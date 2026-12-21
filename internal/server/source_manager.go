package server

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/uitask"
	"github.com/kopia/kopia/internal/vaultmaintenance"
	"github.com/kopia/kopia/notification/notifydata"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/upload"
)

const (
	failedSnapshotRetryInterval = 5 * time.Minute
	refreshTimeout              = 30 * time.Second // max amount of time to refresh a single source
)

type sourceManagerServerInterface interface {
	runSnapshotTask(ctx context.Context, src snapshot.SourceInfo, inner func(ctx context.Context, ctrl uitask.Controller, result *notifydata.ManifestWithError) error) error
	refreshScheduler(reason string)
	taskManager() *uitask.Manager
}

// sourceManager manages the state machine of each source
// Possible states:
//
// - INITIALIZING - fetching configuration from repository
// - READY - waiting for next snapshot
// - PAUSED - inactive
// - FAILED - inactive
// - UPLOADING - uploading a snapshot.
type sourceManager struct {
	upload.NullUploadProgress

	server           sourceManagerServerInterface
	vaultMaintenance *vaultmaintenance.Manager

	src              snapshot.SourceInfo
	rep              repo.Repository
	closed           chan struct{}
	snapshotRequests chan struct{}
	wg               sync.WaitGroup
	refreshMutex     sync.Mutex

	// +checklocks:sourceMutex
	name string
	// +checklocks:sourceMutex
	emoji string
	// +checklocks:sourceMutex
	initialSourceType string

	sourceMutex sync.RWMutex
	// +checklocks:sourceMutex
	uploader *upload.Uploader
	// +checklocks:sourceMutex
	pol policy.SchedulingPolicy
	// +checklocks:sourceMutex
	state string
	// +checklocks:sourceMutex
	nextSnapshotTime *time.Time
	// +checklocks:sourceMutex
	lastSnapshot *snapshot.Manifest
	// +checklocks:sourceMutex
	lastCompleteSnapshot *snapshot.Manifest
	// +checklocks:sourceMutex
	manifestsSinceLastCompleteSnapshot []*snapshot.Manifest
	// +checklocks:sourceMutex
	paused bool
	// +checklocks:sourceMutex
	policyPaused bool
	// +checklocks:sourceMutex
	backupPause string
	// +checklocks:sourceMutex
	queued snapshotRequest
	// +checklocks:sourceMutex
	interruptible bool
	// +checklocks:sourceMutex
	interrupted bool
	// +checklocks:sourceMutex
	resumePending bool
	// +checklocks:sourceMutex
	currentTask string
	// +checklocks:sourceMutex
	lastSnapshotTask *uitask.Info
	// +checklocks:sourceMutex
	lastBackupOutcome *serverapi.SourceBackupOutcome
	// +checklocks:sourceMutex
	lastAttemptedSnapshotTime fs.UTCTimestamp
	// +checklocks:sourceMutex
	isReadOnly bool

	progress     *upload.CountingUploadProgress
	outcomeStore sourceBackupOutcomeStore
}

func (s *sourceManager) Status() *serverapi.SourceStatus {
	s.sourceMutex.RLock()
	defer s.sourceMutex.RUnlock()

	st := &serverapi.SourceStatus{
		Name:              s.name,
		Emoji:             s.emoji,
		InitialSourceType: s.initialSourceType,
		Source:            s.src,
		Status:            s.state,
		PolicyPaused:      s.policyPaused,
		NextSnapshotTime:  s.nextSnapshotTime,
		SchedulingPolicy:  s.pol,
		LastSnapshot:      s.lastSnapshot,
		LastSnapshotTask:  s.lastSnapshotTask,
		LastBackupOutcome: s.lastBackupOutcome,
	}

	if s.policyPaused {
		st.Status = "PAUSED"
		st.NextSnapshotTime = nil
	} else if st.Status == "IDLE" || st.Status == "PENDING" {
		if s.paused || s.backupPause == pauseAll {
			st.Status = "PAUSED"
		} else if s.backupPause == pauseScheduled && s.queued != manualSnapshot {
			st.Status = "IDLE"
		}
	}

	if st.Status == "UPLOADING" {
		c := s.progress.Snapshot()

		st.UploadCounters = &c

		st.CurrentTask = s.currentTask
		if s.currentTask != "" {
			if taskInfo, ok := s.server.taskManager().GetTask(s.currentTask); ok {
				st.CurrentTaskStatus = string(taskInfo.Status)
				st.LastSnapshotTask = &taskInfo
			}
		}
	}

	return st
}

