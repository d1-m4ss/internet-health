package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Choices copied from netprobe_extensions.py.
var (
	SpeedtestServices  = []string{"", "fast", "cloudflare", "ookla"}
	SpeedtestSchedules = []string{"container", "off", "interval", "daily"}
	RetentionChoices   = []int{0, 7, 30, 90, 180, 365}
	WANCheckChoices    = []int{0, 1, 15}
	SpeedDropChoices   = []int{0, 20, 30, 50}
	timeOfDay          = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d\n?$`) // Python: $ also matches before a final newline
)

// SpeedtestTimesMax is SPEEDTEST_TIMES_MAX.
const SpeedtestTimesMax = 4

// Prefs is netprobe-prefs.json; the field order is the key order of PREFS_DEFAULTS.
type Prefs struct {
	SpeedtestService      string   `json:"speedtest_service"`
	SpeedtestSchedule     string   `json:"speedtest_schedule"`
	SpeedtestIntervalH    int      `json:"speedtest_interval_h"`
	SpeedtestTimes        []string `json:"speedtest_times"`
	SpeedtestNotify       bool     `json:"speedtest_notify"`
	ShowPublicIP          bool     `json:"show_public_ip"`
	WANCheckMin           int      `json:"wan_check_min"`
	WANNotify             bool     `json:"wan_notify"`
	HistoryRetentionDays  int      `json:"history_retention_days"`
	NotifyUnraid          bool     `json:"notify_unraid"`
	SpeedtestNotifyManual bool     `json:"speedtest_notify_manual"`
	SpeedtestDropPct      int      `json:"speedtest_drop_pct"`
}

// DefaultPrefs is PREFS_DEFAULTS.
func DefaultPrefs() Prefs {
	return Prefs{SpeedtestSchedule: "container", SpeedtestIntervalH: 6, SpeedtestTimes: []string{"03:00"}, WANCheckMin: 15, NotifyUnraid: true}
}

func inInts(v int64, set []int) bool {
	for _, x := range set {
		if int64(x) == v {
			return true
		}
	}
	return false
}

func intOf(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok || !isInt(n) {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// ParsePrefsPatch validates a JSON object like validate_prefs and applies it over base.
func ParsePrefsPatch(raw []byte, base Prefs) (Prefs, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var extra json.RawMessage
	if err := dec.Decode(&m); err != nil || m == nil || !errors.Is(dec.Decode(&extra), io.EOF) {
		return base, fmt.Errorf("%w: Unknown or invalid preferences", ErrInvalid)
	}
	out := base
	bad := func(msg string) (Prefs, error) { return base, fmt.Errorf("%w: %s", ErrInvalid, msg) }
	known := map[string]bool{"speedtest_service": true, "speedtest_schedule": true, "speedtest_interval_h": true, "speedtest_times": true,
		"speedtest_notify": true, "show_public_ip": true, "wan_check_min": true, "wan_notify": true, "history_retention_days": true,
		"notify_unraid": true, "speedtest_notify_manual": true, "speedtest_drop_pct": true}
	for k := range m {
		if !known[k] {
			return bad("Unknown or invalid preferences")
		}
	}
	if v, ok := m["speedtest_service"]; ok {
		s, isStr := v.(string)
		if !isStr || !slices.Contains(SpeedtestServices, s) {
			return bad("speedtest_service must be one of: '', 'fast', 'cloudflare', 'ookla'")
		}
		out.SpeedtestService = s
	}
	if v, ok := m["speedtest_schedule"]; ok {
		s, isStr := v.(string)
		if !isStr || !slices.Contains(SpeedtestSchedules, s) {
			return bad("speedtest_schedule must be one of: " + strings.Join(SpeedtestSchedules, ", "))
		}
		out.SpeedtestSchedule = s
	}
	if v, ok := m["speedtest_interval_h"]; ok {
		i, isInt := intOf(v)
		if !isInt || i < 1 || i > 168 {
			return bad("speedtest_interval_h must be an integer from 1 to 168")
		}
		out.SpeedtestIntervalH = int(i)
	}
	if v, ok := m["speedtest_times"]; ok {
		list, isList := v.([]any)
		msg := fmt.Sprintf("speedtest_times must be 1 to %d different times of day as HH:MM", SpeedtestTimesMax)
		if !isList || len(list) < 1 || len(list) > SpeedtestTimesMax {
			return bad(msg)
		}
		var times []string
		seen := map[string]bool{}
		for _, x := range list {
			s, isStr := x.(string)
			if !isStr || !timeOfDay.MatchString(s) || seen[s] {
				return bad(msg)
			}
			seen[s] = true
			times = append(times, s)
		}
		out.SpeedtestTimes = times
	}
	intChoice := func(key string, set []int, dst *int, label string) error {
		v, ok := m[key]
		if !ok {
			return nil
		}
		i, isInt := intOf(v)
		if !isInt || !inInts(i, set) {
			parts := make([]string, len(set))
			for n, x := range set {
				parts[n] = fmt.Sprint(x)
			}
			return fmt.Errorf("%w: %s must be one of: %s", ErrInvalid, label, strings.Join(parts, ", "))
		}
		*dst = int(i)
		return nil
	}
	for _, c := range []struct {
		key string
		set []int
		dst *int
	}{{"history_retention_days", RetentionChoices, &out.HistoryRetentionDays}, {"wan_check_min", WANCheckChoices, &out.WANCheckMin},
		{"speedtest_drop_pct", SpeedDropChoices, &out.SpeedtestDropPct}} {
		if err := intChoice(c.key, c.set, c.dst, c.key); err != nil {
			return base, err
		}
	}
	for key, dst := range map[string]*bool{"speedtest_notify": &out.SpeedtestNotify, "speedtest_notify_manual": &out.SpeedtestNotifyManual,
		"show_public_ip": &out.ShowPublicIP, "wan_notify": &out.WANNotify, "notify_unraid": &out.NotifyUnraid} {
		if v, ok := m[key]; ok {
			b, isBool := v.(bool)
			if !isBool {
				return bad(key + " must be a boolean")
			}
			*dst = b
		}
	}
	return out, nil
}

// PrefsFile is netprobe-prefs.json of one data folder.
type PrefsFile struct{ Path string }

// NewPrefsFile points at <dataDir>/netprobe-prefs.json.
func NewPrefsFile(dataDir string) PrefsFile {
	return PrefsFile{Path: filepath.Join(dataDir, "netprobe-prefs.json")}
}

// Load is prefs(): no file means the defaults; the legacy engine name "python" becomes "fast".
func (f PrefsFile) Load() (Prefs, error) {
	raw, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultPrefs(), nil
	}
	if err != nil {
		return DefaultPrefs(), err
	}
	var probe map[string]json.RawMessage
	var legacy string
	if json.Unmarshal(raw, &probe) == nil && json.Unmarshal(probe["speedtest_service"], &legacy) == nil && legacy == "python" {
		probe["speedtest_service"] = json.RawMessage(`"fast"`) // the engine is gone; written back with the next save
		raw, _ = json.Marshal(probe)
	}
	p, err := ParsePrefsPatch(raw, DefaultPrefs())
	if err != nil {
		return DefaultPrefs(), err
	}
	return p, nil
}

// Effective is effective_prefs(): a damaged file falls back to the defaults instead of stopping background work.
func (f PrefsFile) Effective() Prefs {
	p, err := f.Load()
	if err != nil {
		slog.Error(fmt.Sprintf("netprobe-prefs.json unusable (%s); defaults apply until it is fixed", err))
		return DefaultPrefs()
	}
	return p
}

// Write stores the preferences atomically (indent 2, the key order of PREFS_DEFAULTS).
func (f PrefsFile) Write(p Prefs) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(f.Path, append(b, '\n'), 0o600)
}
