package speedtest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/sched"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Names of the services in messages (SPEED_NAMES).
var Names = map[string]string{"python": "Speedtest.net", "fast": "Fast.com", "cloudflare": "Cloudflare", "ookla": "Ookla"}

// RunError is SpeedtestRunError: a failure rewritten into a message for the UI.
type RunError struct{ Msg string }

func (e *RunError) Error() string { return e.Msg }

// Result is what a finished test returns to the API (run_speedtest_internal).
type Result struct {
	Timestamp      int64    `json:"timestamp"`
	PingMS         *float64 `json:"ping_ms"`
	DownloadMbps   *float64 `json:"download_mbps"`
	UploadMbps     *float64 `json:"upload_mbps"`
	Server         Server   `json:"server"`
	Backend        string   `json:"backend"`
	Protocol       string   `json:"protocol"`
	Secure         *bool    `json:"secure"`
	JitterMS       *float64 `json:"jitter_ms"`
	LoadedPingMS   *float64 `json:"loaded_ping_ms"`
	LoadedUpPingMS *float64 `json:"loaded_up_ping_ms"`
	PacketLossPct  *float64 `json:"packet_loss_pct"`
	ISP            *string  `json:"isp"`
	ResultURL      *string  `json:"result_url"`
}

// Job is the state of a test started from the web UI.
type Job struct {
	Running    bool    `json:"running"`
	StartedAt  *int64  `json:"started_at"`
	FinishedAt *int64  `json:"finished_at"`
	Success    *bool   `json:"success"`
	Error      *string `json:"error"`
	Result     *Result `json:"result"`
}

// Service runs tests, the schedule and the notifications of one data folder.
type Service struct {
	Store   *store.Store
	DataDir string
	Cfg     config.Config
	Prefs   func() settings.Prefs
	Alert   func() settings.Alert
	Now     func() time.Time
	Loc     *time.Location
	Params  Params
	// Runners replaces a backend (tests); OoklaBase and Machine override the download source.
	Runners   map[string]func(context.Context) (Normalized, error)
	OoklaBase string

	running atomic.Bool
	jobMu   sync.Mutex
	job     Job
	lastMu  sync.Mutex
	lastRun int64
}

// New fills the defaults.
func New(st *store.Store, dataDir string, cfg config.Config, prefs func() settings.Prefs, alert func() settings.Alert, now func() time.Time, loc *time.Location) *Service {
	return &Service{Store: st, DataDir: dataDir, Cfg: cfg, Prefs: prefs, Alert: alert, Now: now, Loc: loc, Params: DefaultParams(), OoklaBase: OoklaBase}
}

// ResolveBackend is resolve_speedtest_backend: the UI choice wins over the container variable, a one-off request over both.
func (s *Service) ResolveBackend(requested *string) (string, error) {
	if requested == nil || strings.TrimSpace(*requested) == "" {
		if chosen := s.Prefs().SpeedtestService; chosen != "" {
			return config.NormalizeSpeedtestBackend(chosen, "speedtest_service")
		}
		return s.Cfg.SpeedtestBackend, nil
	}
	return config.NormalizeSpeedtestBackend(*requested, "backend")
}

// Running reports a test in progress (manual or scheduled).
func (s *Service) Running() bool { return s.running.Load() }

func (s *Service) runBackend(ctx context.Context, backend string) (Normalized, error) {
	if f, ok := s.Runners[backend]; ok {
		return f(ctx)
	}
	switch backend {
	case "cloudflare":
		return s.Params.RunCloudflare(ctx)
	case "ookla":
		bin, err := Binary(ctx, s.DataDir, s.OoklaBase, "")
		if err != nil {
			return Normalized{}, err
		}
		return RunOokla(ctx, bin, OoklaTimeout)
	}
	return s.Params.RunFast(ctx)
}

