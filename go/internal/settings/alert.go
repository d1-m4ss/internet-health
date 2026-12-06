// Package settings reads and writes the small JSON files in the data folder (same names and formats as Python).
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/d1-m4ss/internet-health/internal/pyfmt"
)

// Alert is alert-settings.json (DEFAULTS in netprobe_extensions.py).
type Alert struct {
	Enabled         bool
	LossPct         float64
	LatencyMS       float64
	JitterMS        float64
	DNSMS           float64
	ConfirmSamples  int
	RecoverySamples int
	Turbo           bool
	// Lit keeps how a number was written (5 or 5.0): Python writes back what json.loads produced (int or float).
	Lit map[string]string
}

// DefaultAlert is DEFAULTS.
func DefaultAlert() Alert {
	return Alert{Enabled: true, LossPct: 10, LatencyMS: 150, JitterMS: 80, DNSMS: 250, ConfirmSamples: 2, RecoverySamples: 2}
}

var alertKeys = []string{"enabled", "loss_pct", "latency_ms", "jitter_ms", "dns_ms", "confirm_samples", "recovery_samples", "turbo"}

// ErrInvalid is a validation failure (a 400 for the API).
var ErrInvalid = errors.New("invalid settings")

func isInt(n json.Number) bool { return !strings.ContainsAny(string(n), ".eE") }

// ParseAlertPatch validates a JSON object like validate() and applies it over base.
func ParseAlertPatch(raw []byte, base Alert) (Alert, map[string]bool, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return base, nil, fmt.Errorf("%w: Unknown or invalid settings", ErrInvalid)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return base, nil, fmt.Errorf("%w: Unknown or invalid settings", ErrInvalid) // json.loads: "Extra data"
	}
	out := base
	out.Lit = map[string]string{}
	for k, v := range base.Lit {
		out.Lit[k] = v
	}
	present := map[string]bool{}
	known := map[string]bool{}
	for _, k := range alertKeys {
		known[k] = true
	}
	for k := range m {
		if !known[k] {
			return base, nil, fmt.Errorf("%w: Unknown or invalid settings", ErrInvalid)
		}
	}
	for _, k := range KeyOrder(raw) { // Python checks the keys in file order
		v := m[k]
		present[k] = true
		switch k {
		case "enabled", "turbo":
			b, ok := v.(bool)
			if !ok {
				return base, nil, fmt.Errorf("%w: %s must be a boolean", ErrInvalid, k)
			}
			if k == "enabled" {
				out.Enabled = b
			} else {
				out.Turbo = b
			}
		case "confirm_samples", "recovery_samples":
			n, ok := v.(json.Number)
			if !ok || !isInt(n) {
				return base, nil, fmt.Errorf("%w: %s must be an integer from 1 to 20", ErrInvalid, k)
			}
			i, err := n.Int64()
			if err != nil || i < 1 || i > 20 {
				return base, nil, fmt.Errorf("%w: %s must be an integer from 1 to 20", ErrInvalid, k)
			}
			if k == "confirm_samples" {
				out.ConfirmSamples = int(i)
			} else {
				out.RecoverySamples = int(i)
			}
		default:
			n, ok := v.(json.Number)
			var f float64
			var err error
			if ok {
				f, err = n.Float64()
			}
			limit := 60000.0
			if k == "loss_pct" {
				limit = 100
			}
			if !ok || err != nil || math.IsInf(f, 0) || math.IsNaN(f) || !(f > 0 && f <= limit) {
				return base, nil, fmt.Errorf("%w: %s must be a finite positive number", ErrInvalid, k)
			}
			if isInt(n) {
				out.Lit[k] = strings.TrimPrefix(string(n), "+")
			} else {
				delete(out.Lit, k)
			}
			switch k {
			case "loss_pct":
				out.LossPct = f
			case "latency_ms":
				out.LatencyMS = f
			case "jitter_ms":
				out.JitterMS = f
			case "dns_ms":
				out.DNSMS = f
			}
		}
	}
	return out, present, nil
}

// AlertFile is the alert-settings.json of one data folder.
type AlertFile struct{ Path string }

// NewAlertFile points at <dataDir>/alert-settings.json.
func NewAlertFile(dataDir string) AlertFile {
	return AlertFile{Path: filepath.Join(dataDir, "alert-settings.json")}
}

// Load is settings(): the file over the defaults; an error when it cannot be read or is invalid.
func (f AlertFile) Load() (Alert, error) {
	raw, err := os.ReadFile(f.Path)
	if err != nil {
		return DefaultAlert(), err
	}
	a, _, err := ParseAlertPatch(raw, DefaultAlert())
	if err != nil {
		return DefaultAlert(), err
	}
	return a, nil
}

