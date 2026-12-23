package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

// --- Test doubles for HarnessAdapter and RexController ---

type mockSession struct {
	id         string
	spec       harness.SessionSpec
	onPerm     harness.PermissionHandler
	onUpdate   harness.UpdateHandler
	promptFn   func(ctx context.Context, s *mockSession, text string) (harness.TurnResult, error)
	closed     atomic.Bool
	closeOrder *[]string
	orderMu    *sync.Mutex
}

func (m *mockSession) SessionID() string { return m.id }

func (m *mockSession) Prompt(ctx context.Context, text string) (harness.TurnResult, error) {
	if m.promptFn != nil {
		return m.promptFn(ctx, m, text)
	}
	return harness.TurnResult{
		SessionID:  m.id,
		StopReason: "end_turn",
		OutputText: "OK",
		Usage: harness.Usage{
			InputTokens:      1200,
			CachedReadTokens: 800,
			OutputTokens:     150,
			ThoughtTokens:    50,
			TotalTokens:      2200,
		},
	}, nil
}

func (m *mockSession) Cancel(_ context.Context) error { return nil }

func (m *mockSession) Close(_ context.Context) error {
	if m.closed.CompareAndSwap(false, true) && m.orderMu != nil && m.closeOrder != nil {
		m.orderMu.Lock()
		*m.closeOrder = append(*m.closeOrder, "close:"+m.id)
		m.orderMu.Unlock()
	}
	return nil
}

type mockHarness struct {
	mu       sync.Mutex
	seq      int
	specs    []harness.SessionSpec
	sessions []*mockSession
	promptFn func(ctx context.Context, s *mockSession, text string) (harness.TurnResult, error)
	orderMu  sync.Mutex
	order    []string
}

func (h *mockHarness) Name() string { return "mock-agy" }

func (h *mockHarness) StartSession(_ context.Context, spec harness.SessionSpec, onPerm harness.PermissionHandler, onUpdate harness.UpdateHandler) (harness.SessionHandle, error) {
	h.mu.Lock()
	h.seq++
	sid := spec.ResumeSessionID
	if sid == "" {
		sid = fmt.Sprintf("conv-mock-%04d", h.seq)
	}
	h.specs = append(h.specs, spec)
	sess := &mockSession{
		id:         sid,
		spec:       spec,
		onPerm:     onPerm,
		onUpdate:   onUpdate,
		promptFn:   h.promptFn,
		closeOrder: &h.order,
		orderMu:    &h.orderMu,
	}
	h.sessions = append(h.sessions, sess)
	h.mu.Unlock()
	return sess, nil
}

type mockRex struct {
	mu          sync.Mutex
	clientLive  bool
	statusLog   []StatusSnapshot
	stepInCalls []string
	leafCalls   []string
	orderMu     *sync.Mutex
	order       *[]string
}

func (r *mockRex) StepInAgy(_ context.Context, conversationID, worktreePath string) (StepInOutcome, error) {
	if r.orderMu != nil && r.order != nil {
		r.orderMu.Lock()
		*r.order = append(*r.order, "step_in:"+conversationID)
		r.orderMu.Unlock()
	}
	r.mu.Lock()
	r.stepInCalls = append(r.stepInCalls, conversationID+"@"+worktreePath)
	r.mu.Unlock()
	return StepInOutcome{SessionID: "bots-sess", WindowID: "win-1", BlockID: "blk-step-" + conversationID}, nil
}

func (r *mockRex) OpenLeafReview(_ context.Context, worktreePath, baseRef string) (LeafOutcome, error) {
	r.mu.Lock()
	r.leafCalls = append(r.leafCalls, "review:"+worktreePath+":"+baseRef)
	r.mu.Unlock()
	return LeafOutcome{Verdict: "approved", Comments: "LGTM"}, nil
}

func (r *mockRex) OpenLeafPlan(_ context.Context, planPath string) (LeafOutcome, error) {
	r.mu.Lock()
	r.leafCalls = append(r.leafCalls, "plan:"+planPath)
	r.mu.Unlock()
	return LeafOutcome{Verdict: "approved", Comments: "plan approved"}, nil
}

func (r *mockRex) UpdateStatus(_ context.Context, snap StatusSnapshot) error {
	r.mu.Lock()
	r.statusLog = append(r.statusLog, snap)
	r.mu.Unlock()
	return nil
}

