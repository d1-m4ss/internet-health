// Package logbuf keeps a rolling copy of the log lines for GET /api/logs/live.
package logbuf

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// MaxLines is the size of the buffer (LOG_BUFFER_MAX_LINES in app.py).
const MaxLines = 1000

// Entry is one buffered line.
type Entry struct {
	Seq  int64
	Line string
}

// Buffer is a thread-safe ring of the newest lines.
type Buffer struct {
	mu      sync.Mutex
	entries []Entry
	seq     int64
	size    int
}

// New makes a buffer holding at most size lines.
func New(size int) *Buffer { return &Buffer{size: size} }

// Add stores a line and returns its sequence number.
func (b *Buffer) Add(line string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	b.entries = append(b.entries, Entry{Seq: b.seq, Line: line})
	if len(b.entries) > b.size {
		b.entries = append([]Entry(nil), b.entries[len(b.entries)-b.size:]...)
	}
	return b.seq
}

// Since returns the lines newer than seq (at most limit, the newest ones) and the newest sequence number.
func (b *Buffer) Since(seq int64, limit int) ([]string, int64) {
	if limit < 1 {
		limit = 1
	}
	if limit > MaxLines {
		limit = MaxLines
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	lines := []string{}
	for _, e := range b.entries {
		if e.Seq > seq {
			lines = append(lines, e.Line)
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, b.seq
}

// Handler is a slog.Handler writing "2006-01-02 15:04:05,000 [LEVEL] message" like the Python format, to the
// buffer and to out.
type Handler struct {
	buf  *Buffer
	out  func(string)
	attr []slog.Attr
}

// NewHandler returns a handler that also passes every line to out (stdout in the app).
func NewHandler(buf *Buffer, out func(string)) *Handler { return &Handler{buf: buf, out: out} }

func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARNING"
	case l >= slog.LevelInfo:
		return "INFO"
	}
	return "DEBUG"
}

func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	ts := r.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	msg := r.Message
	for _, a := range h.attr {
		msg += fmt.Sprintf(" %s=%v", a.Key, a.Value)
	}
	r.Attrs(func(a slog.Attr) bool {
		msg += fmt.Sprintf(" %s=%v", a.Key, a.Value)
		return true
	})
	line := fmt.Sprintf("%s,%03d [%s] %s", ts.Format("2006-01-02 15:04:05"), ts.Nanosecond()/1e6, levelName(r.Level), msg)
	if r.Level >= slog.LevelInfo {
		h.buf.Add(line)
	}
	if h.out != nil {
		h.out(line)
	}
	return nil
}

func (h *Handler) WithAttrs(a []slog.Attr) slog.Handler {
	c := *h
	c.attr = append(append([]slog.Attr(nil), h.attr...), a...)
	return &c
}

func (h *Handler) WithGroup(string) slog.Handler { return h }
