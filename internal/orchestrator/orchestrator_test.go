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
	fixedID  string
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
		if h.fixedID != "" {
			sid = h.fixedID
		} else {
			sid = fmt.Sprintf("conv-mock-%04d", h.seq)
		}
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
		NoReview: true, // test exercises manual DispatchReview -> lock -> ClaimVerdict flow explicitly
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

	// Verify stateless AttentionRouter emits immediately (no in-memory timers) and silences IM when clientLive=true.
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
	cMu.Lock()
	if len(coalDigest) != 2 || coalDigest[0].ShouldPushIM || coalDigest[1].ShouldPushIM {
		t.Fatalf("expected 2 immediate transactional digests with ShouldPushIM=false when client active, got %+v", coalDigest)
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

	// Worker on spacedRepo finishes -> explicit worktree created cleanly.
	d1, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:        it.ID,
		RepoPath:      spacedRepo,
		Role:          store.DispatchRoleWorker,
		WorkspaceMode: store.WorkspaceModeWorktree,
		Goal:          "Edit in spaced repo",
		DoneWhen:      "Done",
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

func TestDispatchDefaultModelAndThoughtLevel(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			return harness.TurnResult{
				SessionID:  s.id,
				StopReason: "end_turn",
				OutputText: "All checks passed.\nVERDICT: pass",
			}, nil
		},
	}
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "defaults-s",
		Name:      "Defaults Space",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{
		SpaceID: sp.ID,
		Title:   "Default model & thought check",
	})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}

	// 1. DispatchStart without Model / ThoughtLevel -> defaults to gemini-4-neon + medium.
	wDisp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Check worker defaults",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: wDisp.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait worker: %v", err)
	}
	gotWorker, err := st.GetDispatch(ctx, wDisp.ID)
	if err != nil {
		t.Fatalf("GetDispatch worker: %v", err)
	}
	if gotWorker.Model != "gemini-4-neon" || gotWorker.ThoughtLevel != store.ThoughtLevelMedium {
		t.Fatalf("worker defaults = (%q, %q), want (\"gemini-4-neon\", \"medium\")", gotWorker.Model, gotWorker.ThoughtLevel)
	}

	// 2. DispatchReview without Model / ThoughtLevel -> defaults to gemini-4-neon + medium.
	revRes, err := orch.DispatchReview(ctx, ipc.DispatchReviewParams{
		OfDispatchID: wDisp.ID,
	})
	if err != nil {
		t.Fatalf("DispatchReview: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: revRes.Dispatch.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait reviewer: %v", err)
	}
	gotReviewer, err := st.GetDispatch(ctx, revRes.Dispatch.ID)
	if err != nil {
		t.Fatalf("GetDispatch reviewer: %v", err)
	}
	if gotReviewer.Model != "gemini-4-neon" || gotReviewer.ThoughtLevel != store.ThoughtLevelMedium {
		t.Fatalf("reviewer defaults = (%q, %q), want (\"gemini-4-neon\", \"medium\")", gotReviewer.Model, gotReviewer.ThoughtLevel)
	}

	// 3. Verify harness SessionSpecs also received the exact defaults for both sessions.
	mh.mu.Lock()
	specs := append([]harness.SessionSpec(nil), mh.specs...)
	mh.mu.Unlock()
	if len(specs) != 2 {
		t.Fatalf("expected 2 harness sessions (worker + reviewer), got %d", len(specs))
	}
	for i, spc := range specs {
		if spc.Model != "gemini-4-neon" || spc.ThoughtLevel != "medium" {
			t.Fatalf("session spec[%d] = (%q, %q), want (\"gemini-4-neon\", \"medium\")", i, spc.Model, spc.ThoughtLevel)
		}
	}
}

