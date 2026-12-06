package api

import (
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"github.com/d1-m4ss/internet-health/internal/sched"
	"github.com/d1-m4ss/internet-health/internal/settings"
)

var digitsOnly = regexp.MustCompile(`^[0-9]+$`)

func forbiddenOrigin(w http.ResponseWriter) {
	JSON(w, 403, map[string]string{"error": "Same-origin settings request required"})
}

// jsonBody is request.get_json(): the content type must be JSON (415 otherwise), a broken body is a plain 400.
// ok=false: the response has been written.
func jsonBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if !isJSONType(r.Header.Get("Content-Type")) {
		htmlError(w, 415, "Unsupported Media Type", "Did not attempt to load JSON data because the request Content-Type was not 'application/json'.")
		return nil, false
	}
	raw, err := io.ReadAll(r.Body)
	if err == nil {
		var clean []byte
		var valid bool
		if clean, valid = settings.CleanJSON(raw); valid {
			return clean, true
		}
	}
	htmlError(w, 400, "Bad Request", "The browser (or proxy) sent a request that this server could not understand.")
	return nil, false
}

func isJSONType(ct string) bool {
	mt := ct
	for i := 0; i < len(ct); i++ {
		if ct[i] == ';' {
			mt = ct[:i]
			break
		}
	}
	mt = lowerTrim(mt)
	return mt == "application/json" || (len(mt) > 12 && mt[:12] == "application/" && len(mt) > 17 && mt[len(mt)-5:] == "+json")
}

func lowerTrim(s string) string {
	b := []byte(s)
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\t') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t') {
		end--
	}
	b = b[start:end]
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func htmlError(w http.ResponseWriter, code int, title, description string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, "<!doctype html>\n<html lang=en>\n<title>"+strconv.Itoa(code)+" "+title+"</title>\n<h1>"+title+"</h1>\n<p>"+pyfmt.HTMLEscape(description)+"</p>\n")
}

func (d Deps) registerSettings(mux *http.ServeMux) {
	mgr := d.Settings
	loc, tzName := sched.Location(d.Config.AppTimezone)
	handle := func(w http.ResponseWriter, r *http.Request, prefs bool) {
		if r.Method == http.MethodPost {
			if !SameOrigin(r) {
				forbiddenOrigin(w)
				return
			}
			body, ok := jsonBody(w, r)
			if !ok {
				return
			}
			var err error
			if prefs {
				_, err = mgr.UpdatePrefs(body)
			} else {
				_, err = mgr.UpdateAlert(body)
			}
			if errors.Is(err, settings.ErrInvalid) {
				msg := "Invalid preferences"
				if !prefs {
					msg = "Invalid settings; thresholds must be finite positive numbers and confirmation counts integers 1–20"
				}
				JSON(w, 400, map[string]string{"error": msg})
				return
			}
			if err != nil {
				htmlError(w, 500, "Internal Server Error", "The server encountered an internal error and was unable to complete your request. Either the server is overloaded or there is an error in the application.")
				return
			}
		}
		if prefs {
			d.prefsView(w, loc, tzName)
		} else {
			d.settingsView(w)
		}
	}
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) { handle(w, r, false) })
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) { handle(w, r, false) })
	mux.HandleFunc("GET /api/prefs", func(w http.ResponseWriter, r *http.Request) { handle(w, r, true) })
	mux.HandleFunc("POST /api/prefs", func(w http.ResponseWriter, r *http.Request) { handle(w, r, true) })

	authorized := func(r *http.Request) bool {
		return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-NetProbe-Notify-Key")), []byte(d.Token)) == 1
	}
	mux.HandleFunc("GET /api/notifications/pending", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r) {
			JSON(w, 403, map[string]string{"error": "Forbidden"})
			return
		}
		rows, err := d.Store.R.Query("SELECT id,ts,level,subject,message,description FROM np_notifications WHERE acked=0 ORDER BY id LIMIT 20")
		if err != nil {
			serverError(w, err)
			return
		}
		list := []map[string]any{}
		for rows.Next() {
			var id, ts int64
			var level, subject, message string
			var description *string
			if err := rows.Scan(&id, &ts, &level, &subject, &message, &description); err != nil {
				rows.Close()
				serverError(w, err)
				return
			}
			list = append(list, map[string]any{"id": id, "ts": ts, "level": level, "subject": subject, "message": message, "description": snull(description)})
		}
		rows.Close()
		var latest *int64
		if err := d.Store.R.QueryRow("SELECT MAX(cycle_ts) FROM np_targets").Scan(&latest); err != nil {
			serverError(w, err)
			return
		}
		deliver := mgr.Alert.Effective().Enabled && mgr.Prefs.Effective().NotifyUnraid
		if !deliver {
			list = []map[string]any{}
		}
		var lp any
		if latest != nil {
			lp = *latest
		}
		JSON(w, 200, map[string]any{"notifications": list, "latest_probe_ts": lp, "process_started_at": d.ProcessStartedAt, "max_sample_age": 180})
	})
	mux.HandleFunc("POST /api/notifications/{id}/ack", func(w http.ResponseWriter, r *http.Request) {
		idText := r.PathValue("id")
		id, err := strconv.ParseInt(idText, 10, 64)
		if !digitsOnly.MatchString(idText) || err != nil {
			htmlError(w, 404, "Not Found", "The requested URL was not found on the server. If you entered the URL manually please check your spelling and try again.")
			return
		}
		if !authorized(r) {
			JSON(w, 403, map[string]string{"error": "Forbidden"})
			return
		}
		var found int64
		if err := d.Store.R.QueryRow("SELECT id FROM np_notifications WHERE id=?", id).Scan(&found); err != nil {
			JSON(w, 404, map[string]string{"error": "Unknown notification"})
			return
		}
		if _, err := d.Store.W.Exec("UPDATE np_notifications SET acked=1 WHERE id=?", id); err != nil {
			serverError(w, err)
			return
		}
		JSON(w, 200, map[string]bool{"ok": true})
	})
}

