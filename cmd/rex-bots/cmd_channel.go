package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"rex-bots/internal/imessage"
	"rex-bots/internal/ipc"
)

const channelProbeTimeout = 1 * time.Second

func (a *app) cmdChannel(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(a.stdout, `Usage: rex-bots channel <status|doctor|test> [flags] [--json]

Subcommands:
  status  Show configured attention channel status (read-only; never autostart daemon)
  doctor  Run strictly read-only diagnostics (FDA / chat.db / osascript) without sending messages
  test    Validate outbound channel delivery (defaults to --dry-run=true; never autostart on dry-run)`)
		if len(args) == 0 {
			return errors.New("channel subcommand required: status|doctor|test")
		}
		return nil
	}

	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		return a.cmdChannelStatus(rest)
	case "doctor":
		return a.cmdChannelDoctor(rest)
	case "test":
		return a.cmdChannelTest(rest)
	default:
		return fmt.Errorf("unknown channel subcommand %q (expected status|doctor|test)", sub)
	}
}

// dialRunningDaemonOnly connects to an already-running daemon socket with a short
// timeout and NEVER spawns/autostarts a background daemon.
func (a *app) dialRunningDaemonOnly(ctx context.Context) (*ipc.Client, error) {
	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, channelProbeTimeout)
	defer cancel()
	return ipc.Dial(probeCtx, sockPath)
}

