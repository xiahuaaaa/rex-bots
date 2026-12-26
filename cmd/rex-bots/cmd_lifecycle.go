package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	chiefassets "rex-bots/assets/chief"
	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

const (
	defaultAutostartProbeTimeout = 500 * time.Millisecond
	defaultAutostartWaitTimeout  = 5 * time.Second
	defaultDownWaitTimeout       = 5 * time.Second
	daemonLogFileName            = "daemon.log"
)

type spawnedDaemon struct {
	pid    int
	exitCh <-chan error
}

type spawnDaemonFunc func(paths *config.Paths, sockPath, logPath string) (spawnedDaemon, error)
type inspectPIDFunc func(pid int) (string, error)
type signalPIDFunc func(pid int, sig syscall.Signal) error
type ensureWorkspaceFunc func(ctx context.Context, opts rexbridge.BotsWorkspaceOptions, dryRun bool) (rexbridge.BotsWorkspaceResult, error)

type daemonEnsureResult struct {
	AlreadyRunning bool   `json:"already_running"`
	Started        bool   `json:"started"`
	PID            int    `json:"pid,omitempty"`
	SocketPath     string `json:"socket_path"`
	LogPath        string `json:"log_path"`
}

type upResult struct {
	Home       string                         `json:"home"`
	Daemon     daemonEnsureResult             `json:"daemon"`
	Workspace  *rexbridge.BotsWorkspaceResult `json:"workspace,omitempty"`
	DryRun     bool                           `json:"dry_run,omitempty"`
	Warning    string                         `json:"warning,omitempty"`
}

type downResult struct {
	Stopped        bool   `json:"stopped"`
	AlreadyStopped bool   `json:"already_stopped"`
	PID            int    `json:"pid,omitempty"`
	SocketPath     string `json:"socket_path"`
}

type statusResult struct {
	Running       bool                       `json:"running"`
	PID           int                        `json:"pid,omitempty"`
	Home          string                     `json:"home"`
	SocketPath    string                     `json:"socket_path"`
	LogPath       string                     `json:"log_path"`
	ActiveWorkers int                        `json:"active_workers"`
	MaxSlots      int                        `json:"max_slots"`
	NeedsYouCount int                        `json:"needs_you_count"`
	SpacesCount   int                        `json:"spaces_count"`
	TodayMetrics  *store.DailyMetricsSummary `json:"today_metrics,omitempty"`
	BotsSession   *botsSessionStatus         `json:"bots_session,omitempty"`
}

type botsSessionStatus struct {
	Available    bool   `json:"available"`
	Exists       bool   `json:"exists"`
	SessionID    string `json:"session_id,omitempty"`
	BoardBlockID string `json:"board_block_id,omitempty"`
	ChiefBlockID string `json:"chief_block_id,omitempty"`
	Error        string `json:"error,omitempty"`
}

// ensureRuntimeInitialized idempotently prepares REX_BOTS_HOME directories,
// baseline SOUL.md/MEMORY.md/forgotten.md, chief-home, and state.sqlite.
func (a *app) ensureRuntimeInitialized(ctx context.Context, paths *config.Paths) error {
	if err := config.EnsureDir(paths.Home, config.DirPerm); err != nil {
		return err
	}
	if err := config.EnsureFileAtomic(paths.SoulMD, []byte(chiefassets.DefaultSoulMD()), config.FilePerm); err != nil {
		return err
	}
	if err := paths.Init(); err != nil {
		return err
	}
	if err := prepareChiefHome(paths, a.executablePath()); err != nil {
		return err
	}

	initCtx, cancel := context.WithTimeout(ctx, a.timeout())
	defer cancel()
	st, err := store.Open(initCtx, paths.StateDB)
	if err != nil {
		return fmt.Errorf("init state.sqlite: %w", err)
	}
	if err := st.Close(); err != nil {
		return fmt.Errorf("close state.sqlite: %w", err)
	}
	return nil
}

func probeDaemonSocket(ctx context.Context, sockPath string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, defaultAutostartProbeTimeout)
	defer cancel()
	c, err := ipc.Dial(probeCtx, sockPath)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func readDaemonPIDFile(pidPath string) (int, bool, error) {
	raw, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	firstLine := strings.SplitN(strings.TrimSpace(string(raw)), "\n", 2)[0]
	pid, err := strconv.Atoi(strings.TrimSpace(firstLine))
	if err != nil || pid <= 1 {
		return 0, true, fmt.Errorf("invalid pid in %s: %q", pidPath, strings.TrimSpace(string(raw)))
	}
	return pid, true, nil
}

