package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	chiefassets "rex-bots/assets/chief"
	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/harness"
	"rex-bots/internal/harness/agyacp"
	"rex-bots/internal/harness/claude"
	"rex-bots/internal/harness/codex"
	"rex-bots/internal/harness/gemini"
	"rex-bots/internal/harness/opencode"
	"rex-bots/internal/imessage"
	"rex-bots/internal/ipc"
	"rex-bots/internal/orchestrator"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

const defaultClientActiveWindow = 10 * time.Minute

type daemonOptions struct {
	NoObserver             bool
	DryRunRex              bool
	DisableBackgroundLoops bool
	DisableIMessagePoll    bool
	MaxSlots               int
	WorkerModel            string
	ReviewModel            string
	Harness                harness.HarnessAdapter
	IMessageAdapter        *imessage.Adapter
	QuotaProvider          orchestrator.QuotaProvider
	ReadyCh                chan<- string // Optional signal carrying bound socket path (for tests).
}

func (a *app) cmdDaemon(args []string) error {
	fs := newFlagSet("daemon", a.stderr)
	noObserver := fs.Bool("no-observer", false, "Do not launch background rex do --all Lua observer")
	dryRunRex := fs.Bool("dry-run-rex", false, "Use dry-run mode for RexBridge (never invokes external rex/leaf CLI)")
	maxSlots := fs.Int("max-slots", orchestrator.DefaultMaxSlots, "Maximum concurrent active code worktree slots")
	workerModel := fs.String("worker-model", orchestrator.DefaultWorkerModel, "Default worker base model ID")
	reviewModel := fs.String("review-model", "", "Default independent reviewer base model ID (defaults to config.json reviewer.model)")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	reviewModelExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "review-model" {
			reviewModelExplicit = true
		}
	})
	revModelVal := ""
	if reviewModelExplicit {
		revModelVal = strings.TrimSpace(*reviewModel)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return a.runDaemon(ctx, daemonOptions{
		NoObserver:  *noObserver,
		DryRunRex:   *dryRunRex,
		MaxSlots:    *maxSlots,
		WorkerModel: strings.TrimSpace(*workerModel),
		ReviewModel: revModelVal,
	})
}

