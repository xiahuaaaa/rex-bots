package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/imessage"
	"rex-bots/internal/ipc"
	"rex-bots/internal/orchestrator"
	"rex-bots/internal/store"
)

func TestGuardRuleMatcherWiring(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	wt := filepath.Join(fakeHome, ".local", "share", "rex-bots", "worktrees", "demo", "dsp_1")
	rexHome := filepath.Join(fakeHome, ".local", "share", "rex-bots")

	m := guardRuleMatcher{}

	// 1. Safe npm ci candidate builds deterministic rule signature & matches once persisted.
	argsCI, _ := json.Marshal(map[string]any{"CommandLine": "git merge --ff-only origin/main && npm ci && npm test"})
	inCI := orchestrator.PermissionMatchInput{
		SpaceID:      "spc_1",
		SpacePolicy:  store.SpacePolicyStandard,
		HomeDir:      fakeHome,
		RexBotsHome:  rexHome,
		WorktreeRoot: wt,
		ToolName:     "run_command",
		ToolArgsJSON: string(argsCI),
	}
	cand := m.BuildCandidate(inCI)
	if !cand.Allowed || cand.ToolClass != "command" || cand.MatchKind != "cmd_segment" || cand.Pattern != "npm:ci" {
		t.Fatalf("unexpected candidate for npm ci: %+v", cand)
	}
	rules := []store.PermissionRule{
		{
			ID:        "rul_ci",
			Scope:     store.RuleScopeSpace,
			SpaceID:   "spc_1",
			ToolClass: cand.ToolClass,
			MatchKind: cand.MatchKind,
			Pattern:   cand.Pattern,
			Signature: cand.Signature,
			Decision:  "allow",
		},
	}
	if ok, _ := m.MatchRules(inCI, rules); !ok {
		t.Fatalf("expected standard space to match persisted npm:ci rule")
	}
	// Strict space ignores learned space rules.
	inCIStrict := inCI
	inCIStrict.SpacePolicy = store.SpacePolicyStrict
	if ok, _ := m.MatchRules(inCIStrict, rules); ok {
		t.Fatalf("strict space must not auto-allow via space permission_rules")
	}

	// 2. High-risk git push main is hard-blocked from candidate creation and rule matching.
	argsPush, _ := json.Marshal(map[string]any{"CommandLine": "git push origin main"})
	inPush := inCI
	inPush.ToolArgsJSON = string(argsPush)
	if candPush := m.BuildCandidate(inPush); candPush.Allowed {
		t.Fatalf("git push origin main must be hard-blocked from rule creation, got %+v", candPush)
	}
	forged := []store.PermissionRule{
		{ID: "forged", Scope: store.RuleScopeSpace, ToolClass: "command", MatchKind: "cmd_segment", Pattern: "git:push", Decision: "allow"},
	}
	if ok, _ := m.MatchRules(inPush, forged); ok {
		t.Fatalf("git push origin main bypassed forged rule!")
	}
}

