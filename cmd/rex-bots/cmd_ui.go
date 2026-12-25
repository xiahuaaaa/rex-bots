package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"rex-bots/internal/config"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/tui"
)

type focusBlockFunc func(ctx context.Context, sessionID, blockID string) error

func defaultFocusBlock(ctx context.Context, sessionID, blockID string) error {
	bridge := rexbridge.NewBridge(rexbridge.BridgeConfig{})
	return bridge.FocusBlock(ctx, sessionID, blockID)
}

func (a *app) cmdUI(args []string) error {
	fs := newFlagSet("ui", a.stderr)
	noOSC7501 := fs.Bool("no-osc7501", false, "Disable OSC 7501 sidebar status emission")
	hostLabel := fs.String("host", "", "Optional host label displayed in the top bar")
	autostart := a.registerAutostartFlag(fs)
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	if *autostart {
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		_, err := a.ensureDaemonRunning(ctx)
		cancel()
		if err != nil {
			return err
		}
	}

	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}

	var statusWriter io.Writer
	if !*noOSC7501 {
		statusWriter = a.stdout
	}

	model := tui.NewModel(tui.Config{
		HostLabel:    strings.TrimSpace(*hostLabel),
		Dial:         tui.DefaultDialer(sockPath),
		StatusWriter: statusWriter,
		Now:          a.now,
		OpenChief:    a.makeOpenChiefHandler(*autostart),
	})

	runner := a.runTUIFn
	if runner == nil {
		runner = defaultRunTUI
	}
	return runner(model, a.stdin, a.stdout)
}

func (a *app) makeOpenChiefHandler(autostart bool) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if autostart {
			if _, err := a.ensureDaemonRunning(ctx); err != nil {
				return "", fmt.Errorf("autostart daemon: %w", err)
			}
		}

		paths, err := a.resolvePaths()
		if err != nil {
			return "", err
		}
		wsBin, _, err := resolveRexBinPath("", a.executablePath())
		if err != nil {
			return "", err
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
		res, err := wsFn(ctx, wsOpts, false)
		if err != nil {
			return "", fmt.Errorf("ensure bots workspace: %w", err)
		}

		if res.SessionID != "" && res.ChiefBlockID != "" {
			focusFn := a.focusBlockFn
			if focusFn == nil {
				focusFn = defaultFocusBlock
			}
			if err := focusFn(ctx, res.SessionID, res.ChiefBlockID); err != nil {
				return "", fmt.Errorf("focus Chief pane: %w", err)
			}
			if res.Created {
				return "Opened and focused Chief pane", nil
			}
			return "Focused Chief pane", nil
		}
		return "Chief pane ready", nil
	}
}