func (a *app) runDaemon(ctx context.Context, opts daemonOptions) error {
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	if err := config.EnsureDir(paths.Home, config.DirPerm); err != nil {
		return err
	}
	if err := config.EnsureFileAtomic(paths.SoulMD, []byte(chiefassets.DefaultSoulMD()), config.FilePerm); err != nil {
		return err
	}
	if err := paths.Init(); err != nil {
		return err
	}

	rtCfg, err := paths.LoadRuntimeConfig()
	if err != nil {
		return fmt.Errorf("load config.json: %w", err)
	}

	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}

	// Check PID lease and live/stale socket BEFORE opening SQLite or running
	// destructive startup reconciliation (which marks active dispatches failed
	// and expires pending permissions).
	leaseState, existingLease, leaseErr := config.InspectPIDLease(paths.DaemonPID)
	switch leaseState {
	case config.LeaseStateActive:
		return fmt.Errorf("daemon already running (pid=%d)", existingLease.PID)
	case config.LeaseStateIndeterminate:
		return fmt.Errorf("refusing to start daemon: daemon.pid lease state is indeterminate: %v", leaseErr)
	}
	if err := ipc.CleanStaleSocketWithPID(sockPath, paths.DaemonPID); err != nil {
		if errors.Is(err, ipc.ErrSocketInUse) {
			return fmt.Errorf("daemon already running on %s", sockPath)
		}
		return fmt.Errorf("clean stale socket: %w", err)
	}
	myPID := os.Getpid()
	myLease, err := config.WritePIDLease(paths.DaemonPID, myPID)
	if err != nil {
		return fmt.Errorf("write daemon.pid: %w", err)
	}
	defer func() {
		// Only remove daemon.pid if it still belongs to this daemon process so
		// we never delete a newer daemon's lease.
		raw, rErr := os.ReadFile(paths.DaemonPID)
		if rErr != nil {
			return
		}
		cur, pErr := config.ParsePIDLease(raw)
		if pErr != nil || cur.PID != myPID {
			return
		}
		if myLease.StartToken != "" && cur.StartToken != "" && cur.StartToken != myLease.StartToken {
			return
		}
		_ = os.Remove(paths.DaemonPID)
	}()

	initCtx, initCancel := context.WithTimeout(ctx, 15*time.Second)
	st, err := store.Open(initCtx, paths.StateDB)
	initCancel()
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	wtMgr := worktree.NewManager(paths.Worktrees)
	reg := buildDefaultHarnessRegistry(nil)
	if rtCfg.Harness.Default != "" {
		_ = reg.SetDefault(rtCfg.Harness.Default)
	}
	adapter := opts.Harness
	if adapter != nil {
		_ = reg.Register(adapter)
		_ = reg.SetDefault(adapter.Name())
	} else {
		if defAdapter, defErr := reg.Default(); defErr == nil {
			adapter = defAdapter
		} else {
			adapter = agyacp.NewAdapter(agyacp.AdapterConfig{})
		}
	}

	var observer *rexbridge.Observer
	var obsWG sync.WaitGroup
	obsCtx, obsCancel := context.WithCancel(ctx)
	defer func() {
		obsCancel()
		obsWG.Wait()
	}()

	if !opts.NoObserver && !opts.DryRunRex {
		observer = rexbridge.NewObserver(rexbridge.ObserverConfig{
			OnError: func(obsErr error) {
				fmt.Fprintf(a.stderr, "rex-bots daemon: rex observer: %v\n", obsErr)
			},
		})
		obsWG.Add(1)
		go func() {
			defer obsWG.Done()
			_ = observer.Run(obsCtx)
		}()
	}

	idleWindow := time.Duration(rtCfg.IMessage.IdleThresholdSec) * time.Second
	if idleWindow <= 0 {
		idleWindow = defaultClientActiveWindow
	}

	bridge := rexbridge.NewBridge(rexbridge.BridgeConfig{
		DryRun:   opts.DryRunRex,
		Observer: observer,
	})
	rexCtrl := &rexBridgeController{
		bridge:       bridge,
		observer:     observer,
		activeWindow: idleWindow,
		now:          a.currentTime,
	}

	// Build iMessage channel bridge (disabled cleanly when not configured).
	hub := ipc.NewEventHub(128)
	imsgBridge, imsgAdapter := buildIMessageChannelBridge(ctx, st, hub, rtCfg, opts.IMessageAdapter, a.currentTime)

	autoRevEnabled := rtCfg.Reviewer.Enabled
	autoRevModel := rtCfg.Reviewer.Model
	if strings.TrimSpace(opts.ReviewModel) != "" {
		autoRevModel = strings.TrimSpace(opts.ReviewModel)
	}
	autoRevThought := store.ThoughtLevel(rtCfg.Reviewer.ThoughtLevel)
	if !autoRevThought.Valid() {
		autoRevThought = orchestrator.DefaultAutoReviewThought
	}

	stitchBaseURL := ""
	if rtCfg.StitchLoop.Enabled {
		stitchBaseURL = rtCfg.StitchLoop.BaseURL
	}

	quotaProv := opts.QuotaProvider
	var ownedQuota *agyUsageQuotaProvider
	if quotaProv == nil {
		ownedQuota = newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			ParentContext:   ctx,
			LowThresholdPct: rtCfg.Quota.LowThresholdPct,
			CheckInterval:   time.Duration(rtCfg.Quota.CheckIntervalSec) * time.Second,
			DefaultCooldown: time.Duration(rtCfg.Quota.CooldownSec) * time.Second,
			Now:             a.currentTime,
		})
		defer ownedQuota.Close()
		quotaProv = ownedQuota
	}

	orch, err := orchestrator.New(orchestrator.Config{
		Paths:                paths,
		Store:                st,
		Worktrees:            wtMgr,
		Harness:              adapter,
		HarnessRegistry:      reg,
		Hub:                  hub,
		Rex:                  rexCtrl,
		ChiefDeliverer:       rexCtrl,
		RuleMatcher:          guardRuleMatcher{},
		QuotaProvider:        quotaProv,
		QuotaLowThresholdPct: rtCfg.Quota.LowThresholdPct,
		QuotaCooldown:        time.Duration(rtCfg.Quota.CooldownSec) * time.Second,
		DefaultWorkspaceMode: rtCfg.Workspace.DefaultMode,
		Channel:              imsgBridge,
		ChannelRecipient:     rtCfg.IMessage.SelfHandle,
		IdleThreshold:        idleWindow,
		StitchLoopBaseURL:    stitchBaseURL,
		GuardBinaryPath:      resolveDelegateBinary(a.executablePath()),
		MaxSlots:             opts.MaxSlots,
		MaxAutoReworks:       rtCfg.Reviewer.MaxRework,
		DefaultWorkerModel:   opts.WorkerModel,
		DefaultReviewModel:   autoRevModel,
		AutoReviewModel:      autoRevModel,
		AutoReviewThought:    autoRevThought,
		AutoReviewEnabled:    &autoRevEnabled,
		BackgroundLoops:      !opts.DisableBackgroundLoops,
	})
	if err != nil {
		return fmt.Errorf("init orchestrator: %w", err)
	}
	orchShutDown := false
	defer func() {
		if !orchShutDown {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = orch.Shutdown(shutCtx)
			cancel()
		}
	}()
	if err := orch.EnsureChiefHome(ctx); err != nil {
		return fmt.Errorf("prepare chief-home: %w", err)
	}

	// Self-heal stale working items, orphaned dispatches, and expired inbox leases from previous daemon runs.
	recCtx, recCancel := context.WithTimeout(ctx, 10*time.Second)
	if rep, recErr := orch.ReconcileOnStartup(recCtx); recErr != nil {
		fmt.Fprintf(a.stderr, "rex-bots daemon: startup reconcile warning: %v\n", recErr)
	} else if rep.RecoveredWorkingItems > 0 || rep.FailedOrphanDispatches > 0 {
		fmt.Fprintf(a.stdout, "rex-bots daemon: reconciled %d orphan dispatch(es) and %d stale working item(s)\n",
			rep.FailedOrphanDispatches, rep.RecoveredWorkingItems)
	}
	// Seed whitelisted episodic transcript index on startup (chief-home + managed spaces/worktrees only).
	_, _ = orch.IndexWhitelistedTranscripts(recCtx)
	recCancel()

	// Optional read-only iMessage inbound polling loop when enabled and configured.
	var imsgWG sync.WaitGroup
	imsgCtx, imsgCancel := context.WithCancel(ctx)
	defer func() {
		imsgCancel()
		imsgWG.Wait()
	}()
	if imsgAdapter != nil && imsgBridge.Enabled() && !opts.DisableIMessagePoll {
		pollInterval := time.Duration(rtCfg.IMessage.PollIntervalSec) * time.Second
		if pollInterval <= 0 {
			pollInterval = time.Duration(config.DefaultIMessagePollSec) * time.Second
		}
		imsgWG.Add(1)
		go func() {
			defer imsgWG.Done()
			runIMessageInboundLoop(imsgCtx, st, orch, imsgAdapter, pollInterval)
		}()
	}

	srv, err := ipc.NewServer(sockPath, orch.IPCService(), hub)
	if err != nil {
		return fmt.Errorf("create ipc server: %w", err)
	}
	srv.SetPIDPath(paths.DaemonPID)

	// Pass context.Background() to srv.Start so in-flight RPCs are drained cleanly
	// by srv.Shutdown(shutCtx) during SIGINT/SIGTERM instead of being aborted early.
	if err := srv.Start(context.Background()); err != nil {
		if errors.Is(err, ipc.ErrSocketInUse) {
			return fmt.Errorf("daemon already running on %s", sockPath)
		}
		return fmt.Errorf("start ipc server: %w", err)
	}

	fmt.Fprintf(a.stdout, "rex-bots daemon listening on %s (pid=%d)\n", sockPath, os.Getpid())
	if opts.ReadyCh != nil {
		opts.ReadyCh <- sockPath
	}

	<-ctx.Done()

	imsgCancel()
	imsgWG.Wait()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srvErr := srv.Shutdown(shutCtx)
	orchShutDown = true
	orchErr := orch.Shutdown(shutCtx)
	obsCancel()
	obsWG.Wait()

	if srvErr != nil && !errors.Is(srvErr, context.Canceled) {
		return srvErr
	}
	if orchErr != nil && !errors.Is(orchErr, context.Canceled) {
		return orchErr
	}
	return nil
}