func (a *app) cmdChannelStatus(args []string) error {
	fs := newFlagSet("channel status", a.stderr)
	channelName := fs.String("channel", "", "Optional filter channel name (e.g. imessage)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	// Probe already-running daemon strictly read-only (never autostart).
	if client, err := a.dialRunningDaemonOnly(ctx); err == nil {
		defer client.Close()
		res, rpcErr := client.ChannelStatus(ctx, ipc.ChannelStatusParams{
			Channel: strings.TrimSpace(*channelName),
		})
		if rpcErr == nil {
			if *asJSON {
				return a.writeJSON(res)
			}
			if len(res.Channels) == 0 {
				fmt.Fprintln(a.stdout, "No channels configured.")
				return nil
			}
			for _, ch := range res.Channels {
				fmt.Fprintf(a.stdout, "%s\tenabled=%v\thealthy=%v\tpending=%d\t%s\n",
					ch.Channel, ch.Enabled, ch.Healthy, ch.PendingOut, ch.Detail)
			}
			return nil
		}
	}

	// Offline fallback: inspect local config.json strictly read-only.
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	rtCfg, err := paths.LoadRuntimeConfig()
	if err != nil {
		return err
	}
	filter := strings.ToLower(strings.TrimSpace(*channelName))
	var entries []ipc.ChannelStatusEntry
	if filter == "" || filter == "imessage" {
		entries = append(entries, ipc.ChannelStatusEntry{
			Channel: "imessage",
			Enabled: rtCfg.IMessage.Enabled,
			Healthy: rtCfg.IMessage.Enabled && rtCfg.IMessage.SelfHandle != "",
			Detail:  fmt.Sprintf("daemon offline; config check (idle_threshold=%ds)", rtCfg.IMessage.IdleThresholdSec),
		})
	}
	res := &ipc.ChannelStatusResult{Channels: entries}
	if *asJSON {
		return a.writeJSON(res)
	}
	if len(res.Channels) == 0 {
		fmt.Fprintln(a.stdout, "No matching channels configured.")
		return nil
	}
	for _, ch := range res.Channels {
		fmt.Fprintf(a.stdout, "%s\tenabled=%v\thealthy=%v\t%s\n", ch.Channel, ch.Enabled, ch.Healthy, ch.Detail)
	}
	return nil
}

func (a *app) cmdChannelDoctor(args []string) error {
	fs := newFlagSet("channel doctor", a.stderr)
	channelName := fs.String("channel", "imessage", "Channel name to diagnose (default: imessage)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	chName := strings.ToLower(strings.TrimSpace(*channelName))
	if chName != "imessage" {
		return fmt.Errorf("unsupported channel %q (supported: imessage)", chName)
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	rtCfg, err := paths.LoadRuntimeConfig()
	if err != nil {
		return err
	}

	var rep imessage.DoctorReport
	if strings.TrimSpace(rtCfg.IMessage.SelfHandle) == "" {
		rep = imessage.DoctorReport{
			Channel: "imessage",
			Ready:   false,
			Checks: []imessage.DoctorCheck{
				{
					Name:   "self_handle",
					OK:     false,
					Detail: fmt.Sprintf("imessage.self_handle not configured in %s", paths.ConfigJSON),
				},
			},
		}
	} else {
		chatDB, dbErr := rtCfg.IMessage.ResolvedChatDBPath()
		if dbErr != nil {
			return dbErr
		}
		adapter, aErr := imessage.NewAdapter(imessage.Config{
			SelfHandle: rtCfg.IMessage.SelfHandle,
			ChatDBPath: chatDB,
		})
		if aErr != nil {
			return aErr
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		rep = adapter.Doctor(ctx)
	}

	if *asJSON {
		return a.writeJSON(rep)
	}
	fmt.Fprintf(a.stdout, "Channel %s doctor: ready=%v\n", rep.Channel, rep.Ready)
	for _, c := range rep.Checks {
		mark := "OK"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(a.stdout, "  [%s] %s: %s\n", mark, c.Name, c.Detail)
	}
	return nil
}

func (a *app) cmdChannelTest(args []string) error {
	fs := newFlagSet("channel test", a.stderr)
	channelName := fs.String("channel", "imessage", "Channel name to test (default: imessage)")
	msg := fs.String("message", "rex-bots channel connectivity check", "Test message body")
	dryRun := fs.Bool("dry-run", true, "Dry-run validation without sending a real message (default true)")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	chName := strings.ToLower(strings.TrimSpace(*channelName))
	if chName != "imessage" {
		return fmt.Errorf("unsupported channel %q (supported: imessage)", chName)
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	// Dry-run mode NEVER autostarts a background daemon; only probe an already-running one.
	var (
		client *ipc.Client
		err    error
	)
	if *dryRun {
		client, err = a.dialRunningDaemonOnly(ctx)
	} else {
		client, err = a.dialClientWithAutostart(ctx, *autostart)
	}
	if err == nil {
		defer client.Close()
		res, rpcErr := client.ChannelTest(ctx, ipc.ChannelTestParams{
			Channel: chName,
			Message: strings.TrimSpace(*msg),
			DryRun:  *dryRun,
		})
		if rpcErr == nil {
			if *asJSON {
				return a.writeJSON(res)
			}
			fmt.Fprintf(a.stdout, "Channel %s test ok=%v dry_run=%v: %s\n", chName, res.OK, res.DryRun, res.Detail)
			return nil
		}
		if !*dryRun {
			return rpcErr
		}
	} else if !*dryRun {
		return err
	}

	// Safe offline dry-run check: never sends any real message and never starts a daemon.
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	rtCfg, err := paths.LoadRuntimeConfig()
	if err != nil {
		return err
	}
	if strings.TrimSpace(rtCfg.IMessage.SelfHandle) == "" {
		res := &ipc.ChannelTestResult{
			OK:     false,
			DryRun: true,
			Detail: fmt.Sprintf("imessage.self_handle is not configured in %s", paths.ConfigJSON),
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Channel imessage dry-run: %s\n", res.Detail)
		return nil
	}
	chatDB, err := rtCfg.IMessage.ResolvedChatDBPath()
	if err != nil {
		return err
	}
	adapter, err := imessage.NewAdapter(imessage.Config{
		SelfHandle: rtCfg.IMessage.SelfHandle,
		ChatDBPath: chatDB,
	})
	if err != nil {
		return err
	}
	rep := adapter.Doctor(ctx)
	formatted := adapter.FormatOutboundBody(*msg)
	res := &ipc.ChannelTestResult{
		OK:     rep.Ready,
		DryRun: true,
		Detail: fmt.Sprintf("dry-run verified (ready=%v, formatted_len=%d)", rep.Ready, len(formatted)),
	}
	if *asJSON {
		return a.writeJSON(res)
	}
	fmt.Fprintf(a.stdout, "Channel imessage test ok=%v dry_run=true: %s\n", res.OK, res.Detail)
	return nil
}
