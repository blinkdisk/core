package vaultmaintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/internal/listcache"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/maintenance"
)

const (
	claimPrefix   blob.ID = "blinkdisk-maintenance-"
	recoveryDelay         = 24 * time.Hour
	indexWarning          = claimPrefix + "index-warning"
)

var (
	ErrProfile  = errors.New("cannot access the local maintenance profile")
	ErrIndex    = errors.New("maintenance paused after an index error")
	ErrClock    = errors.New("synchronize this computer's clock before changing maintenance")
	ErrBusy     = errors.New("maintenance is already in progress")
	ErrConflict = errors.New("maintenance settings have changed")
	ErrOwner    = errors.New("this computer is not the maintenance owner")
	ErrInvalid  = errors.New("invalid maintenance settings")
	ErrConfirm  = errors.New("confirm that the previous computer has stopped maintenance")
)

// Only enable unattended failover on stores known to implement the read-after-
// write and atomic listing guarantees in blob.Storage. An arbitrary S3-compatible
// endpoint or a mounted sync service may have different consistency semantics.
func coordinatedStorage(ci blob.ConnectionInfo, provider string) bool {
	switch ci.Type {
	case "filesystem":
		// Paths on internal disks can also be synced folders or network
		// mounts. Only an explicitly portable disk can move between hosts.
		return provider == "EXTERNAL_DRIVE"
	case "bdc", "gcs", "azureBlob":
		return true
	case "s3":
		opts, ok := ci.Config.(*s3.Options)
		return ok && (opts.Endpoint == "" || strings.HasSuffix(opts.Endpoint, ".amazonaws.com"))
	default:
		return false
	}
}

func digest(data any) string {
	encoded, _ := json.Marshal(data)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// Recovery is always explicit. It is bound to the exact set shown to the user,
// never a client-provided path, and must not remove a newly acquired claim.
func recoveryToken(claims []blob.Metadata, now time.Time) string {
	if len(claims) == 0 {
		return ""
	}
	for _, c := range claims {
		if !isClaim(c.BlobID) || c.Timestamp.IsZero() || now.Sub(c.Timestamp) < recoveryDelay {
			return ""
		}
	}
	slices.SortFunc(claims, func(a, b blob.Metadata) int { return strings.Compare(string(a.BlobID), string(b.BlobID)) })
	return digest(claims)
}

func isClaim(id blob.ID) bool {
	suffix, ok := strings.CutPrefix(string(id), string(claimPrefix))
	return ok && len(suffix) == 36 && uuid.Validate(suffix) == nil
}

// A repository refresh invalidates the epoch state, but may still reuse
// cached blob lists from before the previous owner released its claim.
func freshListing(ctx context.Context) context.Context {
	return bdc.RequireCompleteListing(listcache.WithForcedRefresh(ctx))
}

func (m *Manager) isCloud() bool {
	return m.dr.BlobReader().ConnectionInfo().Type == "bdc"
}

// A disconnected drive and a missing pack both return ErrBlobNotFound.
// Check the uncached repository ID because the same path can also be reused
// by another drive while this process is running.
func (m *Manager) checkDrive(ctx context.Context) error {
	st := m.dr.BlobReader()
	if st.ConnectionInfo().Type != "filesystem" {
		return nil
	}
	var data gather.WriteBuffer
	defer data.Close()
	if err := st.GetBlob(ctx, format.KopiaRepositoryBlobID, 0, -1, &data); err != nil {
		return err
	}
	header, err := format.ParseKopiaRepositoryJSON(data.ToByteSlice())
	if err != nil {
		return err
	}
	if !bytes.Equal(header.UniqueID, m.dr.UniqueID()) {
		return repo.ErrRepositoryIDMismatch
	}
	return nil
}

func (m *Manager) checkStorage(ctx context.Context) error {
	if !m.isCloud() {
		return m.checkDrive(ctx)
	}
	_, err := blob.ListAllBlobs(bdc.RequireCompleteListing(ctx), m.dr.BlobReader(), claimPrefix)
	return err
}

// Kopia merges tombstones only when they are strictly newer than the entry
// they remove. A lagging client could otherwise leave two live owners.
func (m *Manager) checkManifests(ctx context.Context, resolve bool) error {
	for _, labels := range []map[string]string{{"type": "maintenance"}, preferenceLabels()} {
		md, err := m.dr.FindManifests(ctx, labels)
		if err != nil {
			return err
		}
		if len(md) > 1 && !resolve {
			return ErrConflict
		}
		for _, entry := range md {
			if entry.ModTime.After(m.dr.Time()) {
				return ErrClock
			}
		}
	}
	return nil
}

func (m *Manager) verifyWrite(ctx context.Context, expected *state) error {
	if err := m.dr.Refresh(ctx); err != nil {
		return err
	}
	if err := m.checkManifests(ctx, false); err != nil {
		return err
	}
	current, err := m.read(ctx, m.dr)
	if err != nil {
		return err
	}
	if current.revision() != expected.revision() || digest(current.preference) != digest(expected.preference) {
		return ErrConflict
	}
	return nil
}

// A missing reference must also stop the other installations. Keep this
// warning outside the index we cannot trust. It contains no customer data.
func listClaims(ctx context.Context, st blob.Reader) ([]blob.Metadata, []blob.ID, error) {
	all, err := blob.ListAllBlobs(bdc.RequireCompleteListing(ctx), st, claimPrefix)
	var warnings []blob.ID
	claims := slices.DeleteFunc(all, func(md blob.Metadata) bool {
		suffix, ok := strings.CutPrefix(string(md.BlobID), string(indexWarning)+"-")
		if md.BlobID == indexWarning || (ok && len(suffix) == 36 && uuid.Validate(suffix) == nil) {
			warnings = append(warnings, md.BlobID)
		}
		return !isClaim(md.BlobID)
	})
	return claims, warnings, err
}

// Each incident gets its own random name. A verification may only clear
// warnings already visible when it started, never a concurrent report.
func (m *Manager) publishWarning(ctx context.Context, st blob.Storage) error {
	version := m.recheck.Load()
	id := indexWarning + "-" + blob.ID(uuid.NewString())
	if err := st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}); err != nil {
		return err
	}
	m.profileMu.Lock()
	if m.recheck.Load() == version {
		// Once published, the shared marker is authoritative. A repair on
		// another computer must also unblock this installation. Keep the
		// local recheck so our next run still verifies its own view.
		m.pendingWarning.Store(false)
		m.indexProblem.Store(false)
	}
	m.profileMu.Unlock()
	m.persistCheck(ctx)
	return nil
}