// guardRuleMatcher bridges internal/guard's deterministic rule engine into
// orchestrator.PermissionRuleMatcher.
type guardRuleMatcher struct{}

func toGuardPermissionInput(in orchestrator.PermissionMatchInput) guard.WorkerPermissionInput {
	return guard.WorkerPermissionInput{
		HomeDir:        in.HomeDir,
		RexBotsHome:    in.RexBotsHome,
		WorktreeRoot:   in.WorktreeRoot,
		ConversationID: in.ConversationID,
		ToolName:       in.ToolName,
		ToolTitle:      in.ToolTitle,
		ToolArgsJSON:   in.ToolArgsJSON,
	}
}

func (guardRuleMatcher) MatchRules(in orchestrator.PermissionMatchInput, rules []store.PermissionRule) (bool, string) {
	if in.SpacePolicy == store.SpacePolicyStrict {
		// Strict spaces never apply learned space-level allow rules beyond L1.
		return guard.EvaluateWorkerPermissionAutoAllow(toGuardPermissionInput(in))
	}
	gRules := make([]guard.PermissionRule, 0, len(rules))
	for _, r := range rules {
		gRules = append(gRules, guard.PermissionRule{
			ID:         r.ID,
			Scope:      string(r.Scope),
			SpaceID:    r.SpaceID,
			DispatchID: r.DispatchID,
			ToolClass:  r.ToolClass,
			MatchKind:  r.MatchKind,
			Pattern:    r.Pattern,
			Signature:  r.Signature,
			Decision:   r.Decision,
			Reason:     r.Reason,
		})
	}
	allowed, reason, _ := guard.EvaluateWorkerPermissionWithRules(toGuardPermissionInput(in), gRules)
	return allowed, reason
}

