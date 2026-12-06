package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/d1-m4ss/internet-health/internal/maint"
)

func stripSentinel(err, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

func (d Deps) registerMaint(mux *http.ServeMux) {
	mt, w := d.Maint, d.WAN
	mux.HandleFunc("GET /api/public-ip", func(rw http.ResponseWriter, r *http.Request) { JSON(rw, 200, w.Public()) })
	mux.HandleFunc("POST /api/public-ip/refresh", func(rw http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(rw)
			return
		}
		JSON(rw, 202, w.Request())
	})
	mux.HandleFunc("POST /api/wan/forget", func(rw http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(rw)
			return
		}
		var body map[string]any
		if raw := silentJSON(r); raw != nil {
			json.Unmarshal(raw, &body)
		}
		if body == nil || body["confirm"] != true || len(body) != 1 {
			JSON(rw, 400, map[string]string{"error": `Expected {"confirm": true}`})
			return
		}
		n, err := w.Forget()
		if err != nil {
			serverError(rw, err)
			return
		}
		JSON(rw, 200, map[string]int64{"forgotten": n})
	})
	mux.HandleFunc("POST /api/history/cleanup", func(rw http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(rw)
			return
		}
		var body map[string]json.RawMessage
		if raw := silentJSON(r); raw != nil {
			json.Unmarshal(raw, &body)
		}
		bad := body == nil
		for k := range body {
			if k != "days" && k != "dry_run" && k != "confirm" {
				bad = true
			}
		}
		if bad {
			JSON(rw, 400, map[string]string{"error": "Expected {days, dry_run, confirm}"})
			return
		}
		flag := func(key string) (bool, bool) {
			v, ok := body[key]
			if !ok {
				return false, true
			}
			var b bool
			if json.Unmarshal(v, &b) != nil || (string(v) != "true" && string(v) != "false") {
				return false, false
			}
			return b, true
		}
		dry, ok1 := flag("dry_run")
		confirm, ok2 := flag("confirm")
		if !ok1 || !ok2 {
			JSON(rw, 400, map[string]string{"error": "dry_run and confirm must be booleans"})
			return
		}
		if !dry && !confirm {
			JSON(rw, 400, map[string]string{"error": `Deleting history needs "confirm": true (or "dry_run": true to only count)`})
			return
		}
		days := -1 // anything that is not an int fails the validation
		if v, ok := body["days"]; ok {
			var n json.Number
			if json.Unmarshal(v, &n) == nil && !strings.ContainsAny(string(n), ".eE") && !strings.HasPrefix(string(v), `"`) {
				if i, err := n.Int64(); err == nil {
					days = int(i)
				}
			}
		}
		res, err := mt.Cleanup(days, dry)
		switch {
		case errors.Is(err, maint.ErrInvalid):
			JSON(rw, 400, map[string]string{"error": stripSentinel(err, maint.ErrInvalid)})
		case errors.Is(err, maint.ErrBusy):
			JSON(rw, 409, map[string]string{"error": err.Error()})
		case err != nil:
			serverError(rw, err)
		default:
			JSON(rw, 200, res.Map())
		}
	})
	mux.HandleFunc("GET /api/backups", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		JSON(rw, 200, mt.Status())
	})
	mux.HandleFunc("POST /api/backups", func(rw http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(rw)
			return
		}
		started, err := mt.Start()
		if errors.Is(err, maint.ErrNoSpace) {
			JSON(rw, 507, map[string]string{"error": stripSentinel(err, maint.ErrNoSpace)})
			return
		}
		if err != nil {
			serverError(rw, err)
			return
		}
		if !started {
			JSON(rw, 409, map[string]string{"error": "A backup is already running"})
			return
		}
		JSON(rw, 202, mt.Status())
	})
	mux.HandleFunc("GET /api/backups/{name}", func(rw http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !maint.ValidName(name) {
			JSON(rw, 400, map[string]string{"error": "Not a backup name"})
			return
		}
		path, err := mt.File(name)
		if err != nil {
			JSON(rw, 404, map[string]string{"error": "No such backup"})
			return
		}
		f, err := os.Open(path)
		if err != nil {
			JSON(rw, 404, map[string]string{"error": "No such backup"})
			return
		}
		defer f.Close()
		st, _ := f.Stat()
		rw.Header().Set("Content-Type", "application/vnd.sqlite3")
		rw.Header().Set("Content-Disposition", "attachment; filename="+name)
		rw.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(rw, r, name, st.ModTime().Truncate(time.Second), f)
	})
	mux.HandleFunc("POST /api/backups/{name}/delete", func(rw http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(rw)
			return
		}
		err := mt.Delete(r.PathValue("name"))
		switch {
		case errors.Is(err, maint.ErrInvalid):
			JSON(rw, 400, map[string]string{"error": stripSentinel(err, maint.ErrInvalid)})
		case errors.Is(err, os.ErrNotExist):
			JSON(rw, 404, map[string]string{"error": "No such backup"})
		case err != nil:
			serverError(rw, err)
		default:
			JSON(rw, 200, mt.Status())
		}
	})
}