func (a *app) ensureDaemonRunning(ctx context.Context) (daemonEnsureResult, error) {
	paths, err := a.resolvePaths()
	if err != nil {
		return daemonEnsureResult{}, err
	}
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return daemonEnsureResult{}, err
	}
	logPath := filepath.Join(paths.Home, daemonLogFileName)

	// Fast path: daemon already listening on sockPath.
	if probeDaemonSocket(ctx, sockPath) {
		pid, _, _ := readDaemonPIDFile(paths.DaemonPID)
		return daemonEnsureResult{
			AlreadyRunning: true,
			PID:            pid,
			SocketPath:     sockPath,
			LogPath:        logPath,
		}, nil
	}

	// Idempotently initialize runtime files before spawning daemon.
	if err := a.ensureRuntimeInitialized(ctx, paths); err != nil {
		return daemonEnsureResult{}, err
	}

	// Re-probe after init in case another caller just brought daemon up.
	if probeDaemonSocket(ctx, sockPath) {
		pid, _, _ := readDaemonPIDFile(paths.DaemonPID)
		return daemonEnsureResult{
			AlreadyRunning: true,
			PID:            pid,
			SocketPath:     sockPath,
			LogPath:        logPath,
		}, nil
	}

	spawnFn := a.spawnDaemonFn
	if spawnFn == nil {
		spawnFn = a.defaultSpawnDaemon
	}
	spawned, err := spawnFn(paths, sockPath, logPath)
	if err != nil {
		return daemonEnsureResult{}, err
	}

	waitLimit := a.autostartTimeout
	if waitLimit <= 0 {
		waitLimit = defaultAutostartWaitTimeout
	}
	deadline := time.NewTimer(waitLimit)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		if probeDaemonSocket(ctx, sockPath) {
			pid, _, _ := readDaemonPIDFile(paths.DaemonPID)
			if pid == 0 {
				pid = spawned.pid
			}
			return daemonEnsureResult{
				Started:    true,
				PID:        pid,
				SocketPath: sockPath,
				LogPath:    logPath,
			}, nil
		}

		select {
		case exitErr := <-spawned.exitCh:
			// Handle concurrent autostart race: if a peer won the socket first,
			// our child exits with "daemon already running", so verify socket once more.
			if probeDaemonSocket(ctx, sockPath) {
				pid, _, _ := readDaemonPIDFile(paths.DaemonPID)
				return daemonEnsureResult{
					AlreadyRunning: true,
					PID:            pid,
					SocketPath:     sockPath,
					LogPath:        logPath,
				}, nil
			}
			tail := readLogTail(logPath, 20, 2048)
			if tail != "" {
				return daemonEnsureResult{}, fmt.Errorf("autostart daemon exited early (%v); recent %s:\n%s", exitErr, logPath, tail)
			}
			return daemonEnsureResult{}, fmt.Errorf("autostart daemon exited early (%v); inspect %s", exitErr, logPath)

		case <-deadline.C:
			tail := readLogTail(logPath, 20, 2048)
			if tail != "" {
				return daemonEnsureResult{}, fmt.Errorf("timed out waiting %s for daemon on %s; recent %s:\n%s", waitLimit, sockPath, logPath, tail)
			}
			return daemonEnsureResult{}, fmt.Errorf("timed out waiting %s for daemon on %s (log: %s)", waitLimit, sockPath, logPath)

		case <-ctx.Done():
			return daemonEnsureResult{}, ctx.Err()

		case <-ticker.C:
		}
	}
}

