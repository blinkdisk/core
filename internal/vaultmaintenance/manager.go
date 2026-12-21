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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/atomicfile"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/bdc"
	"github.com/kopia/kopia/repo/logging"
	"github.com/kopia/kopia/repo/maintenance"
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
	ID           string    `json:"id"`
	FirstSeen    time.Time `json:"firstSeen"`
	BackedUp     bool      `json:"backedUp"`
	InvalidIndex bool      `json:"invalidIndex,omitempty"`
}

type Manager struct {
	dr           repo.DirectRepository
	native       bool
	networkDrive bool
	local        localProfile
	file         string
	profileMu    sync.Mutex
	eligible     atomic.Bool
	check        chan struct{}
	op           sync.Mutex
	running      atomic.Bool
	failed       atomic.Bool
	spaceFull    atomic.Bool
	indexProblem atomic.Bool
	verified     atomic.Bool
	recheck      atomic.Bool
	clockSkew    atomic.Bool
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
		dr:           dr,
		native:       nativeVault(vaultID, dr.UniqueID()),
		networkDrive: provider == "NETWORK_DRIVE",
		check:        make(chan struct{}, 1),
	}
	key := sha256.Sum256([]byte(dr.ClientOptions().UsernameAtHost()))
	m.file = filepath.Join(dr.ConfigFilename()+".backup-outcomes", hex.EncodeToString(dr.UniqueID()), "maintenance-"+hex.EncodeToString(key[:])+".json")
	data, err := os.ReadFile(atomicfile.MaybePrefixLongFilenameOnWindows(m.file))
	if err != nil || json.Unmarshal(data, &m.local) != nil || m.local.ID == "" || m.local.FirstSeen.IsZero() {
		m.local = localProfile{ID: uuid.NewString(), FirstSeen: dr.Time()}
		if err := m.persistProfile(); err != nil {
			log(context.Background()).Warn("Unable to persist the local maintenance profile")
		}
	}
	m.eligible.Store(m.local.BackedUp)
	m.indexProblem.Store(m.local.InvalidIndex)
	return m
}

