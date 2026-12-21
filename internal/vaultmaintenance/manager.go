// Package vaultmaintenance coordinates the desktop app's use of Kopia maintenance.
// Kopia's native maintenance parameters and schedule remain authoritative.
package vaultmaintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/internal/ospath"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/logging"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
)

const (
	Automatic = "automatic"
	Manual    = "manual"
	External  = "external"

	grace = 7 * 24 * time.Hour
)

var log = logging.Module("vault-maintenance")

// The local record is scoped to one repository and client profile. A matching
// hostname, a restored snapshot, or another computer's manifest is not proof
// that this installation has made a backup.
type localProfile struct {
	ID             string    `json:"id"`
	FirstSeen      time.Time `json:"firstSeen"`
	BackedUp       bool      `json:"backedUp"`
	InvalidIndex   bool      `json:"invalidIndex,omitempty"`
	Recheck        bool      `json:"recheck,omitempty"`
	Notify         bool      `json:"notify,omitempty"`
	ImportReviewed bool      `json:"importReviewed,omitempty"`
}

type Manager struct {
	dr             repo.DirectRepository
	native         bool
	provider       string
	local          localProfile
	file           string
	profileMu      sync.Mutex
	profileIssue   atomic.Bool
	eligible       atomic.Bool
	check          chan struct{}
	op             sync.Mutex
	background     sync.Mutex
	running        atomic.Bool
	failed         atomic.Bool
	storageRetryAt atomic.Int64
	indexProblem   atomic.Bool
	pendingWarning atomic.Bool
	importReviewed atomic.Bool
	recheck        atomic.Uint64
	clockSkew      atomic.Bool
}

func nativeVault(id string, repoID []byte) bool {
	suffix, ok := strings.CutPrefix(id, "vlt_")
	return string(repoID) == id || (ok && suffix != "" && string(repoID) == "strg_"+suffix)
}

func New(dr repo.DirectRepository, vaultID, provider string) *Manager {
	if vaultID == "" || dr == nil || dr.ClientOptions().ReadOnly {
		return nil
	}

	m := &Manager{
		dr:       dr,
		native:   nativeVault(vaultID, dr.UniqueID()),
		provider: provider,
		check:    make(chan struct{}, 1),
	}
	key := sha256.Sum256([]byte(dr.ClientOptions().UsernameAtHost()))
	m.file = filepath.Join(dr.ConfigFilename()+".backup-outcomes", hex.EncodeToString(dr.UniqueID()), "maintenance-"+hex.EncodeToString(key[:])+".json")
	data, err := os.ReadFile(ospath.SafeLongFilename(m.file))
	switch {
	case errors.Is(err, os.ErrNotExist):
		m.local = localProfile{ID: uuid.NewString(), FirstSeen: dr.Time()}
		if err := m.persistProfile(); err != nil {
			log(context.Background()).Warn("Unable to persist the local maintenance profile")
			m.local = localProfile{}
		}
	case err != nil || json.Unmarshal(data, &m.local) != nil || uuid.Validate(m.local.ID) != nil || m.local.FirstSeen.IsZero():
		// A temporary read error must not replace the identity of a pinned
		// owner or remove a pending verification.
		log(context.Background()).Warn("Unable to load the local maintenance profile")
		m.local = localProfile{}
	}
	m.eligible.Store(m.local.BackedUp)
	m.indexProblem.Store(m.local.InvalidIndex)
	m.pendingWarning.Store(m.local.Notify)
	m.importReviewed.Store(m.local.ImportReviewed)
	if m.local.Recheck {
		m.recheck.Store(1)
	}
	return m
}

