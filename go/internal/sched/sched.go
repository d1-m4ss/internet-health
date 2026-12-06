// Package sched holds the clock arithmetic of the speedtest schedule and the nightly cleanup (same results as Python).
package sched

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// Constants copied from netprobe_extensions.py.
const (
	SpeedtestCatchup = 7200
	CleanupArmDelay  = 3 * 3600
	cleanupFloorGap  = 18 * 3600
)

// CleanupHours are the hours of the quiet window.
var CleanupHours = []int{3, 4, 5}

// Location is tz(): APP_TIMEZONE (UTC when unset or unknown) and its name.
func Location(name string) (*time.Location, string) {
	if name == "" {
		name = "UTC"
	}
	if name != "Local" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc, name
		}
	}
	slog.Warn("APP_TIMEZONE " + strconv.Quote(name) + " is unknown; the speedtest schedule uses UTC")
	return time.UTC, "UTC"
}

// localToEpoch is datetime(y,m,d,h,min,tzinfo=tz).timestamp() with fold=0: an ambiguous time is the first of the two,
// a time inside a gap uses the offset from before the transition.
func localToEpoch(loc *time.Location, y int, mo time.Month, d, h, min int) int64 {
	naive := time.Date(y, mo, d, h, min, 0, 0, time.UTC).Unix()
	offAt := func(unix int64) int {
		_, off := time.Unix(unix, 0).In(loc).Zone()
		return off
	}
	before, after := offAt(naive-86400), offAt(naive+86400)
	var valid []int64
	seen := map[int]bool{}
	for _, off := range []int{before, after} {
		if seen[off] {
			continue
		}
		seen[off] = true
		if t := naive - int64(off); offAt(t) == off {
			valid = append(valid, t)
		}
	}
	switch len(valid) {
	case 0:
		return naive - int64(before)
	case 1:
		return valid[0]
	}
	return min64(valid[0], valid[1])
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Slots is schedule_slots: the scheduled instants of yesterday, today and tomorrow, ascending.
func Slots(loc *time.Location, times []string, now int64) []int64 {
	t := time.Unix(now, 0).In(loc)
	var out []int64
	for off := -1; off <= 1; off++ {
		day := time.Date(t.Year(), t.Month(), t.Day()+off, 12, 0, 0, 0, time.UTC)
		for _, text := range times {
			h, _ := strconv.Atoi(trimNL(text[:2]))
			m, _ := strconv.Atoi(trimNL(text[3:]))
			out = append(out, localToEpoch(loc, day.Year(), day.Month(), day.Day(), h, m))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n') {
		s = s[:len(s)-1]
	}
	return s
}

// NextDaily is the first slot after now (ok=false when there is none).
func NextDaily(loc *time.Location, times []string, now int64) (int64, bool) {
	for _, s := range Slots(loc, times, now) {
		if s > now {
			return s, true
		}
	}
	return 0, false
}

// CleanupState is history-cleanup.json (an empty map when missing or damaged).
func CleanupState(dataDir string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(dataDir, "history-cleanup.json"))
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	dec := json.NewDecoder(bytesReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func numberOf(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	}
	return 0
}

// Floor is _cleanup_floor.
func Floor(state map[string]any) int64 {
	if last, ok := state["last"].(map[string]any); ok {
		if ts := numberOf(last["ts"]); ts != 0 {
			return ts + cleanupFloorGap
		}
	}
	return numberOf(state["armed_at"]) + CleanupArmDelay
}

// NextCleanup is next_cleanup for an active retention setting.
func NextCleanup(loc *time.Location, state map[string]any, now int64) (int64, bool) {
	threshold := now
	if f := Floor(state); f > threshold {
		threshold = f
	}
	t := time.Unix(threshold, 0).In(loc)
	for _, h := range CleanupHours {
		if t.Hour() == h {
			return threshold, true
		}
	}
	for off := 0; off < 3; off++ {
		slot := localToEpoch(loc, t.Year(), t.Month(), t.Day()+off, CleanupHours[0], 0)
		if slot >= threshold {
			return slot, true
		}
	}
	return 0, false
}
