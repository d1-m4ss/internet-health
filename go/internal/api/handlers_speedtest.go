package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

const busyMessage = "A Speedtest is already running. Wait for it to finish and try again."

func (d Deps) registerSpeedtest(mux *http.ServeMux) {
	sp := d.Speedtest
	fail := func(w http.ResponseWriter, code int, msg string) {
		JSON(w, code, map[string]any{"success": false, "error": msg})
	}
	mux.HandleFunc("POST /api/speedtest/run", func(w http.ResponseWriter, r *http.Request) {
		var payload any
		if raw := silentJSON(r); raw != nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			dec.Decode(&payload)
		}
		var body map[string]any
		switch x := payload.(type) {
		case map[string]any:
			body = x
		case nil:
		default:
			if truthy(x) { // payload.get(...) on a list, string or number
				msg := fmt.Sprintf("'%s' object has no attribute 'get'", pyType(x))
				slog.Error("Manual speedtest failed: " + msg)
				fail(w, 500, msg)
				return
			}
		}
		var backend *string
		if v, ok := body["backend"]; ok && v != nil {
			s := pyStrOf(v)
			backend = &s
		}
		if body["async"] == true {
			if !sp.StartJob(backend) {
				fail(w, 409, busyMessage)
				return
			}
			JSON(w, 202, map[string]any{"success": true, "started": true})
			return
		}
		res, err := sp.RunInternal(context.Background(), backend) // Python runs the whole test whatever the client does
		if err != nil {
			msg := strings.TrimSpace(err.Error())
			if msg == "" {
				msg = fmt.Sprintf("%T", err)
			}
			slog.Error("Manual speedtest failed: " + msg)
			fail(w, 500, msg)
			return
		}
		JSON(w, 200, map[string]any{"success": true, "result": res})
	})
	mux.HandleFunc("GET /api/speedtest/status", func(w http.ResponseWriter, r *http.Request) { JSON(w, 200, sp.Status()) })
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func pyType(v any) string {
	switch x := v.(type) {
	case []any:
		return "list"
	case string:
		return "str"
	case bool:
		return "bool"
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return "float"
		}
		return "int"
	}
	return "object"
}

// pyStrOf is str(value) for a decoded JSON value (the backend name may be any JSON value).
func pyStrOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return string(x)
	}
	return fmt.Sprint(v)
}