func TestProgressTrackerCapCoalescingAndPathSanitization(t *testing.T) {
	// 1. Path sanitization for verbose relative & worktree-prefixed paths.
	cases := []struct {
		title string
		wt    string
		want  string
	}{
		{
			title: "Read ../../../../../.gemini/antigravity-cli/mcp/slxp/loop_pull_diff.json",
			wt:    "/tmp/wt/repo/dsp_1",
			want:  "Read loop_pull_diff.json",
		},
		{
			title: "Edit /tmp/wt/repo/dsp_1/internal/ipc/server.go",
			wt:    "/tmp/wt/repo/dsp_1",
			want:  "Edit internal/ipc/server.go",
		},
		{
			title: "Read /Users/tester/a/b/c/deep_config.yaml",
			wt:    "/tmp/wt/repo/dsp_1",
			want:  "Read deep_config.yaml",
		},
		{
			title: "Fetch https://example.com/a/b/c/d.json",
			wt:    "/tmp/wt/repo/dsp_1",
			want:  "Fetch https://example.com/a/b/c/d.json",
		},
		{
			title: "path=../../../foo/bar/baz.go",
			wt:    "",
			want:  "path=baz.go",
		},
	}
	for _, tc := range cases {
		if got := SanitizeToolTitle(tc.title, tc.wt); got != tc.want {
			t.Errorf("SanitizeToolTitle(%q, %q) = %q, want %q", tc.title, tc.wt, got, tc.want)
		}
	}

	// 2. Per-dispatch ring buffer cap (200 events) + dispatch LRU cap (32 dispatches).
	pt := newProgressTracker(progressMaxRetainedDispatches, progressMaxEventsPerDispatch)
	for i := 1; i <= 250; i++ {
		pt.RecordToolUpdate("dsp_big", "", "tool_call", &harness.ToolCallInfo{
			ToolCallID: fmt.Sprintf("call_%d", i),
			Name:       "run_command",
			Title:      fmt.Sprintf("step %d", i),
			Status:     "completed",
		})
	}
	evs, steps := pt.Snapshot("dsp_big", 500) // capped at 200
	if len(evs) != 200 || steps != 250 {
		t.Fatalf("ring buffer cap: len=%d steps=%d, want 200 and 250", len(evs), steps)
	}
	if evs[0].Seq != 51 || evs[len(evs)-1].Seq != 250 {
		t.Fatalf("ring buffer seq window = [%d..%d], want [51..250]", evs[0].Seq, evs[len(evs)-1].Seq)
	}
	// Default limit (0 -> 100) returns latest 100 events.
	defEvs, _ := pt.Snapshot("dsp_big", 0)
	if len(defEvs) != 100 || defEvs[0].Seq != 151 || defEvs[99].Seq != 250 {
		t.Fatalf("default limit window = len %d [%d..%d], want 100 [151..250]", len(defEvs), defEvs[0].Seq, defEvs[len(defEvs)-1].Seq)
	}

	// Eviction beyond 32 retained dispatches.
	ptLRU := newProgressTracker(32, 200)
	for i := 1; i <= 35; i++ {
		ptLRU.RecordState(fmt.Sprintf("dsp_%02d", i), "started", "in_progress", "")
	}
	evicted, _ := ptLRU.Snapshot("dsp_01", 10)
	kept, _ := ptLRU.Snapshot("dsp_35", 10)
	if len(evicted) != 0 || len(kept) != 1 {
		t.Fatalf("LRU eviction failed: evicted=%d kept=%d, want 0 and 1", len(evicted), len(kept))
	}

	// 3. Consecutive agent_message chunks coalesce into 1 tail event capped at ~400 runes & throttled.
	t0 := time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)
	ev1, _, pub1 := pt.RecordAgentMessage("dsp_msg", "Analyzing ", t0)
	ev2, _, pub2 := pt.RecordAgentMessage("dsp_msg", "the codebase", t0.Add(50*time.Millisecond))
	ev3, _, pub3 := pt.RecordAgentMessage("dsp_msg", " now.", t0.Add(300*time.Millisecond))
	if !pub1 || pub2 || !pub3 {
		t.Fatalf("agent_message throttle unexpected: pub1=%v pub2=%v pub3=%v, want true/false/true", pub1, pub2, pub3)
	}
	if ev1.Seq != ev2.Seq || ev2.Seq != ev3.Seq {
		t.Fatalf("expected coalesced single seq, got %d/%d/%d", ev1.Seq, ev2.Seq, ev3.Seq)
	}
	if ev3.Detail != "Analyzing the codebase now." {
		t.Fatalf("coalesced detail = %q", ev3.Detail)
	}
	// Overflow detail > 400 runes must cap cleanly.
	longChunk := strings.Repeat("中文摘要", 150) // 600 runes
	ev4, _, _ := pt.RecordAgentMessage("dsp_msg", longChunk, t0.Add(time.Second))
	if rc := len([]rune(ev4.Detail)); rc > progressAgentDetailMaxRunes {
		t.Fatalf("coalesced agent_message detail rune count = %d > %d", rc, progressAgentDetailMaxRunes)
	}
}

