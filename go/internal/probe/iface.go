package probe

import (
	"context"
	"time"
)

// PingResult is one target's answer; it matches the dict run_ping returns.
type PingResult struct {
	Host     string
	Address  string // "" when the address is unknown (None in Python)
	Latency  float64
	Jitter   float64
	Loss     float64
	Measured bool
	SampleTS int64
}

// Pinger sends count echo requests (one per second) and waits wait after the last one.
type Pinger interface {
	Ping(ctx context.Context, host string, count int, wait time.Duration) PingResult
}

// DNSResult is what one server did during a cycle.
type DNSResult struct {
	Latency   *float64 // nil: the server answered nothing
	Answers   int
	LastError string
}

// Resolver measures one DNS server against the test domains.
type Resolver interface {
	Measure(ctx context.Context, domains []string, server string, count int) DNSResult
}

// Clock is the time source (replaced in tests and by NETPROBE_FAKE_NOW).
type Clock interface{ Now() time.Time }

// SystemClock is the real time.
type SystemClock struct{}

// Now returns the wall time.
func (SystemClock) Now() time.Time { return time.Now() }