func (s *sourceManager) setStatus(stat string) {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.state = stat
}

func (s *sourceManager) getNextSnapshotTime() (time.Time, bool) {
	s.sourceMutex.RLock()
	defer s.sourceMutex.RUnlock()

	if s.nextSnapshotTime == nil || s.paused || s.policyPaused || s.queued != noSnapshot || s.currentTask != "" {
		return time.Time{}, false
	}

	return *s.nextSnapshotTime, true
}

func (s *sourceManager) finishSnapshotTask(ctx context.Context, manifest *snapshot.Manifest) {
	s.sourceMutex.Lock()

	taskInfo, ok := s.server.taskManager().GetTask(s.currentTask)
	if ok {
		taskInfo.LogLines = nil
		s.lastSnapshotTask = &taskInfo
	}

	s.currentTask = ""
	s.sourceMutex.Unlock()

	if ok {
		s.recordBackupOutcome(ctx, taskInfo, manifest)
	}
}

func (s *sourceManager) setNextSnapshotTime(t time.Time) {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.nextSnapshotTime = &t
}

func (s *sourceManager) setUploader(u *upload.Uploader) {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.uploader = u
	if u == nil {
		s.interruptible = false
	} else if s.interrupted {
		u.Cancel()
	}
}

func (s *sourceManager) start(ctx context.Context, isLocal bool) {
	outcome, err := s.outcomeStore.load()
	if err != nil {
		userLog(ctx).Errorf("unable to load backup outcome for %v: %v", s.src, err)
	}

	s.sourceMutex.Lock()
	s.lastBackupOutcome = outcome
	s.isReadOnly = !isLocal
	s.sourceMutex.Unlock()

	s.refreshStatus(ctx)

	if isLocal {
		if outcome != nil && outcome.Status == "SUCCESS" && s.vaultMaintenance != nil && s.src.UserName == s.rep.ClientOptions().Username {
			s.vaultMaintenance.BackupSucceeded(ctx)
		}
		s.loadResumeMarker(ctx)
	}

	s.wg.Go(func() { s.run(ctx, isLocal) })
}

func (s *sourceManager) run(ctx context.Context, isLocal bool) {
	// make sure we run in a detached context, which ignores outside cancellation and deadline.
	ctx = context.WithoutCancel(ctx)

	s.setStatus("INITIALIZING")
	defer s.setStatus("STOPPED")

	if isLocal {
		s.runLocal(ctx)
	} else {
		s.runReadOnly()
	}
}

func (s *sourceManager) runLocal(ctx context.Context) {
	s.setStatus("IDLE")

	for {
		select {
		case <-s.closed:
			return

		case <-s.snapshotRequests:
			s.sourceMutex.Lock()
			if !s.readyLocked() {
				s.sourceMutex.Unlock()
				continue
			}

			s.state = "PENDING"
			s.sourceMutex.Unlock()

			userLog(ctx).Debugw("snapshotting", "source", s.src)

			var manifest snapshot.Manifest
			var started bool

			err := s.server.runSnapshotTask(ctx, s.src, func(ctx context.Context, ctrl uitask.Controller, result *notifydata.ManifestWithError) error {
				started = s.beginSnapshot(ctx, ctrl.CurrentTaskID())
				if !started {
					return errBackupDeferred
				}

				err := s.snapshotInternal(ctx, ctrl, result)
				manifest = result.Manifest

				if s.endSnapshot() {
					return errBackupDeferred
				}

				return err
			})
			s.finishSnapshotTask(ctx, &manifest)

			if err != nil && !errors.Is(err, errBackupDeferred) {
				userLog(ctx).Errorf("snapshot error: %v", err)

				s.backoffBeforeNextSnapshot()
			} else if started {
				s.refreshStatus(ctx)
			}

			s.server.refreshScheduler("snapshot finished")

			s.setStatus("IDLE")
		}
	}
}

func (s *sourceManager) backoffBeforeNextSnapshot() {
	if _, ok := s.getNextSnapshotTime(); !ok {
		return
	}

	s.setNextSnapshotTime(clock.Now().Add(failedSnapshotRetryInterval))
}

func (s *sourceManager) isRunningReadOnly() bool {
	s.sourceMutex.RLock()
	defer s.sourceMutex.RUnlock()

	return s.isReadOnly
}

func (s *sourceManager) runReadOnly() {
	s.setStatus("REMOTE")

	// wait until closed
	<-s.closed
}

func (s *sourceManager) upload(ctx context.Context) serverapi.SourceActionResponse {
	userLog(ctx).Infof("upload triggered via API: %v", s.src)

	return serverapi.SourceActionResponse{Success: s.requestSnapshot(ctx)}
}

