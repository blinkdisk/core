// Package snapshotmaintenance provides helpers to run snapshot GC and low-level repository snapshotmaintenance.
package snapshotmaintenance

import (
	"context"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/snapshot/snapshotgc"
)

// ErrReadonly indicates a failure when attempting to run maintenance on a read-only repository.
var ErrReadonly = errors.New("not running maintenance on read-only repository connection")

// Run runs the complete snapshot and repository maintenance.
func Run(ctx context.Context, dr repo.DirectRepositoryWriter, mode maintenance.Mode, force bool, safety maintenance.SafetyParameters) error {
	_, err := RunWithResult(ctx, dr, mode, Options{Force: force, Safety: safety})
	return err
}

// Options controls how a maintenance cycle is run.
type Options struct {
	Force       bool
	Safety      maintenance.SafetyParameters
	VerifyQuick bool // check references before compaction even when no GC is due
}

// Result identifies the cycle that acquired the lock and the reference time
// used to schedule the next run.
type Result struct {
	Mode        maintenance.Mode
	ScheduledAt time.Time
}

// RunWithResult reports the cycle that actually acquired the local lock and ran.
// No work being due and a busy lock both return ModeNone.
func RunWithResult(ctx context.Context, dr repo.DirectRepositoryWriter, mode maintenance.Mode, opt Options) (Result, error) {
	result := Result{Mode: maintenance.ModeNone}
	if dr.ClientOptions().ReadOnly {
		return result, ErrReadonly
	}

	dr.LogManager().Enable()

	err := maintenance.RunExclusive(ctx, dr, mode, opt.Force,
		func(ctx context.Context, runParams maintenance.RunParameters) error {
			result = Result{Mode: runParams.Mode, ScheduledAt: runParams.ScheduledAt}
			// The lock is held and the indexes have just been refreshed.
			// Full GC already verifies the same references before deletion.
			if runParams.Mode == maintenance.ModeFull {
				if err := snapshotgc.Run(ctx, dr, true, opt.Safety, runParams.MaintenanceStartTime); err != nil {
					return errors.Wrap(err, "snapshot GC failure")
				}
			} else if opt.VerifyQuick {
				if err := snapshotgc.VerifyReferences(ctx, dr); err != nil {
					return errors.Wrap(err, "verify references before quick maintenance")
				}
			}

			//nolint:wrapcheck
			return maintenance.Run(ctx, runParams, opt.Safety)
		})
	return result, err
}