func (a *app) defaultSpawnDaemon(paths *config.Paths, sockPath, logPath string) (spawnedDaemon, error) {
	bin := a.executablePath()
	resolvedBin, err := exec.LookPath(bin)
	if err != nil {
		return spawnedDaemon{}, fmt.Errorf("autostart daemon: resolve binary %q: %w", bin, err)
	}

	if err := config.EnsureDir(filepath.Dir(logPath), config.DirPerm); err != nil {
		return spawnedDaemon{}, fmt.Errorf("autostart daemon: prepare log dir: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, config.FilePerm)
	if err != nil {
		return spawnedDaemon{}, fmt.Errorf("autostart daemon: open %s: %w", logPath, err)
	}
	_ = logFile.Chmod(config.FilePerm)

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		_ = logFile.Close()
		return spawnedDaemon{}, fmt.Errorf("autostart daemon: open %s: %w", os.DevNull, err)
	}

	cmdArgs := []string{"--home", paths.Home}
	if strings.TrimSpace(a.socketPath) != "" {
		cmdArgs = append(cmdArgs, "--socket", sockPath)
	}
	cmdArgs = append(cmdArgs, "daemon")

	cmd := exec.Command(resolvedBin, cmdArgs...)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = mergeEnv(os.Environ(), map[string]string{
		config.EnvHome: paths.Home,
	})

	startErr := cmd.Start()
	_ = devNull.Close()
	_ = logFile.Close()
	if startErr != nil {
		return spawnedDaemon{}, fmt.Errorf("autostart daemon: start %q: %w", resolvedBin, startErr)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	return spawnedDaemon{
		pid:    cmd.Process.Pid,
		exitCh: exitCh,
	}, nil
}

func readLogTail(path string, maxLines, maxBytes int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	if info, err := f.Stat(); err == nil && info.Size() > int64(maxBytes) {
		_, _ = f.Seek(info.Size()-int64(maxBytes), 0)
	}

	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func (a *app) cmdUp(args []string) error {
	fs := newFlagSet("up", a.stderr)
	noWorkspace := fs.Bool("no-workspace", false, "Start daemon only without configuring the Rex 'bots' workspace")
	dryRun := fs.Bool("dry-run", false, "Do not spawn daemon or invoke external rex CLI")
	binFlag := fs.String("bin", "", "Binary path passed to Rex 'bots' workspace panes")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}
	logPath := filepath.Join(paths.Home, daemonLogFileName)

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	res := upResult{
		Home:   paths.Home,
		DryRun: *dryRun,
	}

	if *dryRun {
		running := probeDaemonSocket(ctx, sockPath)
		pid, _, _ := readDaemonPIDFile(paths.DaemonPID)
		res.Daemon = daemonEnsureResult{
			AlreadyRunning: running,
			PID:            pid,
			SocketPath:     sockPath,
			LogPath:        logPath,
		}
	} else {
		if err := a.ensureRuntimeInitialized(ctx, paths); err != nil {
			return err
		}
		dRes, err := a.ensureDaemonRunning(ctx)
		if err != nil {
			return err
		}
		res.Daemon = dRes
	}

	if !*noWorkspace {
		wsBin, _, bErr := resolveRexBinPath(*binFlag, a.executablePath())
		if bErr != nil {
			return bErr
		}
		wsHome := ""
		if strings.TrimSpace(a.homeDir) != "" || strings.TrimSpace(os.Getenv(config.EnvHome)) != "" {
			wsHome = paths.Home
		}
		wsOpts := rexbridge.BotsWorkspaceOptions{
			Binary:    wsBin,
			Home:      wsHome,
			ChiefHome: paths.ChiefHome,
		}
		wsFn := a.workspaceFn
		if wsFn == nil {
			wsFn = defaultEnsureWorkspace
		}
		wsRes, wsErr := wsFn(ctx, wsOpts, *dryRun)
		if wsErr != nil {
			return fmt.Errorf("ensure bots workspace: %w", wsErr)
		}
		res.Workspace = &wsRes
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	if res.DryRun {
		fmt.Fprintf(a.stdout, "[dry-run] rex-bots home: %s (daemon running=%v, socket=%s)\n",
			res.Home, res.Daemon.AlreadyRunning, res.Daemon.SocketPath)
	} else if res.Daemon.Started {
		fmt.Fprintf(a.stdout, "Started rex-bots daemon (pid=%d, socket=%s, log=%s)\n",
			res.Daemon.PID, res.Daemon.SocketPath, res.Daemon.LogPath)
	} else {
		fmt.Fprintf(a.stdout, "rex-bots daemon already running (pid=%d, socket=%s)\n",
			res.Daemon.PID, res.Daemon.SocketPath)
	}
	if res.Workspace != nil {
		verb := "ready"
		if res.Workspace.Created {
			verb = "created"
		}
		fmt.Fprintf(a.stdout, "Rex workspace %q %s (session=%s, board=%s, chief=%s)\n",
			res.Workspace.SessionLabel, verb, res.Workspace.SessionID, res.Workspace.BoardBlockID, res.Workspace.ChiefBlockID)
	}
	return nil
}

func defaultEnsureWorkspace(ctx context.Context, opts rexbridge.BotsWorkspaceOptions, dryRun bool) (rexbridge.BotsWorkspaceResult, error) {
	bridge := rexbridge.NewBridge(rexbridge.BridgeConfig{DryRun: dryRun})
	return bridge.EnsureBotsWorkspace(ctx, opts)
}

func (a *app) cmdDown(args []string) error {
	fs := newFlagSet("down", a.stderr)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}

	pid, exists, pidErr := readDaemonPIDFile(paths.DaemonPID)
	if pidErr != nil {
		return pidErr
	}

	res := downResult{
		SocketPath: sockPath,
	}

	if !exists {
		if probeDaemonSocket(context.Background(), sockPath) {
			return fmt.Errorf("daemon is listening on %s but %s is missing; stop it manually", sockPath, paths.DaemonPID)
		}
		res.AlreadyStopped = true
		return a.writeDownResult(res, *asJSON)
	}

	sigFn := a.signalPIDFn
	if sigFn == nil {
		sigFn = syscall.Kill
	}
	inspectFn := a.inspectPIDFn
	if inspectFn == nil {
		inspectFn = defaultInspectPID
	}

	// Check if PID is still alive.
	if err := sigFn(pid, 0); errors.Is(err, syscall.ESRCH) {
		_ = removePIDIfMatching(paths.DaemonPID, pid)
		res.AlreadyStopped = true
		res.PID = pid
		return a.writeDownResult(res, *asJSON)
	}

	// Safety check: confirm PID actually belongs to a rex-bots daemon before sending SIGTERM.
	cmdLine, err := inspectFn(pid)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			_ = removePIDIfMatching(paths.DaemonPID, pid)
			res.AlreadyStopped = true
			res.PID = pid
			return a.writeDownResult(res, *asJSON)
		}
		return fmt.Errorf("verify daemon pid %d: %w", pid, err)
	}
	if !isRexBotsDaemonCommand(cmdLine) {
		return fmt.Errorf("refusing to signal pid %d (%q): does not look like a rex-bots daemon process (stale %s?)",
			pid, strings.TrimSpace(cmdLine), paths.DaemonPID)
	}

	if err := sigFn(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("send SIGTERM to pid %d: %w", pid, err)
	}

	waitLimit := a.downWaitTimeout
	if waitLimit <= 0 {
		waitLimit = defaultDownWaitTimeout
	}
	deadline := time.Now().Add(waitLimit)
	for {
		if err := sigFn(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon pid %d did not exit within %s after SIGTERM", pid, waitLimit)
		}
		time.Sleep(50 * time.Millisecond)
	}

	_ = removePIDIfMatching(paths.DaemonPID, pid)
	res.Stopped = true
	res.PID = pid
	return a.writeDownResult(res, *asJSON)
}

