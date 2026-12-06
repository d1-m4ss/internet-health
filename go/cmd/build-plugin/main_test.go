package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const (
	bridge   = "/boot/config/custom/netprobe-unraid-notify.sh"
	cron     = "/boot/config/plugins/dynamix/netprobe-notify.cron"
	template = "/boot/config/plugins/internet-health/internet-health.xml"
)

type fileEl struct {
	Name   string `xml:"Name,attr"`
	Run    string `xml:"Run,attr"`
	Method string `xml:"Method,attr"`
	Inline string `xml:"INLINE"`
	SHA256 string `xml:"SHA256"`
}

type pluginEl struct {
	Name      string   `xml:"name,attr"`
	Version   string   `xml:"version,attr"`
	PluginURL string   `xml:"pluginURL,attr"`
	Min       string   `xml:"min,attr"`
	Files     []fileEl `xml:"FILE"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func read(t *testing.T, root, relative string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func builtPlugin(t *testing.T) (pluginEl, map[string]fileEl) {
	t.Helper()
	text, err := build(repoRoot(t), pluginURL)
	if err != nil {
		t.Fatal(err)
	}
	var p pluginEl
	if err := xml.Unmarshal([]byte(text), &p); err != nil {
		t.Fatalf("the plugin is not valid XML: %v", err)
	}
	named := map[string]fileEl{}
	for _, f := range p.Files {
		if f.Name != "" {
			named[f.Name] = f
		}
	}
	return p, named
}

func TestHeaderNamesThePluginAndTakesTheVersionFromTheChangesFile(t *testing.T) {
	p, _ := builtPlugin(t)
	first := strings.Split(read(t, repoRoot(t), changesFile), "\n")[0]
	if p.Name != "internet-health" || first != "###"+p.Version || p.PluginURL != pluginURL || p.Min != "6.9.0" {
		t.Errorf("header: %+v (first line of CHANGES: %q)", p, first)
	}
}

func TestItEmbedsExactlyTheRepositoryFiles(t *testing.T) {
	_, files := builtPlugin(t)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	want := []string{bridge, cron, template}
	sort.Strings(want)
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("files: %v", names)
	}
	root := repoRoot(t)
	for name, source := range map[string]string{bridge: "src/netprobe-unraid-notify.sh", cron: "scripts/netprobe-notify.cron", template: "docs/unraid/internet-health.xml"} {
		if files[name].Inline != read(t, root, source) {
			t.Errorf("%s is not the text of %s", name, source)
		}
	}
}

func TestEveryHashIsTheSha256OfTheEmbeddedText(t *testing.T) {
	_, files := builtPlugin(t)
	for name, f := range files {
		sum := sha256.Sum256([]byte(f.Inline))
		if f.SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: hash %s", name, f.SHA256)
		}
	}
}

func TestTheScriptStartsAtItsShebangAndTheCronRunsTheInstalledScript(t *testing.T) {
	_, files := builtPlugin(t)
	if first := strings.Split(files[bridge].Inline, "\n")[0]; first != "#!/bin/bash" {
		t.Errorf("first line of the bridge: %q", first)
	}
	var lines []string
	for _, l := range strings.Split(files[cron].Inline, "\n") {
		if l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	want := "* * * * * /usr/bin/bash " + bridge + " 2>&1 | /usr/bin/logger -t netprobe-notify"
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("cron lines: %q", lines)
	}
}

func TestInstallAndRemoveScriptsRunInBashAndRemoveIsMarked(t *testing.T) {
	p, _ := builtPlugin(t)
	var runs []fileEl
	for _, f := range p.Files {
		if f.Run != "" {
			runs = append(runs, f)
		}
	}
	if len(runs) != 2 || runs[0].Run != "/bin/bash" || runs[0].Method != "" || runs[1].Run != "/bin/bash" || runs[1].Method != "remove" {
		t.Fatalf("runs: %+v", runs)
	}
	root := repoRoot(t)
	if runs[0].Inline != read(t, root, "unraid-plugin/install.sh") || runs[1].Inline != read(t, root, "unraid-plugin/remove.sh") {
		t.Error("the embedded install or remove script differs from the file")
	}
}

func TestTheTemplateInThePluginStillPointsAtThePublishedImage(t *testing.T) {
	_, files := builtPlugin(t)
	var tmpl struct {
		Repository string `xml:"Repository"`
	}
	if err := xml.Unmarshal([]byte(files[template].Inline), &tmpl); err != nil {
		t.Fatal(err)
	}
	if tmpl.Repository != "ghcr.io/d1-m4ss/internet-health:latest" {
		t.Errorf("repository %q", tmpl.Repository)
	}
}

func TestAFileThatCannotSitInCdataIsRefused(t *testing.T) {
	root := t.TempDir()
	repo := repoRoot(t)
	for _, rel := range []string{"unraid-plugin/internet-health.plg.tmpl", "unraid-plugin/CHANGES.txt", "unraid-plugin/install.sh",
		"src/netprobe-unraid-notify.sh", "scripts/netprobe-notify.cron", "docs/unraid/internet-health.xml"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(read(t, repo, rel)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, "unraid-plugin/remove.sh"), []byte("echo ]]>\n"), 0o644)
	_, err := build(root, pluginURL)
	if err == nil || !regexp.MustCompile(`unraid-plugin/remove\.sh contains '\]\]>'`).MatchString(err.Error()) {
		t.Fatalf("error: %v", err)
	}
}

// hostScripts runs install.sh / remove.sh against a scratch folder standing in for /boot.
type hostScripts struct {
	t                     *testing.T
	boot, calls, fake     string
	plugdir, userTemplate string
}

func newHost(t *testing.T) *hostScripts {
	t.Helper()
	tmp := t.TempDir()
	h := &hostScripts{t: t, boot: filepath.Join(tmp, "boot"), calls: filepath.Join(tmp, "update_cron.calls"), fake: filepath.Join(tmp, "update_cron")}
	if err := os.WriteFile(h.fake, []byte("#!/bin/sh\necho called >> '"+h.calls+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.plugdir = filepath.Join(h.boot, "config/plugins/internet-health")
	h.userTemplate = filepath.Join(h.boot, "config/plugins/dockerMan/templates-user/my-InternetHealth.xml")
	h.write(filepath.Join(h.plugdir, "internet-health.xml"), "<Container>shipped</Container>")
	return h
}

func (h *hostScripts) write(path, text string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *hostScripts) run(name string) (string, error) {
	cmd := exec.Command("bash", filepath.Join(repoRoot(h.t), "unraid-plugin", name))
	cmd.Env = append(os.Environ(), "INTERNET_HEALTH_BOOT="+h.boot, "INTERNET_HEALTH_UPDATE_CRON="+h.fake)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallCopiesTheTemplateAndReloadsCron(t *testing.T) {
	h := newHost(t)
	if out, err := h.run("install.sh"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := read(t, "/", h.userTemplate); got != "<Container>shipped</Container>" {
		t.Errorf("template: %q", got)
	}
	if got := read(t, "/", h.calls); got != "called\n" {
		t.Errorf("cron reloads: %q", got)
	}
}

func TestInstallNeverOverwritesTheUsersTemplate(t *testing.T) {
	h := newHost(t)
	h.write(h.userTemplate, "<Container>my settings</Container>")
	out, err := h.run("install.sh")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := read(t, "/", h.userTemplate); got != "<Container>my settings</Container>" {
		t.Errorf("template: %q", got)
	}
	if !strings.Contains(out, "left as it is") {
		t.Errorf("output: %q", out)
	}
}

func TestRemoveDeletesTheBridgeCronAndPluginFolderButKeepsTheTemplate(t *testing.T) {
	h := newHost(t)
	bridgeFile := filepath.Join(h.boot, "config/custom/netprobe-unraid-notify.sh")
	cronFile := filepath.Join(h.boot, "config/plugins/dynamix/netprobe-notify.cron")
	h.write(bridgeFile, "x")
	h.write(cronFile, "x")
	h.write(h.userTemplate, "<Container>mine</Container>")
	if out, err := h.run("remove.sh"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, p := range []string{bridgeFile, cronFile, h.plugdir} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s still exists", p)
		}
	}
	if got := read(t, "/", h.userTemplate); got != "<Container>mine</Container>" {
		t.Errorf("template: %q", got)
	}
	if got := read(t, "/", h.calls); got != "called\n" {
		t.Errorf("cron reloads: %q", got)
	}
}
