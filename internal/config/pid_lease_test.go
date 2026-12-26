package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPIDLease_FormatAndParse(t *testing.T) {
	lease := PIDLease{
		SchemaVersion: PIDLeaseSchemaVersion,
		PID:           4242,
		StartToken:    "Sat Dec 26 16:45:51 2026",
	}
	raw := FormatPIDLease(lease)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d: %q", len(lines), string(raw))
	}
	if lines[0] != "4242" {
		t.Fatalf("line 1 must be bare PID, got %q", lines[0])
	}
	if !strings.Contains(lines[1], `"schema_version":1`) || !strings.Contains(lines[1], `"start_token":"Sat Dec 26 16:45:51 2026"`) {
		t.Fatalf("unexpected line 2 JSON: %q", lines[1])
	}

	parsed, err := ParsePIDLease(raw)
	if err != nil {
		t.Fatalf("ParsePIDLease failed: %v", err)
	}
	if parsed != lease {
		t.Fatalf("parsed=%+v want=%+v", parsed, lease)
	}

	// Legacy 1-line PID file backward compatibility.
	legacy, err := ParsePIDLease([]byte("9876\n"))
	if err != nil {
		t.Fatalf("ParsePIDLease legacy failed: %v", err)
	}
	if legacy.PID != 9876 || legacy.StartToken != "" || legacy.SchemaVersion != PIDLeaseSchemaVersion {
		t.Fatalf("unexpected legacy parse: %+v", legacy)
	}

	// Mismatched PID between line 1 and JSON metadata should error.
	if _, err := ParsePIDLease([]byte("1234\n{\"schema_version\":1,\"pid\":5678}\n")); err == nil {
		t.Fatalf("expected mismatch error")
	}
}

func TestPIDLease_InspectStates(t *testing.T) {
	origAlive := processAliveChecker
	origProber := processStartTokenProber
	t.Cleanup(func() {
		processAliveChecker = origAlive
		processStartTokenProber = origProber
	})

	dir := t.TempDir()
	pidPath := filepath.Join(dir, "daemon.pid")

	// Missing file -> dead (safe to reclaim).
	state, _, err := InspectPIDLease(pidPath)
	if err != nil || state != LeaseStateDead {
		t.Fatalf("missing file: state=%s err=%v", state, err)
	}

	// Write a 2-line lease.
	lease := PIDLease{
		SchemaVersion: 1,
		PID:           55555,
		StartToken:    "Mon Jan  1 00:00:00 2026",
	}
	if err := os.WriteFile(pidPath, FormatPIDLease(lease), 0o600); err != nil {
		t.Fatalf("write lease: %v", err)
	}

	// Case 1: process is dead -> LeaseStateDead.
	processAliveChecker = func(pid int) (bool, error) { return false, nil }
	processStartTokenProber = func(pid int) (string, error) { return "", errors.New("not running") }
	state, got, err := InspectPIDLease(pidPath)
	if err != nil || state != LeaseStateDead || got.PID != 55555 {
		t.Fatalf("dead case: state=%s got=%+v err=%v", state, got, err)
	}

	// Case 2: process is alive and start token matches -> LeaseStateActive (fail-closed).
	processAliveChecker = func(pid int) (bool, error) { return true, nil }
	processStartTokenProber = func(pid int) (string, error) { return "Mon Jan  1 00:00:00 2026", nil }
	state, _, err = InspectPIDLease(pidPath)
	if err != nil || state != LeaseStateActive {
		t.Fatalf("active case: state=%s err=%v", state, err)
	}

	// Case 3: PID recycled by a different process (different start token) -> LeaseStateDead.
	processAliveChecker = func(pid int) (bool, error) { return true, nil }
	processStartTokenProber = func(pid int) (string, error) { return "Tue Jan  2 12:34:56 2026", nil }
	state, _, err = InspectPIDLease(pidPath)
	if err != nil || state != LeaseStateDead {
		t.Fatalf("recycled pid case: state=%s err=%v", state, err)
	}

	// Case 4: process is alive, but start token probe fails -> LeaseStateIndeterminate.
	processAliveChecker = func(pid int) (bool, error) { return true, nil }
	processStartTokenProber = func(pid int) (string, error) { return "", errors.New("ps unavailable") }
	state, _, err = InspectPIDLease(pidPath)
	if err == nil || state != LeaseStateIndeterminate {
		t.Fatalf("probe error case: state=%s err=%v", state, err)
	}

	// Case 5: corrupt daemon.pid -> LeaseStateIndeterminate.
	if err := os.WriteFile(pidPath, []byte("not-a-pid\n"), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}
	state, _, err = InspectPIDLease(pidPath)
	if err == nil || state != LeaseStateIndeterminate {
		t.Fatalf("corrupt pid case: state=%s err=%v", state, err)
	}
}

func TestPIDLease_WriteAndInspectCurrentProcess(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "daemon.pid")
	lease, err := WritePIDLease(pidPath, os.Getpid())
	if err != nil {
		t.Fatalf("WritePIDLease: %v", err)
	}
	if lease.PID != os.Getpid() {
		t.Fatalf("lease.PID=%d want=%d", lease.PID, os.Getpid())
	}
	state, got, err := InspectPIDLease(pidPath)
	if err != nil {
		t.Fatalf("InspectPIDLease: %v", err)
	}
	if state != LeaseStateActive || got.PID != os.Getpid() {
		t.Fatalf("expected active for current process, got state=%s lease=%+v", state, got)
	}
}
