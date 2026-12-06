package speedtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

type msgCase struct {
	Name     string         `json:"name"`
	Settings map[string]any `json:"settings"`
	Prefs    map[string]any `json:"prefs"`
	History  [][4]any       `json:"history"`
	Calls    []struct {
		Now     int64   `json:"now"`
		Manual  bool    `json:"manual"`
		Result  *Result `json:"result"`
		Error   *string `json:"error"`
		Backend string  `json:"backend"`
	} `json:"calls"`
	Expect []map[string]any `json:"expect"`
	State  map[string]any   `json:"state"`
}

func newService(t *testing.T) (*Service, string, *int64) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := int64(1_700_000_000)
	loc, _ := time.LoadLocation("Europe/Berlin")
	s := New(st, dir, config.Config{SpeedtestBackend: "fast", SpeedtestEnabled: true, SpeedtestInterval: 14400},
		func() settings.Prefs { return settings.DefaultPrefs() }, func() settings.Alert { return settings.DefaultAlert() },
		func() time.Time { return time.Unix(now, 0) }, loc)
	return s, dir, &now
}

// The completion and "slowed down" messages, their texts and the drop state equal what the Python extension queues.
func TestMessagesMatchPython(t *testing.T) {
	raw, err := os.ReadFile("../../../tests/golden/speedtest_messages.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []msgCase
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 8 {
		t.Fatalf("%v %d", err, len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			s, dir, now := newService(t)
			a := settings.DefaultAlert()
			if v, ok := c.Settings["enabled"].(bool); ok {
				a.Enabled = v
			}
			s.Alert = func() settings.Alert { return a }
			p := settings.DefaultPrefs()
			p.SpeedtestNotify, _ = c.Prefs["speedtest_notify"].(bool)
			p.SpeedtestNotifyManual, _ = c.Prefs["speedtest_notify_manual"].(bool)
			if v, ok := c.Prefs["speedtest_drop_pct"].(float64); ok {
				p.SpeedtestDropPct = int(v)
			}
			s.Prefs = func() settings.Prefs { return p }
			for _, h := range c.History {
				if _, err := s.Store.W.Exec("DELETE FROM speedtests WHERE ts=?", int64(h[0].(float64))); err != nil {
					t.Fatal(err)
				}
				s.Store.W.Exec("INSERT INTO speedtests(ts,ping_ms,download_mbps,upload_mbps,backend) VALUES (?,?,?,?,?)", int64(h[0].(float64)), 10.0, h[1], h[2], h[3])
			}
			for _, call := range c.Calls {
				*now = call.Now
				if call.Result != nil {
					r := call.Result
					s.Store.W.Exec("INSERT INTO speedtests(ts,ping_ms,download_mbps,upload_mbps,backend) VALUES (?,?,?,?,?)", r.Timestamp, r.PingMS, r.DownloadMbps, r.UploadMbps, r.Backend)
					if err := s.Notify(r, nil, "", call.Manual); err != nil {
						t.Fatal(err)
					}
				} else if err := s.Notify(nil, errors.New(*call.Error), call.Backend, call.Manual); err != nil {
					t.Fatal(err)
				}
			}
			rows, _ := s.Store.R.Query("SELECT ts,level,subject,message,description FROM np_notifications ORDER BY id")
			var got []map[string]any
			for rows.Next() {
				var ts int64
				var level, subject, message, description string
				rows.Scan(&ts, &level, &subject, &message, &description)
				got = append(got, map[string]any{"ts": float64(ts), "level": level, "subject": subject, "message": message, "description": description})
			}
			rows.Close()
			if len(got) == 0 {
				got = nil
			}
			var want []map[string]any = c.Expect
			if len(want) == 0 {
				want = nil
			}
			if !reflect.DeepEqual(got, want) {
				gb, _ := json.MarshalIndent(got, "", " ")
				wb, _ := json.MarshalIndent(want, "", " ")
				t.Fatalf("messages differ\n--- go\n%s\n--- python\n%s", gb, wb)
			}
			state := settings.ReadDoc(filepath.Join(dir, "speedtest-state.json")).M
			if len(state) == 0 && len(c.State) == 0 {
				return
			}
			if state["low"] != c.State["low"] {
				t.Fatalf("state %v, python %v", state, c.State)
			}
		})
	}
}

