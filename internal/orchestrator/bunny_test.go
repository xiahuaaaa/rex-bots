package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

type fakeQuotaProvider struct {
	mu              sync.Mutex
	status          QuotaStatus
	rateLimitCalls  int
	lastCooldownDur time.Duration
}

func (f *fakeQuotaProvider) CheckQuota(_ context.Context) QuotaStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status.InCooldown && !f.status.CooldownEnd.IsZero() && time.Now().UTC().After(f.status.CooldownEnd) {
		st := f.status
		st.InCooldown = false
		return st
	}
	return f.status
}

func (f *fakeQuotaProvider) RecordRateLimit(cooldown time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rateLimitCalls++
	f.lastCooldownDur = cooldown
	f.status.InCooldown = true
	f.status.CooldownEnd = time.Now().UTC().Add(cooldown)
}

func TestBunny1_AdaptiveWorkspaceAndSafetyGuardrails(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// Part A: Single worker under default `auto` connects directly to repo;
	// a concurrent second write worker on the same repo auto-switches to APFS worktree.
	worker1Started := make(chan struct{}, 1)
	releaseWorkers := make(chan struct{})
	var (
		mu   sync.Mutex
		cwds = make(map[string]string)
	)
	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			mu.Lock()
			if strings.Contains(text, "FIRST_DIRECT") {
				cwds["first"] = s.spec.CWD
				mu.Unlock()
				select {
				case worker1Started <- struct{}{}:
				default:
				}
				select {
				case <-releaseWorkers:
				case <-pctx.Done():
					return harness.TurnResult{}, pctx.Err()
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "direct done"}, nil
			}
			cwds["second"] = s.spec.CWD
			mu.Unlock()
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "worktree done"}, nil
		},
	}

	orch, paths, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)
	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "bunny-ws-space",
		Name:      "Bunny WS",
		Objective: "Verify adaptive workspace and ironclad safety",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}
	it1, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Direct task"})
	it2, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Concurrent task"})

	d1, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it1.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true,
		Goal:     "FIRST_DIRECT: single worker in repo",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d1: %v", err)
	}
	select {
	case <-worker1Started:
	case <-time.After(3 * time.Second):
		t.Fatalf("worker 1 never started")
	}

	// While worker 1 is running in repo, launch worker 2 on same repo with default `auto`.
	d2, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it2.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true,
		Goal:     "SECOND_CONCURRENT: must auto-switch to worktree",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d2: %v", err)
	}

	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d2.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d2: %v", err)
	}
	close(releaseWorkers)
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d1.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d1: %v", err)
	}

	got1, _ := st.GetDispatch(ctx, d1.ID)
	got2, _ := st.GetDispatch(ctx, d2.ID)
	if got1.WorkspaceMode != store.WorkspaceModeDirect || got1.WorktreePath != "" {
		t.Fatalf("d1 expected direct workspace with empty worktree_path, got mode=%q wt=%q", got1.WorkspaceMode, got1.WorktreePath)
	}
	if got2.WorkspaceMode != store.WorkspaceModeWorktree || !strings.HasPrefix(filepath.Clean(got2.WorktreePath), filepath.Clean(paths.Worktrees)+string(filepath.Separator)) {
		t.Fatalf("d2 expected managed worktree under %s, got mode=%q wt=%q", paths.Worktrees, got2.WorkspaceMode, got2.WorktreePath)
	}

	mu.Lock()
	cwd1, cwd2 := cwds["first"], cwds["second"]
	mu.Unlock()
	if filepath.Clean(cwd1) != filepath.Clean(repo) {
		t.Fatalf("d1 CWD = %q, want direct repo %q", cwd1, repo)
	}
	if filepath.Clean(cwd2) == filepath.Clean(repo) || cwd2 != got2.WorktreePath {
		t.Fatalf("d2 CWD = %q, want isolated worktree %q", cwd2, got2.WorktreePath)
	}

	// Main repo must remain free of injected .agents/hooks.json in direct mode.
	if _, err := os.Stat(filepath.Join(repo, ".agents", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct mode polluted main repo with .agents/hooks.json")
	}

	// Direct workspace ItemMerge must return clear guidance error.
	if _, err := orch.ItemMerge(ctx, ipc.ItemMergeParams{ItemID: it1.ID}); !errors.Is(err, store.ErrInvalidTransition) || !strings.Contains(err.Error(), "direct workspace already on working tree, no worktree merge needed") {
		t.Fatalf("ItemMerge on direct workspace err = %v, want direct workspace ErrInvalidTransition", err)
	}

	// Ironclad safety: even if a dispatch row is corrupted to point WorktreePath at repo or an
	// external directory outside paths.Worktrees, CleanupItemWorktrees MUST refuse to delete it!
	externalDir := filepath.Join(t.TempDir(), "external-do-not-delete")
	if err := os.MkdirAll(externalDir, 0o755); err != nil {
		t.Fatalf("mkdir externalDir: %v", err)
	}
	badDisp1, err := st.CreateDispatch(ctx, store.CreateDispatchParams{
		ItemID:        it1.ID,
		SpaceID:       sp.ID,
		Role:          store.DispatchRoleWorker,
		Model:         DefaultWorkerModel,
		ThoughtLevel:  DefaultThoughtLevel,
		Mode:          store.DispatchModeAuto,
		RepoPath:      repo,
		WorktreePath:  repo, // Dangerous: equals repo!
		WorkspaceMode: store.WorkspaceModeWorktree,
		State:         store.DispatchStateDone,
		Goal:          "corrupt repo path",
		DoneWhen:      "done",
	})
	if err != nil {
		t.Fatalf("CreateDispatch badDisp1: %v", err)
	}
	badDisp2, err := st.CreateDispatch(ctx, store.CreateDispatchParams{
		ItemID:        it1.ID,
		SpaceID:       sp.ID,
		Role:          store.DispatchRoleWorker,
		Model:         DefaultWorkerModel,
		ThoughtLevel:  DefaultThoughtLevel,
		Mode:          store.DispatchModeAuto,
		RepoPath:      repo,
		WorktreePath:  externalDir, // Dangerous: outside paths.Worktrees!
		WorkspaceMode: store.WorkspaceModeWorktree,
		State:         store.DispatchStateDone,
		Goal:          "corrupt external path",
		DoneWhen:      "done",
	})
	if err != nil {
		t.Fatalf("CreateDispatch badDisp2: %v", err)
	}
	_, _ = badDisp1, badDisp2

	if cleaned := orch.CleanupItemWorktrees(ctx, it1.ID, true); cleaned != 0 {
		t.Fatalf("CleanupItemWorktrees unexpectedly cleaned %d unsafe paths", cleaned)
	}
	if _, err := os.Stat(filepath.Join(repo, "app.go")); err != nil {
		t.Fatalf("main repo damaged after CleanupItemWorktrees: %v", err)
	}
	if _, err := os.Stat(externalDir); err != nil {
		t.Fatalf("externalDir deleted by CleanupItemWorktrees: %v", err)
	}

	// Legitimate managed worktree on it2 IS cleaned up cleanly.
	if cleaned := orch.CleanupItemWorktrees(ctx, it2.ID, true); cleaned != 1 {
		t.Fatalf("CleanupItemWorktrees(it2) = %d, want 1", cleaned)
	}
	if _, err := os.Stat(got2.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed worktree %s removed, statErr=%v", got2.WorktreePath, err)
	}
}

