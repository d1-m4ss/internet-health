package maint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/d1-m4ss/internet-health/internal/store"
)

func newSvc(t *testing.T, now int64) *Service {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "n.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Service{Store: st, DataDir: dir, Now: func() time.Time { return time.Unix(now, 0) }, Loc: time.UTC}
}

func TestCleanupBatchesAndBusy409(t *testing.T) {
	const now = 1_800_000_000
	s := newSvc(t, now)
	old := int64(now - 100*86400)
	tx, _ := s.Store.W.Begin()
	for i := 0; i < 45000; i++ {
		tx.Exec("INSERT INTO np_events(ts,target,previous,state,reasons,metrics) VALUES (?,?,?,?,?,?)", old-int64(i), "x", "OK", "DOWN", "[]", "{}")
	}
	tx.Exec("INSERT INTO np_events(ts,target,previous,state,reasons,metrics) VALUES (?,?,?,?,?,?)", int64(now), "x", "DOWN", "OK", "[]", "{}")
	tx.Commit()
	dry, err := s.Cleanup(90, true)
	if err != nil || dry.Deleted["np_events"] != 45000 || dry.Total < 45000 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	var n int
	s.Store.R.QueryRow("SELECT COUNT(*) FROM np_events").Scan(&n)
	if n != 45001 {
		t.Fatalf("dry run deleted rows: %d", n)
	}
	s.cleaning.Store(true)
	if _, err := s.Cleanup(90, false); !errors.Is(err, ErrBusy) {
		t.Fatalf("want busy, got %v", err)
	}
	s.cleaning.Store(false)
	if _, err := s.Cleanup(90, false); err != nil {
		t.Fatal(err)
	}
	s.Store.R.QueryRow("SELECT COUNT(*) FROM np_events").Scan(&n)
	if n != 1 {
		t.Fatalf("left %d rows", n)
	}
	if _, err := s.Cleanup(5, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("days=5 accepted: %v", err)
	}
}

func TestBackupKeepsNewest5(t *testing.T) {
	now := int64(1_800_000_000)
	s := newSvc(t, now)
	s.Now = func() time.Time { return time.Unix(now, 0) }
	for i := 0; i < 7; i++ {
		now++
		if _, err := s.makeBackup(); err != nil {
			t.Fatal(err)
		}
	}
	b := s.Backups()
	if len(b) != BackupKeep {
		t.Fatalf("%d backups", len(b))
	}
	if b[0].Name <= b[4].Name {
		t.Fatalf("not newest first: %v", b)
	}
	st, _ := os.Stat(filepath.Join(s.backupPath(), b[0].Name))
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	if _, err := s.makeBackup(); err == nil {
		t.Fatal("same-second backup accepted")
	}
}

func TestBackupNameRejectsTraversal(t *testing.T) {
	s := newSvc(t, 1_800_000_000)
	for _, n := range []string{"../n.sqlite", "netprobe-1.sqlite", "netprobe-20260101-000000.sqlite/../x", "", ".partial-1"} {
		if ValidName(n) {
			t.Errorf("%q valid", n)
		}
		if err := s.Delete(n); !errors.Is(err, ErrInvalid) {
			t.Errorf("delete %q: %v", n, err)
		}
	}
	if err := s.Delete("netprobe-20260101-000000.sqlite"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}
