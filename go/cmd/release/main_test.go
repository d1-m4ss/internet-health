package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const sample = `# Changelog

Intro text.

## Unreleased

- **New thing.** Does it.
- Fixed a bug.

## 0.2.0 — 2026-01-02

- Older notes.

## 0.1.0 — 2025-12-01

First public version.
`

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func mustErr(t *testing.T, err error, pattern string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error matching %q", pattern)
	}
	if !regexp.MustCompile(pattern).MatchString(err.Error()) {
		t.Fatalf("error %q does not match %q", err, pattern)
	}
}

func TestRepositoryState(t *testing.T) {
	root := repoRoot(t)
	v, err := readVersion(root)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^\d+\.\d+\.\d+(-dev)?$`).MatchString(v) {
		t.Fatalf("version %q", v)
	}
	server, _ := os.ReadFile(filepath.Join(root, "go/internal/api/server.go"))
	if !strings.Contains(string(server), "version.Version") {
		t.Error("the API no longer reports version.Version")
	}
	text, _ := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	secs := sections(string(text))
	unreleased := 0
	for _, s := range secs {
		if s.name == "Unreleased" {
			unreleased++
		}
	}
	if unreleased != 1 || secs[0].name != "Unreleased" {
		t.Fatalf("the CHANGELOG needs exactly one Unreleased section, first (got %d)", unreleased)
	}
	cur, _ := parse(v)
	if strings.HasSuffix(v, "-dev") {
		if newest, ok := lastReleased(string(text)); ok && !newest.less(cur) {
			t.Errorf("the development version %s is not above the last released one %s", v, newest)
		}
	} else if _, err := releaseNotes(string(text), v); err != nil {
		t.Errorf("a released version has notes: %v", err)
	}
	page, _ := os.ReadFile(filepath.Join(root, "src/index.html"))
	if !strings.Contains(string(page), `id="footerVersion"`) || !strings.Contains(string(page), "/api/about") {
		t.Error("the page footer no longer shows the version")
	}
	docker, _ := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if !strings.Contains(string(docker), "ARG VERSION") {
		t.Error("the Dockerfile has no ARG VERSION")
	}
}

func TestSectionsAndNotes(t *testing.T) {
	var got []string
	for _, s := range sections(sample) {
		got = append(got, s.name+"|"+s.version+"|"+s.date)
	}
	want := []string{"Unreleased||", "0.2.0|0.2.0|2026-01-02", "0.1.0|0.1.0|2025-12-01"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("sections %v", got)
	}
	for ver, notes := range map[string]string{"0.2.0": "- Older notes.\n", "0.1.0": "First public version.\n"} {
		if got, err := releaseNotes(sample, ver); err != nil || got != notes {
			t.Errorf("notes of %s: %q %v", ver, got, err)
		}
	}
	_, err := releaseNotes(sample, "9.9.9")
	mustErr(t, err, "no section for 9.9.9")
}

func TestCuttingAReleaseKeepsEverything(t *testing.T) {
	cut, err := cutChangelog(sample, "0.3.0", "2026-02-03")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cut, "## Unreleased\n\n## 0.3.0 — 2026-02-03\n\n- **New thing.**") {
		t.Fatalf("cut:\n%s", cut)
	}
	if n, _ := releaseNotes(cut, "0.3.0"); n != "- **New thing.** Does it.\n- Fixed a bug.\n" {
		t.Errorf("notes of 0.3.0: %q", n)
	}
	if n, _ := releaseNotes(cut, "0.2.0"); n != "- Older notes.\n" {
		t.Errorf("notes of 0.2.0: %q", n)
	}
	if !strings.HasPrefix(cut, "# Changelog\n\nIntro text.\n") {
		t.Error("the intro was lost")
	}
	again, err := cutChangelog(strings.Replace(cut, "## Unreleased\n\n## 0.3.0", "## Unreleased\n- x\n\n## 0.3.0", 1), "0.3.1", "2026-02-04")
	if err != nil || strings.Count(again, "## Unreleased") != 1 {
		t.Errorf("a second cut: %v, %d Unreleased headings", err, strings.Count(again, "## Unreleased"))
	}
}

func TestNothingToReleaseIsRefused(t *testing.T) {
	empty := strings.Replace(sample, "- **New thing.** Does it.\n- Fixed a bug.\n", "", 1)
	_, err := cutChangelog(empty, "0.3.0", "2026-02-03")
	mustErr(t, err, "nothing to release")
	_, err = cutChangelog("# Changelog\n\n## 0.1.0 — 2025-12-01\n\n- x\n", "0.2.0", "2026-01-01")
	mustErr(t, err, "no '## Unreleased'")
}

func TestVersions(t *testing.T) {
	for in, want := range map[string]version{"1.2.3": {1, 2, 3}, "1.2.3-dev": {1, 2, 3}} {
		if got, err := parse(in); err != nil || got != want {
			t.Errorf("parse(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"1.2", "v1.2.3", "1.2.3-rc1", "a.b.c", "", "1.2.3.4"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("parse(%q) should fail", bad)
		}
	}
	for in, want := range map[string]string{"1.2.3": "1.2.4-dev", "1.9.9": "1.9.10-dev"} {
		if got, _ := nextDev(in); got != want {
			t.Errorf("nextDev(%s) = %s", in, got)
		}
	}
	if v, ok := lastReleased(sample); !ok || v != (version{0, 2, 0}) {
		t.Errorf("lastReleased = %v %v", v, ok)
	}
}

// flow is a throw-away git repository holding a version file and a CHANGELOG.
type flow struct {
	t    *testing.T
	root string
}

func newFlow(t *testing.T) *flow {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"go/internal/version", "tests"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go/internal/version/version.go", "package version\n\nconst Version = \"0.3.0-dev\" // keep this comment\n\nconst X = 1\n")
	write("go/go.mod", "module example.com/x\n\ngo 1.21\n")
	write("CHANGELOG.md", sample)
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	f := &flow{t: t, root: root}
	f.git("init", "-q", "-b", "main")
	f.git("add", ".")
	f.git("commit", "-q", "-m", "start")
	return f
}

func (f *flow) git(args ...string) string {
	f.t.Helper()
	out, err := git(f.root, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestAReleaseMakesTwoCommitsATagAndTheNextDevVersion(t *testing.T) {
	f := newFlow(t)
	plan, err := release("0.3.0", f.root, options{noTests: true, day: "2026-03-04"})
	if err != nil || len(plan) != 4 {
		t.Fatalf("release: %v %v", plan, err)
	}
	if got := f.git("log", "--format=%s", "-3"); got != "Start 0.3.1-dev\nRelease 0.3.0\nstart" {
		t.Errorf("log:\n%s", got)
	}
	if got := f.git("tag", "--list"); got != "v0.3.0" {
		t.Errorf("tags: %q", got)
	}
	if got := strings.Split(f.git("show", "v0.3.0:go/internal/version/version.go"), "\n")[2]; got != `const Version = "0.3.0" // keep this comment` {
		t.Errorf("the tagged version line: %q", got)
	}
	if v, _ := readVersion(f.root); v != "0.3.1-dev" {
		t.Errorf("version after the release: %s", v)
	}
	code, _ := os.ReadFile(filepath.Join(f.root, codeFile))
	if !strings.Contains(string(code), "keep this comment") {
		t.Error("the comment on the version line was lost")
	}
	log, _ := os.ReadFile(filepath.Join(f.root, "CHANGELOG.md"))
	if !strings.Contains(string(log), "## Unreleased\n\n## 0.3.0 — 2026-03-04") {
		t.Error("the CHANGELOG was not cut")
	}
	if got := f.git("status", "--porcelain"); got != "" {
		t.Errorf("the tree is dirty: %q", got)
	}
	f.git("checkout", "-q", "v0.3.0") // the tag points at the release commit, where the version and the notes agree
	if v, err := checkTag("v0.3.0", f.root); err != nil || v != "0.3.0" {
		t.Errorf("checkTag: %v %v", v, err)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	f := newFlow(t)
	plan, err := release("0.3.0", f.root, options{dryRun: true, day: "2026-03-04"})
	if err != nil || !strings.Contains(plan[0], "VERSION 0.3.0-dev -> 0.3.0") {
		t.Fatalf("plan %v %v", plan, err)
	}
	if f.git("tag", "--list") != "" || f.git("log", "--format=%s") != "start" {
		t.Error("a dry run changed the repository")
	}
	if v, _ := readVersion(f.root); v != "0.3.0-dev" {
		t.Errorf("version %s", v)
	}
}

