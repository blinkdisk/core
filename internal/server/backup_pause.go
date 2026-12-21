package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/ospath"
	"github.com/kopia/kopia/internal/serverapi"
)

// Electron combines device conditions with the timed pause and owns its expiry.
// Neither kind of hold changes the scheduling policy stored in the repository.
const (
	pauseOff       = "off"
	pauseScheduled = "scheduled"
	pauseAll       = "all"
)

var errBackupDeferred = errors.New("backup deferred")

func validBackupPause(mode string) bool {
	return mode == pauseOff || mode == pauseScheduled || mode == pauseAll
}

func backupsPausedError() *apiError {
	return requestError(serverapi.ErrorBackupsPaused, "backups are paused")
}

func (s *Server) backupsPaused() bool {
	s.serverMutex.RLock()
	defer s.serverMutex.RUnlock()

	return s.backupPause == pauseAll
}

type backupPauseChange struct {
	Mode     string `json:"mode"`
	Sequence uint64 `json:"sequence"`
}

func handleBackupPause(ctx context.Context, rc requestContext) (any, *apiError) {
	var req backupPauseChange

	if err := json.Unmarshal(rc.body, &req); err != nil || !validBackupPause(req.Mode) || req.Sequence == 0 {
		return nil, requestError(serverapi.ErrorMalformedRequest, "invalid backup pause request")
	}

	return rc.srv.setBackupPause(ctx, req), nil
}

func (s *Server) setBackupPause(ctx context.Context, change backupPauseChange) backupPauseChange {
	s.serverMutex.Lock()
	defer s.serverMutex.Unlock()

	// A timed-out request may still be waiting for this lock. Even a no-op
	// must supersede older requests from the same desktop process.
	if change.Sequence <= s.backupPauseSequence {
		return backupPauseChange{Mode: s.backupPause, Sequence: s.backupPauseSequence}
	}

	s.backupPauseSequence = change.Sequence
	if s.backupPause == change.Mode {
		return change
	}

	s.backupPause = change.Mode
	for _, sm := range s.sourceManagers {
		sm.setBackupPause(ctx, change.Mode)
	}

	s.refreshScheduler("backup pause changed")

	return change
}

type snapshotRequest int

const (
	noSnapshot snapshotRequest = iota
	automaticSnapshot
	manualSnapshot
)

func (s *sourceManager) setBackupPause(ctx context.Context, mode string) {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.backupPause = mode
	s.applyBackupHoldsLocked(ctx)
}

// +checklocks:s.sourceMutex
func (s *sourceManager) setPolicyPausedLocked(ctx context.Context, paused bool) {
	if s.policyPaused != paused {
		s.policyPaused = paused
		s.applyBackupHoldsLocked(ctx)
	}
}

// +checklocks:s.sourceMutex
func (s *sourceManager) applyBackupHoldsLocked(ctx context.Context) {
	if (s.backupPause == pauseAll || s.policyPaused) && (s.interruptible || s.queued != noSnapshot) {
		s.deferSnapshotLocked(ctx)
		s.cancelActiveLocked()
	}

	s.wakeLocked()
}

// Scheduled callbacks may already be in flight when the pause starts.
func (s *sourceManager) scheduleAutomaticSnapshot() {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	if s.backupPause != pauseOff || s.paused || s.policyPaused || s.queued != noSnapshot || s.currentTask != "" ||
		s.nextSnapshotTime == nil || s.nextSnapshotTime.After(clock.Now()) {
		return
	}

	s.nextSnapshotTime = nil
	s.queued = automaticSnapshot
	s.wakeLocked()
}

func (s *sourceManager) requestSnapshot(ctx context.Context) bool {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	if s.paused || s.policyPaused {
		return false
	}

	s.nextSnapshotTime = nil
	s.queued = manualSnapshot
	if s.backupPause == pauseAll {
		// A source creation accepted before the pause may finish writing its
		// policy while paused. Keep its initial backup for later.
		s.deferSnapshotLocked(ctx)
	}

	s.wakeLocked()

	return true
}

// +checklocksread:s.sourceMutex
func (s *sourceManager) readyLocked() bool {
	return !s.paused && !s.policyPaused && s.backupPause != pauseAll && s.queued != noSnapshot &&
		(s.backupPause != pauseScheduled || s.queued == manualSnapshot)
}

// +checklocks:s.sourceMutex
func (s *sourceManager) wakeLocked() {
	if s.readyLocked() {
		select {
		case s.snapshotRequests <- struct{}{}:
		default:
		}
	}
}

// The channel is only a wake-up. Recheck after waiting for a parallel
// upload slot, so a newly paused task cannot slip through the queue.
func (s *sourceManager) beginSnapshot(ctx context.Context, taskID string) bool {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	if !s.readyLocked() {
		return false
	}

	select {
	case <-s.closed:
		return false
	default:
	}

	if s.resumePending {
		s.clearResumeMarker(ctx)
		s.resumePending = false
	}

	s.queued = noSnapshot
	s.interruptible = true
	s.currentTask = taskID
	s.state = "UPLOADING"

	return true
}

func (s *sourceManager) endSnapshot() bool {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	interrupted := s.interrupted
	s.interrupted = false
	s.interruptible = false

	return interrupted
}

// A zero-byte marker alongside this source's hashed outcome file lets an
// interrupted manual backup survive restarting a server with no schedule.
func (s *sourceManager) resumeMarker() string {
	if s.outcomeStore.filename == "" {
		return ""
	}

	return ospath.SafeLongFilename(s.outcomeStore.filename + ".resume")
}

// +checklocks:s.sourceMutex
func (s *sourceManager) deferSnapshotLocked(ctx context.Context) {
	// A restart after a timed pause must also respect battery/network holds.
	s.queued = automaticSnapshot
	if s.resumePending {
		return
	}

	s.resumePending = true
	if marker := s.resumeMarker(); marker != "" {
		err := os.MkdirAll(filepath.Dir(marker), 0o700)
		if err == nil {
			err = atomicfile.Write(marker, bytes.NewReader(nil))
		}
		if err != nil {
			userLog(ctx).Warnf("unable to persist interrupted backup: %v", err)
		}
	}
}

func (s *sourceManager) loadResumeMarker(ctx context.Context) {
	marker := s.resumeMarker()
	if marker == "" {
		return
	}

	if _, err := os.Stat(marker); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			userLog(ctx).Warnf("unable to check interrupted backup: %v", err)
		}

		return
	}

	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.resumePending = true
	s.queued = automaticSnapshot
	s.wakeLocked()
}

func (s *sourceManager) clearResumeMarker(ctx context.Context) {
	if marker := s.resumeMarker(); marker != "" {
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			userLog(ctx).Warnf("unable to clear interrupted backup: %v", err)
		}
	}
}
