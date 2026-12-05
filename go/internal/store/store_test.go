package store

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "d", "netprobe.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func count(t *testing.T, db *sql.DB, table string) int {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The database written by the Python code (tests/fixture_db.py, the upstream schema without indexes, extension tables
// or the newer columns) opens without losing a row.
func TestOpenPythonFixture(t *testing.T) {
	py := os.Getenv("PYTHON")
	if py == "" {
		t.Skip("set PYTHON to a python that can run tests/fixture_db.py")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "netprobe.sqlite")
	tests, _ := filepath.Abs("../../../tests")
	code := fmt.Sprintf("import sys; sys.path.insert(0, %q); from fixture_db import make_database; make_database(%q)", tests, path)
	if out, err := exec.Command(py, "-c", code).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := map[string]int{"measurements": 60, "dns_measurements": 240, "speedtests": 3, "np_targets": 0, "np_state": 0,
		"np_events": 0, "np_notifications": 0, "np_speedtest_extra": 0, "np_flap": 0, "np_outages": 0}
	for table, n := range want {
		if got := count(t, s.R, table); got != n {
			t.Fatalf("%s: %d rows, want %d", table, got, n)
		}
	}
	cols, _ := s.columns("np_notifications")
	cols2, _ := s.columns("np_targets")
	if !cols["tg"] || !cols2["wan_ip"] || !cols2["wan_isp"] {
		t.Fatal("migrated columns missing")
	}
	recent, err := s.FetchRecent(5)
	if err != nil || len(recent) != 5 || recent[0].TS >= recent[4].TS {
		t.Fatalf("recent %v %v", recent, err)
	}
}

func TestLegacyRollbackSwitchesToWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "netprobe.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(DELETE)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE measurements (id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, avg_latency_ms REAL, avg_jitter_ms REAL, avg_loss_pct REAL, avg_dns_latency_ms REAL, score REAL); INSERT INTO measurements(ts) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	var mode string
	raw.QueryRow("PRAGMA journal_mode").Scan(&mode)
	raw.Close()
	if mode != "delete" {
		t.Fatalf("setup: %s", mode)
	}
	for i := 0; i < 2; i++ { // idempotent
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.W.QueryRow("PRAGMA journal_mode").Scan(&mode)
		var sync int
		s.W.QueryRow("PRAGMA synchronous").Scan(&sync)
		if mode != "wal" || sync != 1 || count(t, s.R, "measurements") != 1 {
			t.Fatalf("mode %s synchronous %d", mode, sync)
		}
		s.Close()
	}
}

func f(v float64) *float64 { return &v }

