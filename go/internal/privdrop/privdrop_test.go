package privdrop

import (
	"os"
	"path/filepath"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestPUIDZeroStaysRoot(t *testing.T) {
	p, err := Decide(0, env(map[string]string{"PUID": "0"}))
	if err != nil || p.Drop {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestDefaultsDropToNobody(t *testing.T) {
	p, err := Decide(0, env(nil))
	if err != nil || !p.Drop || p.UID != 99 || p.GID != 100 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestStartedWithUserFlag(t *testing.T) { // docker run --user 99:100: nothing changes
	p, err := Decide(99, env(nil))
	if err != nil || p.Drop {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestNonNumericPUIDExits64(t *testing.T) {
	for _, m := range []map[string]string{{"PUID": "abc"}, {"PGID": "1x"}, {"PUID": "-1"}, {"PUID": "9 9"}} {
		if _, err := Decide(0, env(m)); err == nil {
			t.Errorf("%v accepted", m)
		}
	}
	if ExitBadID != 64 {
		t.Fatal("exit code")
	}
}

func TestPrivdropChownsOnlyForeignFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a"), nil, 0o600)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "b"), nil, 0o600)
	var seen []string
	// the files belong to the test user: asking for another owner changes all of them (dir, a, sub, b)
	n, err := ChownForeign(dir, os.Getuid()+1, os.Getgid(), func(p string, _, _ int) error { seen = append(seen, p); return nil })
	if err != nil || n != 4 || len(seen) != 4 {
		t.Fatalf("%d %v %v", n, err, seen)
	}
	// the right owner already: nothing to do
	seen = nil
	n, _ = ChownForeign(dir, os.Getuid(), os.Getgid(), func(p string, _, _ int) error { seen = append(seen, p); return nil })
	if n != 0 || len(seen) != 0 {
		t.Fatalf("changed %v", seen)
	}
}
