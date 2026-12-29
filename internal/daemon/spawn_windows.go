//go:build windows

package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

const (
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000
	stillActive            = 259
)

// Spawn starts a detached `dockhop serve` for the state directory. stdout and
// stderr are appended to logFile; stdin is NUL. The child gets its own
// process group and no console; CREATE_BREAKAWAY_FROM_JOB is requested
// best-effort so the daemon survives its parent's job object.
func Spawn(exe, stateDir, logFile string) (int, error) {
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open log file: %w", err)
	}
	defer lf.Close()

	start := func(flags uint32) (*exec.Cmd, error) {
		cmd := exec.Command(exe, "serve", "--state-dir", stateDir)
		cmd.Stdout, cmd.Stderr = lf, lf
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		return cmd, cmd.Start()
	}
	cmd, err := start(detachedProcess | createNewProcessGroup | createBreakawayFromJob)
	if err != nil {
		// Jobs that forbid breakaway reject the flag; retry without it.
		cmd, err = start(detachedProcess | createNewProcessGroup)
	}
	if err != nil {
		return 0, fmt.Errorf("spawn daemon: %w", err)
	}
	pid := cmd.Process.Pid
	cmd.Process.Release()
	return pid, nil
}

func pidAlive(pid int) bool {
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}