func (s *sourceManager) cancel(ctx context.Context) serverapi.SourceActionResponse {
	userLog(ctx).Debugw("cancel triggered via API", "source", s.src)

	s.sourceMutex.Lock()
	s.cancelActiveLocked()
	s.sourceMutex.Unlock()

	return serverapi.SourceActionResponse{Success: true}
}

// A canceled file upload can return an error instead of an incomplete
// manifest. Mark its task canceled so neither form generates a failure.
// +checklocks:s.sourceMutex
func (s *sourceManager) cancelActiveLocked() {
	if !s.interruptible {
		return
	}

	s.interrupted = true
	s.interruptible = false
	s.server.taskManager().CancelTask(s.currentTask)
	if s.uploader != nil {
		s.uploader.Cancel()
	}
}

func (s *sourceManager) pause(ctx context.Context) serverapi.SourceActionResponse {
	userLog(ctx).Debugw("pause triggered via API", "source", s.src)

	s.sourceMutex.Lock()
	s.paused = true
	s.cancelActiveLocked()
	s.sourceMutex.Unlock()

	s.server.refreshScheduler("source paused")

	return serverapi.SourceActionResponse{Success: true}
}

func (s *sourceManager) resume(ctx context.Context) serverapi.SourceActionResponse {
	userLog(ctx).Debugw("resume triggered via API", "source", s.src)

	s.sourceMutex.Lock()
	if s.paused && s.nextSnapshotTime == nil {
		s.nextSnapshotTime = s.findClosestNextSnapshotTimeReadLocked()
	}
	s.paused = false
	s.wakeLocked()
	s.sourceMutex.Unlock()

	s.server.refreshScheduler("source unpaused")

	return serverapi.SourceActionResponse{Success: true}
}

func (s *sourceManager) stop(_ context.Context) {
	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.cancelActiveLocked()
	close(s.closed)
}

func (s *sourceManager) waitUntilStopped() {
	s.wg.Wait()
}

func (s *sourceManager) snapshotInternal(ctx context.Context, ctrl uitask.Controller, result *notifydata.ManifestWithError) error {
	localEntry, err := localfs.NewEntry(s.src.Path)
	if err != nil {
		return errors.Wrap(err, "unable to create local filesystem")
	}

	onUpload := func(int64) {}

	s.sourceMutex.Lock()
	manifestsSinceLastCompleteSnapshot := append([]*snapshot.Manifest(nil), s.manifestsSinceLastCompleteSnapshot...)
	s.lastAttemptedSnapshotTime = fs.UTCTimestampFromTime(clock.Now())
	s.sourceMutex.Unlock()

	if len(manifestsSinceLastCompleteSnapshot) > 0 {
		result.Previous = manifestsSinceLastCompleteSnapshot[0]
	}

	//nolint:wrapcheck
	return repo.WriteSession(ctx, s.rep, repo.WriteSessionOptions{
		Purpose: "Source Manager Uploader",
		OnUpload: func(numBytes int64) {
			// extra indirection to allow changing onUpload function later
			// once we have the uploader
			onUpload(numBytes)
		},
	}, func(ctx context.Context, w repo.RepositoryWriter) error {
		userLog(ctx).Debugf("uploading %v", s.src)

		u := upload.NewUploader(w)

		ctrl.OnCancel(u.Cancel)

		policyTree, err := policy.TreeForSource(ctx, w, s.src)
		if err != nil {
			return errors.Wrap(err, "unable to create policy getter")
		}

		// The writer may already see a hold that arrived after this task
		// acquired its slot and before the next repository refresh.
		if policyTree.EffectivePolicy().Paused {
			s.sourceMutex.Lock()
			s.setPolicyPausedLocked(ctx, true)
			s.sourceMutex.Unlock()
			return nil
		}

		// set up progress that will keep counters and report to the uitask.
		prog := &uitaskProgress{
			p:    s.progress,
			ctrl: ctrl,
		}
		u.Progress = prog
		onUpload = func(numBytes int64) {
			u.Progress.UploadedBytes(numBytes)
		}

		userLog(ctx).Debugf("starting upload of %v", s.src)
		s.setUploader(u)

		manifest, err := u.Upload(ctx, localEntry, policyTree, s.src, manifestsSinceLastCompleteSnapshot...)

		prog.report(true)
		s.setUploader(nil)

		if err != nil {
			return errors.Wrap(err, "upload error")
		}

		result.Manifest = *manifest

		ignoreIdenticalSnapshot := policyTree.EffectivePolicy().RetentionPolicy.IgnoreIdenticalSnapshots.OrDefault(false)
		if ignoreIdenticalSnapshot && len(manifestsSinceLastCompleteSnapshot) > 0 {
			if manifestsSinceLastCompleteSnapshot[0].RootObjectID() == manifest.RootObjectID() {
				userLog(ctx).Debug("Not saving snapshot because no files have been changed since previous snapshot")
				return nil
			}
		}

		snapshotID, err := snapshot.SaveSnapshot(ctx, w, manifest)
		if err != nil {
			return errors.Wrap(err, "unable to save snapshot")
		}

		if _, err := policy.ApplyRetentionPolicy(ctx, w, s.src, true); err != nil {
			return errors.Wrap(err, "unable to apply retention policy")
		}

		userLog(ctx).Debugf("created snapshot %v", snapshotID)

		return nil
	})
}

