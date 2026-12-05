// internet-health is the single-binary server. Subcommands: serve (default), healthcheck.
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/d1-m4ss/internet-health/internal/api"
	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
	"github.com/d1-m4ss/internet-health/internal/probe"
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
	h := api.New(api.Deps{Config: cfg, Health: health.New(now()), Logs: buf, Gateway: probe.DefaultGateway, Now: now})
	srv := &http.Server{Addr: fmt.Sprintf("0.0.0.0:%d", cfg.WebPort), Handler: h, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("server stopped: " + err.Error())
		os.Exit(1)
	}
}