func (a *app) writeDownResult(res downResult, asJSON bool) error {
	if asJSON {
		return a.writeJSON(res)
	}
	if res.AlreadyStopped {
		fmt.Fprintln(a.stdout, "rex-bots daemon is already stopped.")
		return nil
	}
	fmt.Fprintf(a.stdout, "Stopped rex-bots daemon (pid=%d).\n", res.PID)
	return nil
}

func defaultInspectPID(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return "", syscall.ESRCH
		}
		return "", err
	}
	cmd := strings.TrimSpace(string(out))
	if cmd == "" {
		return "", syscall.ESRCH
	}
	return cmd, nil
}

// isRexBotsDaemonCommand guards against PID reuse by ensuring the process
// command line clearly runs a rex-bots daemon subcommand (or the Go test daemon harness).
func isRexBotsDaemonCommand(cmdLine string) bool {
	fields := strings.Fields(cmdLine)
	if len(fields) == 0 {
		return false
	}
	exeBase := strings.ToLower(filepath.Base(fields[0]))
	// Support Go test helper subprocesses exercising daemon lifecycle in unit tests.
	if strings.HasSuffix(exeBase, ".test") {
		for _, f := range fields[1:] {
			if strings.Contains(f, "TestHelperDaemonProcess") {
				return true
			}
		}
		return false
	}
	if strings.Contains(exeBase, "rex-bots") {
		// Walk past global flags (--home <dir>, --socket <path>, --autostart...) to find subcommand.
		for i := 1; i < len(fields); i++ {
			arg := fields[i]
			switch {
			case arg == "--home" || arg == "--socket":
				i++ // skip value
			case strings.HasPrefix(arg, "--home=") || strings.HasPrefix(arg, "--socket=") || strings.HasPrefix(arg, "--autostart"):
				continue
			case strings.HasPrefix(arg, "-"):
				continue
			default:
				return arg == "daemon"
			}
		}
		return false
	}
	return false
}

func removePIDIfMatching(pidPath string, expectedPID int) error {
	cur, exists, err := readDaemonPIDFile(pidPath)
	if err != nil || !exists || cur != expectedPID {
		return nil
	}
	return os.Remove(pidPath)
}

