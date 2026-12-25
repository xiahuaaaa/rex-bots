package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/config"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/tui"
)

// TestHelperDaemonProcess runs a real isolated rex-bots daemon when invoked with
// GO_WANT_TEST_DAEMON=1, allowing lifecycle tests to exercise real Setsid
// background spawning, 0600 daemon.log, daemon.pid, IPC readiness, and SIGTERM
// shutdown without needing a pre-built external binary.
func TestHelperDaemonProcess(t *testing.T) {
	if os.Getenv("GO_WANT_TEST_DAEMON") != "1" {
		return
	}
	home := os.Getenv("TEST_DAEMON_HOME")
	sock := os.Getenv("TEST_DAEMON_SOCK")
	if home == "" || sock == "" {
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := &app{
		stdin:      os.Stdin,
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		binaryPath: os.Args[0],
		homeDir:    home,
		socketPath: sock,
		rpcTimeout: 10 * time.Second,
		now:        time.Now,
	}
	if err := a.runDaemon(ctx, daemonOptions{
		NoObserver: true,
		DryRunRex:  true,
	}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func testDaemonSpawner(t *testing.T, pids *[]int) spawnDaemonFunc {
	t.Helper()
	return func(paths *config.Paths, sockPath, logPath string) (spawnedDaemon, error) {
		if err := config.EnsureDir(filepath.Dir(logPath), config.DirPerm); err != nil {
			return spawnedDaemon{}, err
		}
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, config.FilePerm)
		if err != nil {
			return spawnedDaemon{}, err
		}
		_ = logFile.Chmod(config.FilePerm)

		devNull, err := os.Open(os.DevNull)
		if err != nil {
			_ = logFile.Close()
			return spawnedDaemon{}, err
		}

		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperDaemonProcess$")
		cmd.Stdin = devNull
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = mergeEnv(os.Environ(), map[string]string{
			"GO_WANT_TEST_DAEMON": "1",
			"TEST_DAEMON_HOME":    paths.Home,
			"TEST_DAEMON_SOCK":    sockPath,
			config.EnvHome:        paths.Home,
		})
		startErr := cmd.Start()
		_ = devNull.Close()
		_ = logFile.Close()
		if startErr != nil {
			return spawnedDaemon{}, startErr
		}
		if pids != nil {
			*pids = append(*pids, cmd.Process.Pid)
		}
		exitCh := make(chan error, 1)
		go func() {
			exitCh <- cmd.Wait()
		}()
		return spawnedDaemon{pid: cmd.Process.Pid, exitCh: exitCh}, nil
	}
}

func cleanupPIDs(t *testing.T, pids *[]int) {
	t.Helper()
	t.Cleanup(func() {
		for _, pid := range *pids {
			if pid > 1 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				_ = syscall.Kill(pid, syscall.SIGTERM)
				time.Sleep(100 * time.Millisecond)
				if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
}

func makeShortTempSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "rblife-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

func TestLifecycle_UpStatusDownWithRealBackgroundDaemon(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")
	sockPath := makeShortTempSock(t)
	var spawnedPIDs []int
	cleanupPIDs(t, &spawnedPIDs)

	spawner := testDaemonSpawner(t, &spawnedPIDs)
	var capturedWSOpts rexbridge.BotsWorkspaceOptions
	wsCalls := 0
	mockWS := func(_ context.Context, opts rexbridge.BotsWorkspaceOptions, dryRun bool) (rexbridge.BotsWorkspaceResult, error) {
		wsCalls++
		capturedWSOpts = opts
		return rexbridge.BotsWorkspaceResult{
			SessionID:    "sess_bots_1",
			SessionLabel: "bots",
			WindowID:     "win_1",
			BoardBlockID: "blk_board",
			ChiefBlockID: "blk_chief",
			Created:      wsCalls == 1,
			DryRun:       dryRun,
		}, nil
	}

	// 1. status must NOT trigger autostart when daemon is stopped.
	aSt0, outSt0, errSt0 := newTestApp(t, home, sockPath, "")
	aSt0.autostart = true
	aSt0.spawnDaemonFn = spawner
	if code := aSt0.run([]string{"status", "--no-rex", "--json"}); code != 0 {
		t.Fatalf("status stopped failed exit=%d stderr=%s", code, errSt0.String())
	}
	var st0 statusResult
	if err := json.Unmarshal(outSt0.Bytes(), &st0); err != nil {
		t.Fatal(err)
	}
	if st0.Running || len(spawnedPIDs) != 0 {
		t.Fatalf("status must not start daemon: st=%+v spawned=%v", st0, spawnedPIDs)
	}

	// 2. inbox --autostart=false must fail without spawning daemon.
	aNoAuto, _, _ := newTestApp(t, home, sockPath, "")
	aNoAuto.autostart = true
	aNoAuto.spawnDaemonFn = spawner
	if code := aNoAuto.run([]string{"inbox", "--autostart=false", "--json"}); code == 0 {
		t.Fatalf("expected inbox --autostart=false to fail when daemon is stopped")
	}
	if len(spawnedPIDs) != 0 {
		t.Fatalf("inbox --autostart=false must not spawn daemon")
	}

	// 3. `up --json` starts background daemon + configures bots workspace.
	aUp1, outUp1, errUp1 := newTestApp(t, home, sockPath, "")
	aUp1.autostart = true
	aUp1.spawnDaemonFn = spawner
	aUp1.workspaceFn = mockWS
	if code := aUp1.run([]string{"up", "--bin", "/usr/local/bin/rex-bots", "--json"}); code != 0 {
		t.Fatalf("up failed exit=%d stderr=%s", code, errUp1.String())
	}
	var up1 upResult
	if err := json.Unmarshal(outUp1.Bytes(), &up1); err != nil {
		t.Fatalf("decode up1: %v (%s)", err, outUp1.String())
	}
	if !up1.Daemon.Started || up1.Daemon.PID <= 1 {
		t.Fatalf("expected daemon started with valid pid, got %+v", up1.Daemon)
	}
	if up1.Workspace == nil || !up1.Workspace.Created || up1.Workspace.BoardBlockID != "blk_board" {
		t.Fatalf("unexpected workspace result: %+v", up1.Workspace)
	}
	if capturedWSOpts.Binary != "/usr/local/bin/rex-bots" || capturedWSOpts.Home != home {
		t.Fatalf("unexpected workspace opts: %+v", capturedWSOpts)
	}

	// Verify daemon.log exists with 0600 perms.
	logInfo, err := os.Stat(filepath.Join(home, daemonLogFileName))
	if err != nil {
		t.Fatalf("expected daemon.log to exist: %v", err)
	}
	if perm := logInfo.Mode().Perm(); perm != config.FilePerm {
		t.Fatalf("daemon.log perm=%o, want 0600", perm)
	}

	// 4. Second `up` reuses running daemon without spawning another process.
	aUp2, outUp2, errUp2 := newTestApp(t, home, sockPath, "")
	aUp2.autostart = true
	aUp2.spawnDaemonFn = spawner
	aUp2.workspaceFn = mockWS
	if code := aUp2.run([]string{"start", "--json"}); code != 0 {
		t.Fatalf("second up (start alias) failed exit=%d stderr=%s", code, errUp2.String())
	}
	var up2 upResult
	if err := json.Unmarshal(outUp2.Bytes(), &up2); err != nil {
		t.Fatal(err)
	}
	if !up2.Daemon.AlreadyRunning || up2.Daemon.Started || len(spawnedPIDs) != 1 {
		t.Fatalf("expected reuse of single running daemon, got up2=%+v spawned=%v", up2, spawnedPIDs)
	}

	// 5. `status --no-rex --json` reports running=true with matching PID and max_slots=4.
	aSt1, outSt1, errSt1 := newTestApp(t, home, sockPath, "")
	if code := aSt1.run([]string{"status", "--no-rex", "--json"}); code != 0 {
		t.Fatalf("status running failed exit=%d stderr=%s", code, errSt1.String())
	}
	var st1 statusResult
	if err := json.Unmarshal(outSt1.Bytes(), &st1); err != nil {
		t.Fatal(err)
	}
	if !st1.Running || st1.PID != up1.Daemon.PID || st1.MaxSlots != 4 {
		t.Fatalf("unexpected running status: %+v", st1)
	}

	// 6. `down --json` verifies PID via ps and cleanly stops daemon.
	aDown1, outDown1, errDown1 := newTestApp(t, home, sockPath, "")
	if code := aDown1.run([]string{"down", "--json"}); code != 0 {
		t.Fatalf("down failed exit=%d stderr=%s", code, errDown1.String())
	}
	var dn1 downResult
	if err := json.Unmarshal(outDown1.Bytes(), &dn1); err != nil {
		t.Fatal(err)
	}
	if !dn1.Stopped || dn1.PID != up1.Daemon.PID {
		t.Fatalf("unexpected down result: %+v", dn1)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected daemon.pid removed after down, err=%v", err)
	}

	// 7. Second `stop` (alias for down) is idempotent.
	aDown2, outDown2, errDown2 := newTestApp(t, home, sockPath, "")
	if code := aDown2.run([]string{"stop", "--json"}); code != 0 {
		t.Fatalf("second down failed exit=%d stderr=%s", code, errDown2.String())
	}
	var dn2 downResult
	if err := json.Unmarshal(outDown2.Bytes(), &dn2); err != nil || !dn2.AlreadyStopped {
		t.Fatalf("expected already_stopped=true, got %+v err=%v", dn2, err)
	}
}

func TestAutostartOnDemandFromInboxAndUI(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-autostart")
	sockPath := makeShortTempSock(t)
	var spawnedPIDs []int
	cleanupPIDs(t, &spawnedPIDs)

	spawner := testDaemonSpawner(t, &spawnedPIDs)

	// Calling `inbox --json` cold with autostart=true automatically spawns daemon and succeeds.
	aInbox, outInbox, errInbox := newTestApp(t, home, sockPath, "")
	aInbox.autostart = true
	aInbox.spawnDaemonFn = spawner
	if code := aInbox.run([]string{"inbox", "--json"}); code != 0 {
		t.Fatalf("cold inbox with autostart failed exit=%d stderr=%s", code, errInbox.String())
	}
	var inbox inboxOutput
	if err := json.Unmarshal(outInbox.Bytes(), &inbox); err != nil || inbox.MaxSlots != 4 {
		t.Fatalf("unexpected autostarted inbox output: %+v err=%v", inbox, err)
	}
	if len(spawnedPIDs) != 1 {
		t.Fatalf("expected 1 spawned daemon, got %d", len(spawnedPIDs))
	}

	// Calling `ui` reuses the already-running daemon without spawning a second one.
	uiRan := false
	aUI, _, errUI := newTestApp(t, home, sockPath, "")
	aUI.autostart = true
	aUI.spawnDaemonFn = spawner
	aUI.runTUIFn = func(_ tui.Model, _ io.Reader, _ io.Writer) error {
		uiRan = true
		return nil
	}
	if code := aUI.run([]string{"ui", "--no-osc7501"}); code != 0 {
		t.Fatalf("ui with running daemon failed exit=%d stderr=%s", code, errUI.String())
	}
	if !uiRan || len(spawnedPIDs) != 1 {
		t.Fatalf("expected uiRan=true and still 1 daemon, got uiRan=%v spawned=%d", uiRan, len(spawnedPIDs))
	}

	// Cleanly stop via `down`.
	aDown, _, errDown := newTestApp(t, home, sockPath, "")
	if code := aDown.run([]string{"down"}); code != 0 {
		t.Fatalf("down cleanup failed exit=%d stderr=%s", code, errDown.String())
	}
}

func TestAutostartEarlyExitIncludesDaemonLogTail(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-crash")
	sockPath := makeShortTempSock(t)

	a, _, stderr := newTestApp(t, home, sockPath, "")
	a.autostart = true
	a.spawnDaemonFn = func(paths *config.Paths, _ string, logPath string) (spawnedDaemon, error) {
		_ = os.WriteFile(logPath, []byte("booting...\nfatal: simulated startup crash\n"), config.FilePerm)
		ch := make(chan error, 1)
		ch <- errors.New("exit status 1")
		return spawnedDaemon{pid: 99999, exitCh: ch}, nil
	}

	if code := a.run([]string{"inbox", "--json"}); code == 0 {
		t.Fatalf("expected non-zero exit when autostarted daemon crashes")
	}
	if !strings.Contains(stderr.String(), "fatal: simulated startup crash") {
		t.Fatalf("expected daemon.log tail in stderr, got:\n%s", stderr.String())
	}
}

func TestDownRefusesNonRexBotsPIDAndCleansStalePID(t *testing.T) {
	t.Run("refuses_non_rexbots_process", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "rb-pid-guard")
		sockPath := makeShortTempSock(t)
		if err := os.MkdirAll(home, config.DirPerm); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "daemon.pid"), []byte(strconv.Itoa(42424)+"\n"), config.FilePerm); err != nil {
			t.Fatal(err)
		}

		signaledTerm := false
		a, _, stderr := newTestApp(t, home, sockPath, "")
		a.inspectPIDFn = func(pid int) (string, error) {
			return "/usr/sbin/sshd -D", nil
		}
		a.signalPIDFn = func(pid int, sig syscall.Signal) error {
			if sig == syscall.SIGTERM {
				signaledTerm = true
			}
			return nil
		}

		if code := a.run([]string{"down"}); code == 0 {
			t.Fatalf("expected down to refuse signaling unrelated process")
		}
		if signaledTerm {
			t.Fatal("SIGTERM must NOT be sent to a non-rex-bots PID")
		}
		if !strings.Contains(stderr.String(), "refusing to signal pid 42424") {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("cleans_stale_dead_pid", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "rb-pid-stale")
		sockPath := makeShortTempSock(t)
		if err := os.MkdirAll(home, config.DirPerm); err != nil {
			t.Fatal(err)
		}
		pidPath := filepath.Join(home, "daemon.pid")
		if err := os.WriteFile(pidPath, []byte("54321\n"), config.FilePerm); err != nil {
			t.Fatal(err)
		}

		a, out, stderr := newTestApp(t, home, sockPath, "")
		a.signalPIDFn = func(pid int, sig syscall.Signal) error {
			return syscall.ESRCH
		}
		if code := a.run([]string{"down", "--json"}); code != 0 {
			t.Fatalf("down stale pid failed exit=%d stderr=%s", code, stderr.String())
		}
		var res downResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || !res.AlreadyStopped {
			t.Fatalf("expected already_stopped=true, got %+v err=%v", res, err)
		}
		if _, err := os.Stat(pidPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale daemon.pid cleaned up, err=%v", err)
		}
	})

	t.Run("isRexBotsDaemonCommand_strict_subcommand_matching", func(t *testing.T) {
		if !isRexBotsDaemonCommand("/Users/tester/.local/bin/rex-bots --home /tmp/h daemon --no-observer") {
			t.Fatal("expected valid daemon command to match")
		}
		if isRexBotsDaemonCommand("/Users/tester/.local/bin/rex-bots --home /tmp/daemon chief") {
			t.Fatal("must not match chief subcommand even if home path contains 'daemon'")
		}
		if isRexBotsDaemonCommand("/Users/tester/.local/bin/rex-bots ui") {
			t.Fatal("must not match ui subcommand")
		}
		if isRexBotsDaemonCommand("/usr/sbin/sshd -D") {
			t.Fatal("must not match unrelated process")
		}
	})

	t.Run("up_dry_run_does_not_spawn", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "rb-up-dry")
		sockPath := makeShortTempSock(t)
		spawned := false
		a, out, stderr := newTestApp(t, home, sockPath, "")
		a.spawnDaemonFn = func(*config.Paths, string, string) (spawnedDaemon, error) {
			spawned = true
			return spawnedDaemon{}, errors.New("should not spawn")
		}
		if code := a.run([]string{"up", "--dry-run", "--json"}); code != 0 {
			t.Fatalf("up --dry-run failed exit=%d stderr=%s", code, stderr.String())
		}
		if spawned {
			t.Fatal("up --dry-run must not spawn daemon")
		}
		var res upResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil || !res.DryRun || res.Workspace == nil || !res.Workspace.DryRun {
			t.Fatalf("unexpected dry-run up result: %+v err=%v", res, err)
		}
	})
}

