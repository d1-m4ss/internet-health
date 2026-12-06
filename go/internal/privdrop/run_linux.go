//go:build linux

package privdrop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
)

const capNetRaw = 13 // CAP_NET_RAW

// Run drops the privileges when the plan asks for it: the folder is handed over and the program starts again as
// PUID:PGID with CAP_NET_RAW as an ambient capability (the fallback when unprivileged ICMP is not allowed), like
// `setpriv --reuid --regid --clear-groups`. It returns (exitCode, true) when the child ran and the caller must exit.
func Run(dbPath string, plan Plan, args []string) (int, bool) {
	if !plan.Drop {
		return 0, false
	}
	dir := filepath.Dir(dbPath)
	n, err := ChownForeign(dir, plan.UID, plan.GID, os.Lchown)
	if n > 0 {
		fmt.Fprintf(os.Stderr, "entrypoint: handed %d files in %s that did not belong to %d:%d over to them (the first start after an older version, or files made by root)\n", n, dir, plan.UID, plan.GID)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "entrypoint: WARNING: could not change the owner of everything in %s; set PUID=0 to run as root\n", dir)
	}
	sig := make(chan os.Signal, 4) // before the first step, so that no signal is lost
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	start := func(ambient bool) (*exec.Cmd, error) {
		cmd := exec.Command("/proc/self/exe", args...)
		cmd.Args[0] = os.Args[0]
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(plan.UID), Gid: uint32(plan.GID), Groups: []uint32{}}}
		if ambient {
			cmd.SysProcAttr.AmbientCaps = []uintptr{capNetRaw}
		}
		return cmd, cmd.Start()
	}
	cmd, err := start(true)
	if errors.Is(err, syscall.EPERM) { // started with --cap-drop NET_RAW: unprivileged ICMP is enough, as with setpriv before
		cmd, err = start(false)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "entrypoint: cannot start the server as the unprivileged user:", err)
		return 1, true
	}
	go func() {
		for s := range sig {
			_ = cmd.Process.Signal(s)
		}
	}()
	err = cmd.Wait()
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), true
		}
		return ee.ExitCode(), true
	}
	if err != nil {
		return 1, true
	}
	return 0, true
}