// +checklocksread:s.sourceMutex
func (s *sourceManager) findClosestNextSnapshotTimeReadLocked() *time.Time {
	var previousSnapshotTime fs.UTCTimestamp
	if lcs := s.lastCompleteSnapshot; lcs != nil {
		previousSnapshotTime = lcs.StartTime
	}

	// consider attempted snapshots even if they did not end up writing snapshot manifests.
	if s.lastAttemptedSnapshotTime.After(previousSnapshotTime) {
		previousSnapshotTime = s.lastAttemptedSnapshotTime
	}

	t, ok := s.pol.NextSnapshotTime(previousSnapshotTime.ToTime(), clock.Now())
	if !ok {
		return nil
	}

	return &t
}

func (s *sourceManager) refreshStatus(ctx context.Context) {
	// A post-upload refresh and a policy change can run concurrently.
	// Never let an earlier repository read undo a newer hold.
	s.refreshMutex.Lock()
	defer s.refreshMutex.Unlock()

	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()

	pol, _, _, err := policy.GetEffectivePolicy(ctx, s.rep, s.src)
	if err != nil {
		s.setStatus("FAILED")
		return
	}

	if pol.Paused {
		s.sourceMutex.Lock()
		s.setPolicyPausedLocked(ctx, true)
		s.sourceMutex.Unlock()
	}

	snapshots, err := snapshot.ListSnapshots(ctx, s.rep, s.src)
	if err != nil {
		s.setStatus("FAILED")
		return
	}

	s.sourceMutex.Lock()
	defer s.sourceMutex.Unlock()

	s.name = pol.Name
	s.emoji = pol.Emoji
	s.initialSourceType = pol.InitialSourceType
	s.manifestsSinceLastCompleteSnapshot = nil
	s.lastCompleteSnapshot = nil

	snaps := snapshot.SortByTime(snapshots, true)
	if len(snaps) > 0 {
		s.lastSnapshot = snaps[0]
		for _, sn := range snaps {
			s.manifestsSinceLastCompleteSnapshot = append(s.manifestsSinceLastCompleteSnapshot, sn)

			// complete snapshot, end here
			if sn.IncompleteReason == "" {
				s.lastCompleteSnapshot = sn
				break
			}
		}
	} else {
		s.lastSnapshot = nil
	}

	s.refreshScheduleLocked(pol.SchedulingPolicy)
	s.setPolicyPausedLocked(ctx, pol.Paused)
}

// +checklocks:s.sourceMutex
func (s *sourceManager) refreshScheduleLocked(schedule policy.SchedulingPolicy) {
	changed := !reflect.DeepEqual(s.pol, schedule)
	s.pol = schedule

	if changed && s.queued == automaticSnapshot && !s.resumePending {
		s.queued = noSnapshot
	}

	if s.paused {
		s.nextSnapshotTime = nil
		return
	}

	// A periodic repository refresh must not move a deferred fixed-time
	// backup to tomorrow. A new policy or intervening backup supersedes it.
	if due := s.nextSnapshotTime; (s.backupPause != pauseOff || s.policyPaused) && due != nil && !changed &&
		!due.After(clock.Now()) && (s.lastCompleteSnapshot == nil || s.lastCompleteSnapshot.StartTime.ToTime().Before(*due)) {
		return
	}

	s.nextSnapshotTime = s.findClosestNextSnapshotTimeReadLocked()
}

type uitaskProgress struct {
	nextReportTimeNanos atomic.Int64
	p                   *upload.CountingUploadProgress
	ctrl                uitask.Controller
}

// report reports the current progress to UITask.
func (t *uitaskProgress) report(final bool) {
	t.ctrl.ReportCounters(t.p.UITaskCounters(final))
}