func (m *Manager) persistProfile() error {
	if m.local.ID == "" {
		return ErrProfile
	}
	m.profileMu.Lock()
	defer m.profileMu.Unlock()
	p := m.local
	p.BackedUp = m.eligible.Load()
	p.InvalidIndex = m.indexProblem.Load()
	p.Notify = m.pendingWarning.Load()
	p.ImportReviewed = m.importReviewed.Load()
	p.Recheck = m.recheck.Load() != 0
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(ospath.SafeLongFilename(filepath.Dir(m.file)), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(m.file, bytes.NewReader(data))
}

// Don't write to a suspect repository just to record a failed preflight.
func (m *Manager) persistCheck(ctx context.Context) {
	if err := m.persistProfile(); err != nil {
		log(ctx).Warn("Unable to persist the local maintenance check")
	}
}

func (m *Manager) BackupSucceeded(ctx context.Context) {
	if m == nil || m.local.ID == "" {
		return
	}
	if !m.eligible.Swap(true) {
		if err := m.persistProfile(); err != nil {
			log(ctx).Warn("Unable to persist maintenance eligibility")
		}
	}
	m.RequestCheck()
}

// ImportReviewed remembers the import screen or the first settings review
// on an upgraded installation. It never writes to the shared repository.
func (m *Manager) ImportReviewed(ctx context.Context) {
	if m != nil && !m.native && m.local.ID != "" && !m.importReviewed.Swap(true) {
		m.persistCheck(ctx)
	}
}

func (m *Manager) RequestCheck() {
	if m == nil {
		return
	}
	select {
	case m.check <- struct{}{}:
	default:
	}
}

func (m *Manager) Checks() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.check
}

func (m *Manager) profile() string { return m.dr.ClientOptions().UsernameAtHost() }

type preference struct {
	Version       int       `json:"version"`
	Mode          string    `json:"mode"`
	Owner         string    `json:"owner"`
	OwnerID       string    `json:"ownerID,omitempty"`
	AllowHandoff  bool      `json:"allowHandoff,omitempty"`
	Since         time.Time `json:"since"`
	LastFull      time.Time `json:"lastFull,omitzero"`
	LastQuick     time.Time `json:"lastQuick,omitzero"`
	PlannedFull   time.Time `json:"plannedFull,omitzero"`
	PlannedQuick  time.Time `json:"plannedQuick,omitzero"`
	FullFailures  int       `json:"fullFailures,omitempty"`
	QuickFailures int       `json:"quickFailures,omitempty"`
	FullMissed    time.Time `json:"fullMissed,omitzero"`
	QuickMissed   time.Time `json:"quickMissed,omitzero"`
	InvalidIndex  bool      `json:"invalidIndex,omitempty"`
}

func preferenceLabels() map[string]string {
	return map[string]string{"type": "blinkdisk-maintenance"}
}

func (p preference) save(ctx context.Context, w repo.RepositoryWriter) error {
	_, err := w.ReplaceManifests(ctx, preferenceLabels(), p)
	return errors.Wrap(err, "save maintenance preference")
}

func (m *Manager) Initialize(ctx context.Context, w repo.RepositoryWriter) error {
	if m == nil || m.local.ID == "" {
		return nil
	}
	p := preference{Version: 1, Mode: Automatic, Owner: m.profile(), OwnerID: m.local.ID, Since: w.Time()}
	if err := p.save(ctx, w); err != nil {
		return err
	}
	return m.register(ctx, w)
}

type Device struct {
	ID       string    `json:"id"`
	Profile  string    `json:"profile"`
	LastSeen time.Time `json:"lastSeen"`
	Eligible bool      `json:"eligible,omitempty"`
}

func (m *Manager) device(now time.Time) Device {
	return Device{ID: m.local.ID, Profile: m.profile(), LastSeen: now, Eligible: m.eligible.Load()}
}

func deviceLabels() map[string]string {
	return map[string]string{"type": "blinkdisk-maintenance-device"}
}

func (m *Manager) register(ctx context.Context, w repo.RepositoryWriter) error {
	labels := deviceLabels()
	labels["id"] = m.local.ID
	_, err := w.ReplaceManifests(ctx, labels, m.device(w.Time()))
	return errors.Wrap(err, "register maintenance device")
}

func (m *Manager) devices(ctx context.Context, dr repo.DirectRepository) ([]Device, error) {
	devices := []Device{m.device(dr.Time())}
	md, err := dr.FindManifests(ctx, deviceLabels())
	if err != nil {
		return nil, err
	}
	for _, entry := range md {
		if entry.Labels["id"] == m.local.ID {
			continue
		}
		var d Device
		if _, err = dr.GetManifest(ctx, entry.ID, &d); err != nil {
			return nil, err
		}
		if d.ID != "" && d.ID == entry.Labels["id"] && d.Profile != "" && !d.LastSeen.IsZero() {
			devices = append(devices, d)
		}
	}
	return devices, nil
}