func (r *mockRex) AnyClientActive(_ context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clientLive
}

func initTempRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "test-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Rex Test")
	git("config", "user.email", "rex@example.com")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	git("add", "app.go")
	git("commit", "-m", "init")
	return repo
}

func newTestOrchestrator(t *testing.T, h *mockHarness, rex *mockRex, opts func(*Config)) (*Orchestrator, *config.Paths, *store.Store) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "rb-home")
	t.Setenv(config.EnvHome, home)
	paths, err := config.Resolve()
	if err != nil {
		t.Fatalf("config.Resolve: %v", err)
	}
	if err := paths.Init(); err != nil {
		t.Fatalf("paths.Init: %v", err)
	}
	st, err := store.Open(context.Background(), paths.StateDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := Config{
		Paths:          paths,
		Store:          st,
		Harness:        h,
		Rex:            rex,
		CoalesceWindow: 40 * time.Millisecond,
	}
	if opts != nil {
		opts(&cfg)
	}
	orch, err := New(cfg)
	if err != nil {
		t.Fatalf("orchestrator.New: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = orch.Shutdown(shutCtx)
	})
	return orch, paths, st
}

func TestParallelWorkersSlotCapZeroPollutionAndReportOverflow(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	var (
		inFlight    atomic.Int32
		maxObserved atomic.Int32
		gate        = make(chan struct{})
		fourRunning = make(chan struct{})
		notifyOnce  sync.Once
	)
	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur == 4 {
				notifyOnce.Do(func() { close(fourRunning) })
			}
			defer inFlight.Add(-1)

			// Verify every worker runs sandboxed and received working_state constraint in SystemAppend.
			if !s.spec.Sandbox {
				return harness.TurnResult{}, errors.New("worker must run with Sandbox=true")
			}
			if !strings.Contains(s.spec.SystemAppend, "never touch global config") {
				return harness.TurnResult{}, errors.New("missing working_state constraint in SystemAppend")
			}

			// Verify worktree git status is 100% clean despite injected .agents/hooks.json!
			status, err := worktree.StatusPorcelain(pctx, s.spec.CWD)
			if err != nil || status != "" {
				return harness.TurnResult{}, fmt.Errorf("worktree polluted: status=%q err=%v", status, err)
			}

			select {
			case <-gate:
			case <-pctx.Done():
				return harness.TurnResult{}, pctx.Err()
			}

			// Produce a >4000-token output on the first session to verify report persistence & truncation.
			outText := "DONE_OK"
			if strings.HasSuffix(s.id, "0001") {
				outText = "HEAD_SIG " + strings.Repeat("word-token ", 5000) + " TAIL_SIG"
			}
			return harness.TurnResult{
				SessionID:  s.id,
				StopReason: "end_turn",
				OutputText: outText,
				Usage: harness.Usage{
					InputTokens:      3000,
					CachedReadTokens: 1500,
					OutputTokens:     250,
					ThoughtTokens:    80,
				},
			}, nil
		},
	}
	mrex := &mockRex{clientLive: true}
	orch, paths, st := newTestOrchestrator(t, mh, mrex, nil)

	// Verify EnsureChiefHome initializes isolated git repo, GEMINI.md, hooks.json.
	if err := orch.EnsureChiefHome(ctx); err != nil {
		t.Fatalf("EnsureChiefHome: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.ChiefHome, ".git")); err != nil {
		t.Fatalf("chief-home/.git missing: %v", err)
	}
	if _, err := os.Stat(paths.ChiefGeminiMD()); err != nil {
		t.Fatalf("chief-home/GEMINI.md missing: %v", err)
	}
	if _, err := os.Stat(paths.ChiefHooksJSON()); err != nil {
		t.Fatalf("chief-home/.agents/hooks.json missing: %v", err)
	}

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "parallel-space",
		Name:      "Parallel Space",
		Objective: "Test 4-slot cap and worktree isolation",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	if _, err := orch.StateAdd(ctx, ipc.StateAddParams{
		Scope:   store.SpaceScope(sp.ID),
		Kind:    store.WorkingStateKindConstraint,
		Content: "never touch global config",
	}); err != nil {
		t.Fatalf("StateAdd: %v", err)
	}

	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{
		SpaceID: sp.ID,
		Title:   "Run 6 workers under 4-slot cap",
	})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}

	// Launch 6 worker dispatches; only 4 may run concurrently, 2 must stay queued until slots free.
	dispIDs := make([]string, 6)
	for i := 0; i < 6; i++ {
		d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
			ItemID:   it.ID,
			RepoPath: repo,
			Role:     store.DispatchRoleWorker,
			Goal:     fmt.Sprintf("Worker task %d", i),
			DoneWhen: "Tests green",
		})
		if err != nil {
			t.Fatalf("DispatchStart #%d: %v", i, err)
		}
		dispIDs[i] = d.ID
	}

	select {
	case <-fourRunning:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for 4 concurrent workers")
	}
	time.Sleep(60 * time.Millisecond)
	if maxObserved.Load() > 4 {
		t.Fatalf("concurrency cap violated: maxObserved=%d > 4", maxObserved.Load())
	}

	// Verify 2 dispatches are still queued while 4 are running.
	queued, err := st.ListDispatches(ctx, store.ListDispatchesFilter{States: []store.DispatchState{store.DispatchStateQueued}})
	if err != nil || len(queued) != 2 {
		t.Fatalf("queued dispatches = %d (err=%v), want 2", len(queued), err)
	}

	// Release gate and wait for all 6 dispatches to finish via DispatchWait.
	close(gate)
	waitRes, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{
		ItemID:    it.ID,
		TimeoutMS: 5000,
	})
	if err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}
	if len(waitRes.Dispatches) != 6 {
		t.Fatalf("expected 6 dispatches, got %d", len(waitRes.Dispatches))
	}

	foundReport := false
	for _, d := range waitRes.Dispatches {
		if d.State != store.DispatchStateDone {
			t.Fatalf("dispatch %s state = %q (summary=%q), want done", d.ID, d.State, d.FinalSummary)
		}
		if d.WorktreePath == "" {
			t.Fatalf("worker dispatch %s missing worktree_path", d.ID)
		}
		if d.FinalReportPath != "" {
			foundReport = true
			raw, rErr := os.ReadFile(d.FinalReportPath)
			if rErr != nil || !strings.Contains(string(raw), "HEAD_SIG") || !strings.Contains(string(raw), "TAIL_SIG") {
				t.Fatalf("full report on disk invalid: path=%s err=%v", d.FinalReportPath, rErr)
			}
			if !strings.Contains(d.FinalSummary, "truncated") {
				t.Fatalf("expected truncated final_summary for large output")
			}
		}
	}
	if !foundReport {
		t.Fatalf("expected at least one >4k token dispatch to persist final_report_path")
	}

	// Verify Token accounting recorded all 6 turns.
	daily, err := st.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("GetDailyMetrics: %v", err)
	}
	if daily.TurnCount != 6 || daily.InputTokens != 18000 || daily.CachedTokens != 9000 {
		t.Fatalf("unexpected daily metrics: %+v", daily)
	}

	// Verify readonly dispatch does NOT create a worktree and uses mode=plan.
	roDisp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "Audit repo",
		DoneWhen: "Report ready",
	})
	if err != nil {
		t.Fatalf("DispatchStart readonly: %v", err)
	}
	roWait, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: roDisp.ID, TimeoutMS: 3000})
	if err != nil || len(roWait.Dispatches) != 1 || roWait.Dispatches[0].WorktreePath != "" || roWait.Dispatches[0].Mode != store.DispatchModePlan {
		t.Fatalf("unexpected readonly dispatch: %+v err=%v", roWait, err)
	}
}

