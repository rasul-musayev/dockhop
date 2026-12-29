package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rasul-musayev/dockhop/internal/proxy"
)

// State is the on-disk daemon.json document.
type State struct {
	PID       int    `json:"pid"`
	Endpoint  string `json:"endpoint"`
	Host      string `json:"host"`
	StartedAt string `json:"started_at"`
	Version   string `json:"version"`
	LogFile   string `json:"log_file"`
}

func statePath(stateDir string) string { return filepath.Join(stateDir, "daemon.json") }

// WriteState writes <stateDir>/daemon.json atomically (temp file + rename).
func WriteState(stateDir string, st State) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(stateDir, "daemon-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, statePath(stateDir))
}

// ReadState reads <stateDir>/daemon.json. A missing file returns an error
// satisfying errors.Is(err, os.ErrNotExist).
func ReadState(stateDir string) (*State, error) {
	b, err := os.ReadFile(statePath(stateDir))
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("daemon.json: %w", err)
	}
	return &st, nil
}

// RemoveState removes daemon.json; a missing file is not an error. On Windows
// a concurrent reader (status/down polling) can briefly block the delete, so
// it is retried for a short while.
func RemoveState(stateDir string) {
	path := statePath(stateDir)
	deadline := time.Now().Add(time.Second)
	for {
		err := os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Probe fetches GET /_dockhop/status from the endpoint.
func Probe(endpointURL string, timeout time.Duration) (*proxy.Status, error) {
	return proxy.FetchStatus(endpointURL, timeout)
}

// Kill forcefully terminates the process with pid.
func Kill(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// PIDAlive reports whether a process with pid exists.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return pidAlive(pid)
}

// IsStale reports whether a recorded daemon is gone: its pid is dead or its
// control endpoint does not answer.
func IsStale(st *State) bool {
	if st == nil || st.PID <= 0 {
		return true
	}
	if !PIDAlive(st.PID) {
		return true
	}
	_, err := Probe(st.Endpoint, time.Second)
	return err != nil
}
