// Package maint holds the history retention (cleanup), the database backups and the nightly maintenance loop.
package maint

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/d1-m4ss/internet-health/internal/sched"
	"github.com/d1-m4ss/internet-health/internal/settings"
	"github.com/d1-m4ss/internet-health/internal/store"
)

// Constants copied from netprobe_extensions.py.
const (
	CleanupBatch     = 20000
	CleanupPause     = 50 * time.Millisecond
	CleanupCatchup   = 2 * 86400
	CleanupVacuumMin = 1000
	CleanupVacuumMax = 256 * 1024 * 1024
	BackupDir        = "db-backups"
	BackupKeep       = 5
	MaintenanceEvery = 600 * time.Second
)

var backupName = regexp.MustCompile(`^netprobe-\p{Nd}{8}-\p{Nd}{6}\.sqlite$`)

// ValidName reports whether name is a backup file name (the Python regex, `$` also before a final newline).
func ValidName(name string) bool {
	return backupName.MatchString(strings.TrimSuffix(name, "\n"))
}

type table struct{ name, cond string }

var cleanupTables = []table{{"measurements", "ts < ?"}, {"dns_measurements", "ts < ?"}, {"speedtests", "ts < ?"}, {"np_targets", "ts < ?"},
	{"np_speedtest_extra", "ts < ?"}, {"np_events", "ts < ?"}, {"np_notifications", "(acked=1 OR tg=1) AND ts < ?"},
	{"np_outages", "status NOT IN ('open','pending') AND COALESCE(end_ts,last_ts) < ?"}}

// ErrBusy is CleanupBusy.
var ErrBusy = errors.New("A history cleanup is already running")

// ErrInvalid is a rejected argument (a 400).
var ErrInvalid = errors.New("invalid")

// Service is the maintenance of one data folder.
type Service struct {
	Store   *store.Store
	DataDir string
	Now     func() time.Time
	Loc     *time.Location
	Prefs   func() settings.Prefs
	// NoThreads keeps jobs from starting in the background (the contract harness).
	NoThreads bool
	// Locked runs fn under the settings lock (nil: no lock, tests and the CLI).
	Locked func(fn func())

	cleaning atomic.Bool
	backupMu sync.Mutex
	jobMu    sync.Mutex
	job      BackupJob
	running  atomic.Bool
}

// BackupJob is the state of the last or running backup.
type BackupJob struct {
	Running    bool    `json:"running"`
	StartedAt  *int64  `json:"started_at"`
	FinishedAt *int64  `json:"finished_at"`
	Error      *string `json:"error"`
	Name       *string `json:"name"`
}

// Backup is one file of the backup folder.
type Backup struct {
	Bytes int64  `json:"bytes"`
	Name  string `json:"name"`
	TS    int64  `json:"ts"`
}

// DBBytes is db_bytes: the database and its write-ahead log.
func (s *Service) DBBytes() int64 { return s.Store.Bytes() }

// CleanupResult is what cleanup returns.
type CleanupResult struct {
	Days        int              `json:"days"`
	Cutoff      int64            `json:"cutoff"`
	DryRun      bool             `json:"dry_run"`
	Deleted     map[string]int64 `json:"deleted"`
	Total       int64            `json:"total"`
	BytesBefore int64            `json:"bytes_before"`
	BytesAfter  int64            `json:"bytes_after"`
	TS          int64            `json:"ts"`
}

// Map is the result as a map (keys come out sorted, like Python's sort_keys).
func (r *CleanupResult) Map() map[string]any {
	return map[string]any{"days": r.Days, "cutoff": r.Cutoff, "dry_run": r.DryRun, "deleted": r.Deleted, "total": r.Total,
		"bytes_before": r.BytesBefore, "bytes_after": r.BytesAfter, "ts": r.TS}
}

func (s *Service) path(name string) string { return filepath.Join(s.DataDir, name) }

