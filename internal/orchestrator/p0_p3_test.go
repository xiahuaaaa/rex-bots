package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

type fakeChiefDeliverer struct {
	mu       sync.Mutex
	allow    bool
	messages []string
}

func (f *fakeChiefDeliverer) DeliverToChiefIfIdle(_ context.Context, text string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.allow {
		return false, "chief busy", nil
	}
	f.messages = append(f.messages, text)
	return true, "ok", nil
}

type fakeRuleMatcher struct{}

func (fakeRuleMatcher) MatchRules(in PermissionMatchInput, rules []store.PermissionRule) (bool, string) {
	for _, r := range rules {
		if r.Decision == "allow" && r.Pattern != "" && strings.Contains(in.ToolTitle, r.Pattern) {
			return true, "matched space rule " + r.ID
		}
	}
	return false, ""
}

func (fakeRuleMatcher) BuildCandidate(in PermissionMatchInput) PermissionRuleCandidate {
	if strings.Contains(in.ToolTitle, "git push") {
		return PermissionRuleCandidate{Allowed: false, Reason: "hard blocked"}
	}
	if strings.Contains(in.ToolTitle, "npm ci") {
		return PermissionRuleCandidate{
			Allowed:   true,
			ToolClass: "command",
			MatchKind: "cmd_segment",
			Pattern:   "npm ci",
			Signature: "command:cmd_segment:npm:ci",
			Reason:    "allow npm ci in space",
		}
	}
	return PermissionRuleCandidate{Allowed: false}
}

type fakeOutboundChannel struct {
	mu      sync.Mutex
	enabled bool
	sent    []string
}

func (f *fakeOutboundChannel) Name() string  { return "imessage" }
func (f *fakeOutboundChannel) Enabled() bool { return f.enabled }
func (f *fakeOutboundChannel) Send(_ context.Context, recipient, body string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, recipient+"|"+body)
	return fmt.Sprintf("msg-%d", len(f.sent)), nil
}
func (f *fakeOutboundChannel) HealthCheck(_ context.Context) (bool, string) {
	return f.enabled, "fake channel ok"
}

type idleAwareMockRex struct {
	mockRex
	activeWithin bool
	lastWindow   time.Duration
}

func (r *idleAwareMockRex) AnyClientActiveWithin(_ context.Context, window time.Duration) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastWindow = window
	return r.activeWithin
}