func (m *Manager) persistProfile() error {
	m.profileMu.Lock()
	defer m.profileMu.Unlock()
	p := m.local
	p.BackedUp = m.eligible.Load()
	p.InvalidIndex = m.indexProblem.Load()
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(atomicfile.MaybePrefixLongFilenameOnWindows(filepath.Dir(m.file)), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(m.file, bytes.NewReader(data))
}

// Don't write to a suspect repository just to record a failed preflight.
func (m *Manager) setIndexProblem(ctx context.Context, invalid bool) {
	if m.indexProblem.Swap(invalid) != invalid {
		if err := m.persistProfile(); err != nil {
			log(ctx).Warn("Unable to persist the local maintenance check")
		}
	}
}

func (m *Manager) BackupSucceeded(ctx context.Context) {
	if m == nil {
		return
	}
	if !m.eligible.Swap(true) {
		if err := m.persistProfile(); err != nil {
			log(ctx).Warn("Unable to persist maintenance eligibility")
		}
	}
	m.RequestCheck()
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
	if m == nil {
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
}

func deviceLabels() map[string]string {
	return map[string]string{"type": "blinkdisk-maintenance-device"}
}

func (m *Manager) register(ctx context.Context, w repo.RepositoryWriter) error {
	labels := deviceLabels()
	labels["id"] = m.local.ID
	_, err := w.ReplaceManifests(ctx, labels, Device{m.local.ID, m.profile(), w.Time()})
	return errors.Wrap(err, "register maintenance device")
}

func (m *Manager) devices(ctx context.Context, dr repo.DirectRepository) ([]Device, error) {
	devices := []Device{{m.local.ID, m.profile(), dr.Time()}}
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
	params   *maintenance.Params
	schedule *maintenance.Schedule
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
	switch len(md) {
	case 0:
		s.Mode = External
		if m.native {
			s.Mode = Automatic
		}
		s.Owner = p.Owner
		s.Since = m.local.FirstSeen
		if m.native && s.schedule.NextFullMaintenanceTime.IsZero() && s.schedule.NextQuickMaintenanceTime.IsZero() {
			// Older BlinkDisk releases stored the schedule under another name.
			// The native parameter manifest gives us a conservative initial date.
			params, err := dr.FindManifests(ctx, map[string]string{"type": "maintenance"})
			if err != nil {
				return nil, err
			}
			if len(params) == 1 && !params[0].ModTime.IsZero() {
				s.Since = params[0].ModTime
			}
		}
	case 1:
		if _, err := dr.GetManifest(ctx, md[0].ID, &s.preference); err != nil {
			return nil, err
		}
		if s.Version != 1 || (s.Mode != Manual && s.Mode != Automatic && s.Mode != External) {
			return nil, errors.New("unsupported maintenance preference")
		}
		// An owner changed using Kopia takes precedence, even if a stale
		// BlinkDisk preference still names the previous owner.
		if s.Owner != p.Owner {
			s.Mode = External
			s.Owner = p.Owner
			s.OwnerID = ""
			s.AllowHandoff = false
		}
	default:
		return nil, errors.New("conflicting maintenance preferences")
	}
	return s, nil
}

func (m *Manager) owns(s *state) bool {
	return s.Mode != External && s.Owner == m.profile() && (s.OwnerID == m.local.ID || s.OwnerID == "" && m.eligible.Load())
}

func (s *state) deadline(now time.Time) time.Time {
	var due, missed time.Time
	switch {
	case s.params.FullCycle.Enabled:
		due = s.schedule.NextFullMaintenanceTime
		missed = s.FullMissed
	case s.params.QuickCycle.Enabled:
		due = s.schedule.NextQuickMaintenanceTime
		missed = s.QuickMissed
	default:
		return time.Time{}
	}
	// A failed run can advance Kopia's schedule. Once that new date passes,
	// count from the original missed run, but never override a future pause.
	if !missed.IsZero() && !due.After(now) {
		due = missed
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
	deadline := s.deadline(now)
	return !deadline.IsZero() && !now.Before(deadline)
}

func (m *Manager) coordinated(s *state) bool {
	// For an external vault report whether an explicit opt-in can enable
	// future handoffs. canTransfer still requires an active Automatic policy.
	return !m.networkDrive && (s.Mode == External || s.Version == 1 && (s.OwnerID != "" || s.AllowHandoff)) &&
		coordinatedStorage(m.dr.BlobReader().ConnectionInfo())
}

func (m *Manager) canTransfer(s *state) bool {
	return s.Mode == Automatic && !s.repeatedFailure() && !s.InvalidIndex && m.eligible.Load() && !m.owns(s) && m.coordinated(s)
}

func (s *state) repeatedFailure() bool {
	return s.params.FullCycle.Enabled && s.FullFailures >= 2 || s.params.QuickCycle.Enabled && s.QuickFailures >= 2
}

func (m *Manager) Refresh(ctx context.Context) error {
	if m.running.Load() || !m.op.TryLock() {
		return nil
	}
	defer m.op.Unlock()
	ctx = bdc.RequireCompleteListing(ctx)
	if err := m.checkCloud(ctx); err != nil {
		if errors.Is(err, bdc.ErrUnverifiedListing) {
			return nil
		}
		return err
	}
	return m.dr.Refresh(ctx)
}

func (m *Manager) Next(ctx context.Context) (time.Time, error) {
	ctx = bdc.RequireCompleteListing(ctx)
	if m.running.Load() || m.spaceFull.Load() || m.indexProblem.Load() {
		return time.Time{}, nil
	}
	if err := m.checkCloud(ctx); err != nil {
		return time.Time{}, err
	}
	s, err := m.read(ctx, m.dr)
	if err != nil {
		return time.Time{}, err
	}
	if s.InvalidIndex {
		return time.Time{}, nil
	}
	if m.owns(s) {
		return maintenance.TimeToAttemptNextMaintenance(ctx, m.dr)
	}
	if m.canTransfer(s) {
		return s.deadline(m.dr.Time()), nil
	}
	return time.Time{}, nil
}
