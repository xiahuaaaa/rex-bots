package main

import (
	"context"
	"io"
	"strings"

	"rex-bots/internal/tui"
)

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
	})

	runner := a.runTUIFn
	if runner == nil {
		runner = defaultRunTUI
	}
	return runner(model, a.stdin, a.stdout)
}