func TestP0AutoReviewHeliumLowReworkPassAndZeroDiffSkip(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	var (
		reviewCount atomic.Int32
		revSpecsMu  sync.Mutex
		revSpecs    []harness.SessionSpec
	)
	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				revSpecsMu.Lock()
				revSpecs = append(revSpecs, s.spec)
				revSpecsMu.Unlock()
				n := reviewCount.Add(1)
				if n == 1 {
					return harness.TurnResult{
						SessionID:  s.id,
						StopReason: "end_turn",
						OutputText: "Missing error check.\nVERDICT: rework",
					}, nil
				}
				return harness.TurnResult{
					SessionID:  s.id,
					StopReason: "end_turn",
					OutputText: "Looks clean and well tested.\nVERDICT: pass",
				}, nil
			}
			// Worker modifies app.go and commits it cleanly inside its isolated worktree.
			if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\n// auto-reviewed edit\n"), 0o644); err != nil {
				return harness.TurnResult{}, err
			}
			for _, args := range [][]string{{"add", "app.go"}, {"commit", "-m", "feat: update app"}} {
				cmd := exec.Command("git", append([]string{"-C", s.spec.CWD}, args...)...)
				_ = cmd.Run()
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Worker finished edit"}, nil
		},
	}

	chiefDeliv := &fakeChiefDeliverer{allow: false}
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, func(c *Config) {
		c.ChiefDeliverer = chiefDeliv
		c.ChiefInboxBatchWindow = -1 // immediate flush for synchronous delivery assertion
	})

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "p0-auto", Name: "P0 Auto", RepoPaths: []string{repo}})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Auto-review loop"})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}

	// Start worker with default auto_review=true.
	// Flow: Worker(diff>0) -> AutoReviewer#1(gemini-helium/low -> rework) -> AutoRework -> AutoReviewer#2(pass) -> Item becomes needs_you(code_review) + delivery_state=ready!
	if _, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Implement auto-reviewed feature",
		DoneWhen: "Clean diff",
	}); err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}

	// Wait until item converges to needs_you(code_review) with delivery_state=ready.
	deadline := time.Now().Add(6 * time.Second)
	var finalItem *store.Item
	for time.Now().Before(deadline) {
		cur, gErr := st.GetItem(ctx, it.ID)
		if gErr == nil && cur.Status == store.ItemStatusNeedsYou && cur.DeliveryState == store.DeliveryStateReady && !cur.ReviewLocked {
			finalItem = cur
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalItem == nil {
		cur, _ := st.GetItem(ctx, it.ID)
		disps, _ := st.ListDispatches(ctx, store.ListDispatchesFilter{ItemID: it.ID})
		t.Fatalf("item did not converge to needs_you/ready: item=%+v dispatches=%+v", cur, disps)
	}

	// Verify auto-reviewer used gemini-helium + low thought level for both passes.
	revSpecsMu.Lock()
	gotRevSpecs := append([]harness.SessionSpec(nil), revSpecs...)
	revSpecsMu.Unlock()
	if len(gotRevSpecs) != 2 {
		t.Fatalf("expected 2 auto-reviewer runs (rework then pass), got %d", len(gotRevSpecs))
	}
	for i, rs := range gotRevSpecs {
		if rs.Model != DefaultAutoReviewModel || rs.ThoughtLevel != string(DefaultAutoReviewThought) {
			t.Fatalf("auto-reviewer[%d] = (%q, %q), want (%q, %q)", i, rs.Model, rs.ThoughtLevel, DefaultAutoReviewModel, DefaultAutoReviewThought)
		}
	}

	// Verify Chief inbox buffered updates while Chief was busy, then delivered once idle.
	pendingBefore, err := st.CountPendingChiefInbox(ctx)
	if err != nil || pendingBefore == 0 {
		t.Fatalf("expected pending chief_inbox messages, got %d (err=%v)", pendingBefore, err)
	}
	deliveredBusy, _ := orch.FlushChiefInbox(ctx)
	if deliveredBusy != 0 {
		t.Fatalf("expected 0 delivered while chief busy, got %d", deliveredBusy)
	}
	chiefDeliv.mu.Lock()
	chiefDeliv.allow = true
	chiefDeliv.mu.Unlock()
	deliveredIdle, err := orch.FlushChiefInbox(ctx)
	if err != nil || deliveredIdle == 0 {
		t.Fatalf("expected FlushChiefInbox to deliver when idle, got %d (err=%v)", deliveredIdle, err)
	}
	pendingAfter, _ := st.CountPendingChiefInbox(ctx)
	if pendingAfter != 0 {
		t.Fatalf("expected 0 pending chief_inbox after delivery, got %d", pendingAfter)
	}

	// Zero-diff worker must skip auto-reviewer cleanly!
	mhZero := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Checked only, no files changed"}, nil
		},
	}
	orchZero, _, stZero := newTestOrchestrator(t, mhZero, &mockRex{clientLive: true}, nil)
	spZ, _ := orchZero.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "p0-zero", Name: "Zero", RepoPaths: []string{repo}})
	itZ, _ := orchZero.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: spZ.ID, Title: "Zero diff check"})
	dZ, err := orchZero.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   itZ.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Deploy check only",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart zero-diff: %v", err)
	}
	if _, err := orchZero.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dZ.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait zero-diff: %v", err)
	}
	dispsZ, _ := stZero.ListDispatches(ctx, store.ListDispatchesFilter{ItemID: itZ.ID})
	if len(dispsZ) != 1 {
		t.Fatalf("zero-diff worker should NOT spawn auto-reviewer, got %d dispatches", len(dispsZ))
	}
}