func TestBunny2_BlockedPermReleasesSlotAndVerbatimRequestInjected(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	w1Blocked := make(chan struct{}, 1)
	w2Started := make(chan struct{}, 1)
	w2Release := make(chan struct{})
	var (
		promptMu      sync.Mutex
		workerPrompts []string
		reviewPrompts []string
	)

	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				promptMu.Lock()
				reviewPrompts = append(reviewPrompts, text)
				promptMu.Unlock()
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "VERDICT: pass"}, nil
			}
			promptMu.Lock()
			workerPrompts = append(workerPrompts, text)
			promptMu.Unlock()

			switch {
			case strings.Contains(text, "TASK_PERM_BLOCK"):
				go func() {
					time.Sleep(10 * time.Millisecond)
					select {
					case w1Blocked <- struct{}{}:
					default:
					}
				}()
				opt, err := s.onPerm(pctx, harness.PermissionRequest{
					RPCRequestID: json.RawMessage(`"bunny-slot:1"`),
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
				})
				if err != nil {
					return harness.TurnResult{}, err
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "approved:" + opt}, nil
			case strings.Contains(text, "TASK_HOLD_SLOT"):
				select {
				case w2Started <- struct{}{}:
				default:
				}
				select {
				case <-w2Release:
				case <-pctx.Done():
					return harness.TurnResult{}, pctx.Err()
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "holder done"}, nil
			default:
				// TASK_QUEUED_THIRD: finishes immediately once woken by blocked_perm slot release!
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "third finished while w1 blocked"}, nil
			}
		},
	}

	// Cap slots at 2 so 3rd task queues until w1 enters blocked_perm and releases its slot.
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, func(c *Config) {
		c.MaxSlots = 2
	})
	subPerm, _ := orch.Hub().Subscribe([]string{ipc.EventPermissionRequested})
	defer subPerm.Unsubscribe()

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "bunny-slot", Name: "Slot", RepoPaths: []string{repo}})
	it1, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Task 1 perm"})
	it2, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Task 2 hold"})
	it3, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Task 3 queued"})

	const verbatimText = "KEEP_EXACT_VERBATIM: do not alter wire JSON keys or return HTTP 400 instead of 422."

	// Start holder first to occupy slot 1/2.
	d2, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it2.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "TASK_HOLD_SLOT",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d2: %v", err)
	}
	select {
	case <-w2Started:
	case <-time.After(3 * time.Second):
		t.Fatalf("d2 never started")
	}

	// Start task 1 (occupies slot 2/2) with VerbatimRequest; it will soon hit blocked_perm.
	d1, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:          it1.ID,
		RepoPath:        repo,
		Role:            store.DispatchRoleWorker,
		NoReview:        true,
		VerbatimRequest: verbatimText,
		Goal:            "TASK_PERM_BLOCK",
		DoneWhen:        "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d1: %v", err)
	}

	// Wait until permission event confirms d1 is in blocked_perm.
	var perm store.PendingPermission
	select {
	case ev := <-subPerm.Events:
		_ = json.Unmarshal(ev.Data, &perm)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for d1 permission.requested")
	}

	// Now start task 3 while d1 is STILL blocked_perm and d2 is STILL running.
	// Because blocked_perm freed its slot, active slots = 1 < MaxSlots(2), so d3 runs immediately!
	d3, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it3.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "TASK_QUEUED_THIRD",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d3: %v", err)
	}
	res3, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d3.ID, TimeoutMS: 3000})
	if err != nil || res3.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("d3 should finish while d1 is blocked_perm: res=%+v err=%v", res3, err)
	}

	// Also verify the reverse order: queue a 4th task when slots are full (2 running),
	// then have one enter blocked_perm -> scheduleQueued wakes the queued task automatically.
	// Release d2 and approve d1 first.
	close(w2Release)
	if _, err := orch.ItemDecide(ctx, ipc.ItemDecideParams{
		ItemID:       it1.ID,
		PermissionID: perm.ID,
		Action:       "approve",
	}); err != nil {
		t.Fatalf("ItemDecide approve d1: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d1.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d1: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d2.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d2: %v", err)
	}

	// Dispatch manual reviewer of d1 and confirm VerbatimRequest is fenced into BOTH worker & reviewer prompts!
	revRes, err := orch.DispatchReview(ctx, ipc.DispatchReviewParams{OfDispatchID: d1.ID})
	if err != nil {
		t.Fatalf("DispatchReview: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: revRes.Dispatch.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait rev: %v", err)
	}

	promptMu.Lock()
	gotWorker := append([]string(nil), workerPrompts...)
	gotReview := append([]string(nil), reviewPrompts...)
	promptMu.Unlock()

	foundInWorker := false
	for _, wp := range gotWorker {
		if strings.Contains(wp, "<user_request_verbatim>") && strings.Contains(wp, verbatimText) {
			foundInWorker = true
		}
	}
	if !foundInWorker {
		t.Fatalf("worker prompt missing fenced <user_request_verbatim>: %v", gotWorker)
	}
	if len(gotReview) == 0 || !strings.Contains(gotReview[0], "<user_request_verbatim>") || !strings.Contains(gotReview[0], verbatimText) {
		t.Fatalf("reviewer prompt missing fenced <user_request_verbatim>: %v", gotReview)
	}
	_ = st
}