func TestCmdUI_OpenChiefCallbackWiring(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-ui-chief")
	sockPath := makeShortTempSock(t)

	// Start a real isolated background daemon so autostart=true succeeds without mocking IPC.
	var spawnedPIDs []int
	cleanupPIDs(t, &spawnedPIDs)
	spawner := testDaemonSpawner(t, &spawnedPIDs)

	var (
		gotWSOpts      rexbridge.BotsWorkspaceOptions
		focusedSession string
		focusedBlock   string
		focusCalls     int
		wsCreated      = true
		wsChiefBlock   = "blk_chief_42"
	)

	var capturedModel tui.Model
	a, _, stderr := newTestApp(t, home, sockPath, "")
	a.autostart = true
	a.spawnDaemonFn = spawner
	a.workspaceFn = func(_ context.Context, opts rexbridge.BotsWorkspaceOptions, _ bool) (rexbridge.BotsWorkspaceResult, error) {
		gotWSOpts = opts
		return rexbridge.BotsWorkspaceResult{
			SessionID:    "sess_bots_99",
			SessionLabel: "bots",
			WindowID:     "win_1",
			BoardBlockID: "blk_board_1",
			ChiefBlockID: wsChiefBlock,
			Created:      wsCreated,
		}, nil
	}
	a.focusBlockFn = func(_ context.Context, sessionID, blockID string) error {
		focusCalls++
		focusedSession = sessionID
		focusedBlock = blockID
		return nil
	}
	a.runTUIFn = func(m tui.Model, _ io.Reader, _ io.Writer) error {
		capturedModel = m
		return nil
	}

	if code := a.run([]string{"ui", "--no-osc7501"}); code != 0 {
		t.Fatalf("ui exit=%d stderr=%s", code, stderr.String())
	}
	if len(spawnedPIDs) != 1 {
		t.Fatalf("expected daemon autostarted once, got %d", len(spawnedPIDs))
	}

	// Simulate pressing 'c' inside the live Bubble Tea model to ensure + focus Chief pane.
	nextModel, cmd := capturedModel.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	if cmd == nil {
		t.Fatal("expected async tea.Cmd from pressing 'c'")
	}
	msg := cmd()
	updatedModel, _ := nextModel.Update(msg)

	if gotWSOpts.Home != home || gotWSOpts.ChiefHome != filepath.Join(home, "chief-home") {
		t.Fatalf("unexpected BotsWorkspaceOptions passed from OpenChief: %+v", gotWSOpts)
	}
	if focusCalls != 1 || focusedSession != "sess_bots_99" || focusedBlock != "blk_chief_42" {
		t.Fatalf("expected FocusBlock(sess_bots_99, blk_chief_42), got calls=%d (%q, %q)", focusCalls, focusedSession, focusedBlock)
	}
	if view := updatedModel.View(); !strings.Contains(view, "Opened and focused Chief pane") {
		t.Fatalf("expected status banner confirming opened & focused Chief pane, view:\n%s", view)
	}

	// Second press when Chief already existed -> Focused Chief pane.
	wsCreated = false
	nextModel2, cmd2 := updatedModel.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	if cmd2 == nil {
		t.Fatal("expected async tea.Cmd on second 'c' press")
	}
	updatedModel2, _ := nextModel2.Update(cmd2())
	if focusCalls != 2 {
		t.Fatalf("expected second FocusBlock call, got %d", focusCalls)
	}
	if view := updatedModel2.View(); !strings.Contains(view, "Focused Chief pane") {
		t.Fatalf("expected status banner 'Focused Chief pane', view:\n%s", view)
	}

	// When ChiefBlockID is empty, FocusBlock is skipped and returns "Chief pane ready".
	wsChiefBlock = ""
	nextModel3, cmd3 := updatedModel2.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	updatedModel3, _ := nextModel3.Update(cmd3())
	if focusCalls != 2 {
		t.Fatalf("FocusBlock must not be called when ChiefBlockID is empty, got %d", focusCalls)
	}
	if view := updatedModel3.View(); !strings.Contains(view, "Chief pane ready") {
		t.Fatalf("expected status banner 'Chief pane ready', view:\n%s", view)
	}

	// Clean up background daemon.
	aDown, _, errDown := newTestApp(t, home, sockPath, "")
	if code := aDown.run([]string{"down"}); code != 0 {
		t.Fatalf("down cleanup failed exit=%d stderr=%s", code, errDown.String())
	}
}