// Effective is effective_settings(): a damaged file never stops history recording.
func (f AlertFile) Effective() Alert {
	a, err := f.Load()
	if err != nil {
		slog.Error(fmt.Sprintf("alert-settings.json unusable (%s); built-in defaults apply until it is fixed", err))
		return DefaultAlert()
	}
	return a
}

// Write stores the settings atomically (temp file, fsync, rename) in the key order of DEFAULTS, indent 2.
func (f AlertFile) Write(a Alert) error {
	var b strings.Builder
	b.WriteString("{\n")
	vals := []string{boolText(a.Enabled), a.num("loss_pct", a.LossPct), a.num("latency_ms", a.LatencyMS), a.num("jitter_ms", a.JitterMS),
		a.num("dns_ms", a.DNSMS), fmt.Sprint(a.ConfirmSamples), fmt.Sprint(a.RecoverySamples), boolText(a.Turbo)}
	for i, k := range alertKeys {
		sep := ","
		if i == len(alertKeys)-1 {
			sep = ""
		}
		fmt.Fprintf(&b, "  %q: %s%s\n", k, vals[i], sep)
	}
	b.WriteString("}\n")
	return WriteFileAtomic(f.Path, []byte(b.String()), 0o600)
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// EnsureDefaults creates the file with the defaults when it does not exist (Extension.__init__).
func (f AlertFile) EnsureDefaults() error {
	if _, err := os.Stat(f.Path); err == nil {
		return nil
	}
	return f.Write(DefaultAlert())
}

// WriteFileAtomic writes a temp file in the same folder, syncs and renames it over path.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".np-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// KeyOrder is the order of the top-level keys of a JSON object as a Python dict has it (first occurrence).
func KeyOrder(raw []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var keys []string
	seen := map[string]bool{}
	depth := 0
	expectKey := false
	for {
		tok, err := dec.Token()
		if err != nil {
			return keys
		}
		switch t := tok.(type) {
		case json.Delim:
			if t == '{' || t == '[' {
				depth++
				expectKey = depth == 1 && t == '{'
			} else {
				depth--
				expectKey = depth == 1
			}
		case string:
			if depth == 1 && expectKey {
				if !seen[t] {
					seen[t] = true
					keys = append(keys, t)
				}
				expectKey = false
				continue
			}
			if depth == 1 {
				expectKey = true
			}
		default:
			if depth == 1 {
				expectKey = true
			}
		}
	}
}

func (a Alert) num(key string, v float64) string {
	if lit, ok := a.Lit[key]; ok {
		return lit
	}
	return pyfmt.Float(v)
}

// Values is the settings object of the API (numbers keep their int/float spelling).
func (a Alert) Values() map[string]any {
	return map[string]any{"enabled": a.Enabled, "loss_pct": json.Number(a.num("loss_pct", a.LossPct)),
		"latency_ms": json.Number(a.num("latency_ms", a.LatencyMS)), "jitter_ms": json.Number(a.num("jitter_ms", a.JitterMS)),
		"dns_ms": json.Number(a.num("dns_ms", a.DNSMS)), "confirm_samples": a.ConfirmSamples,
		"recovery_samples": a.RecoverySamples, "turbo": a.Turbo}
}

// SameThresholds is false when a threshold or count differs (the switches do not count).
func (a Alert) SameThresholds(b Alert) bool {
	return a.LossPct == b.LossPct && a.LatencyMS == b.LatencyMS && a.JitterMS == b.JitterMS && a.DNSMS == b.DNSMS &&
		a.ConfirmSamples == b.ConfirmSamples && a.RecoverySamples == b.RecoverySamples
}

// CleanJSON prepares a request or file body for the strict decoder the way Python's json.loads would read it: a UTF-8
// byte order mark is skipped and the bare NaN / Infinity / -Infinity tokens (which Python accepts and every validator
// then rejects) become a string no validator accepts. ok=false: Python would not parse it either.
func CleanJSON(raw []byte) ([]byte, bool) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if json.Valid(raw) {
		return raw, true
	}
	var out bytes.Buffer
	inStr := false
	for i := 0; i < len(raw); {
		c := raw[i]
		if inStr {
			out.WriteByte(c)
			if c == '\\' && i+1 < len(raw) {
				out.WriteByte(raw[i+1])
				i += 2
				continue
			}
			if c == '"' {
				inStr = false
			}
			i++
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			i++
			continue
		}
		matched := false
		for _, tok := range []string{"-Infinity", "Infinity", "NaN"} {
			if bytes.HasPrefix(raw[i:], []byte(tok)) {
				out.WriteString(`"\u0000nan"`)
				i += len(tok)
				matched = true
				break
			}
		}
		if !matched {
			out.WriteByte(c)
			i++
		}
	}
	if json.Valid(out.Bytes()) {
		return out.Bytes(), true
	}
	return nil, false
}
