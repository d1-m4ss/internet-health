package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
)

func newServer(t *testing.T, now time.Time) (http.Handler, *health.State, *logbuf.Buffer) {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	h := health.New(now)
	l := logbuf.New(logbuf.MaxLines)
	return New(Deps{Config: cfg, Health: h, Logs: l, Gateway: func() string { return "192.168.1.1" }, Now: func() time.Time { return now }}), h, l
}

func get(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGzipOnlyAboveMin(t *testing.T) {
	h, _, _ := newServer(t, time.Unix(1000, 0))
	big := get(h, "/", map[string]string{"Accept-Encoding": "gzip"})
	if big.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("page must be gzipped")
	}
	zr, err := gzip.NewReader(bytes.NewReader(big.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	if !strings.Contains(string(raw), "<html") {
		t.Fatal("not the page")
	}
	small := get(h, "/api/about", map[string]string{"Accept-Encoding": "gzip"})
	if small.Header().Get("Content-Encoding") != "" {
		t.Fatal("tiny answers stay plain")
	}
	plain := get(h, "/", nil)
	if plain.Header().Get("Content-Encoding") != "" {
		t.Fatal("no gzip without Accept-Encoding")
	}
}

func TestPageETag304(t *testing.T) {
	h, _, _ := newServer(t, time.Unix(1000, 0))
	first := get(h, "/", nil)
	etag := first.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || first.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("headers %v", first.Header())
	}
	second := get(h, "/", map[string]string{"If-None-Match": etag})
	if second.Code != 304 || second.Body.Len() != 0 {
		t.Fatalf("code %d body %d", second.Code, second.Body.Len())
	}
}

func TestSameOriginRejectsForeignOrigin(t *testing.T) {
	mk := func(hdr map[string]string) bool {
		r := httptest.NewRequest("POST", "http://nas:8080/api/settings", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		return SameOrigin(r)
	}
	if mk(nil) {
		t.Fatal("header is required")
	}
	if !mk(map[string]string{"X-NetProbe-Request": "settings"}) {
		t.Fatal("no Origin is fine")
	}
	if !mk(map[string]string{"X-NetProbe-Request": "settings", "Origin": "http://nas:8080"}) {
		t.Fatal("same origin is fine")
	}
	if mk(map[string]string{"X-NetProbe-Request": "settings", "Origin": "http://evil.example"}) {
		t.Fatal("foreign origin must be refused")
	}
}

func TestAboutAndConfig(t *testing.T) {
	h, _, _ := newServer(t, time.Unix(1000, 0))
	var about map[string]string
	json.Unmarshal(get(h, "/api/about", nil).Body.Bytes(), &about)
	if about["name"] != "Internet Health" || about["version"] == "" {
		t.Fatalf("%v", about)
	}
	var cfg map[string]any
	json.Unmarshal(get(h, "/api/config", nil).Body.Bytes(), &cfg)
	if cfg["gateway_ip"] != "192.168.1.1" || cfg["router_ip"] != nil || cfg["db_engine"] != "sqlite" || cfg["router_name"] != "Router" {
		t.Fatalf("%v", cfg)
	}
}

func TestHealthStalls(t *testing.T) {
	now := time.Unix(10000, 0)
	h, st, _ := newServer(t, now)
	if w := get(h, "/api/health", nil); w.Code != 200 {
		t.Fatalf("fresh start must be ok, got %d", w.Code)
	}
	st.CycleOK(now.Add(-100 * time.Second))
	if w := get(h, "/api/health", nil); w.Code != 200 {
		t.Fatalf("recent cycle: %d", w.Code)
	}
	st.CycleOK(now.Add(-331 * time.Second)) // interval 30 + 300
	w := get(h, "/api/health", nil)
	var snap map[string]any
	json.Unmarshal(w.Body.Bytes(), &snap)
	if w.Code != 503 || snap["status"] != "stalled" || snap["seconds_since_cycle"].(float64) != 331 {
		t.Fatalf("%d %v", w.Code, snap)
	}
}

func TestLogsLive(t *testing.T) {
	h, _, l := newServer(t, time.Unix(1000, 0))
	for _, s := range []string{"a", "b", "c"} {
		l.Add(s)
	}
	var out struct {
		Lines      []string `json:"lines"`
		NextSeq    int64    `json:"next_seq"`
		BufferSize int      `json:"buffer_size"`
	}
	json.Unmarshal(get(h, "/api/logs/live?since=1&limit=1", nil).Body.Bytes(), &out)
	if len(out.Lines) != 1 || out.Lines[0] != "c" || out.NextSeq != 3 || out.BufferSize != 1000 {
		t.Fatalf("%+v", out)
	}
}

func TestETagWeakAndStarMatch(t *testing.T) {
	h, _, _ := newServer(t, time.Unix(1000, 0))
	etag := get(h, "/", nil).Header().Get("ETag")
	for _, inm := range []string{"*", strings.TrimPrefix(etag, "W/"), `"x", ` + etag} {
		if w := get(h, "/", map[string]string{"If-None-Match": inm}); w.Code != 304 {
			t.Fatalf("If-None-Match %q gave %d", inm, w.Code)
		}
	}
	if w := get(h, "/", map[string]string{"If-None-Match": `"other"`}); w.Code != 200 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestSameOriginKeepsUserInfo(t *testing.T) {
	r := httptest.NewRequest("POST", "http://nas:8080/api/settings", nil)
	r.Header.Set("X-NetProbe-Request", "settings")
	r.Header.Set("Origin", "http://x@nas:8080")
	if SameOrigin(r) {
		t.Fatal("user info in Origin must be refused like in Python")
	}
}

func TestLogsLiveTrimsSpaces(t *testing.T) {
	h, _, l := newServer(t, time.Unix(1000, 0))
	for _, s := range []string{"a", "b", "c"} {
		l.Add(s)
	}
	var out struct{ Lines []string }
	json.Unmarshal(get(h, "/api/logs/live?since=%202&limit=%201", nil).Body.Bytes(), &out)
	if len(out.Lines) != 1 || out.Lines[0] != "c" {
		t.Fatalf("%+v", out)
	}
}
