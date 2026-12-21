package server

import (
	"context"
	"sync"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/vaultmaintenance"
	"github.com/kopia/kopia/notification"
	"github.com/kopia/kopia/notification/notifydata"
	"github.com/kopia/kopia/notification/notifytemplate"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/maintenance"
)

type srvMaintenance struct {
	triggerChan chan maintenance.Mode
	vault       *vaultmaintenance.Manager
	lifetime    context.Context //nolint:containedctx
	closed      chan struct{}
	cancelCtx   context.CancelFunc
	srv         maintenanceManagerServerInterface
	wg          sync.WaitGroup
	dr          repo.DirectRepository

	minMaintenanceInterval time.Duration // +checklocksignore

	mu sync.Mutex
	//+checklocks:mu
	cachedNextMaintenanceTime time.Time
	//+checklocks:mu
	nextMaintenanceNoEarlierThan time.Time
	//+checklocks:mu
	retryDelay time.Duration
}

type maintenanceManagerServerInterface interface {
	runMaintenanceTask(ctx context.Context, dr repo.DirectRepository, vm *vaultmaintenance.Manager, mode maintenance.Mode) error
	refreshScheduler(reason string)
	enableErrorNotifications() bool
	notificationTemplateOptions() notifytemplate.Options
}

func (s *srvMaintenance) trigger() {
	s.beforeRun()

	select {
	case s.triggerChan <- maintenance.ModeAuto:
	default:
	}
}

func (s *srvMaintenance) stop(ctx context.Context) {
	// cancel context for any running maintenance
	s.cancelCtx()

	// stop the goroutine and wait for it
	close(s.closed)
	s.wg.Wait()

	userLog(ctx).Debug("maintenance manager stopped")
}

func (s *srvMaintenance) beforeRun() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// make sure we're not scheduling next maintenance until we refresh
	s.cachedNextMaintenanceTime = time.Time{}
}

func (s *srvMaintenance) afterFailedRun() {
	s.mu.Lock()
	defer s.mu.Unlock()

	// A transient preflight failure can otherwise restart a large snapshot
	// walk every minute without ever reaching Kopia's schedule update.
	delay := s.minMaintenanceInterval
	if s.vault != nil {
		s.retryDelay = min(time.Hour, max(time.Minute, 2*s.retryDelay))
		delay = max(delay, s.retryDelay)
	}
	s.nextMaintenanceNoEarlierThan = clock.Now().Add(delay)
}

func (s *srvMaintenance) afterSuccessfulRun() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retryDelay = 0
	s.nextMaintenanceNoEarlierThan = time.Time{}
}

func (s *srvMaintenance) refresh(ctx context.Context, notify bool) {
	if notify {
		defer s.srv.refreshScheduler("maintenance schedule changed")
	}

	if err := s.refreshNext(ctx); err != nil {
		userLog(ctx).Debugw("unable to refresh maintenance manager", "err", err)
	}
}

func (s *srvMaintenance) refreshNext(ctx context.Context) error {
	var nmt time.Time
	var err error
	if s.vault != nil {
		nmt, err = s.vault.Next(ctx)
	} else {
		nmt, err = maintenance.TimeToAttemptNextMaintenance(ctx, s.dr)
	}
	if err != nil {
		return errors.Wrap(err, "unable to get next maintenance time")
	}

	// The backup scheduler reads this cache under the server lock. Never
	// block it behind a network request to the maintenance store.
	s.mu.Lock()
	defer s.mu.Unlock()

	if !nmt.IsZero() && nmt.Before(s.nextMaintenanceNoEarlierThan) {
		nmt = s.nextMaintenanceNoEarlierThan
	}

	s.cachedNextMaintenanceTime = nmt

	return nil
}

func (s *srvMaintenance) nextMaintenanceTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.cachedNextMaintenanceTime
}

// Starts a periodic, background srvMaintenance task. Returns nil if no task was created.
func maybeStartMaintenanceManager(
	ctx context.Context,
	rep repo.Repository,
	srv maintenanceManagerServerInterface,
	minMaintenanceInterval time.Duration,
	vm *vaultmaintenance.Manager,
) *srvMaintenance {
	// Check whether maintenance can be run and avoid unnecessarily starting a task that
	// would fail later. Don't start a task when the repo is either:
	// - not direct; or
	// - read only.
	// Note: the repo owner is not checked here since the repo owner can be externally
	// changed while the server is running. The server would pick up the new owner
	// the next time a maintenance task executes.
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return nil
	}

	if rep.ClientOptions().ReadOnly {
		userLog(ctx).Warnln("the repository connection is read-only, maintenance tasks will not be performed on this repository")

		return nil
	}

	mctx, cancel := context.WithCancel(ctx)

	m := srvMaintenance{
		triggerChan:            make(chan maintenance.Mode, 1),
		vault:                  vm,
		lifetime:               mctx,
		closed:                 make(chan struct{}),
		srv:                    srv,
		cancelCtx:              cancel,
		minMaintenanceInterval: minMaintenanceInterval,
		dr:                     dr,
	}

	m.wg.Add(1)

	userLog(ctx).Debug("starting maintenance manager")

	if vm != nil {
		vm.RequestCheck()
	} else {
		m.refresh(ctx, false)
	}

	go func() {
		defer m.wg.Done()

		for {
			select {
			case <-vm.Checks():
				if err := vm.Check(mctx); err != nil {
					userLog(ctx).Debugw("unable to check maintenance devices", "err", err)
				}
				m.refresh(mctx, true)
			case mode := <-m.triggerChan:
				userLog(ctx).Debug("starting maintenance task")

				m.beforeRun()

				t0 := clock.Now()

				if err := srv.runMaintenanceTask(mctx, dr, vm, mode); err != nil {
					userLog(ctx).Debugw("maintenance task failed", "err", err)
					m.afterFailedRun()

					if srv.enableErrorNotifications() && !errors.Is(err, vaultmaintenance.ErrBusy) && !errors.Is(err, vaultmaintenance.ErrOwner) {
						notification.Send(ctx,
							rep,
							"generic-error",
							notifydata.NewErrorInfo("Maintenance", "Scheduled Maintenance", t0, clock.Now(), err),
							notification.SeverityError,
							srv.notificationTemplateOptions(),
						)
					}
				} else if vm != nil {
					m.afterSuccessfulRun()
				}

				m.refresh(mctx, true)

			case <-m.closed:
				userLog(ctx).Debug("stopping maintenance manager")
				return
			}
		}
	}()

	return &m
}
