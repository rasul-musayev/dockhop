//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// Spawn starts a detached `dockhop serve` for the state directory. stdout and
// stderr are appended to logFile; stdin is /dev/null. The returned pid is the
// detached process.
func Spawn(exe, stateDir, logFile string) (int, error) {
	lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, fmt.Errorf("open log file: %w", err)
	}
	defer lf.Close()
	cmd := exec.Command(exe, "serve", "--state-dir", stateDir)
	cmd.Stdout, cmd.Stderr = lf, lf
	// New session: survives the parent's terminal and process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("spawn daemon: %w", err)
	}
	pid := cmd.Process.Pid
	cmd.Process.Release()
	return pid, nil
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
