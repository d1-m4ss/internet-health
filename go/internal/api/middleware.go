// Package api is the HTTP layer; paths, codes and headers match the Python app.
package api

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

// GzipMin is the smallest body that is compressed (GZIP_MIN in netprobe_extensions.py).
const GzipMin = 1024

var gzipTypes = map[string]bool{"text/html": true, "application/json": true, "text/csv": true}

// SameOrigin mirrors same_origin_request: the settings header must be present and a foreign Origin is refused.
func SameOrigin(r *http.Request) bool {
	if r.Header.Get("X-NetProbe-Request") != "settings" {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		if strings.HasPrefix(o, "//") { // urlsplit gives a netloc without a scheme
			o = "http:" + o
		}
		u, err := url.Parse(o)
		if err != nil || u.Host == "" || u.Scheme == "" || netloc(u) != strings.TrimSuffix(r.Host, ":80") {
			return false
		}
	}
	return true
}

// netloc is urlsplit(...).netloc: user info is kept.
func netloc(u *url.URL) string {
	host := u.Host
	if u.Scheme == "http" {
		host = strings.TrimSuffix(host, ":80") // werkzeug's request.host drops the default port
	}
	if u.User != nil {
		return u.User.String() + "@" + host
	}
	return host
}

// etagMatches is the weak comparison of If-None-Match (a "*" matches anything).
func etagMatches(header, etag string) bool {
	want := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || strings.TrimPrefix(part, "W/") == want {
			return true
		}
	}
	return false
}

type bufWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (b *bufWriter) Header() http.Header         { return b.header }
func (b *bufWriter) WriteHeader(code int)        { b.code = code }
func (b *bufWriter) Write(p []byte) (int, error) { return b.body.Write(p) }

// Compress gzips GET 200 answers of the known types and gives the page a weak ETag (304 on a match).
func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.HasPrefix(r.URL.Path, "/api/backups/") {
			next.ServeHTTP(w, r) // a backup is streamed from the file, never held in memory
			return
		}
		bw := &bufWriter{header: http.Header{}, code: 200}
		next.ServeHTTP(bw, r)
		h := w.Header()
		for k, v := range bw.header {
			h[k] = v
		}
		body := bw.body.Bytes()
		if bw.code != 200 || h.Get("X-Passthrough") != "" {
			h.Del("X-Passthrough")
			w.WriteHeader(bw.code)
			w.Write(body)
			return
		}
		if r.URL.Path == "/" {
			h.Set("Cache-Control", "no-cache")
			etag := fmt.Sprintf(`W/"%x"`, md5.Sum(body))
			h.Set("ETag", etag)
			if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		ct := strings.TrimSpace(strings.SplitN(h.Get("Content-Type"), ";", 2)[0])
		if h.Get("Content-Encoding") == "" && gzipTypes[ct] && strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") && len(body) >= GzipMin {
			var z bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&z, 5)
			zw.Write(body)
			zw.Close()
			body = z.Bytes()
			h.Set("Content-Encoding", "gzip")
			h.Add("Vary", "Accept-Encoding")
		}
		h.Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(200)
		w.Write(body)
	})
}

// RawQuery makes ';' an ordinary character of a value, like werkzeug (Go would silently drop the pair), and turns a
// panic in a handler into a 500 instead of a dropped connection.
func Robust(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, ";") {
			r.URL.RawQuery = strings.ReplaceAll(r.URL.RawQuery, ";", "%3B")
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 4<<20) // no request of this app is anywhere near this size
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error(fmt.Sprintf("handler panic: %v", v))
				JSON(w, 500, map[string]string{"error": "internal error"})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