func TestDispatchProgressRPCAndLiveEventPayload(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			// Emit realistic ACP updates: tool_call -> tool_call_update -> agent_message_chunk stream -> modify file.
			s.onUpdate(harness.SessionUpdate{
				SessionID: s.id,
				Type:      "tool_call",
				ToolCall: &harness.ToolCallInfo{
					ToolCallID: "tc_1",
					Name:       "read_file",
					Title:      "../../../../../.gemini/antigravity-cli/mcp/slxp/loop_pull_diff.json",
					Status:     "pending",
				},
			})
			s.onUpdate(harness.SessionUpdate{
				SessionID: s.id,
				Type:      "tool_call_update",
				ToolCall: &harness.ToolCallInfo{
					ToolCallID: "tc_1",
					Name:       "read_file",
					Title:      "../../../../../.gemini/antigravity-cli/mcp/slxp/loop_pull_diff.json",
					Status:     "completed",
				},
			})
			s.onUpdate(harness.SessionUpdate{
				SessionID: s.id,
				Type:      "agent_message_chunk",
				Text:      "Editing app.go ",
			})
			s.onUpdate(harness.SessionUpdate{
				SessionID: s.id,
				Type:      "agent_message_chunk",
				Text:      "to add greeting.\n",
			})
			_ = os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\n// live progress edit\n"), 0o644)
			return harness.TurnResult{
				SessionID:  s.id,
				StopReason: "end_turn",
				OutputText: "Updated app.go cleanly.",
			}, nil
		},
	}

	orch, _, _ := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)

	// Subscribe to EventDispatchUpdated before launching worker.
	sub, _ := orch.Hub().Subscribe([]string{ipc.EventDispatchUpdated})
	defer sub.Unsubscribe()

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "prog-s",
		Name:      "Progress Space",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{
		SpaceID: sp.ID,
		Title:   "Live progress item",
	})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}

	disp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true, // keep test focused on worker progress events without spawning a second reviewer session
		Goal:     "Update app.go",
		DoneWhen: "app.go updated",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: disp.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}

	// Verify live EventDispatchUpdated payloads preserved tool_call AND carried progress_event + step_count.
	var (
		sawToolCall      bool
		sawToolUpdate    bool
		sawAgentMessage  bool
		sawSanitizedPath bool
	)
	drainDeadline := time.After(500 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-sub.Events:
			var body struct {
				UpdateType    string                     `json:"update_type"`
				ToolCall      *harness.ToolCallInfo      `json:"tool_call"`
				ProgressEvent *ipc.DispatchProgressEvent `json:"progress_event"`
				StepCount     int                        `json:"step_count"`
			}
			if err := json.Unmarshal(ev.Data, &body); err != nil || body.ProgressEvent == nil {
				continue
			}
			switch body.UpdateType {
			case "tool_call":
				sawToolCall = true
				if body.ToolCall == nil || body.StepCount != 1 {
					t.Fatalf("tool_call event missing tool_call or step_count=1: %+v", body)
				}
				if body.ToolCall.Title == "loop_pull_diff.json" && body.ProgressEvent.Title == "read_file: loop_pull_diff.json" {
					sawSanitizedPath = true
				}
			case "tool_call_update":
				sawToolUpdate = true
				// Same ToolCallID tc_1 must NOT double-increment step_count.
				if body.StepCount != 1 || body.ProgressEvent.Status != "completed" {
					t.Fatalf("tool_call_update unexpected step_count=%d status=%q", body.StepCount, body.ProgressEvent.Status)
				}
			case "agent_message_chunk":
				sawAgentMessage = true
				if body.ProgressEvent.Kind != "agent_message" {
					t.Fatalf("expected kind=agent_message, got %q", body.ProgressEvent.Kind)
				}
			}
		case <-drainDeadline:
			break drainLoop
		}
	}
	if !sawToolCall || !sawToolUpdate || !sawAgentMessage || !sawSanitizedPath {
		t.Fatalf("missing expected live progress events: toolCall=%v toolUpdate=%v agentMsg=%v sanitized=%v",
			sawToolCall, sawToolUpdate, sawAgentMessage, sawSanitizedPath)
	}

	// Verify DispatchProgress over real Unix Socket IPC server + client.
	sockDir, err := os.MkdirTemp("/tmp", "rbprog-*")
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

	// Missing dispatch -> CodeNotFound (store.ErrNotFound).
	if _, err := cli.DispatchProgress(ctx, ipc.DispatchProgressParams{DispatchID: "dsp_nonexistent"}); !ipc.IsCode(err, ipc.CodeNotFound) {
		t.Fatalf("DispatchProgress(missing) err = %v, want CodeNotFound", err)
	}

	// Finished dispatch remains inspectable with step count, diff stat, and timeline events.
	prog, err := cli.DispatchProgress(ctx, ipc.DispatchProgressParams{DispatchID: disp.ID, Limit: 50})
	if err != nil {
		t.Fatalf("DispatchProgress: %v", err)
	}
	if prog.Dispatch == nil || prog.Dispatch.ID != disp.ID {
		t.Fatalf("unexpected Dispatch in progress result: %+v", prog.Dispatch)
	}
	if prog.StepCount != 1 {
		t.Fatalf("StepCount = %d, want 1", prog.StepCount)
	}
	if !strings.Contains(prog.DiffStat, "1 file changed") {
		t.Fatalf("DiffStat = %q, want '1 file changed'", prog.DiffStat)
	}
	// Expect started (state) -> tool_call -> tool_call_update -> agent_message (coalesced) -> machine_check (state) -> completed (state).
	if len(prog.Events) != 6 {
		t.Fatalf("expected 6 progress events, got %d: %+v", len(prog.Events), prog.Events)
	}
	wantKinds := []string{"state", "tool_call", "tool_call_update", "agent_message", "state", "state"}
	for i, wk := range wantKinds {
		if prog.Events[i].Kind != wk {
			t.Fatalf("event[%d].Kind = %q, want %q (all=%+v)", i, prog.Events[i].Kind, wk, prog.Events)
		}
	}
	if prog.Events[4].Title != "machine_check" || prog.Events[4].Status != "completed" {
		t.Fatalf("expected machine_check pass state at index 4, got %+v", prog.Events[4])
	}
	if prog.Events[3].Detail != "Editing app.go to add greeting.\n" {
		t.Fatalf("coalesced agent_message detail = %q", prog.Events[3].Detail)
	}
}