// maybeReport occasionally reports current progress to UI task.
func (t *uitaskProgress) maybeReport() {
	n := clock.Now().UnixNano()

	nrt := t.nextReportTimeNanos.Load()
	if n > nrt && t.nextReportTimeNanos.CompareAndSwap(nrt, n+time.Second.Nanoseconds()) {
		t.report(false)
	}
}

// Enabled implements UploadProgress, always returns true.
func (t *uitaskProgress) Enabled() bool {
	return true
}

// UploadStarted is emitted once at the start of an upload.
func (t *uitaskProgress) UploadStarted() {
	t.p.UploadStarted()
	t.maybeReport()
}

// UploadFinished is emitted once at the end of an upload.
func (t *uitaskProgress) UploadFinished() {
	t.p.UploadFinished()
	t.maybeReport()
}

// CachedFile is emitted whenever uploader reuses previously uploaded entry without hashing the file.
func (t *uitaskProgress) CachedFile(path string, size int64) {
	t.p.CachedFile(path, size)
	t.maybeReport()
}

// HashingFile is emitted at the beginning of hashing of a given file.
func (t *uitaskProgress) HashingFile(fname string) {
	t.p.HashingFile(fname)
	t.maybeReport()
}

// FinishedHashingFile is emitted at the end of hashing of a given file.
func (t *uitaskProgress) FinishedHashingFile(fname string, numBytes int64) {
	t.p.FinishedHashingFile(fname, numBytes)
	t.maybeReport()
}

// FinishedFile is emitted when the system is done examining a file.
func (t *uitaskProgress) FinishedFile(fname string, err error) {
	t.p.FinishedFile(fname, err)
	t.maybeReport()
}

// HashedBytes is emitted while hashing any blocks of bytes.
func (t *uitaskProgress) HashedBytes(numBytes int64) {
	t.p.HashedBytes(numBytes)
	t.maybeReport()
}

// Error is emitted when an error is encountered.
func (t *uitaskProgress) Error(path string, err error, isIgnored bool) {
	t.p.Error(path, err, isIgnored)
	t.maybeReport()
}

// UploadedBytes is emitted whenever bytes are written to the blob storage.
func (t *uitaskProgress) UploadedBytes(numBytes int64) {
	t.p.UploadedBytes(numBytes)
	t.maybeReport()
}

// StartedDirectory is emitted whenever a directory starts being uploaded.
func (t *uitaskProgress) StartedDirectory(dirname string) {
	t.p.StartedDirectory(dirname)
	t.maybeReport()

	t.ctrl.ReportProgressInfo(dirname)
}

// FinishedDirectory is emitted whenever a directory is finished uploading.
func (t *uitaskProgress) FinishedDirectory(dirname string) {
	t.p.FinishedDirectory(dirname)
	t.maybeReport()
}

// ExcludedFile is emitted whenever a file is excluded.
func (t *uitaskProgress) ExcludedFile(fname string, numBytes int64) {
	t.p.ExcludedFile(fname, numBytes)
	t.maybeReport()
}

// ExcludedDir is emitted whenever a directory is excluded.
func (t *uitaskProgress) ExcludedDir(dirname string) {
	t.p.ExcludedDir(dirname)
	t.maybeReport()
}

// EstimatedDataSize is emitted whenever the size of upload is estimated.
func (t *uitaskProgress) EstimatedDataSize(fileCount, totalBytes int64) {
	t.p.EstimatedDataSize(fileCount, totalBytes)
	t.maybeReport()
}

// EstimationParameters returns parameters to be used for estimation.
func (t *uitaskProgress) EstimationParameters() upload.EstimationParameters {
	return t.p.EstimationParameters()
}

// +checklocksread:server.serverMutex
func newSourceManager(src snapshot.SourceInfo, server *Server, rep repo.Repository) *sourceManager {
	var repositoryID []byte
	if direct, ok := rep.(repo.DirectRepository); ok {
		repositoryID = direct.UniqueID()
	}

	m := &sourceManager{
		src:              src,
		backupPause:      server.backupPause,
		rep:              rep,
		server:           server,
		vaultMaintenance: server.vaultMaintenance,
		state:            "UNKNOWN",
		closed:           make(chan struct{}),
		snapshotRequests: make(chan struct{}, 1),
		progress:         &upload.CountingUploadProgress{},
		outcomeStore:     newSourceBackupOutcomeStore(server.options.ConfigFile, repositoryID, src),
	}
	m.outcomeStore.events = server.options.BackupEventWriter

	return m
}