func (d Deps) settingsView(w http.ResponseWriter) {
	values, err := d.Settings.Alert.Load()
	if err != nil {
		JSON(w, 503, map[string]string{"error": "Persistent settings cannot be read"})
		return
	}
	var retention any
	if days := d.Settings.Prefs.Effective().HistoryRetentionDays; days != 0 {
		retention = days
	}
	started, _ := d.History.StartedAt()
	turbo := d.TurboAvailable == nil || d.TurboAvailable() // the watcher thread of the Python app always runs
	JSON(w, 200, map[string]any{"settings": values.Values(), "storage": map[string]any{"bytes": d.Store.Bytes(), "retention_days": retention},
		"started_at": started, "turbo_available": turbo})
}

func (d Deps) prefsView(w http.ResponseWriter, loc *time.Location, tzName string) {
	p, err := d.Settings.Prefs.Load()
	if err != nil {
		JSON(w, 503, map[string]string{"error": "Persistent preferences cannot be read"})
		return
	}
	now := d.Now().Unix()
	var next any
	switch p.SpeedtestSchedule {
	case "interval":
		var last int64
		d.Store.R.QueryRow("SELECT COALESCE(MAX(ts),0) FROM speedtests").Scan(&last)
		next = max(now, last+int64(p.SpeedtestIntervalH)*3600)
	case "daily":
		if ts, ok := sched.NextDaily(loc, p.SpeedtestTimes, now); ok {
			next = ts
		}
	}
	state := d.Settings.CleanupState()
	var nextCleanup any
	if p.HistoryRetentionDays != 0 {
		if ts, ok := sched.NextCleanup(loc, state, now); ok {
			nextCleanup = ts
		}
	}
	var oldest *int64
	d.Store.R.QueryRow("SELECT MIN(ts) FROM np_targets").Scan(&oldest)
	var oldestV any
	if oldest != nil {
		oldestV = *oldest
	}
	var last any
	if v, ok := state["last"]; ok {
		last = v
	}
	JSON(w, 200, map[string]any{"prefs": p, "schedule": map[string]any{"next_ts": next, "timezone": tzName},
		"history": map[string]any{"last": last, "next_ts": nextCleanup, "db_bytes": d.Store.Bytes(), "oldest_ts": oldestV}})
}
