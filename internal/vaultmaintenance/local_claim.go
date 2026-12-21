package vaultmaintenance

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/internal/ospath"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
)

// Keep the exact random claim name on this installation, never a hostname
// or a device identifier in public storage. The OS releases the file lock
// when the process dies. A second live worker cannot clean up its claim.
func (m *Manager) localClaim(ctx context.Context, fn func(context.Context, blob.Storage, blob.ID) error) (result error) {
	defer func() { m.profileIssue.Store(errors.Is(result, ErrProfile)) }()
	path := ospath.SafeLongFilename(m.file + ".claim")
	lock := flock.New(path + ".lock")
	ok, err := lock.TryLock()
	if err != nil {
		return ErrProfile
	}
	if !ok {
		return ErrBusy
	}
	defer lock.Unlock() //nolint:errcheck

	return repo.DirectWriteSession(ctx, m.dr, repo.WriteSessionOptions{Purpose: "maintenanceClaim"}, func(ctx context.Context, w repo.DirectRepositoryWriter) error {
		st := w.BlobStorage()
		previous, err := os.ReadFile(path)
		switch {
		case err == nil:
			m.RequireVerification()
			id, err := uuid.ParseBytes(previous)
			if err != nil || id.String() != string(previous) {
				// We lost the proof of ownership. Discard only the corrupt
				// local record. Remote claims still need explicit recovery.
				if err := os.Remove(path); err != nil {
					return ErrProfile
				}
			} else if err := m.releaseClaim(ctx, st, claimPrefix+blob.ID(id.String()), path); err != nil {
				return err
			}
		case !errors.Is(err, os.ErrNotExist):
			return ErrProfile
		}
		if fn == nil {
			return nil
		}
		suffix := uuid.NewString()
		if err := atomicfile.Write(m.file+".claim", strings.NewReader(suffix)); err != nil {
			return ErrProfile
		}
		id := claimPrefix + blob.ID(suffix)
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := m.releaseClaim(cleanup, st, id, path); err != nil {
				log(cleanup).Warn("Could not release the maintenance claim")
			}
		}()
		return fn(ctx, st, id)
	})
}

func (m *Manager) releaseClaim(ctx context.Context, st blob.Storage, id blob.ID, path string) error {
	// DeleteBlob succeeds on an absent path. Keep the journal until the
	// original drive is available to actually remove the claim.
	if err := m.checkDrive(ctx); err != nil {
		return err
	}
	if err := st.DeleteBlob(ctx, id); err != nil && !errors.Is(err, blob.ErrBlobNotFound) {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrProfile
	}
	return nil
}

func (m *Manager) cleanupInterrupted(ctx context.Context) error {
	if _, err := os.Stat(ospath.SafeLongFilename(m.file + ".claim")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return m.localClaim(ctx, nil)
}
