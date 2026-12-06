package sched

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

type golden struct {
	Zone        string         `json:"zone"`
	Times       []string       `json:"times"`
	Now         int64          `json:"now"`
	State       map[string]any `json:"state"`
	Slots       []float64      `json:"slots"`
	NextCleanup *int64         `json:"next_cleanup"`
}

// Slots and the next cleanup around DST changes in ten zones equal what the Python extension computes.
func TestScheduleGolden(t *testing.T) {
	raw, err := os.ReadFile("../../../tests/golden/schedule.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []golden
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 500 {
		t.Fatalf("%v %d", err, len(cases))
	}
	for _, c := range cases {
		loc, _ := Location(c.Zone)
		var got []float64
		for _, s := range Slots(loc, c.Times, c.Now) {
			got = append(got, float64(s))
		}
		if !reflect.DeepEqual(got, c.Slots) {
			t.Fatalf("%s %v now=%d: slots %v, python %v", c.Zone, c.Times, c.Now, got, c.Slots)
		}
		state := map[string]any{}
		for k, v := range c.State {
			if m, ok := v.(map[string]any); ok {
				n := map[string]any{}
				for kk, vv := range m {
					n[kk] = json.Number(formatNum(vv))
				}
				v = n
			} else {
				v = json.Number(formatNum(v))
			}
			state[k] = v
		}
		next, ok := NextCleanup(loc, state, c.Now)
		if (c.NextCleanup == nil) == ok || (ok && next != *c.NextCleanup) {
			t.Fatalf("%s now=%d state=%v: next cleanup %d,%v python %v", c.Zone, c.Now, c.State, next, ok, c.NextCleanup)
		}
	}
}

func formatNum(v any) string { b, _ := json.Marshal(v); return string(b) }
