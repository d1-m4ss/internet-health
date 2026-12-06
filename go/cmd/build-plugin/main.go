// build-plugin builds the Unraid plugin file (internet-health.plg) from the files of this repository:
//
//	go run ./cmd/build-plugin [--out dist/internet-health.plg] [--plugin-url URL]
//
// The plugin version is the first '###YYYY.MM.DD' heading of unraid-plugin/CHANGES.txt (Unraid compares plugin versions as text, so dates
// sort correctly; bump it whenever a file inside the plugin changes). The bridge script, its cron file, the Docker template and the install /
// remove scripts are embedded, each with its SHA-256, so the plugin needs no download besides itself. See docs/UNRAID-PLUGIN.md.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	templateFile = "unraid-plugin/internet-health.plg.tmpl"
	changesFile  = "unraid-plugin/CHANGES.txt"
	pluginURL    = "https://raw.githubusercontent.com/d1-m4ss/internet-health/main/unraid-plugin/internet-health.plg"
	iconURL      = "https://raw.githubusercontent.com/d1-m4ss/internet-health/main/docs/icon.png"
)

var (
	versionHeading = regexp.MustCompile(`(?m)^###(\d{4}\.\d{2}\.\d{2}[a-z]?)[ \t]*$`)
	placeholder    = regexp.MustCompile(`\{\{(VERSION|PLUGIN_URL|ICON_URL|CHANGES|(?:SHA256|INLINE):[^}]+)\}\}`)
)

// embedded is the file as it must appear inside CDATA: UTF-8 text with a final newline, no "]]>", no carriage returns.
func embedded(root, relative string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s is not UTF-8 text", relative)
	}
	text := string(data)
	switch {
	case strings.Contains(text, "]]>"):
		return "", fmt.Errorf("%s contains ']]>' and cannot sit inside CDATA", relative)
	case strings.Contains(text, "\r"):
		return "", fmt.Errorf("%s has carriage returns: Unraid runs it on Linux", relative)
	case !strings.HasSuffix(text, "\n"):
		return "", fmt.Errorf("%s does not end with a newline", relative)
	}
	return text, nil
}

func pluginVersion(changes string) (string, error) {
	m := versionHeading.FindStringSubmatch(changes)
	if m == nil {
		return "", fmt.Errorf("%s has no '###YYYY.MM.DD' heading", changesFile)
	}
	return m[1], nil
}

// xmlEscape is xml.sax.saxutils.escape: & < > (and the double quote when asked).
func xmlEscape(s string, quote bool) string {
	s = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
	if quote {
		s = strings.ReplaceAll(s, `"`, "&quot;")
	}
	return s
}

func build(root, url string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, changesFile))
	if err != nil {
		return "", err
	}
	changes := string(raw)
	version, err := pluginVersion(changes)
	if err != nil {
		return "", err
	}
	tmpl, err := os.ReadFile(filepath.Join(root, templateFile))
	if err != nil {
		return "", err
	}
	var failure error
	out := placeholder.ReplaceAllStringFunc(string(tmpl), func(match string) string {
		key := placeholder.FindStringSubmatch(match)[1]
		switch key {
		case "VERSION":
			return version
		case "PLUGIN_URL":
			return xmlEscape(url, true)
		case "ICON_URL":
			return iconURL
		case "CHANGES":
			return xmlEscape(strings.TrimSpace(changes), false)
		}
		kind, relative, _ := strings.Cut(key, ":")
		text, err := embedded(root, relative)
		if err != nil {
			if failure == nil {
				failure = err
			}
			return ""
		}
		if kind == "SHA256" {
			sum := sha256.Sum256([]byte(text))
			return hex.EncodeToString(sum[:])
		}
		return text
	})
	if failure != nil {
		return "", failure
	}
	return out, nil
}

func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, templateFile)); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("run it inside the repository (unraid-plugin/ not found)")
		}
		dir = parent
	}
}

func run(args []string) error {
	root, out, url := "", "dist/internet-health.plg", pluginURL
	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			return fmt.Errorf("%s needs a value", args[i])
		}
		switch args[i] {
		case "--root":
			root = args[i+1]
		case "--out":
			out = args[i+1]
		case "--plugin-url":
			url = args[i+1]
		default:
			return fmt.Errorf("unknown flag %s", args[i])
		}
		i++
	}
	if root == "" {
		var err error
		if root, err = findRoot(); err != nil {
			return err
		}
	}
	text, err := build(root, url)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(root, out)
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
		return err
	}
	changes, _ := os.ReadFile(filepath.Join(root, changesFile))
	version, _ := pluginVersion(string(changes))
	fmt.Printf("wrote %s (version %s)\n", out, version)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "build-plugin: %s\n", err)
		os.Exit(1)
	}
}