func TestBunny2b_BlockedPermWakesAlreadyQueuedDispatch(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	hitPermGate := make(chan struct{})
	w1Entered := make(chan struct{}, 1)
	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(text, "FIRST_WILL_BLOCK") {
				select {
				case w1Entered <- struct{}{}:
				default:
				}
				<-hitPermGate
				opt, err := s.onPerm(pctx, harness.PermissionRequest{
					RPCRequestID: json.RawMessage(`"wake-queued:1"`),
					SessionID:    s.id,
					ToolCall: harness.ToolCallInfo{
						Name:  "run_command",
						Title: "git push origin main",
						Args:  json.RawMessage(`{"CommandLine":"git push origin main"}`),
					},
					Options: []harness.PermissionOption{
						{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
					},
				})
				if err != nil {
					return harness.TurnResult{}, err
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "ok:" + opt}, nil
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "queued task ran!"}, nil
		},
	}

	// MaxSlots = 1: d2 MUST stay queued while d1 is running, then wake immediately when d1 hits blocked_perm!
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, func(c *Config) {
		c.MaxSlots = 1
	})
	subPerm, _ := orch.Hub().Subscribe([]string{ipc.EventPermissionRequested})
	defer subPerm.Unsubscribe()

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "wake-q", Name: "Wake Q", RepoPaths: []string{repo}})
	it1, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "W1"})
	it2, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "W2"})

	d1, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it1.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		NoReview: true,
		Goal:     "FIRST_WILL_BLOCK",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d1: %v", err)
	}
	<-w1Entered

	d2, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it2.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "SECOND_QUEUED",
		DoneWhen: "done",
	})
	if err != nil {
		t.Fatalf("DispatchStart d2: %v", err)
	}
	if d2.State != store.DispatchStateQueued {
		t.Fatalf("expected d2 queued while slot 1/1 busy, got %q", d2.State)
	}

	// Let d1 enter blocked_perm -> makePermissionHandler calls scheduleQueued -> d2 finishes without unblocking d1!
	close(hitPermGate)
	res2, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d2.ID, TimeoutMS: 3000})
	if err != nil || res2.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("queued d2 did not wake when d1 entered blocked_perm: res=%+v err=%v", res2, err)
	}

	var perm store.PendingPermission
	select {
	case ev := <-subPerm.Events:
		_ = json.Unmarshal(ev.Data, &perm)
	case <-time.After(2 * time.Second):
		t.Fatalf("missing permission event for d1")
	}
	_, _ = orch.ItemDecide(ctx, ipc.ItemDecideParams{ItemID: it1.ID, PermissionID: perm.ID, Action: "approve"})
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d1.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait d1: %v", err)
	}
	_ = st
}

