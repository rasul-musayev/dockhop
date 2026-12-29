//go:build windows

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const processQueryLimitedInformation = 0x1000

var procQueryFullProcessImageNameW = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")

// processImagePath returns the executable path of pid.
func processImagePath(pid int) (string, error) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer syscall.CloseHandle(h)
	buf := make([]uint16, 512)
	size := uint32(len(buf))
	r1, _, e1 := procQueryFullProcessImageNameW.Call(uintptr(h), 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r1 == 0 {
		if e1 != nil && e1 != syscall.Errno(0) {
			return "", e1
		}
		return "", syscall.EINVAL
	}
	return syscall.UTF16ToString(buf[:size]), nil
}

// SameExecutable reports whether pid runs the same executable as this process.
// A pid recorded in daemon.json can be reused by an unrelated process after a
// crash; callers must not kill it in that case.
func SameExecutable(pid int) bool {
	if pid <= 0 {
		return false
	}
	img, err := processImagePath(pid)
	if err != nil {
		return false
	}
	img = filepath.Clean(img)
	if self, err := os.Executable(); err == nil {
		if strings.EqualFold(filepath.Clean(self), img) {
			return true
		}
		return strings.EqualFold(filepath.Base(self), filepath.Base(img))
	}
	return strings.EqualFold(filepath.Base(img), "dockhop.exe")
}
