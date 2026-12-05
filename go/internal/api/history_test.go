package api

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/config"
	"github.com/d1-m4ss/internet-health/internal/health"
	"github.com/d1-m4ss/internet-health/internal/history"
	"github.com/d1-m4ss/internet-health/internal/logbuf"
	"github.com/d1-m4ss/internet-health/internal/store"
)

func historyServer(t *testing.T) http.Handler {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Unix(1700002000, 0)
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	return New(Deps{Config: cfg, Health: health.New(now), Logs: logbuf.New(10), Gateway: func() string { return "" },
		Now: func() time.Time { return now }, Store: st, History: &history.Reader{Store: st, Now: func() int64 { return now.Unix() }}})
}

// The invalid-input answers are werkzeug's HTML BadRequest pages, not JSON.
func TestWindowAndWANValidation(t *testing.T) {
	h := historyServer(t)
	cases := map[string]string{
		"/api/history?range=0":                                     "range must be seconds between 1 and 2678400",
		"/api/history?range=2678401":                               "range must be seconds between 1 and 2678400",
		"/api/history?range=abc":                                   "range must be seconds between 1 and 2678400",
		"/api/history?from=5":                                      "from and to must both be epoch seconds",
		"/api/history?from=x&to=5":                                 "from and to must both be epoch seconds",
		"/api/history?from=10&to=5":                                "the window must be positive and at most 2678400 seconds",
		"/api/history?from=1&to=99999999999":                       "the window must be positive and at most 2678400 seconds",
		"/api/history?wan_ip=999.1":                                "wan_ip must be an IP address (or empty) and wan_isp at most 120 characters",
		"/api/history?wan_ip=&wan_isp=" + strings.Repeat("x", 121): "wan_ip must be an IP address (or empty) and wan_isp at most 120 characters",
	}
	for path, msg := range cases {
		w := get(h, path, nil)
		if w.Code != 400 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || !strings.Contains(w.Body.String(), "<p>"+msg+"</p>") {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/history?range=%20600%20", "/api/history?wan_ip=&wan_isp=" + strings.Repeat("x", 120), "/api/events", "/api/loss"} {
		if w := get(h, path, nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

func TestEmptyDatabaseAnswers(t *testing.T) {
	h := historyServer(t)
	for path, want := range map[string]string{
		"/api/score/latest":     `{"data":null}`,
		"/api/speedtest/latest": `{"result":null}`,
		"/api/history":          `{"data":[]}`,
		"/api/targets/recent":   `{"data":[],"started_at":null}`,
	} {
		if got := strings.TrimSpace(get(h, path, nil).Body.String()); got != want {
			t.Fatalf("%s: %s want %s", path, got, want)
		}
	}
}
