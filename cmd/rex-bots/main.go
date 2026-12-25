package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/tui"
)

const appVersion = "0.1.0-phase0"

type execFunc func(argv0 string, argv []string, envv []string) error
type runTUIFunc func(model tui.Model, stdin io.Reader, stdout io.Writer) error

type app struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	binaryPath       string
	homeDir          string // Optional override for tests; defaults to config.Resolve().
	socketPath       string // Optional explicit socket override.
	agySummariesDB   string // Optional override for agy conversation_summaries.db path (tests).
	autostart        bool   // Automatically start background daemon when needed (default true).
	autostartTimeout time.Duration
	downWaitTimeout  time.Duration
	rpcTimeout       time.Duration
	now              func() time.Time
	execFn           execFunc
	runTUIFn         runTUIFunc
	reloadRexFn      rexReloadFunc
	spawnDaemonFn    spawnDaemonFunc
	inspectPIDFn     inspectPIDFunc
	signalPIDFn      signalPIDFunc
	workspaceFn      ensureWorkspaceFunc
	focusBlockFn     focusBlockFunc
	doctorLookPathFn func(string) (string, error)
	doctorVersionFn  func(context.Context, string) string
}

func newDefaultApp() *app {
	binPath, _ := os.Executable()
	if binPath == "" && len(os.Args) > 0 {
		binPath = os.Args[0]
	}
	return &app{
		stdin:       os.Stdin,
		stdout:      os.Stdout,
		stderr:      os.Stderr,
		binaryPath:  binPath,
		autostart:   true,
		rpcTimeout:  30 * time.Second,
		now:         time.Now,
		execFn:      defaultExec,
		runTUIFn:    defaultRunTUI,
		reloadRexFn: defaultRexReload,
	}
}

func main() {
	os.Exit(newDefaultApp().run(os.Args[1:]))
}

func (a *app) run(args []string) int {
	if len(args) == 0 {
		a.printUsage(a.stderr)
		return 2
	}

	// Support global flags before subcommand: --home <dir>, --socket <path>, -h/--help
	for len(args) > 0 {
		switch {
		case args[0] == "--home" && len(args) >= 2:
			a.homeDir = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--home="):
			a.homeDir = strings.TrimPrefix(args[0], "--home=")
			args = args[1:]
		case args[0] == "--socket" && len(args) >= 2:
			a.socketPath = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--socket="):
			a.socketPath = strings.TrimPrefix(args[0], "--socket=")
			args = args[1:]
		case args[0] == "--autostart":
			a.autostart = true
			args = args[1:]
		case strings.HasPrefix(args[0], "--autostart="):
			v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(args[0], "--autostart=")))
			a.autostart = (v == "1" || v == "true" || v == "yes")
			args = args[1:]
		case args[0] == "-h" || args[0] == "--help" || args[0] == "help":
			a.printUsage(a.stdout)
			return 0
		case args[0] == "-v" || args[0] == "--version" || args[0] == "version":
			fmt.Fprintf(a.stdout, "rex-bots %s\n", appVersion)
			return 0
		default:
			goto dispatch
		}
	}

dispatch:
	if len(args) == 0 {
		a.printUsage(a.stderr)
		return 2
	}

	sub := args[0]
	rest := args[1:]

	var err error
	switch sub {
	case "init":
		err = a.cmdInit(rest)
	case "guard-hook":
		// guard-hook must always exit 0 after emitting explicit JSON to stdout.
		return a.cmdGuardHook(rest)
	case "inbox":
		err = a.cmdInbox(rest)
	case "decide":
		err = a.cmdDecide(rest)
	case "step-in":
		err = a.cmdStepIn(rest)
	case "hand-back":
		err = a.cmdHandBack(rest)
	case "review":
		err = a.cmdReview(rest)
	case "chief-ctl":
		err = a.cmdChiefCtl(rest)
	case "channel":
		err = a.cmdChannel(rest)
	case "daemon":
		err = a.cmdDaemon(rest)
	case "ui":
		err = a.cmdUI(rest)
	case "chief":
		err = a.cmdChief(rest)
	case "rex":
		err = a.cmdRex(rest)
	case "up", "start":
		err = a.cmdUp(rest)
	case "down", "stop":
		err = a.cmdDown(rest)
	case "status":
		err = a.cmdStatus(rest)
	case "doctor":
		err = a.cmdDoctor(rest)
	default:
		fmt.Fprintf(a.stderr, "rex-bots: unknown command %q\n\n", sub)
		a.printUsage(a.stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(a.stderr, "rex-bots %s: %v\n", sub, err)
		return 1
	}
	return 0
}