func (guardRuleMatcher) BuildCandidate(in orchestrator.PermissionMatchInput) orchestrator.PermissionRuleCandidate {
	sig, ok, why := guard.BuildPermissionRuleSignature(toGuardPermissionInput(in))
	if !ok {
		return orchestrator.PermissionRuleCandidate{
			Allowed: false,
			Reason:  why,
		}
	}
	return orchestrator.PermissionRuleCandidate{
		Allowed:   true,
		ToolClass: sig.ToolClass,
		MatchKind: sig.MatchKind,
		Pattern:   sig.Pattern,
		Signature: sig.Signature,
		Reason:    sig.Label,
	}
}

// imessageChannelBridge adapts internal/imessage.Adapter to orchestrator.OutboundChannel.
type imessageChannelBridge struct {
	enabled bool
	adapter *imessage.Adapter
	detail  string
}

func buildIMessageChannelBridge(
	ctx context.Context,
	st *store.Store,
	hub *ipc.EventHub,
	rtCfg config.RuntimeConfig,
	injected *imessage.Adapter,
	nowFn func() time.Time,
) (*imessageChannelBridge, *imessage.Adapter) {
	if injected != nil {
		return &imessageChannelBridge{enabled: true, adapter: injected}, injected
	}
	if !rtCfg.IMessage.Enabled {
		return &imessageChannelBridge{
			enabled: false,
			detail:  "disabled in config.json",
		}, nil
	}
	if strings.TrimSpace(rtCfg.IMessage.SelfHandle) == "" {
		return &imessageChannelBridge{
			enabled: false,
			detail:  "imessage.self_handle is empty",
		}, nil
	}
	chatDB, err := rtCfg.IMessage.ResolvedChatDBPath()
	if err != nil {
		return &imessageChannelBridge{
			enabled: false,
			detail:  err.Error(),
		}, nil
	}
	adapter, err := imessage.NewAdapter(imessage.Config{
		SelfHandle: rtCfg.IMessage.SelfHandle,
		ChatDBPath: chatDB,
		Now:        nowFn,
		OnOutboundMatched: func(bodySHA256, msgGUID string) {
			if st == nil {
				return
			}
			mCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			since := time.Now().UTC().Add(-10 * time.Minute)
			_, _ = st.MatchOutboxEchoGUID(mCtx, "imessage", bodySHA256, msgGUID, since)
		},
		PreSendGuard:     makeIMessagePreSendGuard(st),
		OnInboundDismiss: makeIMessageInboundDismissHandler(st, hub),
	})
	if err != nil {
		return &imessageChannelBridge{
			enabled: false,
			detail:  err.Error(),
		}, nil
	}
	return &imessageChannelBridge{
		enabled: true,
		adapter: adapter,
	}, adapter
}