func TestBunny3_ZeroTokenMachineCheckAndSilentL1Rework(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// Unit check of runMachineCheck on untracked files + normal HTML placeholder non-false-positive.
	unitRepo := initTempRepo(t)
	if err := os.WriteFile(filepath.Join(unitRepo, "form.html"), []byte(`<input placeholder="Enter name" />`+"\n"), 0o644); err != nil {
		t.Fatalf("write form.html: %v", err)
	}
	repClean := runMachineCheck(ctx, unitRepo, "HEAD")
	if !repClean.Passed || repClean.HasHardPlaceholder || repClean.CheckedFiles != 1 {
		t.Fatalf("lowercase HTML placeholder false positive: %+v", repClean)
	}
	if err := os.WriteFile(filepath.Join(unitRepo, "stub.py"), []byte("def handle():\n    raise NotImplementedError('PLACEHOLDER')\n"), 0o644); err != nil {
		t.Fatalf("write stub.py: %v", err)
	}
	repDirty := runMachineCheck(ctx, unitRepo, "HEAD")
	if repDirty.Passed || !repDirty.HasHardPlaceholder || len(repDirty.Findings) == 0 {
		t.Fatalf("expected untracked NotImplementedError/PLACEHOLDER caught, got %+v", repDirty)
	}

	// End-to-end 2-step pre-delivery flow:
	// Turn 1: Worker writes `TODO: implement` -> 0-token machine check triggers 0-LLM silent L1 rework (NO Reviewer called yet!).
	// Turn 2: Worker receives file:line feedback, writes clean implementation -> machine check PASS -> AutoReviewer receives <machine_check> -> VERDICT: pass!
	var (
		workerTurns   atomic.Int32
		reviewerTurns atomic.Int32
		mu            sync.Mutex
		reworkText    string
		reviewPrompt  string
	)
	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				reviewerTurns.Add(1)
				mu.Lock()
				reviewPrompt = text
				mu.Unlock()
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Clean.\nVERDICT: pass"}, nil
			}
			turn := workerTurns.Add(1)
			if turn == 1 {
				// Deliver incomplete placeholder code on turn 1.
				badCode := "package app\n\nfunc Compute() int {\n\t// TODO: implement\n\tpanic(\"not implemented\")\n}\n"
				if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte(badCode), 0o644); err != nil {
					return harness.TurnResult{}, err
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Initial draft"}, nil
			}
			// Turn 2: rework after machine check feedback!
			mu.Lock()
			reworkText = text
			mu.Unlock()
			goodCode := "package app\n\nfunc Compute() int {\n\treturn 42\n}\n"
			if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte(goodCode), 0o644); err != nil {
				return harness.TurnResult{}, err
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Completed implementation"}, nil
		},
	}

	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)
	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "mc-space", Name: "MC Space", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Machine check item"})

	d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Implement Compute()",
		DoneWhen: "Returns 42",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}

	// Wait until item converges to needs_you(code_review) + delivery_state=ready.
	deadline := time.Now().Add(6 * time.Second)
	var finalIt *store.Item
	for time.Now().Before(deadline) {
		cur, gErr := st.GetItem(ctx, it.ID)
		if gErr == nil && cur.Status == store.ItemStatusNeedsYou && cur.DeliveryState == store.DeliveryStateReady && !cur.ReviewLocked {
			finalIt = cur
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalIt == nil {
		cur, _ := st.GetItem(ctx, it.ID)
		t.Fatalf("item did not converge after machine-check rework: %+v", cur)
	}

	if workerTurns.Load() != 2 {
		t.Fatalf("expected 2 worker turns (initial placeholder + silent L1 rework), got %d", workerTurns.Load())
	}
	if reviewerTurns.Load() != 1 {
		t.Fatalf("expected Reviewer called ONLY ONCE (after machine check passed), got %d", reviewerTurns.Load())
	}

	mu.Lock()
	gotRework, gotReview := reworkText, reviewPrompt
	mu.Unlock()
	if !strings.Contains(gotRework, "app.go:") || !strings.Contains(gotRework, "TODO: implement") {
		t.Fatalf("L1 machine-check rework feedback missing file:line finding:\n%s", gotRework)
	}
	if !strings.Contains(gotReview, "<machine_check>") || !strings.Contains(gotReview, "PASS (1 files)") {
		t.Fatalf("reviewer prompt missing <machine_check> report:\n%s", gotReview)
	}

	finalDisp, _ := st.GetDispatch(ctx, d.ID)
	var storedRep MachineCheckReport
	if err := json.Unmarshal([]byte(finalDisp.MachineCheckJSON), &storedRep); err != nil || !storedRep.Passed || storedRep.CheckedFiles != 1 {
		t.Fatalf("unexpected persisted machine_check_json %q (err=%v)", finalDisp.MachineCheckJSON, err)
	}

	daily, _ := st.GetDailyMetrics(ctx, time.Now().UTC())
	if daily.HumanInterruptions != 0 {
		t.Fatalf("expected 0 human interruptions for silent L1 machine-check rework, got %d", daily.HumanInterruptions)
	}
}

func TestBunny4_FixedSevenSectionSpaceContext(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)
	orch, paths, _ := newTestOrchestrator(t, &mockHarness{}, &mockRex{clientLive: true}, nil)

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "seven-sec",
		Name:      "Seven Sections",
		Objective: "Ship Bunny optimizations cleanly",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("SpaceCreate: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(paths.Home, filepath.FromSlash(sp.ContextPath)))
	if err != nil {
		t.Fatalf("ReadFile context.md: %v", err)
	}
	content := string(raw)
	for _, sec := range []string{
		"## 1. Objective",
		"## 2. Scope & Repos",
		"## 3. Decided (Locked)",
		"## 4. Discussed (Not Locked)",
		"## 5. Current Progress",
		"## 6. Open Questions",
		"## 7. Verification & Risks",
		repo,
		"Ship Bunny optimizations cleanly",
	} {
		if !strings.Contains(content, sec) {
			t.Errorf("context.md missing expected section/content %q:\n%s", sec, content)
		}
	}
}

func TestBunny5_LowQuotaCircuitBreakerAndChiefInboxBatchRateLimit(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// --- Part A: Low quota (<20%) pauses Cron + Auto-Reviewer & populates SnapshotResult ---
	qp := &fakeQuotaProvider{
		status: QuotaStatus{
			Known:        true,
			RemainingPct: 14,
		},
	}
	var reviewerCalled atomic.Int32
	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				reviewerCalled.Add(1)
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "VERDICT: pass"}, nil
			}
			if strings.Contains(text, "SIMULATE_429") {
				return harness.TurnResult{}, errors.New("API error: HTTP 429 Too Many Requests")
			}
			// Modify app.go so auto-review would normally spawn.
			_ = os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\n// edited under low quota\n"), 0o644)
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Edited app.go"}, nil
		},
	}

	chiefDeliv := &fakeChiefDeliverer{allow: true}
	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, func(c *Config) {
		c.QuotaProvider = qp
		c.QuotaLowThresholdPct = 20
		c.QuotaCooldown = 5 * time.Minute
		c.ChiefDeliverer = chiefDeliv
		c.ChiefInboxBatchWindow = 60 * time.Millisecond
		c.ChiefInboxMaxWakeupsPerMin = 2
	})

	// 1. SnapshotGet exposes QuotaLow=true, QuotaRemainingPct=14, QuotaMessage non-empty.
	snap, err := orch.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil {
		t.Fatalf("SnapshotGet: %v", err)
	}
	if !snap.QuotaLow || snap.QuotaRemainingPct != 14 || !strings.Contains(snap.QuotaMessage, "14%") {
		t.Fatalf("unexpected SnapshotGet quota fields: low=%v pct=%d msg=%q", snap.QuotaLow, snap.QuotaRemainingPct, snap.QuotaMessage)
	}

	// 2. RunDueCronJobs pauses background cron with 0 LLM calls and records paused_low_quota.
	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "quota-s", Name: "Quota Space", RepoPaths: []string{repo}})
	cj, err := st.CreateCronJob(ctx, store.CreateCronJobParams{
		SpaceID:          sp.ID,
		Name:             "bg-check",
		ScheduleExpr:     "@every 5m",
		DispatchSpecJSON: `{"role":"readonly","goal":"bg check","done_when":"done"}`,
		NextRunAt:        time.Now().UTC().Add(-time.Minute), // due now
	})
	if err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	if triggered := orch.RunDueCronJobs(ctx); triggered != 0 {
		t.Fatalf("RunDueCronJobs under low quota triggered = %d, want 0", triggered)
	}
	cjAfter, _ := st.GetCronJob(ctx, cj.ID)
	if cjAfter.LastStatus != "paused_low_quota" {
		t.Fatalf("cron LastStatus = %q, want paused_low_quota", cjAfter.LastStatus)
	}

	// 3. Worker finishes with real code diff -> auto-reviewer skipped due to low quota, item converges cleanly.
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Low quota edit"})
	d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Edit under low quota",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if reviewerCalled.Load() != 0 {
		t.Fatalf("auto-reviewer was spawned despite low quota (calls=%d)", reviewerCalled.Load())
	}
	itAfter, _ := st.GetItem(ctx, it.ID)
	if itAfter.Status != store.ItemStatusNeedsYou || itAfter.DeliveryState != store.DeliveryStateReady {
		t.Fatalf("item did not converge to needs_you/ready when auto-review paused: %+v", itAfter)
	}

	// 4. HTTP 429 worker failure calls RecordRateLimit and trips cooldown even when RemainingPct >= 20%.
	qp.mu.Lock()
	qp.status = QuotaStatus{Known: true, RemainingPct: 80}
	qp.mu.Unlock()
	if sHealthy, _ := orch.SnapshotGet(ctx, ipc.SnapshotParams{}); sHealthy.QuotaLow {
		t.Fatalf("expected QuotaLow=false at 80%% before 429")
	}

	it429, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "429 test"})
	d429, _ := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it429.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleReadonly,
		Goal:     "SIMULATE_429",
		DoneWhen: "done",
	})
	_, _ = orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d429.ID, TimeoutMS: 3000})

	qp.mu.Lock()
	rlCalls := qp.rateLimitCalls
	qp.mu.Unlock()
	if rlCalls != 1 {
		t.Fatalf("expected RecordRateLimit called once on HTTP 429, got %d", rlCalls)
	}
	if sCool, _ := orch.SnapshotGet(ctx, ipc.SnapshotParams{}); !sCool.QuotaLow || !strings.Contains(strings.ToLower(sCool.QuotaMessage), "cooldown") {
		t.Fatalf("expected QuotaLow=true with cooldown message after 429, got %+v", sCool)
	}

	// --- Part B: chief_inbox 2s batching window + per-minute wakeup cap + <=450 rune pyramid digest ---
	// Clear any pending messages from Part A first.
	time.Sleep(80 * time.Millisecond)
	_, _ = orch.FlushChiefInbox(ctx)
	// Reset wakeup counter & delivered messages for a clean Part B assertion.
	orch.mu.Lock()
	orch.chiefWakeTimes = nil
	orch.mu.Unlock()
	chiefDeliv.mu.Lock()
	chiefDeliv.messages = nil
	chiefDeliv.mu.Unlock()

	// Burst-enqueue 8 long entries (including permission_blocked which must rise to top of pyramid).
	for i := 0; i < 7; i++ {
		orch.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
			DedupeKey: fmt.Sprintf("burst-done-%d", i),
			Kind:      "dispatch_done",
			SpaceID:   sp.ID,
			ItemID:    fmt.Sprintf("it-%d", i),
			Summary:   fmt.Sprintf("完成任务 %d：%s", i, strings.Repeat("详细输出摘要内容", 10)),
		})
	}
	orch.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
		DedupeKey: "burst-perm-top",
		Kind:      "permission_blocked",
		SpaceID:   sp.ID,
		ItemID:    "it-urgent",
		Summary:   "Worker 需要批准 git push 操作",
	})

	// Immediately inside batch window (<60ms): FlushChiefInbox MUST defer (return 0) so bursts coalesce!
	if n, err := orch.FlushChiefInbox(ctx); err != nil || n != 0 {
		t.Fatalf("FlushChiefInbox inside batch window returned (%d, %v), want (0, nil)", n, err)
	}

	// Wait past the batch window -> all 8 entries coalesce into 1 pyramid wakeup <= 450 runes!
	time.Sleep(80 * time.Millisecond)
	n1, err := orch.FlushChiefInbox(ctx)
	if err != nil || n1 != 8 {
		t.Fatalf("FlushChiefInbox after batch window returned (%d, %v), want (8, nil)", n1, err)
	}
	chiefDeliv.mu.Lock()
	if len(chiefDeliv.messages) != 1 {
		t.Fatalf("expected 1 coalesced wakeup message, got %d", len(chiefDeliv.messages))
	}
	msg1 := chiefDeliv.messages[0]
	chiefDeliv.mu.Unlock()
	if rc := utf8.RuneCountInString(msg1); rc > chiefInboxPyramidMaxRunes {
		t.Fatalf("pyramid digest exceeded %d runes: got %d\n%s", chiefInboxPyramidMaxRunes, rc, msg1)
	}
	if !strings.Contains(msg1, "8 update(s)") || !strings.Contains(msg1, "permission_blocked") {
		t.Fatalf("pyramid digest missing headline count or prioritized permission_blocked:\n%s", msg1)
	}

	// Wakeup #2 succeeds (cap is 2/min).
	orch.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
		DedupeKey: "wave-2",
		Kind:      "dispatch_done",
		Summary:   "Wave 2 update",
	})
	time.Sleep(80 * time.Millisecond)
	if n2, err := orch.FlushChiefInbox(ctx); err != nil || n2 != 1 {
		t.Fatalf("FlushChiefInbox wave 2 = (%d, %v), want (1, nil)", n2, err)
	}

	// Wakeup #3 within same minute MUST be rate-limited (cap=2/min) without dropping pending row!
	orch.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
		DedupeKey: "wave-3-limited",
		Kind:      "dispatch_done",
		Summary:   "Wave 3 should wait for rate limit",
	})
	time.Sleep(80 * time.Millisecond)
	if n3, err := orch.FlushChiefInbox(ctx); err != nil || n3 != 0 {
		t.Fatalf("FlushChiefInbox wave 3 expected rate-limited (0, nil), got (%d, %v)", n3, err)
	}
	remPending, _ := st.CountPendingChiefInbox(ctx)
	if remPending != 1 {
		t.Fatalf("rate-limited message was dropped! pending=%d, want 1", remPending)
	}
}

