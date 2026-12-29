//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// processImagePath returns the executable path (or, failing that, the comm
// name) of pid on platforms with /proc.
func processImagePath(pid int) (string, error) {
	if runtime.GOOS == "linux" {
		if p, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
			return strings.TrimSuffix(p, " (deleted)"), nil
		}
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
			return strings.TrimSpace(string(b)), nil
		}
	}
	return "", errors.New("process image unavailable")
}

// SameExecutable reports whether pid runs the same executable as this process.
// When the image cannot be inspected (no /proc), it reports true so the
// documented kill fallback keeps working.
func SameExecutable(pid int) bool {
	if pid <= 0 {
		return false
	}
	img, err := processImagePath(pid)
	if err != nil {
		return true
	}
	base := filepath.Base(img)
	if self, err := os.Executable(); err == nil && filepath.Base(self) == base {
		return true
	}
	return base == "dockhop"
}
