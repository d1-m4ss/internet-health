package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/history"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
	"github.com/d1-m4ss/internet-health/internal/maint"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/speedtest"
	"github.com/d1-m4ss/internet-health/internal/store"
	"github.com/d1-m4ss/internet-health/internal/telegram"
	"github.com/d1-m4ss/internet-health/internal/version"
	"github.com/d1-m4ss/internet-health/internal/wan"
	"github.com/d1-m4ss/internet-health/internal/web"
)

// Deps is what the handlers need; later tasks add fields.
type Deps struct {
	Config  config.Config
	Health  *health.State
	Logs    *logbuf.Buffer
	Gateway func() string
	Now     func() time.Time
	Store   *store.Store
	History *history.Reader

	Settings         *settings.Manager
	Token            string
	ProcessStartedAt int64
	TurboAvailable   func() bool
	Telegram         *telegram.Service
	Speedtest        *speedtest.Service
	Maint            *maint.Service
	WAN              *wan.Service
}

// JSON writes v like Flask's jsonify (compact, keys sorted for maps, newline at the end).
func JSON(w http.ResponseWriter, code int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // Flask does not escape < > &
	if err := enc.Encode(v); err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
		return
	}
	b := asciiOnly(bytes.TrimRight(buf.Bytes(), "\n")) // ensure_ascii, like Flask
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(append(b, '\n'))
}

// New builds the router.
func New(d Deps) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(web.Index)
	})
	mux.HandleFunc("GET /api/about", func(w http.ResponseWriter, r *http.Request) {
		JSON(w, 200, map[string]string{"name": version.Name, "version": version.Version})
	})
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		snap, ok := d.Health.Check(d.Now(), d.Config.ProbeInterval)
		code := 200
		if !ok {
			code = 503
		}
		JSON(w, code, snap)
	})
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		JSON(w, 200, configView(d))
	})
	mux.HandleFunc("GET /api/logs/live", func(w http.ResponseWriter, r *http.Request) {
		since, _ := pyfmt.Int(r.URL.Query().Get("since")) // an unreadable value means 0, like int() with a fallback in Python
		limit := 250
		if v, ok := pyfmt.Int(r.URL.Query().Get("limit")); ok {
			limit = int(v)
		}
		lines, next := d.Logs.Since(since, limit)
		JSON(w, 200, map[string]any{"lines": lines, "next_seq": next, "buffer_size": logbuf.MaxLines})
	})
	if d.Store != nil {
		d.registerHistory(mux)
		if d.Settings != nil {
			d.registerSettings(mux)
		}
		if d.Maint != nil && d.WAN != nil {
			d.registerMaint(mux)
		}
		if d.Speedtest != nil {
			d.registerSpeedtest(mux)
		}
		if d.Telegram != nil {
			d.registerTelegram(mux)
		}
	}
	return Robust(Compress(werkzeugErrors(mux)))
}

func configView(d Deps) map[string]any {
	c := d.Config
	var gw any
	if g := d.Gateway(); g != "" {
		gw = g
	}
	var router any
	if c.RouterIP != "" {
		router = c.RouterIP
	}
	return map[string]any{
		"probe_interval": c.ProbeInterval, "ping_count": c.PingCount, "app_timezone": c.AppTimezone,
		"gateway_ip": gw, "router_ip": router, "router_name": c.RouterName, "sites": c.Sites,
		"dns_test_site": c.DNSTestSite(), "dns_test_sites": c.DNSTestSites,
		"dns_servers": c.DNSServers, "dns_servers_detail": c.DNSServersDetail,
		"weight_loss": c.WeightLoss, "weight_latency": c.WeightLatency, "weight_jitter": c.WeightJitter,
		"weight_dns_latency": c.WeightDNSLatency,
		"threshold_loss":     c.ThresholdLoss, "threshold_latency": c.ThresholdLatency,
		"threshold_jitter": c.ThresholdJitter, "threshold_dns_latency": c.ThresholdDNS,
		"speedtest_enabled": c.SpeedtestEnabled, "speedtest_interval": c.SpeedtestInterval,
		"speedtest_backend":            c.SpeedtestBackend,
		"speedtest_backends_available": map[string]bool{"fast": true, "cloudflare": true, "ookla": true},
		"live_log_poll_seconds":        c.LiveLogPollSeconds, "db_engine": "sqlite",
	}
}

// werkzeugErrors answers unknown paths and wrong methods with the HTML pages Flask sends.
func werkzeugErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for strings.Contains(r.URL.Path, "//") { // werkzeug merges slashes; Go would redirect
			r.URL.Path = strings.ReplaceAll(r.URL.Path, "//", "/")
		}
		if r.URL.Path != path.Clean(r.URL.Path) && r.URL.Path != path.Clean(r.URL.Path)+"/" {
			htmlError(w, 404, "Not Found", "The requested URL was not found on the server. If you entered the URL manually please check your spelling and try again.")
			return
		}
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r) // sets the path values of the matched pattern
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if r.Method == http.MethodOptions && rec.Code == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", rec.Header().Get("Allow")+", OPTIONS")
			w.WriteHeader(200)
			return
		}
		if rec.Code == http.StatusMethodNotAllowed {
			if allow := rec.Header().Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow+", OPTIONS")
			}
			htmlError(w, 405, "Method Not Allowed", "The method is not allowed for the requested URL.")
			return
		}
		htmlError(w, 404, "Not Found", "The requested URL was not found on the server. If you entered the URL manually please check your spelling and try again.")
	})
}

// asciiOnly writes every non-ASCII character as \uXXXX (non-ASCII can only occur inside JSON strings).
func asciiOnly(b []byte) []byte {
	var out bytes.Buffer
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			out.WriteByte(byte(r))
		case r < 0x10000:
			fmt.Fprintf(&out, "\\u%04x", r)
		default:
			r -= 0x10000
			fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		}
	}
	return out.Bytes()
}