func makeIMessagePreSendGuard(st *store.Store) imessage.OutboxSendGuard {
	return func(ctx context.Context, msg imessage.OutboundMessage) (bool, string, error) {
		if st == nil || strings.TrimSpace(msg.OutboxID) == "" {
			return false, "", nil
		}
		status, err := st.GetOutboxStatus(ctx, msg.OutboxID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, "", nil
			}
			return false, "", err
		}
		if status == store.OutboxStatusDismissed {
			return true, "outbox entry already dismissed", nil
		}
		return false, "", nil
	}
}

func makeIMessageInboundDismissHandler(st *store.Store, hub *ipc.EventHub) imessage.InboundDismissHandler {
	return func(ctx context.Context, ev imessage.DismissalEvent) error {
		if st == nil {
			return nil
		}
		by := strings.TrimSpace(ev.DismissedBy)
		if by == "" {
			by = "imessage"
		}
		var (
			dismissed int
			headSeq   int64
			err       error
		)
		if strings.TrimSpace(ev.PermissionID) != "" {
			dismissed, headSeq, err = st.DismissPendingOutboxByPermission(ctx, ev.PermissionID, by)
		} else if strings.TrimSpace(ev.ItemID) != "" {
			dismissed, headSeq, err = st.DismissPendingOutboxByItem(ctx, ev.ItemID, by)
		}
		if err != nil {
			return err
		}
		if dismissed > 0 && hub != nil {
			_, _ = hub.Publish(ipc.EventOutboxUpdated, map[string]any{
				"action":        "dismissed",
				"dismissed_by":  by,
				"item_id":       ev.ItemID,
				"permission_id": ev.PermissionID,
				"count":         dismissed,
				"outbox_seq":    headSeq,
			})
		}
		return nil
	}
}

func (b *imessageChannelBridge) Name() string {
	return "imessage"
}

func (b *imessageChannelBridge) Enabled() bool {
	return b != nil && b.enabled && b.adapter != nil
}

// Compile-time assertion that imessageChannelBridge fulfills both OutboundChannel
// and OutboundChannelWithMeta so FlushChannelOutbox passes OutboxID into PreSendGuard.
var (
	_ orchestrator.OutboundChannel         = (*imessageChannelBridge)(nil)
	_ orchestrator.OutboundChannelWithMeta = (*imessageChannelBridge)(nil)
)

func (b *imessageChannelBridge) Send(ctx context.Context, recipient, body string) (string, error) {
	if !b.Enabled() {
		return "", errors.New("imessage channel is disabled")
	}
	formatted := b.adapter.FormatOutboundBody(body)
	if err := b.adapter.Send(ctx, imessage.OutboundMessage{
		Recipient: recipient,
		Body:      formatted,
	}); err != nil {
		return "", err
	}
	return imessage.BodySHA256(formatted), nil
}