func (m *Manager) acquire(ctx context.Context, st blob.Storage, id blob.ID, change *Change) ([]blob.ID, error) {
	if err := st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}); err != nil {
		return nil, err
	}
	claims, warnings, err := listClaims(ctx, st)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(claims, func(md blob.Metadata) bool { return md.BlobID == id })
	if i < 0 {
		return nil, ErrBusy
	}
	// Kopia refuses maintenance outside these bounds. Check before changing
	// the owner or advancing its schedule, using this fresh storage write.
	storageTime := claims[i].Timestamp
	if maintenance.CheckClockSkew(m.dr.Time(), storageTime) != nil {
		return nil, ErrClock
	}
	if change == nil || change.Recover == "" {
		if len(claims) != 1 {
			return nil, ErrBusy
		}
		return warnings, nil
	}

	// Keep our own claim visible throughout recovery. A newly active claim or
	// a changed assignment invalidates the user's confirmation.
	if err := m.dr.Refresh(ctx); err != nil {
		return nil, err
	}
	if err := m.checkManifests(ctx, change != nil && change.Resolve); err != nil {
		return nil, err
	}
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return nil, err
	}
	if s.revision() != change.Revision {
		return nil, ErrConflict
	}
	claims, _, err = listClaims(ctx, st)
	if err != nil {
		return nil, err
	}
	old := slices.DeleteFunc(claims, func(md blob.Metadata) bool { return md.BlobID == id })
	if recoveryToken(old, storageTime) != change.Recover {
		return nil, ErrConflict
	}
	for _, c := range old {
		if err := st.DeleteBlob(ctx, c.BlobID); err != nil {
			return nil, err
		}
	}
	remaining, warnings, err := listClaims(ctx, st)
	if err != nil {
		return nil, err
	}
	if len(remaining) != 1 || remaining[0].BlobID != id {
		return nil, ErrBusy
	}
	return warnings, nil
}

// Publish one unique intent per contender before listing. Only a sole visible
// contender may proceed. Two simultaneous attempts can both back off, but on a
// strongly consistent store they cannot both enter. Keep the claim until all
// writers have flushed, including on cancellation and failed maintenance.
func (m *Manager) exclusive(ctx context.Context, change *Change, fn func(context.Context, *state) error) error {
	if m.local.ID == "" {
		return ErrProfile
	}
	if change == nil {
		// A scheduled task may have raced a local refresh. Finish the
		// refresh before checking the assignment again under the claim.
		m.op.Lock()
		m.background.Lock()
	} else if !m.tryLockIdle() {
		return ErrBusy
	}
	defer m.unlockOperation()
	return m.exclusiveLocked(ctx, change, fn)
}

func (m *Manager) exclusiveLocked(ctx context.Context, change *Change, fn func(context.Context, *state) error) error {
	ctx = freshListing(ctx)
	if err := m.checkDrive(ctx); err != nil {
		return err
	}
	claims, _, err := listClaims(ctx, m.dr.BlobReader())
	if err != nil {
		return err
	}
	if len(claims) > 0 && (change == nil || change.Recover == "") {
		if err := m.cleanupInterrupted(ctx); err != nil {
			return err
		}
		if claims, _, err = listClaims(ctx, m.dr.BlobReader()); err != nil {
			return err
		}
		if len(claims) > 0 {
			return ErrBusy
		}
	}
	return m.localClaim(ctx, func(ctx context.Context, st blob.Storage, id blob.ID) error {
		ctx, stop := keepClaim(ctx, st, id)
		defer stop()
		warnings, err := m.acquire(ctx, st, id, change)
		if err != nil {
			return err
		}
		if err := m.dr.Refresh(ctx); err != nil {
			return err
		}
		if err := m.checkManifests(ctx, change != nil && change.Resolve); err != nil {
			return err
		}
		s, err := m.read(ctx, m.dr)
		if err != nil {
			return err
		}

		s.warnings = warnings
		s.quarantined = len(warnings) != 0
		before, revision := digest(s.preference), s.revision()
		if err = fn(ctx, s); err != nil {
			if errors.Is(err, ErrIndex) && m.pendingWarning.Load() && s.Mode != External {
				if markErr := m.publishWarning(ctx, st); markErr != nil {
					log(ctx).Warn("Could not share the maintenance warning with other computers")
				}
			}
			return err
		}
		if before != digest(s.preference) || revision != s.revision() {
			if err := m.verifyWrite(ctx, s); err != nil {
				return err
			}
		}
		if !s.quarantined {
			for _, warning := range warnings {
				if err := st.DeleteBlob(ctx, warning); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
