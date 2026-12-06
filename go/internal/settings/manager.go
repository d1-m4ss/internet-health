package settings

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/d1-m4ss/internet-health/internal/store"
)

// Manager serialises updates of the settings files of one data folder (Extension.lock).
type Manager struct {
	Dir   string
	Alert AlertFile
	Prefs PrefsFile
	Store *store.Store
	Now   func() time.Time
	// Outer is the lock the probe recorder holds while it reads the thresholds and writes a cycle (Extension.lock in Python).
	Outer sync.Locker

	mu sync.Mutex
}

// NewManager points at a data folder.
func NewManager(dir string, st *store.Store, now func() time.Time) *Manager {
	return &Manager{Dir: dir, Alert: NewAlertFile(dir), Prefs: NewPrefsFile(dir), Store: st, Now: now}
}

// UpdateAlert is update_settings: validates the patch, writes the merged file and resets the confirmation streaks when a
// threshold or count changed (a switch alone never does).
func (m *Manager) UpdateAlert(raw []byte) (Alert, error) {
	defer m.lock()()
	old := m.Alert.Effective() // a damaged file can always be repaired by a valid POST
	merged, _, err := ParseAlertPatch(raw, old)
	if err != nil {
		return old, err
	}
	if err := m.Alert.Write(merged); err != nil {
		return old, err
	}
	if !merged.SameThresholds(old) {
		if _, err := m.Store.W.Exec("UPDATE np_state SET candidate=active, streak=0"); err != nil {
			return merged, err
		}
	}
	return merged, nil
}

// UpdatePrefs is update_prefs.
func (m *Manager) UpdatePrefs(raw []byte) (Prefs, error) {
	defer m.lock()()
	old := m.Prefs.Effective()
	merged, err := ParsePrefsPatch(raw, old)
	if err != nil {
		return old, err
	}
	if err := m.Prefs.Write(merged); err != nil {
		return old, err
	}
	if merged.HistoryRetentionDays != old.HistoryRetentionDays {
		// the first deletion waits for the next quiet night: switching the option on never deletes at once
		state := ReadDoc(m.cleanupPath())
		state.Set("armed_at", m.Now().Unix())
		if err := state.Write(m.cleanupPath()); err != nil {
			return merged, err
		}
	}
	if merged.NotifyUnraid && !old.NotifyUnraid {
		// switching the Unraid integration back on never replays what happened while it was off
		if _, err := m.Store.W.Exec("UPDATE np_notifications SET acked=1 WHERE acked=0"); err != nil {
			return merged, err
		}
	}
	return merged, nil
}

// CleanupState is cleanup_state().
func (m *Manager) CleanupState() map[string]any { return cleanupState(m.Dir) }

func (m *Manager) cleanupPath() string { return filepath.Join(m.Dir, "history-cleanup.json") }

func cleanupState(dir string) map[string]any {
	return ReadDoc(filepath.Join(dir, "history-cleanup.json")).M
}

func (m *Manager) lock() func() {
	if m.Outer != nil {
		m.Outer.Lock()
	}
	m.mu.Lock()
	return func() {
		m.mu.Unlock()
		if m.Outer != nil {
			m.Outer.Unlock()
		}
	}
}

// Locked runs fn under the same locks UpdatePrefs holds (for other writers of the cleanup state file).
func (m *Manager) Locked(fn func()) {
	defer m.lock()()
	fn()
}