// SendOutbox implements orchestrator.OutboundChannelWithMeta, propagating the
// full outbox ID, status, item/permission IDs into imessage.Adapter.Send so
// PreSendGuard can suppress dismissed notifications right before transmission.
func (b *imessageChannelBridge) SendOutbox(ctx context.Context, entry store.ChannelOutboxEntry) (string, bool, error) {
	if !b.Enabled() {
		return "", false, errors.New("imessage channel is disabled")
	}
	formatted := b.adapter.FormatOutboundBody(entry.Body)
	err := b.adapter.Send(ctx, imessage.OutboundMessage{
		OutboxID:     entry.ID,
		DedupeKey:    entry.DedupeKey,
		Recipient:    entry.Recipient,
		Body:         formatted,
		ItemID:       entry.ItemID,
		PermissionID: entry.PermissionID,
		Status:       string(entry.Status),
	})
	if err != nil {
		if errors.Is(err, imessage.ErrOutboxDismissed) {
			return "", true, nil
		}
		return "", false, err
	}
	return imessage.BodySHA256(formatted), false, nil
}

func (b *imessageChannelBridge) HealthCheck(ctx context.Context) (bool, string) {
	if b == nil || !b.enabled || b.adapter == nil {
		detail := "disabled"
		if b != nil && b.detail != "" {
			detail = b.detail
		}
		return false, detail
	}
	rep := b.adapter.Doctor(ctx)
	if rep.Ready {
		return true, "imessage self-chat ready"
	}
	for _, c := range rep.Checks {
		if !c.OK {
			return false, fmt.Sprintf("%s: %s", c.Name, c.Detail)
		}
	}
	return false, "imessage not ready"
}

func runIMessageInboundLoop(ctx context.Context, st *store.Store, orch *orchestrator.Orchestrator, adapter *imessage.Adapter, interval time.Duration) {
	cursor := loadOrInitIMessageCursor(ctx, st, adapter)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			events, nextCursor, err := adapter.Poll(ctx, cursor)
			if err != nil {
				continue
			}
			for _, ev := range events {
				routeIMessageInboundEvent(ctx, st, orch, adapter, ev)
			}
			if nextCursor > cursor {
				cursor = nextCursor
				_, _ = st.UpsertChannelState(ctx, "imessage", strconv.FormatInt(cursor, 10), "{}")
			}
		}
	}
}

func loadOrInitIMessageCursor(ctx context.Context, st *store.Store, adapter *imessage.Adapter) int64 {
	if cs, err := st.GetChannelState(ctx, "imessage"); err == nil && strings.TrimSpace(cs.Cursor) != "" {
		if n, pErr := strconv.ParseInt(strings.TrimSpace(cs.Cursor), 10, 64); pErr == nil && n >= 0 {
			return n
		}
	}
	latest, err := adapter.LatestRowID(ctx)
	if err != nil {
		return 0
	}
	_, _ = st.UpsertChannelState(ctx, "imessage", strconv.FormatInt(latest, 10), "{}")
	return latest
}