func TestWorkerPermissionAutoAllowAndFailClosedHumanFallback(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// Isolate HOME and ANTIGRAVITY_APP_DATA_DIR strictly inside t.TempDir().
	fakeHome := t.TempDir()
	appDataDir := filepath.Join(fakeHome, ".gemini", "antigravity-cli")
	t.Setenv("HOME", fakeHome)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	sessionUUID := "11111111-2222-4333-8444-555555555555"
	otherUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	// Create fixture files so symlink/realpath resolution sees real directories.
	mcpFile := filepath.Join(appDataDir, "mcp", "slxp", "loop_pull_diff.json")
	ownPlan := filepath.Join(appDataDir, "brain", sessionUUID, "scratch", "plan.md")
	ownScript := filepath.Join(appDataDir, "brain", sessionUUID, "scratch", "run.py")
	otherBrain := filepath.Join(appDataDir, "brain", otherUUID, "x.md")
	settingsFile := filepath.Join(appDataDir, "settings.json")
	for _, f := range []string{mcpFile, ownPlan, ownScript, otherBrain, settingsFile} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", f, err)
		}
		if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}

	stdOpts := []harness.PermissionOption{
		{OptionID: "allow_once_id", Name: "Allow once", Kind: "allow_once"},
		{OptionID: "allow_always_id", Name: "Allow always", Kind: "allow_always"},
		{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
	}

	// --- Part 1: Positive auto-allow cases (0 pending_permissions, 0 human interruptions) ---
	var autoResults []string
	var autoMu sync.Mutex

	mhAuto := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			// Verify dynamic handle.SessionID() resolution works even when disp.ConversationID was initially empty.
			// Intentionally leave req.SessionID empty on the brain write/exec calls to prove ad.handle.SessionID() lookup works!
			reqs := []harness.PermissionRequest{
				{
					RPCRequestID: json.RawMessage(`"perm:mcp"`),
					SessionID:    s.id,
					ToolCall: harness.ToolCallInfo{
						Name:  "read_file",
						Title: mcpFile,
						Args:  json.RawMessage(mustJSON(map[string]any{"Path": mcpFile})),
					},
					Options: stdOpts,
				},
				{
					RPCRequestID: json.RawMessage(`"perm:brain-write"`),
					SessionID:    "",
					ToolCall: harness.ToolCallInfo{
						Name:  "write_file",
						Title: ownPlan,
						Args:  json.RawMessage(mustJSON(map[string]any{"Path": ownPlan})),
					},
					Options: stdOpts,
				},
				{
					RPCRequestID: json.RawMessage(`"perm:brain-py"`),
					SessionID:    "",
					ToolCall: harness.ToolCallInfo{
						Name:  "run_command",
						Title: "python3 " + ownScript,
						Args:  json.RawMessage(mustJSON(map[string]any{"CommandLine": "python3 " + ownScript})),
					},
					Options: stdOpts,
				},
				{
					RPCRequestID: json.RawMessage(`"perm:ff-merge"`),
					SessionID:    s.id,
					ToolCall: harness.ToolCallInfo{
						Name:  "run_command",
						Title: "git merge --ff-only origin/main && npm test",
						Args:  json.RawMessage(mustJSON(map[string]any{"CommandLine": "git merge --ff-only origin/main && npm test"})),
					},
					Options: stdOpts,
				},
			}
			for _, r := range reqs {
				opt, err := s.onPerm(pctx, r)
				if err != nil {
					return harness.TurnResult{}, fmt.Errorf("auto-allow req %s failed: %w", string(r.RPCRequestID), err)
				}
				autoMu.Lock()
				autoResults = append(autoResults, opt)
				autoMu.Unlock()
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "AUTO_ALLOW_OK"}, nil
		},
	}
	mhAuto.fixedID = sessionUUID
	orchAuto, _, stAuto := newTestOrchestrator(t, mhAuto, &mockRex{clientLive: true}, nil)

	subAuto, _ := orchAuto.Hub().Subscribe([]string{ipc.EventDispatchUpdated, ipc.EventPermissionRequested})
	defer subAuto.Unsubscribe()

	spAuto, err := orchAuto.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "auto-s", Name: "Auto Space", RepoPaths: []string{repo}})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	itAuto, err := orchAuto.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: spAuto.ID, Title: "Auto-allow checks"})
	if err != nil {
		t.Fatalf("ItemCreate: %v", err)
	}
	dAuto, err := orchAuto.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   itAuto.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Run safe operations",
		DoneWhen: "Completed without human approval",
	})
	if err != nil {
		t.Fatalf("DispatchStart auto: %v", err)
	}
	resAuto, err := orchAuto.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dAuto.ID, TimeoutMS: 3000})
	if err != nil || resAuto.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("auto-allow dispatch failed: %+v err=%v", resAuto, err)
	}

	autoMu.Lock()
	if len(autoResults) != 4 {
		t.Fatalf("expected 4 auto-allowed calls, got %d (%v)", len(autoResults), autoResults)
	}
	for i, opt := range autoResults {
		if opt != "allow_once_id" {
			t.Fatalf("autoResults[%d] = %q, want allow_once_id (prefer allow_once kind)", i, opt)
		}
	}
	autoMu.Unlock()

	perms, err := stAuto.ListPendingPermissions(ctx, store.ListPendingPermissionsFilter{})
	if err != nil || len(perms) != 0 {
		t.Fatalf("expected 0 pending_permissions for auto-allowed ops, got %d (err=%v)", len(perms), err)
	}
	daily, err := stAuto.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil || daily.HumanInterruptions != 0 {
		t.Fatalf("expected 0 human interruptions, got %+v (err=%v)", daily, err)
	}
	prog, err := orchAuto.DispatchProgress(ctx, ipc.DispatchProgressParams{DispatchID: dAuto.ID, Limit: 50})
	if err != nil {
		t.Fatalf("DispatchProgress: %v", err)
	}
	autoAllowedCount := 0
	for _, ev := range prog.Events {
		if ev.Kind == "state" && ev.Title == "auto_allowed" && ev.Status == "completed" {
			autoAllowedCount++
		}
	}
	if autoAllowedCount != 4 {
		t.Fatalf("expected 4 auto_allowed timeline events, got %d (events=%+v)", autoAllowedCount, prog.Events)
	}

	// Verify EventDispatchUpdated broadcasted lightweight auto_allowed progress events and ZERO permission.requested events.
	var sawAutoEvent int
	drainTimer := time.After(300 * time.Millisecond)