func TestP0SafeMergeFailClosedDirtyConflictAndCreatePR(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\n// merged feature\n"), 0o644); err != nil {
				return harness.TurnResult{}, err
			}
			for _, args := range [][]string{{"add", "app.go"}, {"commit", "-m", "feat: add feature"}} {
				cmd := exec.Command("git", append([]string{"-C", s.spec.CWD}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					return harness.TurnResult{}, fmt.Errorf("git %v: %v %s", args, err, string(out))
				}
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Committed feature"}, nil
		},
	}

	orch, _, _ := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)
	orch.prCreator = func(_ context.Context, _, branch, title, _, _ string, _ bool) (string, error) {
		return "https://github.com/example/repo/pull/42?branch=" + branch, nil
	}

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "deliv-s", Name: "Delivery", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Deliverable feature"})

	d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:        it.ID,
		RepoPath:      repo,
		Role:          store.DispatchRoleWorker,
		WorkspaceMode: store.WorkspaceModeWorktree,
		NoReview:      true,
		Goal:          "Implement deliverable",
		DoneWhen:      "Committed",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	resW, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d.ID, TimeoutMS: 3000})
	if err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}
	wtPath := resW.Dispatches[0].WorktreePath

	// 1. Dirty main repository -> ItemMerge MUST fail closed with ErrConflict AND preserve worktree!
	dirtyFile := filepath.Join(repo, "uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("wip"), 0o644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	if _, err := orch.ItemMerge(ctx, ipc.ItemMergeParams{ItemID: it.ID, DispatchID: d.ID}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("ItemMerge with dirty main repo err = %v, want ErrConflict", err)
	}
	if _, statErr := os.Stat(wtPath); statErr != nil {
		t.Fatalf("worktree was removed despite failed merge: %v", statErr)
	}
	_ = os.Remove(dirtyFile)

	// 2. Test ItemCreatePR sets delivery_state=pr_opened & pr_url.
	prRes, err := orch.ItemCreatePR(ctx, ipc.ItemCreatePRParams{ItemID: it.ID, DispatchID: d.ID})
	if err != nil || !strings.HasPrefix(prRes.PRURL, "https://github.com/example/repo/pull/42") || prRes.Item.DeliveryState != store.DeliveryStatePROpened {
		t.Fatalf("ItemCreatePR failed: %+v err=%v", prRes, err)
	}

	// 3. Clean main repository -> ItemMerge fast-forwards cleanly, closes item, removes worktree.
	mergeRes, err := orch.ItemMerge(ctx, ipc.ItemMergeParams{ItemID: it.ID, DispatchID: d.ID})
	if err != nil {
		t.Fatalf("ItemMerge clean failed: %v", err)
	}
	if mergeRes.Item.Status != store.ItemStatusDone || mergeRes.Item.DeliveryState != store.DeliveryStateMerged || mergeRes.MergeCommit == "" || !mergeRes.CleanedUp {
		t.Fatalf("unexpected ItemMerge result: %+v", mergeRes)
	}
	if _, statErr := os.Stat(wtPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected worktree %s to be cleaned up after merge", wtPath)
	}
	mergedContent, _ := os.ReadFile(filepath.Join(repo, "app.go"))
	if !strings.Contains(string(mergedContent), "// merged feature") {
		t.Fatalf("main repo app.go missing merged commit: %q", string(mergedContent))
	}
}

