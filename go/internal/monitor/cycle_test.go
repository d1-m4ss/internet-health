package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/store"
)

type fakePinger map[string]probe.PingResult

func (f fakePinger) Ping(_ context.Context, host string, _ int, _ time.Duration) probe.PingResult {
	r := f[host]
	r.Host = host
	return r
}

type fakeResolver map[string]probe.DNSResult

func (f fakeResolver) Measure(_ context.Context, _ []string, server string, _ int) probe.DNSResult {
	return f[server]
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

type rec struct {
	ts     int64
	failed []string
	n      int
	err    error
}

func (r *rec) RecordProbe(ts int64, _ []probe.PingResult, _ map[string]float64, failed []string) error {
	r.ts, r.failed, r.n = ts, failed, r.n+1
	return r.err
}

func fp(v float64) *float64 { return &v }

func setup(t *testing.T, pings fakePinger, dns fakeResolver) (*Cycle, *rec) {
	t.Helper()
	cfg, _ := config.Load(func(k string) (string, bool) {
		if k == "SITES" {
			return "a.com,b.com", true
		}
		if k == "ROUTER_IP" {
			return "192.168.1.1", true
		}
		return "", false
	})
	st, err := store.Open(filepath.Join(t.TempDir(), "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r := &rec{}
	now := time.Unix(1700000000, 0)
	return &Cycle{Cfg: cfg, Pinger: pings, Resolver: dns, Clock: fixedClock{now}, Store: st, Health: health.New(now), Recorder: r}, r
}

func TestCycleAveragesScoreAndStorage(t *testing.T) {
	good := probe.PingResult{Latency: 20, Jitter: 2, Loss: 0, Measured: true}
	bad := probe.PingResult{Latency: 200, Jitter: 60, Loss: 100}
	c, r := setup(t, fakePinger{"172.17.0.1": good, "192.168.1.1": good, "a.com": good, "b.com": bad},
		fakeResolver{"8.8.8.8": {Latency: fp(4), Answers: 3}, "9.9.9.9": {Latency: fp(8), Answers: 3}, "1.1.1.1": {LastError: "Timeout"}})
	res, err := c.Run(context.Background(), "172.17.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if res.AvgLoss != 25 || res.AvgLatency != 65 || res.AvgJitter != 16.5 || res.AvgDNS != 6 {
		t.Fatalf("%+v", res)
	}
	want := probe.ComputeScore(25, 65, 16.5, 6, probe.Weights{Loss: 0.6, Latency: 0.15, Jitter: 0.2, DNS: 0.05}, probe.Thresholds{Loss: 5, Latency: 100, Jitter: 30, DNS: 100})
	if res.Score != want {
		t.Fatalf("score %v want %v", res.Score, want)
	}
	if len(res.DNSFailed) != 1 || res.DNSFailed[0] != "1.1.1.1" || len(res.DNSPerServer) != 2 {
		t.Fatalf("%+v", res)
	}
	rows, _ := c.Store.FetchRecent(5)
	if len(rows) != 1 || rows[0].TS != 1700000000 || *rows[0].Score != want {
		t.Fatalf("%+v", rows)
	}
	dns, _ := c.Store.FetchDNSForTimestamps([]int64{1700000000})
	if len(dns[1700000000]) != 2 {
		t.Fatalf("%v", dns)
	}
	if r.n != 1 || r.ts != 1700000000 || len(r.failed) != 1 {
		t.Fatalf("recorder %+v", r)
	}
	if snap, ok := c.Health.Check(time.Unix(1700000010, 0), 30); !ok || *snap.LastCycleTS != 1700000000 {
		t.Fatalf("%+v", snap)
	}
}

func TestCycleNoDNSAnswerGetsPenaltyAndNoGateway(t *testing.T) {
	c, _ := setup(t, fakePinger{}, fakeResolver{})
	res, err := c.Run(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pings) != 3 || res.AvgDNS != 200 || len(res.DNSFailed) != 3 {
		t.Fatalf("%+v", res)
	}
}

func TestRecorderFailureDoesNotFailTheCycle(t *testing.T) {
	c, r := setup(t, fakePinger{}, fakeResolver{})
	r.err = errors.New("boom")
	if _, err := c.Run(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if rows, _ := c.Store.FetchRecent(5); len(rows) != 1 {
		t.Fatal("the measurement must be stored before the recorder runs")
	}
}

func TestLoopSurvivesAFailedCycle(t *testing.T) {
	c, _ := setup(t, fakePinger{}, fakeResolver{})
	c.Cfg.ProbeInterval = 1
	c.Store.Close() // every cycle now fails to store
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	calls := 0
	go func() { c.Loop(ctx, "", func() { calls++; cancel() }); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop")
	}
	snap, _ := c.Health.Check(time.Unix(1700000000, 0), 30)
	if calls != 1 || snap.ErrorsInRow != 1 || snap.LastError == nil {
		t.Fatalf("%d %+v", calls, snap)
	}
}

func TestMeanIsExact(t *testing.T) {
	if got := mean([]float64{0.1, 0.2, 0.3}); got != 0.2 { // the naive sum/len gives 0.20000000000000004
		t.Fatalf("%v", got)
	}
}
