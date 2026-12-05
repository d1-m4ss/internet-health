// Package health holds the probe-loop state that /api/health reports.
package health

import (
	"sync"
	"time"
)

// State is shared between the probe loop (writer) and the API (reader).
type State struct {
	mu          sync.Mutex
	started     time.Time
	lastOK      time.Time
	lastError   string
	errorsInRow int
}

// New starts the clock for the first cycle.
func New(now time.Time) *State { return &State{started: now} }

// CycleOK records a stored cycle.
func (s *State) CycleOK(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastOK, s.errorsInRow = now, 0 // like Python: the last error stays visible
}

// CycleFailed records a failed cycle.
func (s *State) CycleFailed(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastError = msg
	s.errorsInRow++
}

// Snapshot is the data of /api/health.
type Snapshot struct {
	Status           string  `json:"status"`
	LastCycleTS      *int64  `json:"last_cycle_ts"`
	SecondsSinceCycl int64   `json:"seconds_since_cycle"`
	LastError        *string `json:"last_error"`
	ErrorsInRow      int     `json:"errors_in_row"`
}

// Check mirrors api_health: stalled when no cycle was stored for interval+300 s (the first cycle gets the same time).
func (s *State) Check(now time.Time, probeInterval int) (Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.started
	var last *int64
	if !s.lastOK.IsZero() {
		ref = s.lastOK
		v := s.lastOK.Unix()
		last = &v
	}
	age := now.Sub(ref).Seconds()
	ok := age <= float64(probeInterval+300)
	snap := Snapshot{Status: "stalled", LastCycleTS: last, SecondsSinceCycl: int64(age), ErrorsInRow: s.errorsInRow}
	if ok {
		snap.Status = "ok"
	}
	if s.lastError != "" {
		e := s.lastError
		snap.LastError = &e
	}
	return snap, ok
}