func TestPermissionBlockAndItemDecideWakeupAndAttentionMetrics(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	var receivedOption atomic.Value
	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			opt, err := s.onPerm(pctx, harness.PermissionRequest{
				RPCRequestID: json.RawMessage(`"jetski-acp-front:2"`),
				SessionID:    s.id,
				ToolCall: harness.ToolCallInfo{
					Name:  "run_command",
					Title: "git push origin main",
					Args:  json.RawMessage(`{"CommandLine":"git push origin main"}`),
				},
				Options: []harness.PermissionOption{
					{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
					{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
				},
				AutoReview: json.RawMessage(`{"reason":"irreversible remote git write"}`),
			})
			if err != nil {
				return harness.TurnResult{}, err
			}
			receivedOption.Store(opt)
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "resumed after " + opt}, nil
		},
	}

	var (
		digestMu sync.Mutex
		digests  []AttentionDigest
	)
	mrex := &mockRex{clientLive: false} // Offline client => ShouldPushIM=true
	orch, _, st := newTestOrchestrator(t, mh, mrex, func(c *Config) {
		c.AttentionSink = func(_ context.Context, d AttentionDigest) {
			digestMu.Lock()
			digests = append(digests, d)
			digestMu.Unlock()
		}
	})

	// Subscribe to real-time IPC events before dispatching.
	sub, _ := orch.Hub().Subscribe([]string{ipc.EventPermissionRequested, ipc.EventPermissionResolved})
	defer sub.Unsubscribe()

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "perm-s", Name: "Perm Space", RepoPaths: []string{repo}})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Perm test item"})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}
	disp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Push branch",
		DoneWhen: "Pushed",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}

	// Wait for EventPermissionRequested over EventHub.
	var perm store.PendingPermission
	select {
	case ev := <-sub.Events:
		if ev.Type != ipc.EventPermissionRequested {
			t.Fatalf("expected permission.requested, got %s", ev.Type)
		}
		if err := json.Unmarshal(ev.Data, &perm); err != nil {
			t.Fatalf("unmarshal permission event: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for permission.requested")
	}
	if perm.RPCRequestID != `"jetski-acp-front:2"` {
		t.Fatalf("persisted rpc_request_id = %q, want verbatim JSON string", perm.RPCRequestID)
	}

	// Confirm Item is in needs_you(permission) and Dispatch is blocked_perm.
	curItem, err := st.GetItem(ctx, it.ID)
	if err != nil || curItem.Status != store.ItemStatusNeedsYou || curItem.NeedsYouKind != store.NeedsYouPermission {
		t.Fatalf("expected needs_you(permission), got %+v err=%v", curItem, err)
	}
	curDisp, err := st.GetDispatch(ctx, disp.ID)
	if err != nil || curDisp.State != store.DispatchStateBlockedPerm {
		t.Fatalf("expected blocked_perm dispatch, got %+v err=%v", curDisp, err)
	}

	// Approve via ItemDecide -> unblocks worker ACP handler immediately.
	decRes, err := orch.ItemDecide(ctx, ipc.ItemDecideParams{
		ItemID:       it.ID,
		PermissionID: perm.ID,
		Action:       "approve",
	})
	if err != nil {
		t.Fatalf("ItemDecide: %v", err)
	}
	if decRes.Permission.ChosenOptionID != "allow" || !decRes.Item.SeenActed {
		t.Fatalf("unexpected ItemDecide result: %+v", decRes)
	}

	// Wait for worker dispatch to complete with received option "allow".
	waitRes, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: disp.ID, TimeoutMS: 3000})
	if err != nil || waitRes.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("dispatch did not finish after approve: %+v err=%v", waitRes, err)
	}
	if got := receivedOption.Load(); got != "allow" {
		t.Fatalf("PermissionHandler received option = %v, want allow", got)
	}

	// Verify human interruption & AttentionRouter immediate flush recorded.
	daily, err := st.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil || daily.HumanInterruptions != 1 || daily.BoundaryChars == 0 {
		t.Fatalf("expected 1 human interruption with boundary_chars > 0, got %+v (err=%v)", daily, err)
	}
	digestMu.Lock()
	gotDigests := len(digests)
	shouldPush := gotDigests > 0 && digests[0].ShouldPushIM
	digestMu.Unlock()
	if gotDigests == 0 || !shouldPush {
		t.Fatalf("expected immediate AttentionDigest with ShouldPushIM=true, got count=%d shouldPush=%v", gotDigests, shouldPush)
	}
}