func TestRouteIMessageInboundEvents(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "rb-home")
	paths, err := config.FromHome(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.Init(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, paths.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sp, err := st.CreateSpace(ctx, store.CreateSpaceParams{Slug: "demo", Name: "Demo"})
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateItem(ctx, store.CreateItemParams{
		SpaceID: sp.ID,
		Title:   "Approve config change",
		Summary: "Needs confirmation",
	})
	if err != nil {
		t.Fatal(err)
	}
	it, err = st.SetItemNeedsYou(ctx, store.SetNeedsYouParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		Kind:            store.NeedsYouQuestion,
		Summary:         "Confirm deploy?",
		Question:        "Proceed?",
		Actor:           store.ActorChief,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Correlate a sent outbox message GUID with the item.
	outb, _, err := st.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
		Channel:   "imessage",
		DedupeKey: "test-outb-1",
		Recipient: "alice@example.com",
		ItemID:    it.ID,
		Body:      "[rex-bots] Confirm deploy?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkOutboxSent(ctx, outb.ID, "ext1"); err != nil {
		t.Fatal(err)
	}
	const msgGUID = "11111111-2222-3333-4444-555555555555"
	if _, err := st.MatchOutboxEchoGUID(ctx, "imessage", outb.BodySHA256, msgGUID, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	orch, err := orchestrator.New(orchestrator.Config{
		Paths:       paths,
		Store:       st,
		Hub:         ipc.NewEventHub(16),
		RuleMatcher: guardRuleMatcher{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = orch.Shutdown(shutCtx)
		cancel()
	}()

	// 1. Natural language command routes to chief_inbox idempotently.
	routeIMessageInboundEvent(ctx, st, orch, nil, imessage.InboundEvent{
		MessageGUID: "NL-GUID-1",
		RowID:       10,
		Kind:        imessage.InboundKindCommand,
		Text:        "please summarize progress",
	})
	entries, err := st.ListChiefInbox(ctx, store.ChiefInboxPending, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 chief_inbox entry from NL iMessage, got %d (err=%v)", len(entries), err)
	}

	// 2. Tapback 👍 targeting matched outbox GUID resolves the Needs You item AND triggers cross-client dismissal.
	pendingOutb, _, err := st.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
		Channel:   "imessage",
		Tier:      store.OutboxTierL2,
		DedupeKey: "pending-second-alert",
		Recipient: "alice@example.com",
		ItemID:    it.ID,
		Body:      "[rex-bots] Reminder: Confirm deploy?",
		Status:    store.OutboxStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}

	hub := orch.Hub()
	adapter, err := imessage.NewAdapter(imessage.Config{
		SelfHandle:       "alice@example.com",
		ChatDBPath:       filepath.Join(t.TempDir(), "unused-chat.db"),
		PreSendGuard:     makeIMessagePreSendGuard(st),
		OnInboundDismiss: makeIMessageInboundDismissHandler(st, hub),
	})
	if err != nil {
		t.Fatal(err)
	}

	routeIMessageInboundEvent(ctx, st, orch, adapter, imessage.InboundEvent{
		MessageGUID: "TAP-GUID-1",
		RowID:       11,
		Kind:        imessage.InboundKindAction,
		Action:      imessage.ActionApprove,
		TargetGUID:  msgGUID,
	})
	updated, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.SeenActed {
		t.Fatalf("expected item %s to be acted on after 👍 Tapback, got %+v", it.ID, updated)
	}

	// Verify pending outbox entry was dismissed and PreSendGuard blocks resending it!
	stAfter, err := st.GetOutboxStatus(ctx, pendingOutb.ID)
	if err != nil || stAfter != store.OutboxStatusDismissed {
		t.Fatalf("expected pending outbox status=dismissed, got %q err=%v", stAfter, err)
	}
	sendErr := adapter.Send(ctx, imessage.OutboundMessage{
		OutboxID: pendingOutb.ID,
		Body:     pendingOutb.Body,
	})
	if !errors.Is(sendErr, imessage.ErrOutboxDismissed) {
		t.Fatalf("expected ErrOutboxDismissed from wired PreSendGuard, got %v", sendErr)
	}
}

func TestDaemonWave2Wiring_QuotaResetsAtAndHistoryAndOutboxIPC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	home := filepath.Join(t.TempDir(), "rb-wave2")
	paths, err := config.FromHome(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.Init(); err != nil {
		t.Fatal(err)
	}
	sock, err := paths.EnsureSafeSocketPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if strings.HasPrefix(sock, "/tmp/rb-") {
			_ = os.RemoveAll(filepath.Dir(sock))
		}
	})

	// Seed a whitelisted chief-home/transcript.jsonl for startup indexing + history.search.
	transcriptPath := filepath.Join(paths.ChiefHome, "transcript.jsonl")
	lines := strings.Join([]string{
		`{"role":"user","content":"First turn about logging"}`,
		`{"role":"assistant","content":"Second turn checking config"}`,
		`{"role":"user","content":"Third turn unique_wave2_phoenix_token must remain exact"}`,
		`{"role":"assistant","content":"Fourth turn acknowledged"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(transcriptPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Provide a deterministic quota provider reporting low quota + ResetsAt.
	qp := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
		ParentContext:   ctx,
		LowThresholdPct: 20,
		CheckInterval:   120 * time.Second,
		Runner: func(_ context.Context) (string, error) {
			return "Quota:\nGemini Models Five Hour Limit Remaining 14% 2026-12-25T18:30:00Z\n", nil
		},
	})
	defer qp.Close()
	_ = qp.Refresh(ctx)

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	a, _, _ := newTestApp(t, home, sock, "")
	go func() {
		errCh <- a.runDaemon(ctx, daemonOptions{
			NoObserver:             true,
			DryRunRex:              true,
			DisableBackgroundLoops: true,
			DisableIMessagePoll:    true,
			QuotaProvider:          qp,
			ReadyCh:                readyCh,
		})
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon ready")
	}

	cli, err := ipc.Dial(ctx, sock)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer cli.Close()

	// 1. Snapshot exposes QuotaLow, QuotaRemainingPct, QuotaResetsAt, SlotWeightCap.
	snap, err := cli.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil {
		t.Fatalf("SnapshotGet: %v", err)
	}
	if !snap.QuotaLow || snap.QuotaRemainingPct != 14 || snap.QuotaResetsAt != "2026-12-25T18:30:00Z" {
		t.Fatalf("unexpected quota snapshot fields: low=%v pct=%d resets=%q", snap.QuotaLow, snap.QuotaRemainingPct, snap.QuotaResetsAt)
	}
	if snap.SlotWeightCap <= 0 {
		t.Fatalf("expected SlotWeightCap > 0, got %d", snap.SlotWeightCap)
	}

	// 2. OutboxService IPC is mounted and responds cleanly.
	outboxRes, err := cli.OutboxSince(ctx, ipc.OutboxSinceParams{SinceSeq: 0, Limit: 10})
	if err != nil {
		t.Fatalf("OutboxSince: %v", err)
	}
	if outboxRes.HeadSeq < 0 {
		t.Fatalf("unexpected outbox head seq: %d", outboxRes.HeadSeq)
	}

	// 3. HistoryService IPC finds the startup-indexed chief-home/transcript.jsonl turn with ±2 context.
	histRes, err := cli.HistorySearch(ctx, ipc.HistorySearchParams{Query: "unique_wave2_phoenix_token", Limit: 5})
	if err != nil {
		t.Fatalf("HistorySearch: %v", err)
	}
	if len(histRes.Hits) != 1 || histRes.Hits[0].Match.TurnIndex != 3 || len(histRes.Hits[0].Context) < 3 {
		t.Fatalf("unexpected history search hits: %+v", histRes.Hits)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemon shutdown err: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown")
	}
}

type recordingIMessageTransport struct {
	sent []string
}

func (r *recordingIMessageTransport) SendText(_ context.Context, _, text string) error {
	r.sent = append(r.sent, text)
	return nil
}

func (r *recordingIMessageTransport) CheckAvailable(_ context.Context) error {
	return nil
}

func TestFlushChannelOutbox_IMessageBridgePreSendGuardSuppressesDismissed(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "rb-outbox-guard")
	paths, err := config.FromHome(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.Init(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, paths.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tr := &recordingIMessageTransport{}
	var guardedIDs []string
	baseGuard := makeIMessagePreSendGuard(st)

	// Enqueue one L2 outbox entry, then simulate a concurrent cross-client dismissal
	// firing right inside PreSendGuard (closing the race window between FlushChannelOutbox's
	// initial GetOutboxStatus check and the actual external AppleScript transmission).
	outb, _, err := st.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
		Channel:   "imessage",
		Tier:      store.OutboxTierL2,
		DedupeKey: "race-dismiss-outb-1",
		Recipient: "alice@example.com",
		ItemID:    "itm_race",
		Body:      "[rex-bots] Urgent permission prompt",
		Status:    store.OutboxStatusPending,
	})
	if err != nil {
		t.Fatal(err)
	}

	adapter, err := imessage.NewAdapter(imessage.Config{
		SelfHandle: "alice@example.com",
		ChatDBPath: filepath.Join(t.TempDir(), "unused-chat.db"),
		Transport:  tr,
		PreSendGuard: func(gctx context.Context, msg imessage.OutboundMessage) (bool, string, error) {
			guardedIDs = append(guardedIDs, msg.OutboxID)
			// Simulate concurrent desktop dismissal landing right before transport send.
			if msg.OutboxID == outb.ID {
				_, _, _ = st.DismissPendingOutboxByItem(gctx, "itm_race", "tui")
			}
			return baseGuard(gctx, msg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	bridge := &imessageChannelBridge{enabled: true, adapter: adapter}
	orch, err := orchestrator.New(orchestrator.Config{
		Paths:            paths,
		Store:            st,
		Hub:              ipc.NewEventHub(16),
		Channel:          bridge,
		ChannelRecipient: "alice@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = orch.Shutdown(shutCtx)
		cancel()
	}()

	sent, err := orch.FlushChannelOutbox(ctx)
	if err != nil {
		t.Fatalf("FlushChannelOutbox: %v", err)
	}
	if sent != 0 {
		t.Fatalf("expected sent=0 for dismissed entry, got %d", sent)
	}
	if len(guardedIDs) != 1 || guardedIDs[0] != outb.ID {
		t.Fatalf("expected PreSendGuard to receive OutboxID=%q, got %v", outb.ID, guardedIDs)
	}
	if len(tr.sent) != 0 {
		t.Fatalf("transport must NOT send dismissed outbox entry, sent=%v", tr.sent)
	}

	// Verify DB row stayed dismissed with 0 retry attempts and no last_error.
	entries, _, err := st.ListOutboxSince(ctx, 0, store.OutboxTierL2, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListOutboxSince: entries=%+v err=%v", entries, err)
	}
	if entries[0].Status != store.OutboxStatusDismissed || entries[0].Attempts != 0 || entries[0].LastError != "" {
		t.Fatalf("dismissed entry must not be retried or marked sent: %+v", entries[0])
	}
}
