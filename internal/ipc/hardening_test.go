package ipc

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"rex-bots/internal/config"
	"rex-bots/internal/store"
)

func TestMapError_ContextConflictRichPayload(t *testing.T) {
	conflictErr := &ContextConflictError{
		Conflict: SpaceContextConflict{
			CurrentRevision: 7,
			CurrentSections: []SectionPatch{
				{Heading: "3. Decided (Locked)", Content: "- Use SQLite"},
				{Heading: "4. Current State", Content: "- In progress"},
			},
			NextStep: "Re-apply your section patches against expected_revision=7.",
		},
	}

	if !errors.Is(conflictErr, store.ErrVersionConflict) {
		t.Fatalf("ContextConflictError must unwrap to store.ErrVersionConflict")
	}

	rpcErr := MapError(conflictErr)
	if rpcErr.Code != CodeConflict {
		t.Fatalf("rpcErr.Code=%d want=%d", rpcErr.Code, CodeConflict)
	}
	if len(rpcErr.Data) == 0 {
		t.Fatalf("expected non-empty rpcErr.Data")
	}
	var decoded SpaceContextConflict
	if err := json.Unmarshal(rpcErr.Data, &decoded); err != nil {
		t.Fatalf("unmarshal rpcErr.Data: %v", err)
	}
	if decoded.CurrentRevision != 7 || len(decoded.CurrentSections) != 2 || decoded.NextStep == "" {
		t.Fatalf("unexpected decoded conflict payload: %+v", decoded)
	}
}

func TestCleanStaleSocketWithPID_LeaseStates(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "rbsock-")
	if err != nil {
		t.Fatalf("os.MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "daemon.sock")
	pidPath := filepath.Join(dir, "daemon.pid")

	createStaleSocket := func() {
		t.Helper()
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		if uln, ok := ln.(*net.UnixListener); ok {
			uln.SetUnlinkOnClose(false)
		}
		if err := ln.Close(); err != nil {
			t.Fatalf("close unix listener: %v", err)
		}
	}

	createStaleSocket()

	// 1. Active PID lease owned by another live process -> refuse to delete stale socket file.
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = sleeper.Process.Kill()
		_ = sleeper.Wait()
	})
	if _, err := config.WritePIDLease(pidPath, sleeper.Process.Pid); err != nil {
		t.Fatalf("WritePIDLease other pid: %v", err)
	}
	err = cleanStaleSocketWithPID(sockPath, pidPath)
	if !errors.Is(err, ErrSocketInUse) {
		t.Fatalf("active other-process lease: expected ErrSocketInUse, got %v", err)
	}
	if _, statErr := os.Stat(sockPath); statErr != nil {
		t.Fatalf("active lease must not delete socket file: %v", statErr)
	}

	// 2. Indeterminate (corrupt) PID lease -> fail conservatively, do not delete socket.
	if err := os.WriteFile(pidPath, []byte("corrupt-pid\n"), 0o600); err != nil {
		t.Fatalf("write corrupt pid: %v", err)
	}
	err = cleanStaleSocketWithPID(sockPath, pidPath)
	if err == nil {
		t.Fatalf("indeterminate lease: expected error")
	}
	if _, statErr := os.Stat(sockPath); statErr != nil {
		t.Fatalf("indeterminate lease must not delete socket file: %v", statErr)
	}

	// 3. Active PID lease owned by current process (os.Getpid()) -> permitted to reclaim stale socket.
	if _, err := config.WritePIDLease(pidPath, os.Getpid()); err != nil {
		t.Fatalf("WritePIDLease self pid: %v", err)
	}
	if err := cleanStaleSocketWithPID(sockPath, pidPath); err != nil {
		t.Fatalf("self lease: expected clean reclaim, got %v", err)
	}
	if _, statErr := os.Stat(sockPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("self lease should remove stale socket, statErr=%v", statErr)
	}

	// 4. Dead PID lease (non-existent PID) -> safe to reclaim stale socket.
	createStaleSocket()
	deadLease := config.PIDLease{
		SchemaVersion: config.PIDLeaseSchemaVersion,
		PID:           99999999,
		StartToken:    "Mon Jan  1 00:00:00 2020",
	}
	if err := os.WriteFile(pidPath, config.FormatPIDLease(deadLease), 0o600); err != nil {
		t.Fatalf("write dead pid: %v", err)
	}
	if err := cleanStaleSocketWithPID(sockPath, pidPath); err != nil {
		t.Fatalf("dead lease: expected clean reclaim, got %v", err)
	}
	if _, statErr := os.Stat(sockPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dead lease should remove stale socket, statErr=%v", statErr)
	}
}