type state struct {
	preference
	params      *maintenance.Params
	schedule    *maintenance.Schedule
	warnings    []blob.ID
	quarantined bool
	interrupted bool
	conflicts   string
}

func (m *Manager) read(ctx context.Context, dr repo.DirectRepository) (*state, error) {
	p, err := maintenance.GetParams(ctx, dr)
	if err != nil {
		return nil, err
	}
	schedule, err := maintenance.GetSchedule(ctx, dr)
	if err != nil {
		return nil, err
	}
	s := &state{params: p, schedule: schedule}
	md, err := dr.FindManifests(ctx, preferenceLabels())
	if err != nil {
		return nil, err
	}
	params, err := dr.FindManifests(ctx, map[string]string{"type": "maintenance"})
	if err != nil {
		return nil, err
	}
	if len(md) > 1 || len(params) > 1 {
		// Bind a repair confirmation to all conflicting entries, including
		// those hidden by Kopia's normal "most recent wins" selection.
		var ids []manifest.ID
		for _, entry := range slices.Concat(md, params) {
			ids = append(ids, entry.ID)
		}
		slices.Sort(ids)
		s.conflicts = digest(ids)
	}
	if len(md) == 0 {
		s.Mode = External
		if m.native {
			s.Mode = Automatic
		}
		s.Owner = p.Owner
		s.Since = m.local.FirstSeen
		if m.native && s.schedule.NextFullMaintenanceTime.IsZero() && s.schedule.NextQuickMaintenanceTime.IsZero() {
			// Older BlinkDisk releases stored the schedule under another name.
			// The native parameter manifest gives us a conservative initial date.
			if len(params) == 1 && !params[0].ModTime.IsZero() {
				s.Since = params[0].ModTime
			}
		}
	} else {
		latest := manifest.PickLatestID(md)
		for _, entry := range md {
			var pref preference
			if _, err := dr.GetManifest(ctx, entry.ID, &pref); err != nil {
				return nil, err
			}
			if pref.Version != 1 || (pref.Mode != Manual && pref.Mode != Automatic && pref.Mode != External) {
				return nil, errors.New("unsupported maintenance preference")
			}
			if entry.ID == latest {
				s.preference = pref
			}
		}
		// An owner changed using Kopia takes precedence, even if a stale
		// BlinkDisk preference still names the previous owner.
		if s.Owner != p.Owner {
			s.Mode = External
			s.Owner = p.Owner
			s.OwnerID = ""
			s.AllowHandoff = false
		}
	}
	if s.Mode != External {
		s.accountForAttempt(schedule.FullAttempt, schedule.NextFullMaintenanceTime, &s.PlannedFull, &s.FullMissed, &s.FullFailures)
		s.accountForAttempt(schedule.QuickAttempt, schedule.NextQuickMaintenanceTime, &s.PlannedQuick, &s.QuickMissed, &s.QuickFailures)
	}
	return s, nil
}

// Kopia advances the schedule before doing the work. Matching an attempt
// without a corresponding result means the process never finished reporting
// that cycle. A different next date can be an intentional pause in Kopia.
func (s *state) accountForAttempt(a *maintenance.CycleAttempt, next time.Time, planned, missed *time.Time, failures *int) {
	if a == nil || !a.Next.Equal(next) || a.Due.IsZero() || next.Equal(*planned) {
		return
	}
	s.interrupted = true
	*planned = next
	if missed.IsZero() {
		*missed = a.Due
	}
	(*failures)++
}

func (m *Manager) owns(s *state) bool {
	if m.local.ID == "" || s.conflicts != "" || s.Mode == External || s.Owner != m.profile() {
		return false
	}
	if s.OwnerID != "" {
		return s.OwnerID == m.local.ID
	}
	// Only an existing BlinkDisk installation can resume its own legacy
	// assignment. A Kopia import can have exactly the same user and host.
	return m.native && s.Mode == Automatic && !s.AllowHandoff && m.eligible.Load()
}

