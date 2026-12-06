// internet-health is the single-binary server. Subcommands: serve (default), healthcheck.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/d1-m4ss/internet-health/internal/api"
	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/history"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
	"github.com/d1-m4ss/internet-health/internal/monitor"
	"github.com/d1-m4ss/internet-health/internal/probe"
	"github.com/d1-m4ss/internet-health/internal/sched"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/speedtest"
	"github.com/d1-m4ss/internet-health/internal/store"
	"github.com/d1-m4ss/internet-health/internal/telegram"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "configuration error:", err)
		os.Exit(2)
	}
	switch cmd {
	case "healthcheck":
		os.Exit(healthcheck(cfg.WebPort))
	case "serve":
		serve(cfg)
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", cmd)
		os.Exit(64)
	}
}

func healthcheck(port int) int {
	c := http.Client{Timeout: 6 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/health", port))
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 1
	}
	return 0
}

func serve(cfg config.Config) {
	buf := logbuf.New(logbuf.MaxLines)
	logger := slog.New(logbuf.NewHandler(buf, func(l string) { fmt.Fprintln(os.Stdout, l) }))
	slog.SetDefault(logger)
	for _, w := range cfg.Warnings {
		logger.Warn(w)
	}
	logger.Info(fmt.Sprintf("Internet Health starting with PROBE_INTERVAL=%ds, PING_COUNT=%d", cfg.ProbeInterval, cfg.PingCount))
	now := time.Now
	if v := os.Getenv("NETPROBE_FAKE_NOW"); v != "" && os.Getenv("NETPROBE_TEST_MODE") == "1" {
		if ts, err := strconv.ParseInt(v, 10, 64); err == nil {
			now = func() time.Time { return time.Unix(ts, 0) }
		}
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		logger.Error("cannot open the database " + cfg.DBPath + ": " + err.Error())
		os.Exit(1)
	}
	logger.Info("Database: SQLite (DB_PATH=" + cfg.DBPath + ")")
	hs := health.New(now())
	dataDir := filepath.Dir(cfg.DBPath)
	mgr := settings.NewManager(dataDir, st, now)
	if err := mgr.Alert.EnsureDefaults(); err != nil {
		logger.Error("cannot write alert-settings.json: " + err.Error())
	}
	loc, _ := sched.Location(cfg.AppTimezone)
	sp := speedtest.New(st, dataDir, cfg, mgr.Prefs.Effective, mgr.Alert.Effective, now, loc)
	token, err := settings.LoadToken(dataDir)
	if err != nil {
		logger.Error("notification token: " + err.Error())
		os.Exit(1)
	}
	if os.Getenv("NETPROBE_TEST_MODE") != "1" { // the contract and scenario tests run without any background work
		th := probe.Thresholds{Loss: cfg.ThresholdLoss, Latency: cfg.ThresholdLatency, Jitter: cfg.ThresholdJitter, DNS: cfg.ThresholdDNS}
		alertFile := mgr.Alert
		gw := probe.DefaultGateway()
		mon, err := monitor.New(&monitor.Monitor{Store: st, Settings: alertFile.Effective, Clock: probe.SystemClock{}, Roles: monitor.NotificationRoles(cfg, gw)})
		if err != nil {
			logger.Error("monitor: " + err.Error())
			os.Exit(1)
		}
		mgr.Outer = mon.Locker()
		cycle := &monitor.Cycle{Recorder: mon, Cfg: cfg, Pinger: probe.ICMP{T: th}, Resolver: probe.DNSClient{}, Clock: probe.SystemClock{}, Store: st, Health: hs}
		if gw != "" {
			logger.Info("Detected default gateway inside container: " + gw)
		} else {
			logger.Warn("No default gateway detected via ip route")
		}
		go cycle.Loop(context.Background(), gw, func() { go sp.RunIfDue(context.Background()) })
	}
	tg := telegram.New(dataDir, st, now, mgr.Alert.Effective, os.LookupEnv)
	if v := os.Getenv("NETPROBE_TELEGRAM_API"); v != "" && os.Getenv("NETPROBE_TEST_MODE") == "1" {
		tg.APIBase = v
	}
	if os.Getenv("NETPROBE_TEST_MODE") != "1" {
		tg.Background = true
		if c := tg.Config(); c.Enabled && c.Ready {
			tg.Start()
		}
	}
	h := api.New(api.Deps{Config: cfg, Health: hs, Logs: buf, Gateway: probe.DefaultGateway, Now: now, Store: st,
		History:  &history.Reader{Store: st, Now: func() int64 { return now().Unix() }},
		Settings: mgr, Telegram: tg, Speedtest: sp, Token: token, ProcessStartedAt: now().Unix()})
	srv := &http.Server{Addr: fmt.Sprintf("0.0.0.0:%d", cfg.WebPort), Handler: h, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("server stopped: " + err.Error())
		os.Exit(1)
	}
}