// Cleanup deletes (or with dryRun only counts) the records older than days days from every history table.
func (s *Service) Cleanup(days int, dryRun bool) (*CleanupResult, error) {
	switch days {
	case 7, 30, 90, 180, 365:
	default:
		return nil, fmt.Errorf("%w: days must be one of: 7, 30, 90, 180, 365", ErrInvalid)
	}
	if !s.cleaning.CompareAndSwap(false, true) {
		return nil, ErrBusy
	}
	defer s.cleaning.Store(false)
	now := s.Now().Unix()
	cutoff := now - int64(days)*86400
	before := s.DBBytes()
	var tables []table
	deleted := map[string]int64{}
	for _, t := range cleanupTables {
		var one int
		err := s.Store.R.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", t.name).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var n int64
		if err := s.Store.R.QueryRow("SELECT COUNT(*) FROM "+t.name+" WHERE "+t.cond, cutoff).Scan(&n); err != nil {
			return nil, err
		}
		tables = append(tables, t)
		deleted[t.name] = n
	}
	var total int64
	for _, n := range deleted {
		total += n
	}
	if !dryRun {
		for _, t := range tables {
			for deleted[t.name] > 0 {
				res, err := s.Store.W.Exec("DELETE FROM "+t.name+" WHERE rowid IN (SELECT rowid FROM "+t.name+" WHERE "+t.cond+" LIMIT ?)", cutoff, CleanupBatch)
				if err != nil {
					return nil, err
				}
				if n, _ := res.RowsAffected(); n < CleanupBatch {
					break
				}
				time.Sleep(CleanupPause)
			}
		}
		if total >= CleanupVacuumMin {
			s.Compact()
		}
	}
	res := &CleanupResult{Days: days, Cutoff: cutoff, DryRun: dryRun, Deleted: deleted, Total: total, BytesBefore: before, BytesAfter: s.DBBytes(), TS: now}
	if !dryRun {
		var werr error
		s.locked(func() {
			state := settings.ReadDoc(s.path("history-cleanup.json"))
			last := settings.NewDoc()
			last.Set("ts", res.TS)
			last.Set("days", int64(days))
			last.Set("total", res.Total)
			last.Set("bytes_before", res.BytesBefore)
			last.Set("bytes_after", res.BytesAfter)
			state.Set("last", last)
			werr = state.Write(s.path("history-cleanup.json"))
		})
		if werr != nil {
			return res, werr
		}
		var parts []string
		for _, t := range cleanupTables {
			if n, ok := deleted[t.name]; ok && n > 0 {
				parts = append(parts, fmt.Sprintf("%s %d", t.name, n))
			}
		}
		what := strings.Join(parts, ", ")
		if what == "" {
			what = "nothing"
		}
		slog.Info(fmt.Sprintf("History cleanup: %d records older than %d days deleted (%s), database %d -> %d bytes", res.Total, days, what, before, res.BytesAfter))
	}
	return res, nil
}

// Compact gives the freed pages back to the file system (skipped for big databases or when a writer holds the lock).
func (s *Service) Compact() bool {
	if s.DBBytes() > CleanupVacuumMax {
		return false
	}
	if _, err := s.Store.W.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		slog.Warn("History cleanup: the file could not be compacted now (" + err.Error() + "); the freed space is reused")
		return false
	}
	if _, err := s.Store.W.Exec("VACUUM"); err != nil {
		slog.Warn("History cleanup: the file could not be compacted now (" + err.Error() + "); the freed space is reused")
		return false
	}
	return true
}

func num(v any) int64 {
	switch n := v.(type) {
	case interface{ Int64() (int64, error) }:
		i, _ := n.Int64()
		return i
	}
	return 0
}

// Tick is maintenance_tick: one check of the automatic cleanup; the result when one ran.
func (s *Service) Tick() (*CleanupResult, error) {
	days := s.Prefs().HistoryRetentionDays
	if days == 0 {
		return nil, nil
	}
	now := s.Now().Unix()
	state := s.cleanupState()
	night := false
	for _, h := range sched.CleanupHours {
		if time.Unix(now, 0).In(s.Loc).Hour() == h {
			night = now >= sched.Floor(state)
		}
	}
	var last int64
	if l, ok := state["last"].(map[string]any); ok {
		last = num(l["ts"])
	}
	overdue := now-max(last, num(state["armed_at"])) >= CleanupCatchup
	if night || overdue {
		res, err := s.Cleanup(days, false)
		if errors.Is(err, ErrBusy) {
			return nil, nil
		}
		return res, err
	}
	return nil, nil
}

func (s *Service) locked(fn func()) {
	if s.Locked == nil {
		fn()
		return
	}
	s.Locked(fn)
}

func (s *Service) cleanupState() map[string]any {
	var m map[string]any
	s.locked(func() { m = settings.ReadDoc(s.path("history-cleanup.json")).M })
	return m
}

// Run is start_maintenance: checks every ten minutes whether the nightly cleanup is due.
func (s *Service) Run(stop <-chan struct{}) {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error(fmt.Sprintf("History cleanup failed: %v", r))
				}
			}()
			if _, err := s.Tick(); err != nil {
				slog.Error("History cleanup failed: " + err.Error())
			}
		}()
		select {
		case <-stop:
			return
		case <-time.After(MaintenanceEvery):
		}
	}
}

// ---- backups ------------------------------------------------------------------------------

func (s *Service) backupPath() string { return s.path(BackupDir) }

