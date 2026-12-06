// Package privdrop is the Go version of docker-entrypoint.sh: a container that starts as root hands the data folder to
// PUID:PGID (default 99:100) and runs the server as that user. PUID=0 stays root; a container started with --user is
// never touched.
package privdrop

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ExitBadID is the exit code for a non-numeric PUID or PGID (the shell entrypoint exits 64 too).
const ExitBadID = 64

// Plan says what to do at start-up.
type Plan struct {
	Drop     bool
	UID, GID int
}

// Decide reads PUID and PGID. Drop is true only for root with a non-zero PUID.
func Decide(euid int, getenv func(string) string) (Plan, error) {
	puid, pgid := getenv("PUID"), getenv("PGID")
	if puid == "" {
		puid = "99"
	}
	if pgid == "" {
		pgid = "100"
	}
	u, err1 := parseID(puid)
	g, err2 := parseID(pgid)
	if err1 != nil || err2 != nil {
		return Plan{}, fmt.Errorf("entrypoint: PUID and PGID must be numbers (got '%s' and '%s')", puid, pgid)
	}
	return Plan{Drop: euid == 0 && u != 0, UID: u, GID: g}, nil
}

func parseID(s string) (int, error) {
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a number")
		}
	}
	n, err := strconv.ParseUint(s, 10, 31)
	return int(n), err
}

// ChownForeign gives every file under dir that does not belong to uid:gid to them; it returns how many it changed.
// Files that already belong to uid:gid are left alone (a restore with another owner keeps working).
func ChownForeign(dir string, uid, gid int, chown func(string, int, int) error) (int, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	changed := 0
	var first error
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid && int(st.Gid) == gid {
			return nil
		}
		if err := chown(path, uid, gid); err != nil {
			if first == nil {
				first = err
			}
			return nil
		}
		changed++
		return nil
	})
	return changed, first
}