func TestRefusals(t *testing.T) {
	f := newFlow(t)
	_, err := release("0.2.0", f.root, options{noTests: true})
	mustErr(t, err, "not newer")
	_, err = release("1.0", f.root, options{noTests: true})
	mustErr(t, err, `looks like 1\.2\.3`)
	dirty := filepath.Join(f.root, "dirty.txt")
	os.WriteFile(dirty, []byte("x"), 0o644)
	_, err = release("0.3.0", f.root, options{noTests: true})
	mustErr(t, err, "not clean")
	os.Remove(dirty)
	if _, err := release("0.3.0", f.root, options{noTests: true, day: "2026-03-04"}); err != nil {
		t.Fatal(err)
	}
	_, err = release("0.3.0", f.root, options{noTests: true})
	mustErr(t, err, "not newer")
}

func TestFailingTestsStopTheRelease(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("the go tool is not installed")
	}
	f := newFlow(t)
	failing := "package version\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Fatal(\"no\") }\n"
	os.WriteFile(filepath.Join(f.root, "go/internal/version/fail_test.go"), []byte(failing), 0o644)
	f.git("add", ".")
	f.git("commit", "-q", "-m", "failing test")
	_, err := release("0.3.0", f.root, options{})
	mustErr(t, err, "Go tests fail")
	if f.git("tag", "--list") != "" {
		t.Error("a tag was made")
	}
	if v, _ := readVersion(f.root); v != "0.3.0-dev" {
		t.Errorf("version %s", v)
	}
}

func TestCheckTagRejectsAMismatch(t *testing.T) {
	f := newFlow(t)
	for tag, message := range map[string]string{"0.3.0": "must look like", "v0.3.0": "Version = 0.3.0-dev", "v0.3.0-rc1": "must look like"} {
		_, err := checkTag(tag, f.root)
		mustErr(t, err, message)
	}
}

func TestCommandLine(t *testing.T) {
	f := newFlow(t)
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(append([]string{"--root", f.root}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	if code, out, _ := do("version"); code != 0 || out != "0.3.0-dev\n" {
		t.Errorf("version: %d %q", code, out)
	}
	if code, out, _ := do("notes", "0.2.0"); code != 0 || out != "- Older notes.\n" {
		t.Errorf("notes: %d %q", code, out)
	}
	code, out, errs := do("notes", "9.9.9")
	if code != 1 || out != "" || !strings.Contains(errs, "no section for 9.9.9") {
		t.Errorf("notes of a missing version: %d %q %q", code, out, errs)
	}
	if code, _, _ := do("check-tag", "v0.3.0"); code != 1 {
		t.Errorf("check-tag of a dev tree: %d", code)
	}
	if code, out, _ := do("release", "0.3.0", "--dry-run"); code != 0 || !strings.HasPrefix(out, "would: VERSION 0.3.0-dev -> 0.3.0") {
		t.Errorf("dry run: %d %q", code, out)
	}
}
