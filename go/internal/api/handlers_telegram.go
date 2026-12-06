package api

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/d1-m4ss/internet-health/internal/pyfmt"
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/telegram"
)

// silentJSON is request.get_json(silent=True): nil unless the body is JSON with a JSON content type.
func silentJSON(r *http.Request) []byte {
	if !isJSONType(r.Header.Get("Content-Type")) {
		return nil
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil
	}
	clean, ok := settings.CleanJSON(raw)
	if !ok {
		return nil
	}
	return clean
}

// pyOSError names the Python exception class of a file error (it is part of the message the UI shows).
func pyOSError(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "PermissionError"
	case errors.Is(err, fs.ErrNotExist):
		return "FileNotFoundError"
	case errors.Is(err, fs.ErrExist):
		return "FileExistsError"
	}
	return "OSError"
}

func (d Deps) registerTelegram(mux *http.ServeMux) {
	tg := d.Telegram
	view := func(w http.ResponseWriter, code int, extra map[string]any) {
		v, err := tg.View()
		if err != nil {
			serverError(w, err)
			return
		}
		for k, x := range extra {
			v[k] = x
		}
		w.Header().Set("Cache-Control", "no-store")
		JSON(w, code, v)
	}
	mux.HandleFunc("GET /api/telegram", func(w http.ResponseWriter, r *http.Request) { view(w, 200, nil) })
	mux.HandleFunc("POST /api/telegram", func(w http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(w)
			return
		}
		v, err := tg.Update(silentJSON(r))
		switch {
		case errors.Is(err, telegram.ErrInvalid):
			JSON(w, 400, map[string]string{"error": strings.TrimPrefix(err.Error(), telegram.ErrInvalid.Error()+": ")})
		case err != nil:
			JSON(w, 500, map[string]string{"error": "Telegram settings could not be saved: " + pyOSError(err)})
		default:
			JSON(w, 200, v)
		}
	})
	mux.HandleFunc("POST /api/telegram/test", func(w http.ResponseWriter, r *http.Request) {
		if !SameOrigin(r) {
			forbiddenOrigin(w)
			return
		}
		var body map[string]any
		if raw := silentJSON(r); raw != nil {
			if json.Unmarshal(raw, &body) != nil {
				body = nil
			}
		}
		token, chat, ok := "", "", true
		for k, v := range body {
			if k != "token" && k != "chat_id" {
				ok = false
			}
			if _, isStr := v.(string); !isStr {
				ok = false
			}
		}
		if !ok {
			JSON(w, 400, map[string]string{"error": "Expected {token, chat_id}"})
			return
		}
		token, _ = body["token"].(string)
		chat, _ = body["chat_id"].(string)
		if err := tg.Test(context.Background(), pyfmt.Strip(token), pyfmt.Strip(chat)); err != nil {
			JSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		view(w, 200, map[string]any{"ok": true})
	})
}
