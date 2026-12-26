package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// PIDLeaseSchemaVersion is the schema version stored on line 2 of daemon.pid.
	PIDLeaseSchemaVersion = 1
)

// LeaseState classifies ownership of an existing daemon.pid lease.
type LeaseState string

const (
	// LeaseStateDead indicates no live owner holds the lease (safe to reclaim).
	LeaseStateDead LeaseState = "dead"

	// LeaseStateActive indicates a live owner holds the lease (fail-closed).
	LeaseStateActive LeaseState = "active"

	// LeaseStateIndeterminate indicates ownership could not be verified
	// conservatively (do not delete or reclaim blindly).
	LeaseStateIndeterminate LeaseState = "indeterminate"
)

// PIDLease stores the PID and process start-time token for daemon.pid.
// Line 1 of daemon.pid remains a bare integer PID for backward compatibility;
// Line 2 stores this struct as compact JSON.
type PIDLease struct {
	SchemaVersion int    `json:"schema_version"`
	PID           int    `json:"pid"`
	StartToken    string `json:"start_token,omitempty"`
}

// Package-level hooks overridable in unit tests for deterministic verification.
var (
	processStartTokenProber = defaultProbeProcessStartToken
	processAliveChecker     = defaultProcessAlive
)

// ProbeProcessStartToken queries the OS for the process start time using
// `TZ=UTC LC_ALL=C ps -p <pid> -o lstart=`. On non-POSIX systems or errors it
// returns an error so callers can degrade gracefully.
func ProbeProcessStartToken(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("config: invalid pid %d", pid)
	}
	return processStartTokenProber(pid)
}

func defaultProbeProcessStartToken(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("config: probe lstart for pid %d: %w", pid, err)
	}
	token := strings.TrimSpace(out.String())
	if token == "" {
		return "", fmt.Errorf("config: empty lstart output for pid %d", pid)
	}
	return token, nil
}

func defaultProcessAlive(pid int) (alive bool, err error) {
	if pid <= 0 {
		return false, nil
	}
	sigErr := syscall.Kill(pid, 0)
	if sigErr == nil {
		return true, nil
	}
	if errors.Is(sigErr, syscall.ESRCH) {
		return false, nil
	}
	if errors.Is(sigErr, syscall.EPERM) {
		// Process exists but is owned by another user -> treat as alive.
		return true, nil
	}
	return false, sigErr
}

// FormatPIDLease renders daemon.pid with line 1 as the bare PID and line 2 as JSON.
func FormatPIDLease(lease PIDLease) []byte {
	if lease.SchemaVersion <= 0 {
		lease.SchemaVersion = PIDLeaseSchemaVersion
	}
	meta, _ := json.Marshal(lease)
	return []byte(fmt.Sprintf("%d\n%s\n", lease.PID, string(meta)))
}

// ParsePIDLease parses both 2-line PID+JSON lease files and legacy 1-line PID files.
func ParsePIDLease(data []byte) (PIDLease, error) {
	normalized := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(strings.TrimSpace(normalized), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return PIDLease{}, errors.New("config: empty pid file")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 0 {
		return PIDLease{}, fmt.Errorf("config: invalid pid %q", lines[0])
	}
	lease := PIDLease{
		SchemaVersion: PIDLeaseSchemaVersion,
		PID:           pid,
	}
	if len(lines) >= 2 && strings.TrimSpace(lines[1]) != "" {
		var meta PIDLease
		if err := json.Unmarshal([]byte(strings.TrimSpace(lines[1])), &meta); err != nil {
			return PIDLease{}, fmt.Errorf("config: invalid pid lease metadata: %w", err)
		}
		if meta.PID != 0 && meta.PID != pid {
			return PIDLease{}, fmt.Errorf("config: pid lease mismatch (line1=%d, meta=%d)", pid, meta.PID)
		}
		if meta.SchemaVersion > 0 {
			lease.SchemaVersion = meta.SchemaVersion
		}
		lease.StartToken = strings.TrimSpace(meta.StartToken)
	}
	return lease, nil
}

// WritePIDLease probes the current process's start token (falling back gracefully
// if unavailable) and atomically writes the 2-line daemon.pid lease.
func WritePIDLease(path string, pid int) (PIDLease, error) {
	if pid <= 0 {
		return PIDLease{}, fmt.Errorf("config: invalid pid %d", pid)
	}
	token, _ := ProbeProcessStartToken(pid)
	lease := PIDLease{
		SchemaVersion: PIDLeaseSchemaVersion,
		PID:           pid,
		StartToken:    token,
	}
	if err := WriteFileAtomic(path, FormatPIDLease(lease), FilePerm); err != nil {
		return PIDLease{}, err
	}
	return lease, nil
}

// InspectPIDLease inspects path and returns whether the lease owner is dead
// (safe to reclaim), active (fail-closed), or indeterminate (conservative, do
// not delete blindly).
func InspectPIDLease(path string) (LeaseState, PIDLease, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return LeaseStateDead, PIDLease{}, nil
	}
	if err != nil {
		return LeaseStateIndeterminate, PIDLease{}, fmt.Errorf("config: read pid lease %s: %w", path, err)
	}

	lease, err := ParsePIDLease(raw)
	if err != nil {
		return LeaseStateIndeterminate, PIDLease{}, err
	}

	alive, err := processAliveChecker(lease.PID)
	if err != nil {
		return LeaseStateIndeterminate, lease, fmt.Errorf("config: probe pid %d liveness: %w", lease.PID, err)
	}
	if !alive {
		return LeaseStateDead, lease, nil
	}

	// Process with lease.PID is alive. If we have a recorded start_token, verify
	// that the PID was not recycled by an unrelated process.
	if lease.StartToken != "" {
		curToken, pErr := processStartTokenProber(lease.PID)
		if pErr != nil {
			// Cannot verify start time conservatively -> indeterminate.
			return LeaseStateIndeterminate, lease, pErr
		}
		if strings.TrimSpace(curToken) != lease.StartToken {
			// PID was recycled by a different process -> original daemon is dead.
			return LeaseStateDead, lease, nil
		}
	}

	return LeaseStateActive, lease, nil
}