func (s *state) deadline() time.Time {
	var due, missed, planned time.Time
	switch {
	case s.params.FullCycle.Enabled:
		due = s.schedule.NextFullMaintenanceTime
		missed = s.FullMissed
		planned = s.PlannedFull
	case s.params.QuickCycle.Enabled:
		due = s.schedule.NextQuickMaintenanceTime
		missed = s.QuickMissed
		planned = s.PlannedQuick
	default:
		return time.Time{}
	}
	// A retry scheduled by BlinkDisk must not reset the grace period.
	// Any other future date may be a deliberate Kopia pause.
	if !missed.IsZero() {
		if deadline := missed.Add(grace); due.Equal(planned) || deadline.After(due) {
			return deadline
		}
		return due
	}
	if due.IsZero() {
		due = s.Since
	}
	if due.IsZero() {
		return time.Time{}
	}
	return due.Add(grace)
}

func (s *state) overdue(now time.Time) bool {
	deadline := s.deadline()
	return !deadline.IsZero() && !now.Before(deadline)
}

func (m *Manager) coordinated(s *state) bool {
	// For an external vault report whether an explicit opt-in can enable
	// future handoffs. canTransfer still requires an active Automatic policy.
	return s.conflicts == "" && (s.Mode == External || s.Version == 1 && (s.OwnerID != "" || s.AllowHandoff)) &&
		coordinatedStorage(m.dr.BlobReader().ConnectionInfo(), m.provider)
}

func (m *Manager) canTransfer(s *state) bool {
	return s.Mode == Automatic && !s.InvalidIndex && !s.quarantined && !m.indexProblem.Load() && m.eligible.Load() && !m.owns(s) && m.coordinated(s)
}

func (s *state) repeatedFailure() bool {
	return s.params.FullCycle.Enabled && s.FullFailures >= 2 || s.params.QuickCycle.Enabled && s.QuickFailures >= 2
}

// Reject competing actions, but let a request wait for a background check
// (e.g. publishing the very warning the user has just asked to verify).
// A manual run keeps its reservation via running until the worker starts.
func (m *Manager) tryLockIdle() bool {
	if !m.op.TryLock() {
		return false
	}
	if m.running.Load() {
		m.op.Unlock()
		return false
	}
	m.background.Lock()
	return true
}

func (m *Manager) unlockOperation() {
	m.background.Unlock()
	m.op.Unlock()
}

func (m *Manager) Refresh(ctx context.Context) error {
	if !m.tryLockIdle() {
		return nil
	}
	defer m.unlockOperation()
	ctx = freshListing(ctx)
	if err := m.checkStorage(ctx); err != nil {
		if errors.Is(err, bdc.ErrUnverifiedListing) {
			return nil
		}
		return err
	}
	return m.dr.Refresh(ctx)
}

func (m *Manager) Next(ctx context.Context) (time.Time, error) {
	ctx = bdc.RequireCompleteListing(ctx)
	if m.local.ID == "" || m.running.Load() || m.indexProblem.Load() {
		return time.Time{}, nil
	}
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return time.Time{}, err
	}
	if s.InvalidIndex {
		return time.Time{}, nil
	}
	var next time.Time
	if m.owns(s) {
		next, err = maintenance.TimeToAttemptNextMaintenance(ctx, m.dr)
	} else if m.canTransfer(s) {
		next = s.deadline()
	}
	if err != nil || next.IsZero() {
		return next, err
	}
	if retry := m.storageRetryAt.Load(); retry != 0 && next.Before(time.Unix(retry, 0)) {
		next = time.Unix(retry, 0)
	}
	claims, warnings, err := listClaims(ctx, m.dr.BlobReader())
	if err != nil || len(warnings) > 0 {
		return time.Time{}, err
	}
	if len(claims) > 0 {
		now := m.dr.Time()
		if recoveryToken(claims, now) != "" {
			return time.Time{}, nil
		}
		if retry := now.Add(5 * time.Minute); next.Before(retry) {
			return retry, nil
		}
	}
	return next, nil
}