// RunInternal is run_speedtest_internal.
func (s *Service) RunInternal(ctx context.Context, requested *string) (*Result, error) {
	backend, err := s.ResolveBackend(requested)
	if err != nil {
		return nil, err
	}
	if !s.running.CompareAndSwap(false, true) {
		return nil, &RunError{"A Speedtest is already running. Wait for it to finish and try again."}
	}
	defer s.running.Store(false)
	slog.Info(fmt.Sprintf("Starting speedtest run (backend=%s)...", backend))
	n, err := s.runBackend(ctx, backend)
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if msg == "" {
			msg = fmt.Sprintf("%T", err)
		}
		return nil, &RunError{msg}
	}
	ts := s.Now().Unix()
	if err := s.Store.InsertSpeedtest(store.Speedtest{TS: ts, PingMS: n.PingMS, DownMbps: n.DownloadMbps, UpMbps: n.UploadMbps,
		ServerID: n.Server.ID, ServerName: n.Server.Name, ServerHost: n.Server.Host, ServerCountry: n.Server.Country, Backend: &backend}); err != nil {
		return nil, &RunError{err.Error()}
	}
	if err := s.saveExtra(ts, n); err != nil {
		slog.Error("Speedtest extras could not be stored: " + err.Error())
	}
	var up, dn string
	if n.DownloadMbps != nil {
		dn = fmt.Sprintf("%v", round2(*n.DownloadMbps))
	} else {
		dn = "None"
	}
	if n.UploadMbps != nil {
		up = fmt.Sprintf("%v", round2(*n.UploadMbps))
	} else {
		up = "None"
	}
	slog.Info(fmt.Sprintf("Speedtest: backend=%s ping=%vms down=%sMbps up=%sMbps server=%s protocol=%s", backend, fmtOpt(n.PingMS), dn, up, deref(n.Server.Name), n.Protocol))
	return &Result{Timestamp: ts, PingMS: n.PingMS, DownloadMbps: n.DownloadMbps, UploadMbps: n.UploadMbps, Server: n.Server, Backend: backend,
		Protocol: n.Protocol, Secure: n.Secure, JitterMS: n.JitterMS, LoadedPingMS: n.LoadedPingMS, LoadedUpPingMS: n.LoadedUpPingMS,
		PacketLossPct: n.PacketLossPct, ISP: n.ISP, ResultURL: n.ResultURL}, nil
}

func round2(v float64) float64 { return float64(int64(v*100+0.5*sign(v))) / 100 }

func sign(v float64) float64 {
	if v < 0 {
		return -1
	}
	return 1
}

func fmtOpt(v *float64) any {
	if v == nil {
		return "None"
	}
	return *v
}

func deref(s *string) string {
	if s == nil {
		return "None"
	}
	return *s
}

func finiteP(v *float64) any {
	if v == nil || *v != *v || *v > 1.7976931348623157e308 || *v < -1.7976931348623157e308 {
		return nil
	}
	return *v
}

func (s *Service) saveExtra(ts int64, n Normalized) error {
	vals := []any{finiteP(n.JitterMS), finiteP(n.PacketLossPct), finiteP(n.LoadedPingMS), finiteP(n.LoadedUpPingMS)}
	if vals[0] == nil && vals[1] == nil && vals[2] == nil && vals[3] == nil {
		return nil
	}
	_, err := s.Store.W.Exec("INSERT OR REPLACE INTO np_speedtest_extra(ts,jitter_ms,packet_loss_pct,loaded_down_ms,loaded_up_ms) VALUES (?,?,?,?,?)",
		ts, vals[0], vals[1], vals[2], vals[3])
	return err
}

// StartJob starts a test in the background (the web UI polls the status); false when one already runs.
func (s *Service) StartJob(requested *string) bool {
	s.jobMu.Lock()
	if s.job.Running || s.running.Load() {
		s.jobMu.Unlock()
		return false
	}
	now := s.Now().Unix()
	s.job = Job{Running: true, StartedAt: &now}
	s.jobMu.Unlock()
	go s.jobMain(requested)
	return true
}

