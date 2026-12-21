package vaultmaintenance

import (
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
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/blob/s3"
)

const (
	claimPrefix   blob.ID = "blinkdisk-maintenance-"
	recoveryDelay         = 24 * time.Hour
)

var (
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
func coordinatedStorage(ci blob.ConnectionInfo) bool {
	switch ci.Type {
	case "bdc", "filesystem", "gcs", "azureBlob":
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
		suffix, ok := strings.CutPrefix(string(c.BlobID), string(claimPrefix))
		if !ok || uuid.Validate(suffix) != nil || c.Timestamp.IsZero() || now.Sub(c.Timestamp) < recoveryDelay {
			return ""
		}
	}
	slices.SortFunc(claims, func(a, b blob.Metadata) int { return strings.Compare(string(a.BlobID), string(b.BlobID)) })
	return digest(claims)
}

func (m *Manager) checkCloud(ctx context.Context) error {
	if m.dr.BlobReader().ConnectionInfo().Type != "bdc" {
		return nil
	}
	_, err := blob.ListAllBlobs(bdc.RequireCompleteListing(ctx), m.dr.BlobReader(), claimPrefix)
	return err
}

// Kopia merges tombstones only when they are strictly newer than the entry
// they remove. A lagging client could otherwise leave two live owners.
func (m *Manager) checkManifests(ctx context.Context) error {
	for _, labels := range []map[string]string{{"type": "maintenance"}, preferenceLabels()} {
		md, err := m.dr.FindManifests(ctx, labels)
		if err != nil {
			return err
		}
		if len(md) > 1 {
			return ErrConflict
		}
		if len(md) == 1 && md[0].ModTime.After(m.dr.Time()) {
			return ErrClock
		}
	}
	return nil
}

func (m *Manager) verifyWrite(ctx context.Context, expected *state) error {
	if err := m.dr.Refresh(ctx); err != nil {
		return err
	}
	if err := m.checkManifests(ctx); err != nil {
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

// An active full cycle can take longer than the recovery delay. Renew the
// marker while it runs, and stop if this process loses its claim.
func keepClaim(ctx context.Context, st blob.Storage, id blob.ID) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(recoveryDelay / 12)
		defer ticker.Stop()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := st.GetMetadata(ctx, id); err != nil {
					return
				}
				if err := st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}); err != nil {
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func (m *Manager) acquire(ctx context.Context, st blob.Storage, id blob.ID, change *Change) error {
	if err := st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}); err != nil {
		return err
	}
	claims, err := blob.ListAllBlobs(ctx, st, claimPrefix)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(claims, func(md blob.Metadata) bool { return md.BlobID == id })
	if i < 0 {
		return ErrBusy
	}
	if offset := m.dr.Time().Sub(claims[i].Timestamp); offset < -5*time.Minute || offset > 5*time.Minute {
		return ErrClock
	}
	if change == nil || change.Recover == "" {
		if len(claims) != 1 {
			return ErrBusy
		}
		return nil
	}

	// Keep our own claim visible throughout recovery. A newly active claim or
	// a changed assignment invalidates the user's confirmation.
	if err := m.dr.Refresh(ctx); err != nil {
		return err
	}
	if err := m.checkManifests(ctx); err != nil {
		return err
	}
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return err
	}
	if s.revision() != change.Revision {
		return ErrConflict
	}
	claims, err = blob.ListAllBlobs(ctx, st, claimPrefix)
	if err != nil {
		return err
	}
	old := slices.DeleteFunc(claims, func(md blob.Metadata) bool { return md.BlobID == id })
	if recoveryToken(old, m.dr.Time()) != change.Recover {
		return ErrConflict
	}
	for _, c := range old {
		if err := st.DeleteBlob(ctx, c.BlobID); err != nil {
			return err
		}
	}
	remaining, err := blob.ListAllBlobs(ctx, st, claimPrefix)
	if err != nil {
		return err
	}
	if len(remaining) != 1 || remaining[0].BlobID != id {
		return ErrBusy
	}
	return nil
}

// Publish one unique intent per contender before listing. Only a sole visible
// contender may proceed. Two simultaneous attempts can both back off, but on a
// strongly consistent store they cannot both enter. Keep the claim until all
// writers have flushed, including on cancellation and failed maintenance.
func (m *Manager) exclusive(ctx context.Context, change *Change, fn func(context.Context, *state) error) error {
	if !m.op.TryLock() {
		return ErrBusy
	}
	defer m.op.Unlock()
	ctx = bdc.RequireCompleteListing(ctx)
	if err := m.checkCloud(ctx); err != nil {
		return err
	}
	return repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceClaim"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		st := w.BlobStorage()
		id := claimPrefix + blob.ID(uuid.NewString())
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := st.DeleteBlob(cleanup, id); err != nil && !errors.Is(err, blob.ErrBlobNotFound) {
				log(cleanup).Warn("Could not release the maintenance claim")
			}
		}()
		if err := m.acquire(ctx, st, id, change); err != nil {
			return err
		}
		ctx, stop := keepClaim(ctx, st, id)
		defer stop()
		if err := m.dr.Refresh(ctx); err != nil {
			return err
		}
		if err := m.checkManifests(ctx); err != nil {
			return err
		}
		s, err := m.read(ctx, m.dr)
		if err != nil {
			return err
		}

		before, revision := digest(s.preference), s.revision()
		if err = fn(ctx, s); err != nil {
			return err
		}
		if before != digest(s.preference) || revision != s.revision() {
			return m.verifyWrite(ctx, s)
		}
		return nil
	})
}