func (a *app) cmdStatus(args []string) error {
	fs := newFlagSet("status", a.stderr)
	noRex := fs.Bool("no-rex", false, "Skip querying Rex server for 'bots' session status")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}
	logPath := filepath.Join(paths.Home, daemonLogFileName)

	res := statusResult{
		Home:       paths.Home,
		SocketPath: sockPath,
		LogPath:    logPath,
	}

	if pid, exists, pErr := readDaemonPIDFile(paths.DaemonPID); pErr == nil && exists {
		res.PID = pid
	}

	// Never trigger autostart during status inspection.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if c, dErr := ipc.Dial(ctx, sockPath); dErr == nil {
		res.Running = true
		snap, sErr := c.SnapshotGet(ctx, ipc.SnapshotParams{})
		_ = c.Close()
		if sErr == nil && snap != nil {
			res.ActiveWorkers = snap.ActiveSlots
			res.MaxSlots = snap.MaxSlots
			res.SpacesCount = len(snap.Spaces)
			res.TodayMetrics = snap.TodayMetrics
			now := a.currentTime()
			for _, it := range snap.Items {
				if it.Status != store.ItemStatusNeedsYou || it.SeenActed {
					continue
				}
				if it.SnoozedUntil != nil && it.SnoozedUntil.After(now) {
					continue
				}
				res.NeedsYouCount++
			}
		}
	} else {
		// Do not report a stale PID when daemon socket is down.
		res.PID = 0
	}

	if !*noRex {
		res.BotsSession = inspectBotsSessionReadOnly(ctx)
	}

	if *asJSON {
		return a.writeJSON(res)
	}

	state := "stopped"
	if res.Running {
		state = fmt.Sprintf("running (pid=%d)", res.PID)
	}
	fmt.Fprintf(a.stdout, "Daemon       : %s\n", state)
	fmt.Fprintf(a.stdout, "Socket       : %s\n", res.SocketPath)
	fmt.Fprintf(a.stdout, "Log          : %s\n", res.LogPath)
	if res.Running {
		fmt.Fprintf(a.stdout, "Workers      : %d/%d\n", res.ActiveWorkers, res.MaxSlots)
		fmt.Fprintf(a.stdout, "Needs You    : %d\n", res.NeedsYouCount)
		fmt.Fprintf(a.stdout, "Spaces       : %d\n", res.SpacesCount)
	}
	if res.BotsSession != nil {
		if !res.BotsSession.Available {
			fmt.Fprintf(a.stdout, "Rex bots     : unavailable (%s)\n", res.BotsSession.Error)
		} else if !res.BotsSession.Exists {
			fmt.Fprintln(a.stdout, "Rex bots     : not created yet (run `rex-bots up`)")
		} else {
			fmt.Fprintf(a.stdout, "Rex bots     : session=%s (board=%s, chief=%s)\n",
				res.BotsSession.SessionID, emptyDash(res.BotsSession.BoardBlockID), emptyDash(res.BotsSession.ChiefBlockID))
		}
	}
	return nil
}

func inspectBotsSessionReadOnly(ctx context.Context) *botsSessionStatus {
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		return &botsSessionStatus{Available: false, Error: "rex CLI not found"}
	}
	call := func(method string, params string) ([]byte, error) {
		return exec.CommandContext(ctx, rexBin, "--autostart=false", "api", "call", method, params).Output()
	}
	raw, err := call("session.list", "{}")
	if err != nil {
		return &botsSessionStatus{Available: false, Error: "rex server not running"}
	}
	var listRes struct {
		Sessions []rexbridge.SessionInfo `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listRes); err != nil {
		return &botsSessionStatus{Available: false, Error: err.Error()}
	}
	st := &botsSessionStatus{Available: true}
	for _, s := range listRes.Sessions {
		if s.Label == "bots" {
			st.Exists = true
			st.SessionID = s.SessionID
			break
		}
	}
	if !st.Exists {
		return st
	}

	reqBody, _ := json.Marshal(map[string]string{"session_id": st.SessionID})
	if blkRaw, bErr := call("session.list_blocks", string(reqBody)); bErr == nil {
		var blkRes struct {
			Blocks []rexbridge.BlockInfo `json:"blocks"`
		}
		if json.Unmarshal(blkRaw, &blkRes) == nil {
			for _, b := range blkRes.Blocks {
				if b.Placement != "placed" {
					continue
				}
				switch b.Label {
				case rexbridge.BoardBlockLabel:
					st.BoardBlockID = b.BlockID
				case rexbridge.ChiefBlockLabel:
					st.ChiefBlockID = b.BlockID
				}
			}
		}
	}
	return st
}