func TestBunny6_MachineCheckReworkClearsStaleReportAndPreservesActiveHandle(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)
	origContent, err := os.ReadFile(filepath.Join(repo, "app.go"))
	if err != nil {
		t.Fatalf("read app.go: %v", err)
	}

	var workerTurns atomic.Int32
	reworkStarted := make(chan struct{}, 1)
	releaseRework := make(chan struct{})

	mh := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			turn := workerTurns.Add(1)
			if turn == 1 {
				// Turn 1: write placeholder to trigger 0-LLM L1 rework inside handlePostCompletion.
				badCode := "package app\n\nfunc Stub() {\n\t// TODO: implement\n}\n"
				if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte(badCode), 0o644); err != nil {
					return harness.TurnResult{}, err
				}
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "wrote placeholder"}, nil
			}
			// Turn 2 (L1 rework): hold open briefly so we verify old goroutine defer did NOT wipe o.active[disp.ID]!
			select {
			case reworkStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseRework:
			case <-pctx.Done():
				return harness.TurnResult{}, pctx.Err()
			}
			// Revert app.go completely so changedFiles == 0. Stale machine_check_json MUST be cleared
			// and MUST NOT trigger a bogus second L1 rework!
			if err := os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), origContent, 0o644); err != nil {
				return harness.TurnResult{}, err
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "reverted cleanly"}, nil
		},
	}

	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, nil)
	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "mc-race", Name: "MC Race", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Rework revert & active handle"})

	d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Implement or revert cleanly",
		DoneWhen: "No placeholders",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}

	// Wait for L1 rework goroutine (turn 2) to start and give turn 1's defer time to execute.
	select {
	case <-reworkStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("L1 rework never started")
	}
	time.Sleep(50 * time.Millisecond)

	// Regression (a): o.active[d.ID] MUST still hold turn 2's activeDispatch handle (not deleted by turn 1 defer)!
	orch.mu.Lock()
	activeEntry, stillActive := orch.active[d.ID]
	orch.mu.Unlock()
	if !stillActive || activeEntry == nil {
		t.Fatalf("o.active[%s] was mistakenly deleted by previous runDispatch defer during L1 rework", d.ID)
	}

	// Release turn 2 (which reverts to zero diff) and wait for completion.
	close(releaseRework)
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}
	time.Sleep(60 * time.Millisecond)

	// Regression (b): stale failed machine_check_json MUST be cleared, and workerTurns MUST remain 2 (no loop)!
	if got := workerTurns.Load(); got != 2 {
		t.Fatalf("expected exactly 2 worker turns (no spurious rework after zero-diff revert), got %d", got)
	}
	gotDisp, err := st.GetDispatch(ctx, d.ID)
	if err != nil {
		t.Fatalf("GetDispatch: %v", err)
	}
	if gotDisp.MachineCheckJSON != "" || gotDisp.ChangedFiles != 0 || gotDisp.DiffStat != "" {
		t.Fatalf("expected stale machine_check_json/diff_stat/changed_files cleared after zero-diff rework, got mc=%q diff=%q files=%d",
			gotDisp.MachineCheckJSON, gotDisp.DiffStat, gotDisp.ChangedFiles)
	}
	disps, err := st.ListDispatches(ctx, store.ListDispatchesFilter{ItemID: it.ID})
	if err != nil || len(disps) != 1 {
		t.Fatalf("zero-diff rework should NOT spawn auto-reviewer, got %d dispatches (err=%v)", len(disps), err)
	}
}
