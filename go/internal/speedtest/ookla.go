package speedtest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Ookla constants.
const (
	OoklaVersion    = "1.2.0"
	OoklaBase       = "https://install.speedtest.net/app/cli"
	OoklaTimeout    = 180 * time.Second
	ooklaArchiveMax = 32 * 1024 * 1024
)

var ooklaArches = map[string]string{"x86_64": "x86_64", "amd64": "x86_64", "aarch64": "aarch64", "arm64": "aarch64", "armv7l": "armhf",
	"armv6l": "armel", "i686": "i386", "i386": "i386", "arm": "armhf", "386": "i386"}

var ooklaMu sync.Mutex // a manual and a scheduled test never download twice

var controlRe = regexp.MustCompile(`[\x00-\x1f\x7f\\]+`)

// Binary is ookla_binary: <data>/ookla/speedtest, downloaded from Ookla first when it is not there yet.
func Binary(ctx context.Context, dataDir, base, machine string) (string, error) {
	target := filepath.Join(dataDir, "ookla", "speedtest")
	ooklaMu.Lock()
	defer ooklaMu.Unlock()
	if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
		return target, nil
	}
	if machine == "" {
		machine = runtime.GOARCH
	}
	arch, ok := ooklaArches[strings.ToLower(machine)]
	if !ok {
		return "", errf("Ookla publishes no Speedtest CLI for the %s architecture", machine)
	}
	url := fmt.Sprintf("%s/ookla-speedtest-%s-linux-%s.tgz", strings.TrimRight(base, "/"), OoklaVersion, arch)
	slog.Info("Downloading the Ookla Speedtest CLI from " + url)
	fail := func(err error) error {
		return errf("The Ookla Speedtest CLI could not be downloaded: %s", errText(unwrap(err)))
	}
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fail(err)
	}
	req.Header.Set("User-Agent", "Internet-Health")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fail(fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode)))
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, ooklaArchiveMax))
	if err != nil {
		return "", fail(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return "", fail(err)
	}
	tr := tar.NewReader(gz)
	var binary []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fail(err)
		}
		if h.Typeflag == tar.TypeReg && strings.TrimLeft(h.Name, "./") == "speedtest" {
			if binary, err = io.ReadAll(io.LimitReader(tr, ooklaArchiveMax)); err != nil {
				return "", fail(err)
			}
			break
		}
	}
	if len(binary) == 0 {
		return "", errf("The Ookla download does not contain the speedtest program")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", fail(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".speedtest-")
	if err != nil {
		return "", fail(err)
	}
	if _, err := tmp.Write(binary); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fail(err)
	}
	tmp.Close()
	os.Chmod(tmp.Name(), 0o755)
	if err := os.Rename(tmp.Name(), target); err != nil {
		os.Remove(tmp.Name())
		return "", fail(err)
	}
	slog.Info("Ookla Speedtest CLI " + OoklaVersion + " installed in " + target)
	return target, nil
}

// ooklaMessage is _ookla_message: the message of the CLI's JSON log lines, or the text itself.
func ooklaMessage(text string) string {
	var messages []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		var item any
		if json.Unmarshal([]byte(line), &item) != nil {
			if s := strings.TrimSpace(line); s != "" {
				messages = append(messages, s)
			}
			continue
		}
		if m, ok := item.(map[string]any); ok {
			if msg := truthy(m["message"]); msg != "" {
				messages = append(messages, strings.TrimSpace(msg))
			}
		}
	}
	return cutRunes(controlRe.ReplaceAllString(strings.Join(messages, "; "), " "), 300)
}

func truthy(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
		return fmt.Sprint(x)
	}
	return fmt.Sprint(v)
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func numberOf(v any) *float64 {
	if f, ok := v.(float64); ok && !isNaNInf(f) {
		return &f
	}
	return nil
}

func isNaNInf(f float64) bool {
	return f != f || f > 1.7976931348623157e308 || f < -1.7976931348623157e308
}

// RunOokla is run_ookla_test: one measurement with the official Ookla CLI.
func RunOokla(ctx context.Context, binary string, timeout time.Duration) (Normalized, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, binary, "--accept-license", "--accept-gdpr", "--format=json", "--progress=no")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return Normalized{}, errf("The Ookla test did not finish within %d s", int(timeout.Seconds()))
	}
	var exitErr *exec.ExitError
	code := 0
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			exitErr = e
			code = e.ExitCode()
			if ws, ok := e.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = -int(ws.Signal()) // Python reports the signal as a negative code
			}
		} else {
			return Normalized{}, errf("The Ookla Speedtest CLI could not be started: %v", err)
		}
	}
	_ = exitErr
	var result map[string]any
	sc := bufio.NewScanner(&stdout)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var item map[string]any
		if json.Unmarshal(sc.Bytes(), &item) != nil || item == nil {
			continue
		}
		if t, _ := item["type"].(string); t == "result" {
			result = item
		} else if _, has := item["download"]; has {
			result = item
		}
	}
	if code != 0 || result == nil {
		detail := ooklaMessage(stderr.String())
		if detail == "" {
			detail = ooklaMessage(stdout.String())
		}
		if detail == "" {
			detail = fmt.Sprintf("exit code %d", code)
		}
		return Normalized{}, errf("The Ookla test failed: %s", detail)
	}
	part := func(name string, src map[string]any) map[string]any {
		if src == nil {
			src = result
		}
		if m, ok := src[name].(map[string]any); ok {
			return m
		}
		return map[string]any{}
	}
	mbps := func(name string) *float64 {
		if b, ok := part(name, nil)["bandwidth"].(float64); ok && b > 0 {
			v := b * 8 / 1e6
			return &v
		}
		return nil
	}
	ping, server := part("ping", nil), part("server", nil)
	down := mbps("download")
	if down == nil {
		return Normalized{}, errf("The Ookla test returned no download speed")
	}
	var id *string
	if v, ok := server["id"]; ok && v != nil {
		s := pyStr(v)
		id = &s
	}
	var names []string
	for _, k := range []string{"name", "location"} {
		if s := truthy(server[k]); s != "" {
			names = append(names, pyStr(server[k]))
		}
	}
	name := strings.Join(names, ", ")
	if name == "" {
		name = "Ookla"
	}
	var host, country *string
	if s, ok := server["host"].(string); ok {
		host = &s
	}
	if s, ok := server["country"].(string); ok {
		country = &s
	}
	var isp, rurl *string
	if s, ok := result["isp"].(string); ok {
		isp = &s
	}
	if s, ok := part("result", nil)["url"].(string); ok {
		rurl = &s
	}
	return Normalized{PingMS: numberOf(ping["latency"]), DownloadMbps: down, UploadMbps: mbps("upload"),
		Server: Server{ID: id, Name: &name, Host: host, Country: country}, JitterMS: numberOf(ping["jitter"]), PacketLossPct: numberOf(result["packetLoss"]),
		ISP: isp, ResultURL: rurl, LoadedPingMS: numberOf(part("latency", part("download", nil))["iqm"]),
		LoadedUpPingMS: numberOf(part("latency", part("upload", nil))["iqm"]), Protocol: "ookla"}, nil
}

// pyStr is str(value) of a JSON value as Python prints it.
func pyStr(v any) string {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprint(x)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}
