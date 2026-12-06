// release is the release helper for Internet Health (versions follow https://semver.org). Run it from the go/ folder of the repository:
//
//	go run ./cmd/release version                  print the version in the code (go/internal/version/version.go)
//	go run ./cmd/release notes 1.0.0              print the CHANGELOG section of a released version (the GitHub Release text)
//	go run ./cmd/release check-tag v1.0.0         exit 1 unless the tag matches the code's version and the CHANGELOG has its section
//	go run ./cmd/release release 1.0.0 [--dry-run] [--no-tests] [--date YYYY-MM-DD]
//	      sets the version, turns "## Unreleased" of the CHANGELOG into "## 1.0.0 — date", commits "Release 1.0.0", tags v1.0.0,
//	      then starts the next development version (1.0.1-dev) in a second commit. Nothing is pushed: it prints the command.
//
// The version lives in one place, `const Version` in go/internal/version/version.go, and is shown by GET /api/about and in the page footer.
// Publishing the container image is done by .github/workflows/release.yml when a tag v* is pushed.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	codeFile      = "go/internal/version/version.go"
	changelogFile = "CHANGELOG.md"
)

var (
	versionLine = regexp.MustCompile(`(?m)^(const Version = ")([^"]+)(")`)
	releaseRe   = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)
	devRe       = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)-dev$`)
	headingRe   = regexp.MustCompile(`(?m)^## (Unreleased|(\d+\.\d+\.\d+))(?: [—-] (\d{4}-\d{2}-\d{2}))?[ \t]*$`)
)

// version is major.minor.patch.
type version [3]int

func (v version) less(o version) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

func parse(s string) (version, error) {
	m := releaseRe.FindStringSubmatch(s)
	if m == nil {
		m = devRe.FindStringSubmatch(s)
	}
	if m == nil {
		return version{}, fmt.Errorf("%q is not a version like 1.2.3", s)
	}
	var v version
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, nil
}

func readVersion(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, codeFile))
	if err != nil {
		return "", err
	}
	m := versionLine.FindSubmatch(data)
	if m == nil {
		return "", fmt.Errorf("no const Version = \"...\" line in %s", codeFile)
	}
	if _, err := parse(string(m[2])); err != nil {
		return "", err
	}
	return string(m[2]), nil
}