func TestIndependentReviewLockRefusesCloseUntilClaimedAndRework(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	var (
		mu              sync.Mutex
		reviewerPrompts []string
		reworkPrompts   []string
	)
	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			mu.Lock()
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				reviewerPrompts = append(reviewerPrompts, text)
				mu.Unlock()
				return harness.TurnResult{
					SessionID:  s.id,
					StopReason: "end_turn",
					OutputText: "Checked diff thoroughly.\nVERDICT: pass",
				}, nil
			}
			if strings.Contains(text, "Rework requested") {
				reworkPrompts = append(reworkPrompts, text)
				mu.Unlock()
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Rework applied"}, nil
			}
			mu.Unlock()
			// Simulate worker modifying a file inside its isolated worktree.
			_ = os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\n// feature implemented\n"), 0o644)
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Feature done"}, nil
		},
	}
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "rev-s", Name: "Rev Space", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Feature needing review"})

	wDisp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Add feature comment",
		DoneWhen: "app.go updated",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: wDisp.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait worker: %v", err)
	}

	// Dispatch independent review -> locks item (review_locked=1).
	revRes, err := orch.DispatchReview(ctx, ipc.DispatchReviewParams{OfDispatchID: wDisp.ID})
	if err != nil {
		t.Fatalf("DispatchReview: %v", err)
	}
	if !revRes.Item.ReviewLocked || revRes.Dispatch.ReviewOfID != wDisp.ID {
		t.Fatalf("expected locked item & review_of_id linkage: %+v", revRes)
	}

	// Hard refusal: closing item while review_locked=1 MUST fail with ErrReviewLocked!
	if _, err := orch.ItemClose(ctx, ipc.ItemCloseParams{
		ItemID:          revRes.Item.ID,
		ExpectedVersion: revRes.Item.Version,
		Note:            "premature close",
	}); !errors.Is(err, store.ErrReviewLocked) {
		t.Fatalf("ItemClose while review_locked err = %v, want ErrReviewLocked", err)
	}

	// Wait for independent reviewer to finish and check its prompt received git diff (not worker chat).
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: revRes.Dispatch.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait reviewer: %v", err)
	}
	mu.Lock()
	gotRevPrompt := ""
	if len(reviewerPrompts) > 0 {
		gotRevPrompt = reviewerPrompts[0]
	}
	mu.Unlock()
	if !strings.Contains(gotRevPrompt, "// feature implemented") || !strings.Contains(gotRevPrompt, "Add feature comment") {
		t.Fatalf("reviewer prompt missing worktree diff or goal:\n%s", gotRevPrompt)
	}

	// Test rework on same worker dispatch (reuses same worktree & conversation_id).
	rwDisp, err := orch.DispatchRework(ctx, ipc.DispatchReworkParams{
		DispatchID: wDisp.ID,
		Feedback:   "Please tighten edge case handling",
	})
	if err != nil {
		t.Fatalf("DispatchRework: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: rwDisp.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait rework: %v", err)
	}
	mu.Lock()
	rwCount := len(reworkPrompts)
	mu.Unlock()
	if rwCount != 1 {
		t.Fatalf("expected 1 rework prompt, got %d", rwCount)
	}

	// Claim review verdict -> unlocks item -> ItemClose now succeeds.
	claimRes, err := orch.DispatchClaimVerdict(ctx, ipc.DispatchClaimVerdictParams{
		ReviewDispatchID: revRes.Dispatch.ID,
	})
	if err != nil {
		t.Fatalf("DispatchClaimVerdict: %v", err)
	}
	if claimRes.Dispatch.Verdict != store.DispatchVerdictPass || claimRes.Item.ReviewLocked {
		t.Fatalf("expected unlocked pass verdict: %+v", claimRes)
	}

	closed, err := orch.ItemClose(ctx, ipc.ItemCloseParams{
		ItemID:          claimRes.Item.ID,
		ExpectedVersion: claimRes.Item.Version,
		Note:            "verified and approved",
	})
	if err != nil || closed.Status != store.ItemStatusDone {
		t.Fatalf("ItemClose after claim failed: %+v err=%v", closed, err)
	}
	_ = st
}