func TestP1ExternalWatchesP2PermissionRulesAndP3CronOutbox(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// --- P1: StitchLoop + GitHubPR ExternalWatch ---
	var loopState atomic.Value
	loopState.Store("ACTIVE")
	fakeSlxp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/outbound/tasks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tasks": []map[string]any{
					{
						"localId":   "slxp-abc",
						"title":     "Cloud refactor",
						"state":     loopState.Load().(string),
						"mode":      "direct",
						"updatedAt": "2026-12-24T01:00:00Z",
						"pullRequests": []map[string]string{
							{"url": "https://github.com/org/repo/pull/99", "title": "Cloud PR"},
						},
					},
				},
			})
		case "/api/approvals":
			_ = json.NewEncoder(w).Encode(map[string]any{"approvals": []any{}, "pendingCount": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeSlxp.Close()

	ghAdapter := &GitHubPRAdapter{
		RunGH: func(_ context.Context, _ []string) ([]byte, error) {
			return []byte(`{"number":99,"title":"Cloud PR","url":"https://github.com/org/repo/pull/99","state":"OPEN","isDraft":false,"reviewDecision":"APPROVED","statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}],"updatedAt":"2026-12-24T01:05:00Z"}`), nil
		},
	}

	// --- P2 + P3 setup ---
	fakeChan := &fakeOutboundChannel{enabled: true}
	idleRex := &idleAwareMockRex{activeWithin: false} // Offline >= 10m => push to outbox!

	var permCalls atomic.Int32
	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Read-only mode") {
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "cron readonly ok"}, nil
			}
			// Request `npm ci` twice: 1st goes to human with RememberRule=true, 2nd auto-allows via space rule!
			n := permCalls.Add(1)
			opt, err := s.onPerm(pctx, harness.PermissionRequest{
				RPCRequestID: json.RawMessage(fmt.Sprintf(`"p2:%d"`, n)),
				SessionID:    s.id,
				ToolCall: harness.ToolCallInfo{
					Name:  "run_command",
					Title: "npm ci",
					Args:  json.RawMessage(`{"CommandLine":"npm ci"}`),
				},
				Options: []harness.PermissionOption{
					{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
					{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
				},
			})
			if err != nil {
				return harness.TurnResult{}, err
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "ran npm ci: " + opt}, nil
		},
	}

	orch, _, st := newTestOrchestrator(t, mh, nil, func(c *Config) {
		c.Rex = idleRex
		c.StitchLoopBaseURL = fakeSlxp.URL
		c.WatchAdapters = []WatchAdapter{
			&StitchLoopAdapter{BaseURL: fakeSlxp.URL},
			ghAdapter,
		}
		c.RuleMatcher = fakeRuleMatcher{}
		c.Channel = fakeChan
		c.ChannelRecipient = "self@example.com"
		c.IdleThreshold = 10 * time.Minute
	})

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "p123-s", Name: "P123", RepoPaths: []string{repo}})

	// 1. ExternalWatch polling + fingerprint dedupe + state transition notification.
	wLoop, err := orch.WatchAdd(ctx, ipc.WatchAddParams{
		SpaceID:     sp.ID,
		Kind:        store.WatchKindStitchLoop,
		ExternalRef: "slxp-abc",
		Title:       "Cloud refactor",
	})
	if err != nil {
		t.Fatalf("WatchAdd loop: %v", err)
	}
	wPR, err := orch.WatchAdd(ctx, ipc.WatchAddParams{
		SpaceID:     sp.ID,
		Kind:        store.WatchKindGitHubPR,
		ExternalRef: "https://github.com/org/repo/pull/99",
	})
	if err != nil {
		t.Fatalf("WatchAdd pr: %v", err)
	}

	poll1, err := orch.WatchPoll(ctx, ipc.WatchPollParams{})
	if err != nil || poll1.Polled != 2 || poll1.Changed != 2 {
		t.Fatalf("poll1 = %+v err=%v", poll1, err)
	}
	// Second poll with identical state -> 0 changes (fingerprint dedupe!).
	poll2, err := orch.WatchPoll(ctx, ipc.WatchPollParams{})
	if err != nil || poll2.Changed != 0 {
		t.Fatalf("poll2 expected 0 changes, got %+v err=%v", poll2, err)
	}
	// Transition stitch_loop task to COMPLETED -> watch marks done & enqueues chief_inbox.
	loopState.Store("COMPLETED")
	poll3, err := orch.WatchPoll(ctx, ipc.WatchPollParams{ID: wLoop.ID})
	if err != nil || poll3.Changed != 1 || poll3.Watches[0].Status != store.WatchStatusDone {
		t.Fatalf("poll3 expected COMPLETED->done transition, got %+v err=%v", poll3, err)
	}
	_ = wPR

	// 2. P2 PermissionRule RememberRule + P3 10-minute idle Outbox push.
	subPerm, _ := orch.Hub().Subscribe([]string{ipc.EventPermissionRequested})
	defer subPerm.Unsubscribe()

	it1, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Rule test 1"})
	d1, _ := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it1.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true,
		Goal:     "Install deps",
		DoneWhen: "Done",
	})

	var perm1 store.PendingPermission
	select {
	case ev := <-subPerm.Events:
		_ = json.Unmarshal(ev.Data, &perm1)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first npm ci permission")
	}

	// Wait briefly for the synchronous Immediate AttentionRouter -> Outbox flush right after EventPermissionRequested.
	outboxDeadline := time.Now().Add(2 * time.Second)
	sentCount := 0
	for time.Now().Before(outboxDeadline) {
		fakeChan.mu.Lock()
		sentCount = len(fakeChan.sent)
		fakeChan.mu.Unlock()
		if sentCount > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if sentCount == 0 {
		t.Fatalf("expected P3 outbox push when idle >= 10m, got 0 sends")
	}
	idleRex.mu.Lock()
	gotWindow := idleRex.lastWindow
	idleRex.mu.Unlock()
	if gotWindow != 10*time.Minute {
		t.Fatalf("idle threshold window = %v, want 10m", gotWindow)
	}
	// Verify channel_outbox captured PermissionID for Tapback correlation.
	var storedPermID string
	if err := st.DB().QueryRowContext(ctx, `SELECT permission_id FROM channel_outbox WHERE item_id = ? ORDER BY created_at DESC LIMIT 1`, it1.ID).Scan(&storedPermID); err != nil || storedPermID != perm1.ID {
		t.Fatalf("channel_outbox permission_id = %q (err=%v), want %q", storedPermID, err, perm1.ID)
	}

	// Approve with RememberRule=true (Space scope).
	decRes, err := orch.ItemDecide(ctx, ipc.ItemDecideParams{
		ItemID:       it1.ID,
		PermissionID: perm1.ID,
		Action:       "approve",
		RememberRule: true,
		RuleScope:    string(store.RuleScopeSpace),
	})
	if err != nil || decRes.Rule == nil {
		t.Fatalf("ItemDecide RememberRule failed: %+v err=%v", decRes, err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d1.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d1: %v", err)
	}

	// Second worker in same space runs `npm ci` -> MUST auto-allow with 0 human prompts!
	it2, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Rule test 2"})
	d2, _ := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it2.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true,
		Goal:     "Install deps again",
		DoneWhen: "Done",
	})
	res2, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d2.ID, TimeoutMS: 3000})
	if err != nil || res2.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("second npm ci worker failed to auto-allow via space rule: %+v err=%v", res2, err)
	}

	// 3. P3 Cron precheck: failing precheck -> 0 LLM dispatches; passing precheck -> dispatches readonly job.
	jobSkip, err := orch.CronAdd(ctx, ipc.CronAddParams{
		SpaceID:          sp.ID,
		Name:             "skip-job",
		ScheduleExpr:     "@every 5m",
		PrecheckCmd:      "exit 1",
		DispatchSpecJSON: `{"role":"readonly","goal":"never runs","done_when":"n/a"}`,
	})
	if err != nil {
		t.Fatalf("CronAdd skip-job: %v", err)
	}
	skipRes, err := orch.CronRunNow(ctx, ipc.CronRunNowParams{IDOrName: jobSkip.Name})
	if err != nil || skipRes.Triggered {
		t.Fatalf("expected failing precheck to skip with 0 LLM calls, got %+v err=%v", skipRes, err)
	}

	jobRun, err := orch.CronAdd(ctx, ipc.CronAddParams{
		SpaceID:          sp.ID,
		Name:             "run-job",
		ScheduleExpr:     "*/15 * * * *",
		PrecheckCmd:      "echo ALERT_FOUND",
		DispatchSpecJSON: `{"role":"readonly","goal":"inspect alert","done_when":"reported"}`,
	})
	if err != nil {
		t.Fatalf("CronAdd run-job: %v", err)
	}
	runRes, err := orch.CronRunNow(ctx, ipc.CronRunNowParams{IDOrName: jobRun.Name})
	if err != nil || !runRes.Triggered || runRes.DispatchID == "" || runRes.PrecheckOut != "ALERT_FOUND" {
		t.Fatalf("expected passing precheck to dispatch job, got %+v err=%v", runRes, err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: runRes.DispatchID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait cron dispatch: %v", err)
	}

	// Verify ChannelStatus & dry-run ChannelTest.
	chStatus, err := orch.ChannelStatus(ctx, ipc.ChannelStatusParams{})
	if err != nil || len(chStatus.Channels) != 1 || !chStatus.Channels[0].Healthy {
		t.Fatalf("ChannelStatus failed: %+v err=%v", chStatus, err)
	}
	chTest, err := orch.ChannelTest(ctx, ipc.ChannelTestParams{Channel: "imessage", DryRun: true})
	if err != nil || !chTest.OK || !chTest.DryRun {
		t.Fatalf("ChannelTest(dry_run) failed: %+v err=%v", chTest, err)
	}
	_ = st
}