func writeVersion(root, v string) error {
	path := filepath.Join(root, codeFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	loc := versionLine.FindSubmatchIndex(data)
	if loc == nil {
		return errors.New("no VERSION line to update")
	}
	out := append([]byte{}, data[:loc[0]]...)
	out = append(out, data[loc[2]:loc[3]]...)
	out = append(out, v...)
	out = append(out, data[loc[6]:loc[7]]...)
	out = append(out, data[loc[1]:]...)
	return os.WriteFile(path, out, 0o644)
}

// section is one "## ..." part of the CHANGELOG.
type section struct {
	name, version, date, body string
}

func sections(text string) []section {
	marks := headingRe.FindAllStringSubmatchIndex(text, -1)
	var out []section
	for i, m := range marks {
		end := len(text)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		s := section{name: text[m[2]:m[3]], body: strings.Trim(text[m[1]:end], "\n")}
		if m[4] >= 0 {
			s.version = text[m[4]:m[5]]
		}
		if m[6] >= 0 {
			s.date = text[m[6]:m[7]]
		}
		out = append(out, s)
	}
	return out
}

func releaseNotes(text, ver string) (string, error) {
	for _, s := range sections(text) {
		if s.version == ver {
			if strings.TrimSpace(s.body) == "" {
				return "", fmt.Errorf("the CHANGELOG section of %s is empty", ver)
			}
			return strings.TrimSpace(s.body) + "\n", nil
		}
	}
	return "", fmt.Errorf("the CHANGELOG has no section for %s", ver)
}

func lastReleased(text string) (version, bool) {
	var best version
	found := false
	for _, s := range sections(text) {
		if s.version == "" {
			continue
		}
		v, err := parse(s.version)
		if err != nil {
			continue
		}
		if !found || best.less(v) {
			best, found = v, true
		}
	}
	return best, found
}

// cutChangelog turns "## Unreleased" and its notes into "## <version> — <day>" and puts a fresh empty "## Unreleased" above.
func cutChangelog(text, ver, day string) (string, error) {
	var unreleased *section
	for _, s := range sections(text) {
		if s.name == "Unreleased" {
			s := s
			unreleased = &s
			break
		}
	}
	if unreleased == nil {
		return "", errors.New("the CHANGELOG has no '## Unreleased' section")
	}
	if strings.TrimSpace(unreleased.body) == "" {
		return "", errors.New("'## Unreleased' is empty: there is nothing to release")
	}
	for _, m := range headingRe.FindAllStringSubmatchIndex(text, -1) {
		if text[m[2]:m[3]] == "Unreleased" {
			return text[:m[0]] + "## Unreleased\n\n## " + ver + " — " + day + text[m[1]:], nil
		}
	}
	return "", errors.New("the CHANGELOG has no '## Unreleased' section")
}

func nextDev(ver string) (string, error) {
	v, err := parse(ver)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%d.%d-dev", v[0], v[1], v[2]+1), nil
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return "", fmt.Errorf("git %s failed: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func checkTag(tag, root string) (string, error) {
	if !strings.HasPrefix(tag, "v") || !releaseRe.MatchString(tag[1:]) {
		return "", fmt.Errorf("tag %q must look like v1.2.3", tag)
	}
	ver := tag[1:]
	have, err := readVersion(root)
	if err != nil {
		return "", err
	}
	if have != ver {
		return "", fmt.Errorf("the code says Version = %s but the tag is %s: run `go run ./cmd/release release %s`", have, tag, ver)
	}
	data, err := os.ReadFile(filepath.Join(root, changelogFile))
	if err != nil {
		return "", err
	}
	if _, err := releaseNotes(string(data), ver); err != nil {
		return "", err
	}
	return ver, nil
}

type options struct {
	dryRun, noTests bool
	day             string
}

func release(ver, root string, opt options) ([]string, error) {
	if !releaseRe.MatchString(ver) {
		return nil, fmt.Errorf("a release version looks like 1.2.3 (got %q)", ver)
	}
	data, err := os.ReadFile(filepath.Join(root, changelogFile))
	if err != nil {
		return nil, err
	}
	changelog := string(data)
	want, _ := parse(ver)
	if prev, ok := lastReleased(changelog); ok && !prev.less(want) {
		return nil, fmt.Errorf("%s is not newer than the last released version %s", ver, prev)
	}
	if status, err := git(root, "status", "--porcelain"); err != nil {
		return nil, err
	} else if status != "" {
		return nil, errors.New("the working tree is not clean: commit or stash first")
	}
	if tags, err := git(root, "tag", "--list", "v"+ver); err != nil {
		return nil, err
	} else if tags != "" {
		return nil, fmt.Errorf("the tag v%s already exists", ver)
	}
	day := opt.day
	if day == "" {
		day = time.Now().Format("2006-01-02")
	}
	cut, err := cutChangelog(changelog, ver, day)
	if err != nil {
		return nil, err
	}
	follow, err := nextDev(ver)
	if err != nil {
		return nil, err
	}
	current, err := readVersion(root)
	if err != nil {
		return nil, err
	}
	plan := []string{
		fmt.Sprintf("VERSION %s -> %s", current, ver),
		fmt.Sprintf("CHANGELOG: Unreleased -> %s (%s)", ver, day),
		fmt.Sprintf("commit 'Release %s', tag v%s", ver, ver),
		fmt.Sprintf("VERSION -> %s, commit 'Start %s'", follow, follow),
	}
	if opt.dryRun {
		return plan, nil
	}
	if !opt.noTests {
		if err := runGoTests(root); err != nil {
			return nil, err
		}
	}
	if err := writeVersion(root, ver); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(root, changelogFile), []byte(cut), 0o644); err != nil {
		return nil, err
	}
	steps := [][]string{
		{"add", codeFile, changelogFile},
		{"commit", "-q", "-m", "Release " + ver},
		{"tag", "-a", "v" + ver, "-m", "Internet Health " + ver},
	}
	for _, s := range steps {
		if _, err := git(root, s...); err != nil {
			return nil, err
		}
	}
	if err := writeVersion(root, follow); err != nil {
		return nil, err
	}
	for _, s := range [][]string{{"add", codeFile}, {"commit", "-q", "-m", "Start " + follow}} {
		if _, err := git(root, s...); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// runGoTests runs the Go tests of the repository; the page is copied into the sources first (that copy is not in git).
func runGoTests(root string) error {
	if page, err := os.ReadFile(filepath.Join(root, "src", "index.html")); err == nil {
		if err := os.WriteFile(filepath.Join(root, "go", "internal", "web", "index.html"), page, 0o644); err != nil {
			return err
		}
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = filepath.Join(root, "go")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	var missing *exec.Error
	if errors.As(err, &missing) {
		return errors.New("the go tool is not installed: cannot run the tests (use --no-tests only if CI has passed)")
	}
	tail := string(out)
	if len(tail) > 3000 {
		tail = tail[len(tail)-3000:]
	}
	fmt.Fprint(os.Stderr, tail)
	return errors.New("the Go tests fail: not releasing")
}

// findRoot walks up from the current directory to the repository root (the folder that holds go/internal/version/version.go).
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, codeFile)); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("run it inside the repository (go/internal/version/version.go not found)")
		}
		dir = parent
	}
}