func TestStepInClosesACPBeforeTakeoverHandBackLeafAndTriageEscalation(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	promptStarted := make(chan struct{}, 1)
	mh := &mockHarness{}
	mrex := &mockRex{
		clientLive: true,
		orderMu:    &mh.orderMu,
		order:      &mh.order,
	}
	mh.promptFn = func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
		select {
		case promptStarted <- struct{}{}:
		default:
		}
		// Block until canceled by Step-in.
		<-pctx.Done()
		return harness.TurnResult{}, pctx.Err()
	}

	orch, _, st := newTestOrchestrator(t, mh, mrex, func(c *Config) {
		c.MaxTriageAttempts = 2
	})
	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "step-s", Name: "Step Space", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Step-in item"})

	disp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Long running task",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	select {
	case <-promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("worker prompt never started")
	}

	// Execute Step-in: MUST close ACP SessionHandle BEFORE calling RexController.StepInAgy!
	stepRes, err := orch.DispatchStepIn(ctx, ipc.DispatchStepInParams{DispatchID: disp.ID})
	if err != nil {
		t.Fatalf("DispatchStepIn: %v", err)
	}
	if stepRes.State != store.DispatchStateHandedToHuman || stepRes.ConversationID == "" || stepRes.RexBlockID == "" {
		t.Fatalf("unexpected StepIn result: %+v", stepRes)
	}

	mh.orderMu.Lock()
	orderCopy := append([]string(nil), mh.order...)
	mh.orderMu.Unlock()
	if len(orderCopy) < 2 || !strings.HasPrefix(orderCopy[0], "close:") || !strings.HasPrefix(orderCopy[1], "step_in:") {
		t.Fatalf("Step-in ordering violated (must Close ACP before StepInAgy): got %v", orderCopy)
	}

	// Open Leaf review on the worktree & check item_events recorded verdict.
	leafRes, err := orch.DispatchOpenLeaf(ctx, ipc.DispatchOpenLeafParams{
		DispatchID: disp.ID,
		Mode:       "review",
	})
	if err != nil || leafRes.Verdict != "approved" {
		t.Fatalf("DispatchOpenLeaf failed: %+v err=%v", leafRes, err)
	}

	// Hand back returns dispatch to done.
	hbRes, err := orch.DispatchHandBack(ctx, ipc.DispatchHandBackParams{
		DispatchID: disp.ID,
		Summary:    "Finished manually",
	})
	if err != nil || hbRes.Dispatch.State != store.DispatchStateDone {
		t.Fatalf("DispatchHandBack failed: %+v err=%v", hbRes, err)
	}

	// Verify L1 Triage -> L2 triage_timeout escalation on repeated worker failures.
	mh.mu.Lock()
	mh.promptFn = func(_ context.Context, _ *mockSession, _ string) (harness.TurnResult, error) {
		return harness.TurnResult{}, errors.New("simulated worker crash")
	}
	mh.mu.Unlock()

	itFail, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Flaky item"})
	dFail, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   itFail.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "Crash test",
		DoneWhen: "Never",
	})
	if err != nil {
		t.Fatalf("DispatchStart flaky: %v", err)
	}
	_, _ = orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dFail.ID, TimeoutMS: 3000})

	// After 1st failure (MaxTriageAttempts=2): item must be in L1 triage (NOT needs_you yet).
	after1, err := st.GetItem(ctx, itFail.ID)
	if err != nil || after1.Status != store.ItemStatusTriage {
		t.Fatalf("after 1st failure expected item status=triage, got %+v err=%v", after1, err)
	}

	// Rework -> 2nd failure hits MaxTriageAttempts=2 -> escalates to L2 needs_you(triage_timeout).
	if _, err := orch.DispatchRework(ctx, ipc.DispatchReworkParams{DispatchID: dFail.ID, Feedback: "try again"}); err != nil {
		t.Fatalf("DispatchRework flaky: %v", err)
	}
	_, _ = orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dFail.ID, TimeoutMS: 3000})

	after2, err := st.GetItem(ctx, itFail.ID)
	if err != nil || after2.Status != store.ItemStatusNeedsYou || after2.NeedsYouKind != store.NeedsYouTriageTimeout {
		t.Fatalf("after 2nd failure expected needs_you(triage_timeout), got %+v err=%v", after2, err)
	}

	// Verify AttentionRouter coalesces non-urgent events over CoalesceWindow and silences IM when clientLive=true.
	var (
		cMu        sync.Mutex
		coalDigest []AttentionDigest
	)
	rActive := NewAttentionRouter(30*time.Millisecond, &mockRex{clientLive: true}, func(_ context.Context, d AttentionDigest) {
		cMu.Lock()
		coalDigest = append(coalDigest, d)
		cMu.Unlock()
	})
	defer rActive.Close()
	rActive.Route(ctx, AttentionEvent{ItemID: "i1", Kind: store.NeedsYouCodeReview, Summary: "ready 1"}, StatusSnapshot{NeedsYouCount: 1})
	rActive.Route(ctx, AttentionEvent{ItemID: "i2", Kind: store.NeedsYouPlanReview, Summary: "ready 2"}, StatusSnapshot{NeedsYouCount: 2})
	time.Sleep(80 * time.Millisecond)
	cMu.Lock()
	if len(coalDigest) != 1 || len(coalDigest[0].Events) != 2 || coalDigest[0].ShouldPushIM {
		t.Fatalf("expected 1 coalesced digest with 2 events and ShouldPushIM=false when client active, got %+v", coalDigest)
	}
	cMu.Unlock()

	// Verify full end-to-end IPC Server + Client round-trip backed by Orchestrator.IPCService().
	sockDir, err := os.MkdirTemp("/tmp", "rborch-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "d.sock")

	srv, err := ipc.NewServer(sockPath, orch.IPCService(), orch.Hub())
	if err != nil {
		t.Fatalf("ipc.NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("ipc.Server.Start: %v", err)
	}
	defer func() {
		sc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
	}()

	cli, err := ipc.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("ipc.Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	snap, err := cli.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil || len(snap.Spaces) == 0 || snap.MaxSlots != DefaultMaxSlots {
		t.Fatalf("IPC SnapshotGet failed: %+v err=%v", snap, err)
	}
	if _, err := cli.ChiefPrompt(ctx, ipc.ChiefPromptParams{Text: "L3"}); !ipc.IsCode(err, ipc.CodeNotImplemented) {
		t.Fatalf("expected CodeNotImplemented for L3 chief.prompt in Phase 0, got %v", err)
	}
}

func TestOrchestratorRegressionFixes(t *testing.T) {
	ctx := context.Background()

	// Regression #4a: repository path containing spaces must sanitize repoSlug cleanly.
	spacedRepo := filepath.Join(t.TempDir(), "my spaced repo")
	if err := os.MkdirAll(spacedRepo, 0o755); err != nil {
		t.Fatalf("mkdir spacedRepo: %v", err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Rex"},
		{"config", "user.email", "rex@example.com"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", spacedRepo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(spacedRepo, "f.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	for _, args := range [][]string{{"add", "f.txt"}, {"commit", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", spacedRepo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	// Regression #4b: UTF-8 boundary diff truncation must never produce invalid UTF-8.
	zh := strings.Repeat("中文差异行\n", 5000)
	cut := truncateUTF8Bytes(zh, 64*1024)
	if len(cut) > 64*1024 || !strings.HasSuffix(cut, "中") && !strings.HasSuffix(cut, "文") && !strings.HasSuffix(cut, "差") && !strings.HasSuffix(cut, "异") && !strings.HasSuffix(cut, "行") && !strings.HasSuffix(cut, "\n") {
		t.Fatalf("truncateUTF8Bytes broke UTF-8 boundary: len=%d", len(cut))
	}

	// Regression #3: parseVerdictFromSummary must fail closed (never default to pass).
	for _, ambiguous := range []string{"", "Looks mostly fine.", "Truncated output without verdict"} {
		if v, ok := parseVerdictFromSummary(ambiguous); ok || v != "" {
			t.Fatalf("parseVerdictFromSummary(%q) = (%q, %v), want fail-closed ('', false)", ambiguous, v, ok)
		}
	}
	if v, ok := parseVerdictFromSummary("All tests green.\n**VERDICT: pass**"); !ok || v != store.DispatchVerdictPass {
		t.Fatalf("parseVerdictFromSummary(markdown pass) = (%q, %v)", v, ok)
	}

	// Regression #1 + #2 + #3 + #4c (ItemClose worktree cleanup):
	// Run with MaxSlots=1 to exercise DispatchRework slot-full rollback AND StepIn racing with slow Close.
	gate := make(chan struct{})
	started := make(chan struct{}, 4)
	var mode atomic.Int32 // 0 = fast done, 1 = block until canceled/gate, 2 = ambiguous reviewer output

	mh := &mockHarness{}
	mh.promptFn = func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
		switch mode.Load() {
		case 1:
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-gate:
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "done"}, nil
			case <-pctx.Done():
				return harness.TurnResult{}, pctx.Err()
			}
		case 2:
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "ambiguous report without verdict line"}, nil
		default:
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "done"}, nil
		}
	}
	mrex := &mockRex{clientLive: true}
	orch, _, st := newTestOrchestrator(t, mh, mrex, func(c *Config) {
		c.MaxSlots = 1
	})

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "reg-s", Name: "Reg", RepoPaths: []string{spacedRepo}})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Regression item"})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}

	// Worker on spacedRepo finishes -> worktree created cleanly.
	d1, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: spacedRepo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Edit in spaced repo",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d1: %v", err)
	}
	res1, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d1.ID, TimeoutMS: 3000})
	if err != nil || res1.Dispatches[0].State != store.DispatchStateDone || res1.Dispatches[0].WorktreePath == "" {
		t.Fatalf("d1 on spacedRepo failed: %+v err=%v", res1, err)
	}
	wtPath := res1.Dispatches[0].WorktreePath

	// Regression #2: Occupy the only slot (MaxSlots=1) with d2, then try DispatchRework(d1) ->
	// MUST return ErrConflict AND restore d1.State back to `done` (NOT leave it stuck in `queued`).
	mode.Store(1)
	d2, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: spacedRepo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "Occupy slot",
		DoneWhen: "Blocked",
	})
	if err != nil {
		t.Fatalf("DispatchStart d2: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("d2 never started")
	}

	if _, err := orch.DispatchRework(ctx, ipc.DispatchReworkParams{
		DispatchID: d1.ID,
		Feedback:   "should fail cleanly when slots full",
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("DispatchRework while slots full err = %v, want ErrConflict", err)
	}
	d1After, err := st.GetDispatch(ctx, d1.ID)
	if err != nil || d1After.State != store.DispatchStateDone {
		t.Fatalf("d1 state corrupted after failed rework: got %+v (want done), err=%v", d1After, err)
	}

	// Regression #1: StepIn on running d2 must NEVER race with handleWorkerFailure to mark d2=failed or item=triage.
	stepRes, err := orch.DispatchStepIn(ctx, ipc.DispatchStepInParams{DispatchID: d2.ID})
	if err != nil || stepRes.State != store.DispatchStateHandedToHuman {
		t.Fatalf("DispatchStepIn d2 failed: %+v err=%v", stepRes, err)
	}
	time.Sleep(50 * time.Millisecond)
	d2After, err := st.GetDispatch(ctx, d2.ID)
	if err != nil || d2After.State != store.DispatchStateHandedToHuman {
		t.Fatalf("d2 state raced after StepIn: got %q, want handed_to_human (err=%v)", d2After.State, err)
	}
	itAfterStep, _ := st.GetItem(ctx, it.ID)
	if itAfterStep.Status == store.ItemStatusTriage {
		t.Fatalf("item erroneously moved to triage during StepIn race")
	}
	// Hand back d2 to free the slot.
	if _, err := orch.DispatchHandBack(ctx, ipc.DispatchHandBackParams{DispatchID: d2.ID}); err != nil {
		t.Fatalf("DispatchHandBack d2: %v", err)
	}
	close(gate)

	// Regression #3: Ambiguous reviewer output must fail closed when claiming without explicit verdict.
	mode.Store(2)
	revRes, err := orch.DispatchReview(ctx, ipc.DispatchReviewParams{OfDispatchID: d1.ID})
	if err != nil {
		t.Fatalf("DispatchReview: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: revRes.Dispatch.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait rev: %v", err)
	}
	if _, err := orch.DispatchClaimVerdict(ctx, ipc.DispatchClaimVerdictParams{
		ReviewDispatchID: revRes.Dispatch.ID,
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("DispatchClaimVerdict on ambiguous report err = %v, want ErrInvalidInput (fail-closed)", err)
	}
	// Item must STILL be review_locked!
	stillLocked, _ := st.GetItem(ctx, it.ID)
	if !stillLocked.ReviewLocked {
		t.Fatalf("item unlocked despite ambiguous verdict rejection")
	}
	// Explicit verdict succeeds, then ItemClose removes the finished worktree checkout cleanly.
	claimed, err := orch.DispatchClaimVerdict(ctx, ipc.DispatchClaimVerdictParams{
		ReviewDispatchID: revRes.Dispatch.ID,
		Verdict:          store.DispatchVerdictPass,
	})
	if err != nil {
		t.Fatalf("explicit DispatchClaimVerdict: %v", err)
	}
	if _, err := orch.ItemClose(ctx, ipc.ItemCloseParams{
		ItemID:          claimed.Item.ID,
		ExpectedVersion: claimed.Item.Version,
	}); err != nil {
		t.Fatalf("ItemClose: %v", err)
	}
	if _, statErr := os.Stat(wtPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected finished worktree %s to be cleaned up on ItemClose, statErr=%v", wtPath, statErr)
	}
}
