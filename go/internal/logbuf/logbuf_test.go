package logbuf

import (
	"log/slog"
	"strings"
	"testing"
)

func TestRingKeepsNewestAndSequence(t *testing.T) {
	b := New(3)
	for _, s := range []string{"1", "2", "3", "4", "5"} {
		b.Add(s)
	}
	lines, next := b.Since(0, 250)
	if strings.Join(lines, "") != "345" || next != 5 {
		t.Fatalf("%v %d", lines, next)
	}
}

func TestHandlerFormatAndLevels(t *testing.T) {
	b := New(10)
	var out []string
	l := slog.New(NewHandler(b, func(s string) { out = append(out, s) }))
	l.Info("hello")
	l.Debug("quiet")
	lines, _ := b.Since(0, 10)
	if len(lines) != 1 || !strings.HasSuffix(lines[0], "[INFO] hello") || len(out) != 1 {
		t.Fatalf("%v %v", lines, out)
	}
}