drainAuto:
	for {
		select {
		case ev := <-subAuto.Events:
			if ev.Type == ipc.EventPermissionRequested {
				t.Fatalf("unexpected permission.requested event for auto-allowed ops: %s", string(ev.Data))
			}
			var body struct {
				ProgressEvent *ipc.DispatchProgressEvent `json:"progress_event"`
			}
			if json.Unmarshal(ev.Data, &body) == nil && body.ProgressEvent != nil && body.ProgressEvent.Title == "auto_allowed" {
				sawAutoEvent++
			}
		case <-drainTimer:
			break drainAuto
		}
	}
	if sawAutoEvent != 4 {
		t.Fatalf("expected 4 broadcasted auto_allowed events, got %d", sawAutoEvent)
	}

	// --- Part 2: Negative cases + missing allow option MUST fall back to human approval ---
	negCases := []struct {
		name     string
		toolName string
		title    string
		args     map[string]any
		options  []harness.PermissionOption
	}{
		{
			name:     "other_session_brain_write",
			toolName: "write_file",
			title:    otherBrain,
			args:     map[string]any{"Path": otherBrain},
			options:  stdOpts,
		},
		{
			name:     "settings_json_write",
			toolName: "write_file",
			title:    settingsFile,
			args:     map[string]any{"Path": settingsFile},
			options:  stdOpts,
		},
		{
			name:     "git_push",
			toolName: "run_command",
			title:    "git push origin main",
			args:     map[string]any{"CommandLine": "git push origin main"},
			options:  stdOpts,
		},
		{
			name:     "rm_rf_tmp",
			toolName: "run_command",
			title:    "rm -rf /tmp/foo",
			args:     map[string]any{"CommandLine": "rm -rf /tmp/foo"},
			options:  stdOpts,
		},
		{
			name:     "safe_read_without_allow_option_fails_closed",
			toolName: "read_file",
			title:    mcpFile,
			args:     map[string]any{"Path": mcpFile},
			options:  []harness.PermissionOption{{OptionID: "deny", Name: "Deny", Kind: "reject_once"}},
		},
	}

	for _, nc := range negCases {
		t.Run(nc.name, func(t *testing.T) {
			mhNeg := &mockHarness{
				promptFn: func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
					opt, err := s.onPerm(pctx, harness.PermissionRequest{
						RPCRequestID: json.RawMessage(`"neg:1"`),
						SessionID:    s.id,
						ToolCall: harness.ToolCallInfo{
							Name:  nc.toolName,
							Title: nc.title,
							Args:  json.RawMessage(mustJSON(nc.args)),
						},
						Options: nc.options,
					})
					if err != nil {
						return harness.TurnResult{}, err
					}
					return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "decided:" + opt}, nil
				},
			}
			mhNeg.fixedID = sessionUUID
			orchNeg, _, stNeg := newTestOrchestrator(t, mhNeg, &mockRex{clientLive: true}, nil)
			subNeg, _ := orchNeg.Hub().Subscribe([]string{ipc.EventPermissionRequested})
			defer subNeg.Unsubscribe()

			spNeg, _ := orchNeg.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "neg-" + nc.name, Name: nc.name, RepoPaths: []string{repo}})
			itNeg, _ := orchNeg.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: spNeg.ID, Title: nc.name})
			dNeg, err := orchNeg.DispatchStart(ctx, ipc.DispatchStartParams{
				ItemID:   itNeg.ID,
				RepoPath: repo,
				Role:     store.DispatchRoleWorker,
				Goal:     "Negative check",
				DoneWhen: "Requires human approval",
			})
			if err != nil {
				t.Fatalf("DispatchStart: %v", err)
			}

			var perm store.PendingPermission
			select {
			case ev := <-subNeg.Events:
				if err := json.Unmarshal(ev.Data, &perm); err != nil {
					t.Fatalf("unmarshal perm: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("case %s was unexpectedly NOT escalated to human approval", nc.name)
			}

			curIt, err := stNeg.GetItem(ctx, itNeg.ID)
			if err != nil || curIt.Status != store.ItemStatusNeedsYou || curIt.NeedsYouKind != store.NeedsYouPermission {
				t.Fatalf("expected needs_you(permission) for %s, got %+v (err=%v)", nc.name, curIt, err)
			}

			// Resolve with deny so worker exits cleanly.
			if _, err := orchNeg.ItemDecide(ctx, ipc.ItemDecideParams{
				ItemID:       itNeg.ID,
				PermissionID: perm.ID,
				Action:       "deny",
			}); err != nil {
				t.Fatalf("ItemDecide(deny): %v", err)
			}
			if _, err := orchNeg.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dNeg.ID, TimeoutMS: 3000}); err != nil {
				t.Fatalf("DispatchWait: %v", err)
			}
		})
	}
}
