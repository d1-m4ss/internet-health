// Package store opens the SQLite file shared with the Python versions (schema unchanged) in WAL mode.
package store

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Store keeps two pools on one file: W for writes (one connection, so writers queue up here instead of failing with
// "database is locked") and R for reads (several connections: reads never wait for VACUUM INTO or a cleanup).
type Store struct {
	Path string
	W, R *sql.DB
}

// dsn builds a file: URI; the path is escaped so that '?', '#' and '%' in DB_PATH name the same file Python opens.
func dsn(path string, pragmas ...string) string {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	u := url.URL{Scheme: "file", Opaque: escapePath(path), RawQuery: q.Encode()}
	return u.String()
}

func escapePath(p string) string {
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	return r.Replace(p)
}

// Open creates the folder, switches the file to WAL, creates or upgrades the schema and opens both pools.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	common := []string{"busy_timeout(30000)", "synchronous(NORMAL)"}
	w, err := sql.Open("sqlite", dsn(path, append(common, "journal_mode(WAL)")...)+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn(path, append(common, "query_only(1)")...))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	s := &Store{Path: path, W: w, R: r}
	var mode string
	if err := w.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		s.Close()
		return nil, err
	}
	if !strings.EqualFold(mode, "wal") {
		slog.Warn(fmt.Sprintf("SQLite journal mode is %s, not WAL (the file system may not support it); history is still saved", mode))
	}
	if err := s.migrate(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// DB is the reader pool (for code that only reads).
func (s *Store) DB() *sql.DB { return s.R }

// Close closes both pools.
func (s *Store) Close() error {
	e1, e2 := s.R.Close(), s.W.Close()
	if e1 != nil {
		return e1
	}
	return e2
}

const baseSchema = `
CREATE TABLE IF NOT EXISTS measurements (
    id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, avg_latency_ms REAL, avg_jitter_ms REAL,
    avg_loss_pct REAL, avg_dns_latency_ms REAL, score REAL);
CREATE TABLE IF NOT EXISTS dns_measurements (
    id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, server_ip TEXT NOT NULL, latency_ms REAL);
CREATE TABLE IF NOT EXISTS speedtests (
    id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, ping_ms REAL, download_mbps REAL, upload_mbps REAL,
    server_id TEXT, server_name TEXT, server_host TEXT, server_country TEXT, requested_server_id TEXT, backend TEXT);
CREATE INDEX IF NOT EXISTS measurements_ts ON measurements(ts);
CREATE INDEX IF NOT EXISTS dns_measurements_ts ON dns_measurements(ts);
CREATE INDEX IF NOT EXISTS speedtests_ts ON speedtests(ts);
CREATE TABLE IF NOT EXISTS np_targets (
    id INTEGER PRIMARY KEY, cycle_ts INTEGER NOT NULL,
    ts INTEGER NOT NULL, target TEXT NOT NULL, address TEXT,
    kind TEXT NOT NULL, latency REAL, jitter REAL, loss REAL,
    UNIQUE(cycle_ts, target));
CREATE INDEX IF NOT EXISTS np_targets_target_ts ON np_targets(target, ts);
CREATE INDEX IF NOT EXISTS np_targets_ts ON np_targets(ts);
CREATE TABLE IF NOT EXISTS np_state (
    target TEXT PRIMARY KEY, active TEXT NOT NULL,
    candidate TEXT NOT NULL, streak INTEGER NOT NULL,
    last_ts INTEGER NOT NULL, since_ts INTEGER NOT NULL,
    reasons TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS np_events (
    id INTEGER PRIMARY KEY, ts INTEGER NOT NULL,
    target TEXT NOT NULL, previous TEXT NOT NULL,
    state TEXT NOT NULL, reasons TEXT NOT NULL, metrics TEXT NOT NULL,
    notified INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS np_events_ts ON np_events(ts);
CREATE TABLE IF NOT EXISTS np_notifications (
    id INTEGER PRIMARY KEY, ts INTEGER NOT NULL UNIQUE,
    level TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL,
    acked INTEGER NOT NULL DEFAULT 0, description TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS np_speedtest_extra (
    ts INTEGER PRIMARY KEY, jitter_ms REAL, packet_loss_pct REAL, loaded_down_ms REAL, loaded_up_ms REAL);
CREATE TABLE IF NOT EXISTS np_flap (
    target TEXT PRIMARY KEY, muted INTEGER NOT NULL,
    last_change_ts INTEGER NOT NULL, cleared_ts INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS np_outages (
    id INTEGER PRIMARY KEY, start_ts INTEGER NOT NULL, end_ts INTEGER,
    last_ts INTEGER NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL, sent_ts INTEGER);
CREATE INDEX IF NOT EXISTS np_outages_start ON np_outages(start_ts);
`

func (s *Store) columns(table string) (map[string]bool, error) {
	rows, err := s.W.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func (s *Store) addColumns(table string, defs [][2]string) error {
	have, err := s.columns(table)
	if err != nil {
		return err
	}
	for _, d := range defs {
		if !have[d[0]] {
			if _, err := s.W.Exec("ALTER TABLE " + table + " ADD COLUMN " + d[0] + " " + d[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrate is ensure_db + ensure_speedtests_schema + the schema part of Extension.__init__.
func (s *Store) migrate() error {
	// Databases from before the extension have speedtests without the newer columns: add them before the index.
	if _, err := s.W.Exec(baseSchema); err != nil {
		return err
	}
	if err := s.addColumns("speedtests", [][2]string{{"server_id", "TEXT"}, {"requested_server_id", "TEXT"}, {"backend", "TEXT"}}); err != nil {
		return err
	}
	if err := s.addColumns("np_targets", [][2]string{{"wan_ip", "TEXT"}, {"wan_isp", "TEXT"}}); err != nil {
		return err
	}
	return s.addColumns("np_notifications", [][2]string{{"tg", "INTEGER NOT NULL DEFAULT 0"}})
}

// Bytes is the size of the database file (the WAL is not counted, like os.path.getsize in Python).
func (s *Store) Bytes() int64 {
	var total int64
	for _, p := range []string{s.Path, s.Path + "-wal"} { // db_bytes: the database and its write-ahead log
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

// BackupInto writes a consistent copy with VACUUM INTO (the target must not exist).
func (s *Store) BackupInto(path string) error {
	// A short-lived connection of its own: VACUUM INTO only reads a snapshot, so the probe loop keeps writing meanwhile.
	c, err := sql.Open("sqlite", dsn(s.Path, "busy_timeout(60000)"))
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetMaxOpenConns(1)
	_, err = c.Exec("VACUUM INTO ?", path)
	return err
}
