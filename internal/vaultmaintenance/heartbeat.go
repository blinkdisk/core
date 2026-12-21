package vaultmaintenance

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/beforeop"
)

const (
	renewalInterval = 10 * time.Minute
	claimLifetime   = 3 * renewalInterval // well below the 24-hour recovery delay
)

// Use wall time here. On some systems the monotonic clock and timers stop
// during sleep, but another computer can still recover an abandoned claim.
type heartbeat struct {
	now  func() time.Time
	last atomic.Int64
}

func (h *heartbeat) age() time.Duration {
	return h.now().Sub(time.Unix(0, h.last.Load()))
}

func (h *heartbeat) check() error {
	if age := h.age(); age < -5*time.Minute || age >= claimLifetime {
		return ErrBusy
	}
	return nil
}

func (h *heartbeat) renew(ctx context.Context, st blob.Storage, id blob.ID) error {
	if err := h.check(); err != nil {
		return err
	}
	if h.age() < renewalInterval {
		return nil
	}
	if _, err := st.GetMetadata(ctx, id); err != nil {
		return err
	}
	started := h.now()
	if err := st.PutBlob(ctx, id, gather.FromSlice([]byte{1}), blob.PutOptions{}); err != nil {
		return err
	}
	claims, _, err := listClaims(ctx, st)
	if err != nil {
		return err
	}
	if len(claims) != 1 || claims[0].BlobID != id {
		return ErrBusy
	}
	if err := h.check(); err != nil {
		return err
	}
	h.last.Store(started.UnixNano())
	return nil
}

func keepClaim(ctx context.Context, st blob.Storage, id blob.ID) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	h := &heartbeat{now: time.Now}
	h.last.Store(h.now().UnixNano())
	// Check on writes as well as on the timer. On resume a storage worker
	// can run before the first tick of the watchdog.
	guarded := beforeop.WithWriteGuard(ctx, func() error {
		if err := h.check(); err != nil {
			cancel()
			return err
		}
		return ctx.Err()
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := h.renew(guarded, st, id); err != nil {
					return
				}
			}
		}
	}()
	return guarded, func() {
		cancel()
		<-done
	}
}
