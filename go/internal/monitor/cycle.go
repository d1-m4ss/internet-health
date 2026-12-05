// Package monitor runs the probe cycle and keeps the state of the targets.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Recorder receives each stored cycle (the alert state machine of Task 6 implements it).
type Recorder interface {
	RecordProbe(ts int64, pings []probe.PingResult, dns []DNSEntry, dnsFailed []string) error
}

// Cycle runs probe cycles. Pings and DNS queries go one after another, as in Python.
type Cycle struct {
	Cfg      config.Config
	Pinger   probe.Pinger
	Resolver probe.Resolver
	Clock    probe.Clock
	Store    *store.Store
	Health   *health.State
	Recorder Recorder // may be nil

	mu         sync.Mutex
	dnsSilent  map[string]bool // reported as silent: the log says it once when it starts and once when it ends
	LastResult CycleResult
}

// CycleResult is what one cycle measured and stored.
type CycleResult struct {
	TS                                            int64
	Pings                                         []probe.PingResult
	AvgLatency, AvgJitter, AvgLoss, AvgDNS, Score float64
	DNSPerServer                                  map[string]float64
	DNSOrdered                                    []DNSEntry
	DNSFailed                                     []string
}

func (c *Cycle) thresholds() probe.Thresholds {
	return probe.Thresholds{Loss: c.Cfg.ThresholdLoss, Latency: c.Cfg.ThresholdLatency, Jitter: c.Cfg.ThresholdJitter, DNS: c.Cfg.ThresholdDNS}
}

// mean is statistics.mean: the exact sum divided by the count, rounded once.
func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sum := new(big.Rat)
	for _, x := range v {
		r := new(big.Rat)
		if r.SetFloat64(x) == nil { // NaN or Inf: fall back to the plain mean
			t := 0.0
			for _, y := range v {
				t += y
			}
			return t / float64(len(v))
		}
		sum.Add(sum, r)
	}
	f, _ := sum.Quo(sum, new(big.Rat).SetInt64(int64(len(v)))).Float64()
	return f
}

// Run is run_probe_cycle: ping every target, query the DNS servers, store the result.
func (c *Cycle) Run(ctx context.Context, gateway string) (CycleResult, error) {
	cfg := c.Cfg
	ts := c.Clock.Now().Unix()
	var targets []string
	if gateway != "" {
		targets = append(targets, gateway)
	}
	if cfg.RouterIP != "" {
		targets = append(targets, cfg.RouterIP)
	}
	targets = append(targets, cfg.Sites...)

	res := CycleResult{TS: ts, DNSPerServer: map[string]float64{}}
	var lat, jit, loss []float64
	for _, host := range targets {
		r := c.Pinger.Ping(ctx, host, cfg.PingCount, time.Duration(cfg.PingWait)*time.Second)
		if r.Measured {
			slog.Info(fmt.Sprintf("ping %s -> loss=%.1f%% avg=%.1fms jitter=%.1fms", host, r.Loss, r.Latency, r.Jitter))
		}
		res.Pings = append(res.Pings, r)
		lat, jit, loss = append(lat, r.Latency), append(jit, r.Jitter), append(loss, r.Loss)
	}
	res.AvgLatency, res.AvgJitter, res.AvgLoss = mean(lat), mean(jit), mean(loss)

	var dnsTimes []float64
	answered := map[string]bool{}
	lastErr := map[string]string{}
	for _, server := range cfg.DNSServers {
		r := c.Resolver.Measure(ctx, cfg.DNSTestSites, server, 3)
		answered[server] = answered[server] || r.Answers > 0
		lastErr[server] = r.LastError
		if r.Latency != nil {
			dnsTimes = append(dnsTimes, *r.Latency)
			if _, dup := res.DNSPerServer[server]; dup { // a repeated address: the last value wins, the position stays (a dict)
				for i := range res.DNSOrdered {
					if res.DNSOrdered[i].Server == server {
						res.DNSOrdered[i].Latency = *r.Latency
					}
				}
			} else {
				res.DNSOrdered = append(res.DNSOrdered, DNSEntry{Server: server, Latency: *r.Latency})
			}
			res.DNSPerServer[server] = *r.Latency
		}
	}
	switch {
	case len(dnsTimes) > 0:
		res.AvgDNS = mean(dnsTimes)
	case len(cfg.DNSServers) > 0:
		res.AvgDNS = cfg.ThresholdDNS * 2 // no server answered: the same penalty a failed ping gets
	}
	c.mu.Lock()
	if c.dnsSilent == nil {
		c.dnsSilent = map[string]bool{}
	}
	for _, server := range cfg.DNSServers {
		if answered[server] {
			if c.dnsSilent[server] {
				delete(c.dnsSilent, server)
				slog.Info(fmt.Sprintf("DNS server %s answers again", server))
			}
		} else {
			if !c.dnsSilent[server] {
				c.dnsSilent[server] = true
				e := lastErr[server]
				if e == "" {
					e = "none"
				}
				slog.Warn(fmt.Sprintf("DNS server %s gave no answer to any query (last error: %s)", server, e))
			}
			res.DNSFailed = append(res.DNSFailed, server)
		}
	}
	c.mu.Unlock()

	res.Score = probe.ComputeScore(res.AvgLoss, res.AvgLatency, res.AvgJitter, res.AvgDNS,
		probe.Weights{Loss: cfg.WeightLoss, Latency: cfg.WeightLatency, Jitter: cfg.WeightJitter, DNS: cfg.WeightDNSLatency}, c.thresholds())
	score, l, j, ls, d := res.Score, res.AvgLatency, res.AvgJitter, res.AvgLoss, res.AvgDNS
	if err := c.Store.InsertMeasurement(store.Measurement{TS: ts, Latency: &l, Jitter: &j, Loss: &ls, DNSLatency: &d, Score: &score}); err != nil {
		return res, err
	}
	if err := c.Store.InsertDNS(ts, res.DNSPerServer); err != nil {
		return res, err
	}
	c.Health.CycleOK(c.Clock.Now())
	if c.Recorder != nil {
		if err := c.Recorder.RecordProbe(ts, res.Pings, res.DNSOrdered, res.DNSFailed); err != nil {
			slog.Error("Persistent target history / alerts could not be recorded: " + err.Error())
		}
	}
	slog.Info(fmt.Sprintf("Probe ts=%d score=%.2f loss=%.2f%% latency=%.1fms jitter=%.1fms dns=%.1fms", ts, score, ls, l, j, d))
	c.mu.Lock()
	c.LastResult = res
	c.mu.Unlock()
	return res, nil
}

// Loop is probe_loop: a cycle, the speedtest check, a pause; one bad cycle never ends the monitoring.
func (c *Cycle) Loop(ctx context.Context, gateway string, afterCycle func()) {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					msg := fmt.Sprint(r)
					slog.Error("Probe cycle failed: " + msg + "\n" + string(debug.Stack()))
					c.Health.CycleFailed(msg)
				}
			}()
			if _, err := c.Run(ctx, gateway); err != nil {
				msg := strings.TrimSpace(err.Error())
				if msg == "" {
					msg = fmt.Sprintf("%T", err)
				}
				slog.Error("Probe cycle failed: " + msg)
				c.Health.CycleFailed(msg)
			}
		}()
		if afterCycle != nil {
			afterCycle()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(c.Cfg.ProbeInterval) * time.Second):
		}
	}
}