func (s *Service) jobMain(requested *string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error(fmt.Sprintf("Speedtest job panicked: %v", r))
			now := s.Now().Unix()
			msg := fmt.Sprintf("%v", r)
			s.jobMu.Lock()
			s.job.Running, s.job.FinishedAt, s.job.Error = false, &now, &msg
			s.jobMu.Unlock()
			s.running.Store(false)
		}
	}()
	res, err := s.RunInternal(context.Background(), requested)
	var outcome Job
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if msg == "" {
			msg = fmt.Sprintf("%T", err)
		}
		slog.Error("Manual speedtest failed: " + msg)
		f := false
		outcome = Job{Success: &f, Error: &msg}
		backend, _ := s.ResolveBackend(nil)
		if nerr := s.Notify(nil, err, backend, true); nerr != nil {
			slog.Error("Speedtest notification could not be queued: " + nerr.Error())
		}
	} else {
		t := true
		outcome = Job{Success: &t, Result: res}
		if nerr := s.Notify(res, nil, "", true); nerr != nil {
			slog.Error("Speedtest notification could not be queued: " + nerr.Error())
		}
	}
	fin := s.Now().Unix()
	s.jobMu.Lock()
	outcome.StartedAt, outcome.FinishedAt = s.job.StartedAt, &fin
	s.job = outcome
	s.jobMu.Unlock()
}

// Status is the state of the job; running is also true while a scheduled test runs.
func (s *Service) Status() Job {
	s.jobMu.Lock()
	j := s.job
	s.jobMu.Unlock()
	j.Running = j.Running || s.running.Load()
	return j
}

// Due is speedtest_due: nil = the container variables decide, otherwise run / do not run.
func (s *Service) Due(now, lastAttempt int64) *bool {
	t, f := true, false
	p := s.Prefs()
	switch p.SpeedtestSchedule {
	case "container":
		return nil
	case "off":
		return &f
	}
	last := lastAttempt
	var stored int64
	s.Store.R.QueryRow("SELECT COALESCE(MAX(ts),0) FROM speedtests").Scan(&stored)
	if stored > last {
		last = stored
	}
	if p.SpeedtestSchedule == "interval" {
		v := now-last >= int64(p.SpeedtestIntervalH)*3600
		return &v
	}
	var slot int64
	found := false
	for _, x := range sched.Slots(s.Loc, p.SpeedtestTimes, now) {
		if x <= now {
			slot, found = x, true
		}
	}
	if found && last < slot && now-slot <= sched.SpeedtestCatchup {
		return &t
	}
	return &f
}

// RunIfDue is run_speedtest_if_due; the probe loop starts it after every cycle.
func (s *Service) RunIfDue(ctx context.Context) {
	now := s.Now().Unix()
	s.lastMu.Lock()
	due := s.Due(now, s.lastRun)
	if due == nil {
		if !s.Cfg.SpeedtestEnabled || now-s.lastRun < int64(s.Cfg.SpeedtestInterval) {
			s.lastMu.Unlock()
			return
		}
	} else if !*due || s.running.Load() {
		s.lastMu.Unlock()
		return
	}
	s.lastRun = now
	s.lastMu.Unlock()
	res, err := s.RunInternal(ctx, nil)
	if err != nil {
		slog.Error("Periodic speedtest failed: " + err.Error())
		backend, _ := s.ResolveBackend(nil)
		if nerr := s.Notify(nil, err, backend, false); nerr != nil {
			slog.Error("Speedtest failure notification could not be queued: " + nerr.Error())
		}
		return
	}
	if nerr := s.Notify(res, nil, "", false); nerr != nil {
		slog.Error("Speedtest notification could not be queued: " + nerr.Error())
	}
}

// ErrNotFound is returned by nothing; kept for symmetry with other packages.
var ErrNotFound = errors.New("not found")