func (a *app) printUsage(w io.Writer) {
	fmt.Fprintf(w, `rex-bots %s — Local-first low-attention-tax coding chief & worker orchestrator

Usage:
  rex-bots [--home <dir>] [--socket <path>] [--autostart=true|false] <command> [flags]

Commands:
  up (start)  Initialize home, auto-start background daemon, and set up bots Rex workspace
  down (stop) Gracefully stop the background rex-bots daemon
  status      Inspect daemon status, active workers, Needs You count, and bots session
  doctor      Probe installed agent CLIs (agy, claude, codex, gemini, opencode) and tools (rex, leaf, git)
  init        Initialize REX_BOTS_HOME, state.sqlite, chief-home (zero global config pollution)
  rex         Install, uninstall, or inspect the Rex Lua plugin (install|uninstall|status)
  daemon      Run rex-bots headless daemon in foreground (store, worktree, agy acp, rexbridge, ipc)
  ui          Launch L2 Bubble Tea dashboard TUI in the bots Rex session
  chief       Launch or resume Chief interactive agy TUI inside isolated chief-home
  inbox       Show pending Needs You items (supports --json for rex.ui.pick)
  decide      Resolve a Needs You item (approve, deny, option, reply, snooze, dismiss)
  step-in     Close ACP handle and open interactive agy takeover pane in bots session
  hand-back   Return a human-taken-over dispatch back to daemon management
  review      Open leaf review or leaf plan for a dispatch/item
  chief-ctl   Chief control plane CLI (space, state, item, dispatch, watch, policy, cron, inbox, history)
  channel     Inspect or diagnose attention channels (status|doctor|test)
  guard-hook  Deterministic PreToolUse hook evaluator (reads stdin, emits strict JSON)
  version     Print version
`, appVersion)
}

func (a *app) resolvePaths() (*config.Paths, error) {
	if strings.TrimSpace(a.homeDir) != "" {
		return config.FromHome(a.homeDir)
	}
	return config.Resolve()
}

func (a *app) resolveSocketPath() (string, error) {
	if strings.TrimSpace(a.socketPath) != "" {
		return a.socketPath, nil
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return "", err
	}
	return paths.SafeSocketPath()
}

func (a *app) dialClient(ctx context.Context) (*ipc.Client, error) {
	return a.dialClientWithAutostart(ctx, a.autostart)
}

func (a *app) dialClientWithAutostart(ctx context.Context, autostart bool) (*ipc.Client, error) {
	if autostart {
		if _, err := a.ensureDaemonRunning(ctx); err != nil {
			return nil, err
		}
	}
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return nil, err
	}
	return ipc.Dial(ctx, sockPath)
}

func (a *app) registerAutostartFlag(fs *flag.FlagSet) *bool {
	return fs.Bool("autostart", a.autostart, "Automatically start background daemon if not running")
}

func (a *app) timeout() time.Duration {
	if a.rpcTimeout > 0 {
		return a.rpcTimeout
	}
	return 30 * time.Second
}

func (a *app) currentTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *app) writeJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *app) executablePath() string {
	if strings.TrimSpace(a.binaryPath) != "" {
		if abs, err := filepath.Abs(a.binaryPath); err == nil {
			return abs
		}
		return a.binaryPath
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "rex-bots"
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseFlagsInterspersed parses flags even when positional arguments appear
// before or between flags (e.g. `decide itm_1 --approve --json`).
func parseFlagsInterspersed(fs *flag.FlagSet, args []string) error {
	boolFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			boolFlags[f.Name] = true
		}
	})

	var flagsPart []string
	var posPart []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posPart = append(posPart, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			name := strings.TrimLeft(arg, "-")
			if name == "" {
				posPart = append(posPart, arg)
				continue
			}
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				flagsPart = append(flagsPart, arg)
				continue
			}
			flagsPart = append(flagsPart, arg)
			if !boolFlags[name] && name != "h" && name != "help" && i+1 < len(args) {
				i++
				flagsPart = append(flagsPart, args[i])
			}
			continue
		}
		posPart = append(posPart, arg)
	}

	reordered := make([]string, 0, len(flagsPart)+len(posPart))
	reordered = append(reordered, flagsPart...)
	reordered = append(reordered, posPart...)
	return fs.Parse(reordered)
}

// stringSliceFlag collects repeatable string flags (e.g. --repo a --repo b).
type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if t := strings.TrimSpace(part); t != "" {
			*s = append(*s, t)
		}
	}
	return nil
}

func defaultRunTUI(model tui.Model, stdin io.Reader, stdout io.Writer) error {
	p := tea.NewProgram(
		model,
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
		tea.WithInput(stdin),
		tea.WithOutput(stdout),
	)
	_, err := p.Run()
	return err
}