func TestInsertAndFetch(t *testing.T) {
	s := open(t)
	for ts := int64(1); ts <= 5; ts++ {
		if err := s.InsertMeasurement(Measurement{TS: ts, Latency: f(float64(ts)), Score: f(90)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InsertDNS(3, map[string]float64{"8.8.8.8": 4.5, "1.1.1.1": 2}); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.FetchRecent(3)
	if len(rows) != 3 || rows[0].TS != 3 || rows[2].TS != 5 || rows[0].Jitter != nil || *rows[0].Latency != 3 {
		t.Fatalf("%+v", rows)
	}
	last, _ := s.FetchLatest()
	if last == nil || last.TS != 5 {
		t.Fatalf("%+v", last)
	}
	dns, _ := s.FetchDNSForTimestamps([]int64{3, 4})
	if len(dns) != 1 || *dns[3]["8.8.8.8"] != 4.5 {
		t.Fatalf("%v", dns)
	}
	id, name := "100", "City"
	if err := s.InsertSpeedtest(Speedtest{TS: 10, DownMbps: f(500), ServerID: &id, ServerName: &name}); err != nil {
		t.Fatal(err)
	}
	st, _ := s.FetchLatestSpeedtest()
	if st == nil || *st.DownMbps != 500 || *st.ServerID != "100" || st.Backend != nil {
		t.Fatalf("%+v", st)
	}
	none := open(t)
	if l, _ := none.FetchLatest(); l != nil {
		t.Fatal("empty database has no latest row")
	}
}

func TestFetchDNSMoreThanOneChunk(t *testing.T) {
	s := open(t)
	var ts []int64
	for i := int64(1); i <= 2000; i++ {
		ts = append(ts, i)
		s.InsertDNS(i, map[string]float64{"8.8.8.8": 1})
	}
	got, err := s.FetchDNSForTimestamps(ts)
	if err != nil || len(got) != 2000 {
		t.Fatalf("%d %v", len(got), err)
	}
}

// Review Focus 4: probe loop, turbo, speedtest and cleanup write at once while a backup runs; nothing fails with "locked".
func TestConcurrentWritersAndBackup(t *testing.T) {
	s := open(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				if err := s.InsertMeasurement(Measurement{TS: int64(w*1000 + i), Score: f(1)}); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	backup := filepath.Join(t.TempDir(), "b.sqlite")
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.BackupInto(backup); err != nil {
			errs <- err
		}
	}()
	for r := 0; r < 2; r++ { // readers are never blocked by the writers
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if _, err := s.FetchRecent(10); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := count(t, s.R, "measurements"); n != 1000 {
		t.Fatalf("%d rows, want 1000", n)
	}
	checkBackup(t, backup)
}

func checkBackup(t *testing.T, path string) {
	t.Helper()
	b, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var res string
	if err := b.QueryRow("PRAGMA integrity_check").Scan(&res); err != nil || res != "ok" {
		t.Fatalf("integrity %q %v", res, err)
	}
}

func TestBackupIntegrity(t *testing.T) {
	s := open(t)
	s.InsertMeasurement(Measurement{TS: 1, Score: f(1)})
	path := filepath.Join(t.TempDir(), "copy.sqlite")
	if err := s.BackupInto(path); err != nil {
		t.Fatal(err)
	}
	checkBackup(t, path)
	if err := s.BackupInto(path); err == nil {
		t.Fatal("an existing target must not be overwritten")
	}
	if s.Bytes() == 0 {
		t.Fatal("size")
	}
}

// DB_PATH may contain characters that are special in a URI; Go must open the same file Python opens.
func TestOddPathsOpenTheNamedFile(t *testing.T) {
	for _, name := range []string{"a#b.sqlite", "a?b.sqlite", "a%20b.sqlite", "a b.sqlite"} {
		path := filepath.Join(t.TempDir(), name)
		s, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s.InsertMeasurement(Measurement{TS: 1, Score: f(1)})
		var mode string
		s.W.QueryRow("PRAGMA journal_mode").Scan(&mode)
		var sync int
		s.W.QueryRow("PRAGMA synchronous").Scan(&sync)
		s.Close()
		if _, err := os.Stat(path); err != nil || mode != "wal" || sync != 1 {
			t.Fatalf("%s: stat %v mode %s synchronous %d", name, err, mode, sync)
		}
	}
}

func TestPragmasOnEveryReaderConnection(t *testing.T) {
	s := open(t)
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := s.R.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		var sync, busy, ro int
		c.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&sync)
		c.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busy)
		c.QueryRowContext(t.Context(), "PRAGMA query_only").Scan(&ro)
		if sync != 1 || busy != 30000 || ro != 1 {
			t.Fatalf("reader %d: synchronous %d busy_timeout %d query_only %d", i, sync, busy, ro)
		}
		if _, err := c.ExecContext(t.Context(), "INSERT INTO measurements(ts) VALUES (1)"); err == nil {
			t.Fatal("a reader must not write")
		}
	}
	for _, c := range conns {
		c.Close()
	}
}

func TestOldSpeedtestsTableGetsTheNewColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	raw, _ := sql.Open("sqlite", "file:"+path)
	raw.Exec("CREATE TABLE speedtests (id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ping_ms REAL, download_mbps REAL, upload_mbps REAL, server_name TEXT, server_host TEXT, server_country TEXT); INSERT INTO speedtests(ts, download_mbps) VALUES (5, 100)")
	raw.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st, err := s.FetchLatestSpeedtest()
	if err != nil || st == nil || st.TS != 5 || *st.DownMbps != 100 || st.ServerID != nil || st.Backend != nil {
		t.Fatalf("%+v %v", st, err)
	}
}