func run(args []string, stdout, stderr io.Writer) int {
	var positional []string
	var root, day string
	var opt options
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--dry-run":
			opt.dryRun = true
		case "--no-tests":
			opt.noTests = true
		case "--root", "--date":
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "release: %s needs a value\n", a)
				return 2
			}
			i++
			if a == "--root" {
				root = args[i]
			} else {
				day = args[i]
			}
		default:
			if strings.HasPrefix(a, "--") {
				fmt.Fprintf(stderr, "release: unknown flag %s\n", a)
				return 2
			}
			positional = append(positional, a)
		}
	}
	opt.day = day
	fail := func(err error) int {
		fmt.Fprintf(stderr, "release: %s\n", err)
		return 1
	}
	if len(positional) == 0 {
		fmt.Fprintln(stderr, "usage: release version | notes X.Y.Z | check-tag vX.Y.Z | release X.Y.Z [--dry-run] [--no-tests] [--date YYYY-MM-DD]")
		return 2
	}
	if root == "" {
		var err error
		if root, err = findRoot(); err != nil {
			return fail(err)
		}
	}
	need := func(n int) bool {
		if len(positional) != n+1 {
			fmt.Fprintf(stderr, "release: %s takes %d argument(s)\n", positional[0], n)
			return false
		}
		return true
	}
	switch positional[0] {
	case "version":
		v, err := readVersion(root)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(stdout, v)
	case "notes":
		if !need(1) {
			return 2
		}
		data, err := os.ReadFile(filepath.Join(root, changelogFile))
		if err != nil {
			return fail(err)
		}
		notes, err := releaseNotes(string(data), positional[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(stdout, notes)
	case "check-tag":
		if !need(1) {
			return 2
		}
		v, err := checkTag(positional[1], root)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "OK: %s\n", v)
	case "release":
		if !need(1) {
			return 2
		}
		plan, err := release(positional[1], root, opt)
		if err != nil {
			return fail(err)
		}
		prefix := "done:  "
		if opt.dryRun {
			prefix = "would: "
		}
		for _, line := range plan {
			fmt.Fprintln(stdout, prefix+line)
		}
		if !opt.dryRun {
			fmt.Fprintf(stdout, "\nNext: check `git log -3`, then publish with\n  git push origin main v%s\n(the tag starts the image build and the GitHub Release)\n", positional[1])
		}
	default:
		fmt.Fprintf(stderr, "release: unknown command %q\n", positional[0])
		return 2
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
