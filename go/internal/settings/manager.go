package settings

import (
	"encoding/json"
	"os"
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

	mu sync.Mutex
}

// NewManager points at a data folder.
func NewManager(dir string, st *store.Store, now func() time.Time) *Manager {
	return &Manager{Dir: dir, Alert: NewAlertFile(dir), Prefs: NewPrefsFile(dir), Store: st, Now: now}
}

// UpdateAlert is update_settings: validates the patch, writes the merged file and resets the confirmation streaks when a
// threshold or count changed (a switch alone never does).
func (m *Manager) UpdateAlert(raw []byte) (Alert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	m.mu.Lock()
	defer m.mu.Unlock()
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
		state := m.CleanupState()
		state["armed_at"] = json.Number(formatInt(m.Now().Unix()))
		if err := m.writeCleanup(state); err != nil {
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

func formatInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// CleanupState is cleanup_state().
func (m *Manager) CleanupState() map[string]any { return cleanupState(m.Dir) }

func (m *Manager) writeCleanup(state map[string]any) error {
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(m.Dir, "history-cleanup.json"), append(b, '\n'), 0o600)
}

func cleanupState(dir string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(dir, "history-cleanup.json"))
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	d := json.NewDecoder(bytesReader(raw))
	d.UseNumber()
	if d.Decode(&out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}