func fakeFast(t *testing.T) (*httptest.Server, *atomic.Int64) {
	var uploaded atomic.Int64
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><script src="/app-abc123.js"></script></html>`)
	})
	mux.HandleFunc("/app-abc123.js", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `var x={token:"TOKEN12345"};`) })
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "TOKEN12345" || r.URL.Query().Get("urlCount") != "5" {
			http.Error(w, "bad", 400)
			return
		}
		fmt.Fprintf(w, `{"client":{"isp":"Test ISP"},"targets":[{"url":"%s/speedtest?c=ro","location":{"city":"Bucharest","country":"RO"}},{"url":"ftp://x/y"},{"nourl":1}]}`, srv.URL)
	})
	speed := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n, _ := copyCount(r)
			uploaded.Add(n)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/0-0") {
			w.Write([]byte("x"))
			return
		}
		buf := make([]byte, 65536)
		for i := 0; i < 2000; i++ {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	}
	mux.HandleFunc("/speedtest", speed)
	mux.HandleFunc("/speedtest/", speed)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &uploaded
}

func copyCount(r *http.Request) (int64, error) {
	var n int64
	buf := make([]byte, 65536)
	for {
		m, err := r.Body.Read(buf)
		n += int64(m)
		if err != nil {
			return n, nil
		}
	}
}

func fastParams(srv *httptest.Server) Params {
	p := DefaultParams()
	p.Page, p.API = srv.URL+"/", srv.URL+"/api"
	p.DownSeconds, p.UpSeconds, p.Warmup = 1.2, 1.2, 0.3
	p.DownConns, p.UpConns, p.Chunk, p.UploadBody = 2, 2, 100_000_000, 100_000
	p.Timeout = 3 * time.Second
	return p
}

func TestFastAgainstFakeServer(t *testing.T) {
	srv, uploaded := fakeFast(t)
	n, err := fastParams(srv).RunFast(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n.DownloadMbps == nil || *n.DownloadMbps <= 0 || n.UploadMbps == nil || *n.UploadMbps <= 0 || uploaded.Load() == 0 {
		t.Fatalf("%+v", n)
	}
	if *n.Server.Name != "Netflix, Bucharest" || deref(n.Server.Country) != "RO" || deref(n.ISP) != "Test ISP" || n.PingMS == nil {
		t.Fatalf("%+v", n.Server)
	}
}

func TestFastLayoutChangedAndNoServers(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>nothing</html>") }))
	defer bad.Close()
	p := DefaultParams()
	p.Page = bad.URL + "/"
	if _, err := p.RunFast(context.Background()); err == nil || !strings.Contains(err.Error(), "no application script found") {
		t.Fatalf("%v", err)
	}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", 503) }))
	down.Close()
	p.Page = down.URL + "/"
	if _, err := p.RunFast(context.Background()); err == nil || !strings.Contains(err.Error(), "fast.com is not reachable") {
		t.Fatalf("%v", err)
	}
}

func TestCloudflareAgainstFakeServer(t *testing.T) {
	var ups atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/__down", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("colo", "OTP")
		if r.URL.Query().Get("bytes") == "0" {
			return
		}
		buf := make([]byte, 65536)
		for i := 0; i < 2000; i++ {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/__up", func(w http.ResponseWriter, r *http.Request) { n, _ := copyCount(r); ups.Add(n) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p := fastParams(srv)
	p.CloudflareURL = srv.URL + "/__down"
	n, err := p.RunCloudflare(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if deref(n.Server.Name) != "OTP" || n.DownloadMbps == nil || n.UploadMbps == nil || ups.Load() == 0 {
		t.Fatalf("%+v", n)
	}
}

func fakeOokla(t *testing.T, script string) string {
	path := filepath.Join(t.TempDir(), "speedtest")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOoklaResultAndFailures(t *testing.T) {
	good := fakeOokla(t, `echo '{"type":"log","message":"hi"}'
echo '{"type":"result","ping":{"latency":9.5,"jitter":1.5},"download":{"bandwidth":12500000,"latency":{"iqm":30.5}},"upload":{"bandwidth":2500000},"packetLoss":0,"isp":"X","server":{"id":123,"name":"Srv","location":"City","host":"h:8080","country":"RO"},"result":{"url":"https://u"}}'`)
	n, err := RunOokla(context.Background(), good, 10*time.Second)
	if err != nil || *n.DownloadMbps != 100 || *n.UploadMbps != 20 || deref(n.Server.ID) != "123" || deref(n.Server.Name) != "Srv, City" || *n.LoadedPingMS != 30.5 {
		t.Fatalf("%v %+v", err, n)
	}
	for script, want := range map[string]string{
		`echo '{"type":"log","level":"error","message":"license refused"}' >&2; exit 2`: "The Ookla test failed: license refused",
		`echo garbage`: "The Ookla test failed: exit code 0",
		`echo '{"type":"result","upload":{"bandwidth":5}}'`: "The Ookla test returned no download speed",
		`sleep 5`: "did not finish within 1 s",
	} {
		_, err := RunOokla(context.Background(), fakeOokla(t, script), time.Second)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q -> %v, want %q", script, err, want)
		}
	}
	if _, err := RunOokla(context.Background(), "/nonexistent/speedtest", time.Second); err == nil || !strings.Contains(err.Error(), "could not be started") {
		t.Fatal(err)
	}
}

func TestOnlyOneTestAtATime(t *testing.T) {
	s, _, _ := newService(t)
	release := make(chan struct{})
	s.Runners = map[string]func(context.Context) (Normalized, error){"fast": func(context.Context) (Normalized, error) {
		<-release
		return Normalized{DownloadMbps: fp(1), Server: Server{Name: sp("x")}, Protocol: "https"}, nil
	}}
	if !s.StartJob(nil) {
		t.Fatal("job did not start")
	}
	for !s.Running() {
		time.Sleep(time.Millisecond)
	}
	if s.StartJob(nil) {
		t.Fatal("a second job started")
	}
	if _, err := s.RunInternal(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("%v", err)
	}
	close(release)
	for s.Status().Running {
		time.Sleep(time.Millisecond)
	}
	if st := s.Status(); st.Success == nil || !*st.Success || st.Result == nil {
		t.Fatalf("%+v", st)
	}
	var n int
	s.Store.R.QueryRow("SELECT COUNT(*) FROM speedtests WHERE backend='fast'").Scan(&n)
	if n != 1 {
		t.Fatal(n)
	}
}

func TestResolveBackend(t *testing.T) {
	s, _, _ := newService(t)
	str := func(v string) *string { return &v }
	for _, c := range []struct {
		prefs, req *string
		want       string
		bad        bool
	}{{nil, nil, "fast", false}, {str("cloudflare"), nil, "cloudflare", false}, {str("ookla"), str("cf"), "cloudflare", false},
		{nil, str(" "), "fast", false}, {nil, str("zzz"), "", true}} {
		p := settings.DefaultPrefs()
		if c.prefs != nil {
			p.SpeedtestService = *c.prefs
		}
		s.Prefs = func() settings.Prefs { return p }
		got, err := s.ResolveBackend(c.req)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("%v %v -> %q %v", c.prefs, c.req, got, err)
		}
	}
}

func TestDueFollowsTheSchedule(t *testing.T) {
	s, _, _ := newService(t)
	loc := time.UTC
	s.Loc = loc
	p := settings.DefaultPrefs()
	s.Prefs = func() settings.Prefs { return p }
	now := time.Date(2024, 1, 10, 3, 30, 0, 0, loc).Unix()
	if s.Due(now, 0) != nil {
		t.Fatal("container mode must defer")
	}
	p.SpeedtestSchedule = "off"
	if d := s.Due(now, 0); d == nil || *d {
		t.Fatal("off")
	}
	p.SpeedtestSchedule, p.SpeedtestTimes = "daily", []string{"03:00"}
	if d := s.Due(now, 0); d == nil || !*d {
		t.Fatal("slot missed by 30 minutes must run")
	}
	if d := s.Due(now, now-60); d == nil || *d {
		t.Fatal("an attempt after the slot must not repeat")
	}
	if d := s.Due(now+3*3600, 0); d == nil || *d {
		t.Fatal("a slot missed by more than two hours is skipped")
	}
	p.SpeedtestSchedule, p.SpeedtestIntervalH = "interval", 6
	if d := s.Due(now, now-3600); d == nil || *d {
		t.Fatal("interval not elapsed")
	}
	if d := s.Due(now, now-7*3600); d == nil || !*d {
		t.Fatal("interval elapsed")
	}
}

func TestLatencyTimesOutOnSilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	p := DefaultParams()
	p.Timeout = 300 * time.Millisecond
	u, _ := url.Parse("http://" + ln.Addr().String())
	start := time.Now()
	if _, _, err := p.Latency(context.Background(), u, 3); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}