// Backups is backups(): newest first.
func (s *Service) Backups() []Backup {
	found := []Backup{}
	entries, err := os.ReadDir(s.backupPath())
	if err != nil {
		return found
	}
	for _, e := range entries {
		if !ValidName(e.Name()) || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := os.Stat(filepath.Join(s.backupPath(), e.Name()))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		found = append(found, Backup{Name: e.Name(), TS: info.ModTime().Unix(), Bytes: info.Size()})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name > found[j].Name })
	return found
}

// FreeBytes is _free_bytes (nil when unknown).
func (s *Service) FreeBytes() *int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.DataDir, &st); err != nil {
		return nil
	}
	v := int64(st.Bavail) * int64(frsize(&st))
	return &v
}

// Status is backup_status().
func (s *Service) Status() map[string]any {
	s.jobMu.Lock()
	j := s.job
	s.jobMu.Unlock()
	var free any
	if f := s.FreeBytes(); f != nil {
		free = *f
	}
	return map[string]any{"running": j.Running, "started_at": j.StartedAt, "finished_at": j.FinishedAt, "error": j.Error, "name": j.Name,
		"backups": s.Backups(), "keep": BackupKeep, "db_bytes": s.DBBytes(), "free_bytes": free}
}

// ErrNoSpace is "not enough free space" (a 507).
var ErrNoSpace = errors.New("no space")

// Start makes a copy in the background; false when one is already running.
func (s *Service) Start() (bool, error) {
	need := int64(float64(s.DBBytes())*1.2) + 8*1024*1024
	if free := s.FreeBytes(); free != nil && *free < need {
		return false, fmt.Errorf("%w: Not enough free space for a backup: %.0f MiB free, about %.0f MiB needed", ErrNoSpace,
			float64(*free)/1048576, float64(need)/1048576)
	}
	if !s.running.CompareAndSwap(false, true) {
		return false, nil
	}
	now := s.Now().Unix()
	s.jobMu.Lock()
	s.job = BackupJob{Running: true, StartedAt: &now}
	s.jobMu.Unlock()
	if s.NoThreads {
		return true, nil
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error(fmt.Sprintf("Database backup panicked: %v", r))
				m := fmt.Sprintf("%v", r)
				fin := s.Now().Unix()
				s.jobMu.Lock()
				s.job.Running, s.job.FinishedAt, s.job.Error, s.job.Name = false, &fin, &m, nil
				s.jobMu.Unlock()
				s.running.Store(false)
			}
		}()
		name, err := s.makeBackup()
		var msg *string
		if err != nil {
			slog.Error("Database backup failed: " + err.Error())
			m := err.Error()
			if m == "" {
				m = fmt.Sprintf("%T", err)
			}
			m = cutRunes(strings.Join(strings.Fields(controlRe.ReplaceAllString(m, " ")), " "), 300)
			msg = &m
		}
		fin := s.Now().Unix()
		s.jobMu.Lock()
		s.job.Running, s.job.FinishedAt, s.job.Error = false, &fin, msg
		if err == nil {
			s.job.Name = &name
		} else {
			s.job.Name = nil
		}
		s.jobMu.Unlock()
		s.running.Store(false)
	}()
	return true, nil
}

var controlRe = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func (s *Service) makeBackup() (string, error) {
	folder := s.backupPath()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	stamp := time.Unix(s.Now().Unix(), 0).In(s.Loc).Format("20060102-150405")
	name, partial := "netprobe-"+stamp+".sqlite", filepath.Join(folder, ".partial-"+stamp)
	target := filepath.Join(folder, name)
	if _, err := os.Stat(target); err == nil {
		return "", errors.New("A backup with this time already exists; try again in a second")
	}
	os.Remove(partial)
	if err := s.Store.BackupInto(partial); err != nil {
		os.Remove(partial)
		return "", err
	}
	if err := os.Chmod(partial, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(partial, target); err != nil {
		return "", err
	}
	all := s.Backups()
	if len(all) > BackupKeep {
		for _, old := range all[BackupKeep:] {
			if err := os.Remove(filepath.Join(folder, old.Name)); err != nil {
				slog.Warn("Old backup " + old.Name + " could not be deleted")
			}
		}
	}
	return name, nil
}

// WaitBackup blocks until no backup runs (tests).
func (s *Service) WaitBackup() {
	for s.running.Load() {
		time.Sleep(5 * time.Millisecond)
	}
}

// Delete is delete_backup.
func (s *Service) Delete(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("%w: Not a backup name", ErrInvalid)
	}
	p := filepath.Join(s.backupPath(), name)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return os.ErrNotExist
	}
	return os.Remove(p)
}

// File returns the path of a backup for download (os.ErrNotExist when there is none).
func (s *Service) File(name string) (string, error) {
	p := filepath.Join(s.backupPath(), name)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return "", os.ErrNotExist
	}
	return p, nil
}
