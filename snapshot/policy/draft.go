package policy

import (
	"context"
	"strings"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
)

// A draft must be invisible to Kopia's source discovery and policy inheritance,
// including clients that know nothing about BlinkDisk.
const draftManifestType = "blinkdisk-policy-draft"

// Older clients stored unfinished policies under a synthetic username. History
// may still exist under that identity even after its policy has been discarded.
const legacyDraftPrefix = "BLINKDISK-DRAFT-"

// IsLegacyDraft identifies old draft sources, never matching the current profile
// itself or a file name that happens to start with the prefix.
func IsLegacyDraft(rep repo.Repository, src snapshot.SourceInfo) bool {
	return src.Path != "" && src.Host != "" && src.UserName != rep.ClientOptions().Username &&
		strings.HasPrefix(src.UserName, legacyDraftPrefix) && len(src.UserName) > len(legacyDraftPrefix)
}

// Draft contains all live revisions of one draft, including concurrent edits.
type Draft struct {
	entries []*manifest.EntryMetadata
}

// Exists reports whether the draft has been saved.
func (d Draft) Exists() bool {
	return len(d.entries) > 0
}

// Load reads the latest revision, with the original profile name.
func (d Draft) Load(ctx context.Context, rep repo.Repository) (*Policy, error) {
	if !d.Exists() {
		return nil, ErrPolicyNotFound
	}

	p, err := GetPolicyByID(ctx, rep, manifest.PickLatestID(d.entries))
	if err != nil {
		return nil, err
	}

	if p.Labels[typeKey] == ManifestType {
		p.Labels[UsernameLabel] = strings.TrimPrefix(p.Labels[UsernameLabel], legacyDraftPrefix)
	}

	return p, nil
}

// Remove deletes only draft manifests. Even legacy snapshots are left intact.
func (d Draft) Remove(ctx context.Context, w repo.RepositoryWriter) error {
	for _, entry := range d.entries {
		if err := w.DeleteManifest(ctx, entry.ID); err != nil {
			return errors.Wrap(err, "unable to discard draft")
		}
	}

	return nil
}

// FindDraft looks up a draft by its actual host, profile and path.
func FindDraft(ctx context.Context, rep repo.Repository, target snapshot.SourceInfo) (Draft, error) {
	drafts, err := findDrafts(ctx, rep, &target)
	return drafts[target], err
}

// ListDrafts returns only draft metadata, without loading every policy body.
func ListDrafts(ctx context.Context, rep repo.Repository) (map[snapshot.SourceInfo]Draft, error) {
	return findDrafts(ctx, rep, nil)
}

// HasBackupSource uses the same two kinds of records as the scheduler. A
// different client may have registered the path while a draft was open.
func HasBackupSource(ctx context.Context, rep repo.Repository, target snapshot.SourceInfo) (bool, error) {
	policies, err := rep.FindManifests(ctx, LabelsForSource(target))
	if err != nil {
		return false, errors.Wrap(err, "unable to check for a source policy")
	}

	if len(policies) > 0 {
		return true, nil
	}

	history, err := snapshot.ListSnapshotManifests(ctx, rep, &target, nil)
	if err != nil {
		return false, errors.Wrap(err, "unable to check for previous backups")
	}

	return len(history) > 0, nil
}

// IsDraftOnly protects unconfirmed locations without disabling a real backup
// if a second client registered it while a stale draft was open.
func IsDraftOnly(ctx context.Context, rep repo.Repository, target snapshot.SourceInfo) (bool, error) {
	if IsLegacyDraft(rep, target) {
		return true, nil
	}

	draft, err := FindDraft(ctx, rep, target)
	if err != nil || !draft.Exists() {
		return false, err
	}

	active, err := HasBackupSource(ctx, rep, target)
	return !active, err
}

func findDrafts(ctx context.Context, rep repo.Repository, target *snapshot.SourceInfo) (map[snapshot.SourceInfo]Draft, error) {
	result := map[snapshot.SourceInfo]Draft{}
	for _, kind := range []string{draftManifestType, ManifestType} {
		labels := map[string]string{typeKey: kind, PolicyTypeLabel: PolicyTypePath}
		if target != nil {
			labels[HostnameLabel], labels[UsernameLabel], labels[PathLabel] = target.Host, target.UserName, target.Path
			if kind == ManifestType {
				labels[UsernameLabel] = legacyDraftPrefix + target.UserName
			}
		}

		entries, err := rep.FindManifests(ctx, labels)
		if err != nil {
			return nil, errors.Wrap(err, "unable to find policy drafts")
		}

		for _, entry := range entries {
			src := snapshot.SourceInfo{
				Host: entry.Labels[HostnameLabel], UserName: entry.Labels[UsernameLabel], Path: entry.Labels[PathLabel],
			}
			if kind == ManifestType {
				if !IsLegacyDraft(rep, src) {
					continue
				}

				src.UserName = strings.TrimPrefix(src.UserName, legacyDraftPrefix)
			}

			d := result[src]
			d.entries = append(d.entries, entry)
			result[src] = d
		}
	}

	return result, nil
}

// SaveDraft writes settings without registering a source. Editing a legacy
// draft migrates it in the same write session.
func SaveDraft(ctx context.Context, w repo.RepositoryWriter, src snapshot.SourceInfo, p *Policy, previous Draft) error {
	if src.Host == "" || src.UserName == "" || src.Path == "" {
		return errors.New("draft requires a source")
	}

	if err := ValidatePolicy(src, p); err != nil {
		return err
	}

	if err := validatePolicyPath(src.Path); err != nil {
		return err
	}

	labels := LabelsForSource(src)
	labels[typeKey] = draftManifestType
	if _, err := w.PutManifest(ctx, labels, p); err != nil {
		return errors.Wrap(err, "unable to save draft")
	}

	return previous.Remove(ctx, w)
}
