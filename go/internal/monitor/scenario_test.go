package monitor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

type scCycle struct {
	TS    int64 `json:"ts"`
	Pings []struct {
		Host     string  `json:"host"`
		Address  *string `json:"address"`
		Latency  float64 `json:"latency"`
		Jitter   float64 `json:"jitter"`
		Loss     float64 `json:"loss"`
		Measured *bool   `json:"measured"`
		SampleTS int64   `json:"sample_ts"`
	} `json:"pings"`
	DNS       [][2]any `json:"dns"`
	DNSFailed []string `json:"dns_failed"`
}

type scenario struct {
	Name     string                     `json:"name"`
	Settings map[string]any             `json:"settings"`
	Roles    map[string][2]*string      `json:"roles"`
	Cycles   []scCycle                  `json:"cycles"`
	Expect   map[string]json.RawMessage `json:"expect"`
}

// dumpTable returns the rows of a table as generic maps (JSON columns parsed, floats normalised).
func dumpTable(t *testing.T, db *sql.DB, table, order string, jsonCols ...string) []map[string]any {
	rows, err := db.Query("SELECT * FROM " + table + " ORDER BY " + order)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		r := map[string]any{}
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			r[c] = v
		}
		for _, c := range jsonCols {
			var parsed any
			if err := json.Unmarshal([]byte(r[c].(string)), &parsed); err != nil {
				t.Fatalf("%s.%s: %v", table, c, err)
			}
			r[c] = parsed
		}
		out = append(out, r)
	}
	return out
}

// normalise makes the Go dump and the Python JSON comparable (all numbers become float64).
func normalise(v any) any {
	b, _ := json.Marshal(v)
	var out any
	json.Unmarshal(b, &out)
	return out
}

func alertFrom(m map[string]any) settings.Alert {
	a := settings.DefaultAlert()
	for k, v := range m {
		switch k {
		case "enabled":
			a.Enabled = v.(bool)
		case "turbo":
			a.Turbo = v.(bool)
		case "loss_pct":
			a.LossPct = v.(float64)
		case "latency_ms":
			a.LatencyMS = v.(float64)
		case "jitter_ms":
			a.JitterMS = v.(float64)
		case "dns_ms":
			a.DNSMS = v.(float64)
		case "confirm_samples":
			a.ConfirmSamples = int(v.(float64))
		case "recovery_samples":
			a.RecoverySamples = int(v.(float64))
		}
	}
	return a
}

func replay(t *testing.T, sc scenario, st *store.Store, from int) *Monitor {
	cfg := alertFrom(sc.Settings)
	roles := map[string]Role{}
	for k, v := range sc.Roles {
		r := Role{Role: *v[0]}
		if v[1] != nil {
			r.Name = *v[1]
		}
		roles[k] = r
	}
	end := sc.Cycles[len(sc.Cycles)-1].TS + 30
	m := &Monitor{Store: st, Settings: func() settings.Alert { return cfg }, Clock: fixedClock{time.Unix(end, 0)}, Roles: roles}
	for _, c := range sc.Cycles[from:] {
		var pings []probe.PingResult
		for _, p := range c.Pings {
			r := probe.PingResult{Host: p.Host, Latency: p.Latency, Jitter: p.Jitter, Loss: p.Loss, SampleTS: p.SampleTS}
			if p.Address != nil {
				r.Address = *p.Address
			}
			r.Measured = p.Loss < 100
			if p.Measured != nil {
				r.Measured = *p.Measured
			}
			pings = append(pings, r)
		}
		var dns []DNSEntry
		for _, d := range c.DNS {
			dns = append(dns, DNSEntry{Server: d[0].(string), Latency: d[1].(float64)})
		}
		if err := m.RecordProbe(c.TS, pings, dns, c.DNSFailed); err != nil {
			t.Fatalf("%s ts %d: %v", sc.Name, c.TS, err)
		}
	}
	return m
}

func compareTables(t *testing.T, name string, st *store.Store, expect map[string]json.RawMessage) {
	tables := []struct {
		table, order string
		jsonCols     []string
	}{{"np_state", "rowid", []string{"reasons"}}, {"np_events", "id", []string{"reasons", "metrics"}},
		{"np_notifications", "id", nil}, {"np_flap", "rowid", nil}, {"np_outages", "id", nil}}
	for _, tb := range tables {
		var want any
		json.Unmarshal(expect[tb.table], &want)
		if rows, ok := want.([]any); ok { // Python stored these columns as JSON text: compare them parsed
			for _, r := range rows {
				for _, c := range tb.jsonCols {
					var parsed any
					if err := json.Unmarshal([]byte(r.(map[string]any)[c].(string)), &parsed); err != nil {
						t.Fatalf("python %s.%s: %v", tb.table, c, err)
					}
					r.(map[string]any)[c] = parsed
				}
			}
		}
		got := normalise(dumpTable(t, st.R, tb.table, tb.order, tb.jsonCols...))
		if want == nil {
			want = []any{}
		}
		if got == nil {
			got = []any{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: table %s differs: %s", name, tb.table, firstDiff(got, want))
		}
	}
	var count int
	st.R.QueryRow("SELECT COUNT(*) FROM np_targets").Scan(&count)
	var want int
	json.Unmarshal(expect["np_targets"], &want)
	if count != want {
		t.Fatalf("%s: np_targets has %d rows, Python %d", name, count, want)
	}
}

func loadScenarios(t *testing.T) []scenario {
	raw, err := os.ReadFile("../../../tests/golden/scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []scenario
	if err := json.Unmarshal(raw, &out); err != nil || len(out) < 10 {
		t.Fatalf("%v %d", err, len(out))
	}
	return out
}

// The same scripted histories the real Python extension processed: events, notification texts (all the wording and
// the flood control), states and flap rows must be identical.
func TestScenariosMatchPython(t *testing.T) {
	t.Setenv("TZ", "UTC")
	time.Local = time.UTC
	for _, sc := range loadScenarios(t) {
		t.Run(sc.Name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "n.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			replay(t, sc, st, 0)
			compareTables(t, sc.Name, st, sc.Expect)
		})
	}
}

// Review Focus 3: a restart in the middle of a scenario (a new Monitor on the same database) changes nothing.
func TestRestartMidScenario(t *testing.T) {
	time.Local = time.UTC
	for _, sc := range loadScenarios(t) {
		t.Run(sc.Name, func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "n.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			half := len(sc.Cycles) / 2
			first := sc
			first.Cycles = sc.Cycles[:half]
			replay(t, first, st, 0)
			replay(t, sc, st, half) // a fresh Monitor takes over the same database
			compareTables(t, fmt.Sprint(sc.Name, " (restart)"), st, sc.Expect)
		})
	}
}

// firstDiff names the first differing row of two tables.
func firstDiff(got, want any) string {
	g, _ := got.([]any)
	w, _ := want.([]any)
	for i := 0; i < len(g) || i < len(w); i++ {
		var a, b any
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if !reflect.DeepEqual(a, b) {
			ab, _ := json.Marshal(a)
			bb, _ := json.Marshal(b)
			return fmt.Sprintf("%d rows in go, %d in python; first difference at row %d\n go:     %.1500s\n python: %.1500s", len(g), len(w), i, ab, bb)
		}
	}
	return "equal"
}
