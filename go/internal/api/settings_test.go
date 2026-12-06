package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/history"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

func settingsServer(t *testing.T) (http.Handler, *store.Store, string) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	mgr := settings.NewManager(dir, st, now)
	mgr.Alert.EnsureDefaults()
	h := New(Deps{Config: config.Config{AppTimezone: "UTC", ProbeInterval: 30}, Health: health.New(now()), Logs: logbuf.New(10), Now: now, Store: st,
		History: &history.Reader{Store: st, Now: func() int64 { return 1_700_000_000 }}, Settings: mgr, Token: "k" + strings.Repeat("x", 40)})
	return h, st, dir
}

func do(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var js = map[string]string{"Content-Type": "application/json", "X-NetProbe-Request": "settings"}

func TestSettingsRequireSameOrigin(t *testing.T) {
	h, _, _ := settingsServer(t)
	for _, hdr := range []map[string]string{{"Content-Type": "application/json"},
		{"Content-Type": "application/json", "X-NetProbe-Request": "settings", "Origin": "http://evil.example"}} {
		if w := do(h, "POST", "/api/settings", `{"turbo":true}`, hdr); w.Code != 403 {
			t.Fatalf("%v -> %d", hdr, w.Code)
		}
	}
	if w := do(h, "POST", "/api/settings", `{"turbo":true}`, js); w.Code != 200 || !strings.Contains(w.Body.String(), `"turbo":true`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/settings", `{"loss_pct":0}`, js); w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestThresholdChangeResetsStreaksButSwitchDoesNot(t *testing.T) {
	h, st, _ := settingsServer(t)
	st.W.Exec("INSERT INTO np_state VALUES ('x','OK','DOWN',1,1,1,'[]')")
	do(h, "POST", "/api/settings", `{"enabled":false}`, js)
	var streak int
	st.R.QueryRow("SELECT streak FROM np_state").Scan(&streak)
	if streak != 1 {
		t.Fatalf("a switch reset the streak: %d", streak)
	}
	do(h, "POST", "/api/settings", `{"dns_ms":300}`, js)
	st.R.QueryRow("SELECT streak FROM np_state").Scan(&streak)
	if streak != 0 {
		t.Fatalf("a changed threshold did not reset the streak: %d", streak)
	}
}

func TestNotifyKeyAndAck(t *testing.T) {
	h, st, _ := settingsServer(t)
	st.W.Exec("INSERT INTO np_notifications(ts,level,subject,message,description) VALUES (1,'normal','s','m','d')")
	key := "k" + strings.Repeat("x", 40)
	for _, k := range []string{"", "wrong", key[:len(key)-1]} {
		if w := do(h, "GET", "/api/notifications/pending", "", map[string]string{"X-NetProbe-Notify-Key": k}); w.Code != 403 {
			t.Fatalf("key %q -> %d", k, w.Code)
		}
	}
	w := do(h, "GET", "/api/notifications/pending", "", map[string]string{"X-NetProbe-Notify-Key": key})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"subject":"s"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/notifications/1/ack", "", map[string]string{"X-NetProbe-Notify-Key": key}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	w = do(h, "GET", "/api/notifications/pending", "", map[string]string{"X-NetProbe-Notify-Key": key})
	if !strings.Contains(w.Body.String(), `"notifications":[]`) {
		t.Fatal(w.Body)
	}
}