func routeIMessageInboundEvent(ctx context.Context, st *store.Store, orch *orchestrator.Orchestrator, adapter *imessage.Adapter, ev imessage.InboundEvent) {
	resolveTargetItem := func() (string, string) {
		if ev.TargetGUID != "" {
			if outb, err := st.FindOutboxByMatchedGUID(ctx, ev.TargetGUID); err == nil && outb.ItemID != "" {
				return outb.ItemID, outb.PermissionID
			}
		}
		items, err := st.ListItems(ctx, store.ListItemsFilter{
			Statuses:       []store.ItemStatus{store.ItemStatusNeedsYou},
			OnlyUnacted:    true,
			ExcludeSnoozed: true,
			Now:            time.Now().UTC(),
		})
		if err == nil && len(items) > 0 {
			return items[0].ID, ""
		}
		return "", ""
	}

	switch ev.Kind {
	case imessage.InboundKindAction:
		itemID, permID := resolveTargetItem()
		if itemID == "" {
			return
		}
		switch ev.Action {
		case imessage.ActionApprove:
			if _, err := orch.ItemDecide(ctx, ipc.ItemDecideParams{
				ItemID:       itemID,
				PermissionID: permID,
				Action:       "approve",
			}); err == nil && adapter != nil {
				_ = adapter.NotifyInboundDismissed(ctx, ev, itemID, permID)
			}
		case imessage.ActionDeny:
			if _, err := orch.ItemDecide(ctx, ipc.ItemDecideParams{
				ItemID:       itemID,
				PermissionID: permID,
				Action:       "deny",
			}); err == nil && adapter != nil {
				_ = adapter.NotifyInboundDismissed(ctx, ev, itemID, permID)
			}
		case imessage.ActionMerge:
			if _, err := orch.ItemMerge(ctx, ipc.ItemMergeParams{
				ItemID:   itemID,
				Strategy: "ff_only",
			}); err == nil && adapter != nil {
				_ = adapter.NotifyInboundDismissed(ctx, ev, itemID, "")
			}
		}

	case imessage.InboundKindFeedback:
		itemID, _ := resolveTargetItem()
		if itemID == "" || strings.TrimSpace(ev.Text) == "" {
			return
		}
		disps, err := st.ListDispatches(ctx, store.ListDispatchesFilter{
			ItemID: itemID,
			Role:   store.DispatchRoleWorker,
		})
		if err == nil && len(disps) > 0 {
			if _, rErr := orch.DispatchRework(ctx, ipc.DispatchReworkParams{
				DispatchID: disps[0].ID,
				Feedback:   ev.Text,
			}); rErr == nil && adapter != nil {
				_ = adapter.NotifyInboundDismissed(ctx, ev, itemID, "")
			}
			return
		}
		if _, dErr := orch.ItemDecide(ctx, ipc.ItemDecideParams{
			ItemID:    itemID,
			Action:    "reply",
			ReplyText: ev.Text,
		}); dErr == nil && adapter != nil {
			_ = adapter.NotifyInboundDismissed(ctx, ev, itemID, "")
		}

	case imessage.InboundKindCommand:
		if strings.TrimSpace(ev.Text) == "" {
			return
		}
		dedupe := "imsg:" + ev.MessageGUID
		if ev.MessageGUID == "" {
			dedupe = fmt.Sprintf("imsg:row:%d", ev.RowID)
		}
		_, _ = st.EnqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
			DedupeKey: dedupe,
			Kind:      "imessage_inbound",
			Summary:   "iMessage instruction: " + store.TruncateRunes(ev.Text, 240),
		})
		_, _ = orch.FlushChiefInbox(ctx)
	}
}

// rexBridgeController bridges internal/rexbridge into orchestrator.RexController,
// orchestrator.RexIdleChecker, and orchestrator.ChiefDeliverer.
type rexBridgeController struct {
	bridge       *rexbridge.Bridge
	observer     *rexbridge.Observer
	emitter      *rexbridge.StatusEmitter
	activeWindow time.Duration
	now          func() time.Time
}

func (c *rexBridgeController) StepInAgy(ctx context.Context, conversationID, worktreePath string) (orchestrator.StepInOutcome, error) {
	res, err := c.bridge.StepInAgy(ctx, conversationID, worktreePath)
	if err != nil {
		return orchestrator.StepInOutcome{}, err
	}
	return orchestrator.StepInOutcome{
		SessionID: res.SessionID,
		WindowID:  res.WindowID,
		BlockID:   res.BlockID,
	}, nil
}

func (c *rexBridgeController) StepInCommand(ctx context.Context, harnessName, conversationID, worktreePath string, command []string) (orchestrator.StepInOutcome, error) {
	res, err := c.bridge.StepInCommand(ctx, harnessName, conversationID, worktreePath, command)
	if err != nil {
		return orchestrator.StepInOutcome{}, err
	}
	return orchestrator.StepInOutcome{
		SessionID: res.SessionID,
		WindowID:  res.WindowID,
		BlockID:   res.BlockID,
	}, nil
}

func buildDefaultHarnessRegistry(lookPath harness.LookPathFunc) *harness.Registry {
	var opts []harness.RegistryOption
	if lookPath != nil {
		opts = append(opts, harness.WithLookPath(lookPath))
	}
	reg := harness.NewRegistry(opts...)
	_ = reg.Register(agyacp.NewAdapter(agyacp.AdapterConfig{}))
	_ = reg.Register(claude.NewAdapter(claude.AdapterConfig{}))
	_ = reg.Register(codex.NewAdapter(codex.AdapterConfig{}))
	_ = reg.Register(gemini.NewAdapter(gemini.AdapterConfig{}))
	_ = reg.Register(opencode.NewAdapter(opencode.AdapterConfig{}))
	return reg
}

func (c *rexBridgeController) OpenLeafReview(ctx context.Context, worktreePath, baseRef string) (orchestrator.LeafOutcome, error) {
	v, err := c.bridge.OpenLeafReview(ctx, worktreePath, baseRef)
	if err != nil {
		return orchestrator.LeafOutcome{}, err
	}
	return leafVerdictToOutcome(v), nil
}

func (c *rexBridgeController) OpenLeafPlan(ctx context.Context, planPath string) (orchestrator.LeafOutcome, error) {
	v, err := c.bridge.OpenLeafPlan(ctx, planPath)
	if err != nil {
		return orchestrator.LeafOutcome{}, err
	}
	return leafVerdictToOutcome(v), nil
}

func (c *rexBridgeController) UpdateStatus(_ context.Context, snap orchestrator.StatusSnapshot) error {
	if c.emitter == nil {
		return nil
	}
	kind := rexbridge.OSCKindQuestion
	if snap.FirstNeedsKind == store.NeedsYouPermission {
		kind = rexbridge.OSCKindPermission
	}
	return c.emitter.EmitBoardStatus(rexbridge.BoardStatusSummary{
		RunningWorkers:     snap.ActiveWorkers,
		NeedsYouCount:      snap.NeedsYouCount,
		FirstNeedsYouKind:  kind,
		FirstNeedsYouTitle: snap.FirstNeedsText,
	})
}

func (c *rexBridgeController) AnyClientActive(ctx context.Context) bool {
	return c.AnyClientActiveWithin(ctx, c.activeWindow)
}

func (c *rexBridgeController) AnyClientActiveWithin(_ context.Context, window time.Duration) bool {
	if c.observer == nil {
		return false
	}
	if window <= 0 {
		window = c.activeWindow
	}
	if window <= 0 {
		window = defaultClientActiveWindow
	}
	now := time.Now().UTC()
	if c.now != nil {
		now = c.now().UTC()
	}
	return c.observer.Tracker().IsAnyClientActive(now, window)
}

func (c *rexBridgeController) DeliverToChiefIfIdle(ctx context.Context, text string) (bool, string, error) {
	if c.bridge == nil {
		return false, "rex bridge unavailable", nil
	}
	rep, err := c.bridge.DeliverToChiefIfIdleWithReport(ctx, text)
	if err != nil {
		var guardErr *rexbridge.PTYGuardError
		if errors.As(err, &guardErr) {
			return false, guardErr.Reason, nil
		}
		return false, "", err
	}
	if !rep.Passed {
		return false, rep.Reason, nil
	}
	return true, "delivered", nil
}

func leafVerdictToOutcome(v rexbridge.LeafVerdict) orchestrator.LeafOutcome {
	comments := strings.Join(v.Comments, "\n")
	if comments == "" {
		comments = v.Summary
	}
	return orchestrator.LeafOutcome{
		Verdict:  string(v.Outcome),
		Comments: comments,
	}
}
