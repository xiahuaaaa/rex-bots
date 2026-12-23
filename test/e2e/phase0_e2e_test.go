package e2e

import (
	"bytes"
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
	"unicode/utf8"

	rexassets "rex-bots/assets/rex"
	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/orchestrator"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

// e2eMockSession executes real file modifications and invokes the worktree's
// real injected `.agents/rexbots-guard.sh` PreToolUse hook to verify deterministic
// guard-to-permission escalation without calling an external LLM.
type e2eMockSession struct {
	id         string
	spec       harness.SessionSpec
	onPerm     harness.PermissionHandler
	onUpdate   harness.UpdateHandler
	promptFn   func(ctx context.Context, s *e2eMockSession, text string) (harness.TurnResult, error)
	closed     atomic.Bool
	onClose    func(id string)
}

func (s *e2eMockSession) SessionID() string { return s.id }

func (s *e2eMockSession) Prompt(ctx context.Context, text string) (harness.TurnResult, error) {
	return s.promptFn(ctx, s, text)
}

func (s *e2eMockSession) Cancel(_ context.Context) error { return nil }

func (s *e2eMockSession) Close(_ context.Context) error {
	if s.closed.CompareAndSwap(false, true) && s.onClose != nil {
		s.onClose(s.id)
	}
	return nil
}

type e2eMockHarness struct {
	mu       sync.Mutex
	seq      int
	promptFn func(ctx context.Context, s *e2eMockSession, text string) (harness.TurnResult, error)
	onClose  func(id string)
}

func (h *e2eMockHarness) Name() string { return "e2e-mock-agy" }

func (h *e2eMockHarness) StartSession(
	_ context.Context,
	spec harness.SessionSpec,
	onPerm harness.PermissionHandler,
	onUpdate harness.UpdateHandler,
) (harness.SessionHandle, error) {
	h.mu.Lock()
	h.seq++
	sid := spec.ResumeSessionID
	if sid == "" {
		sid = fmt.Sprintf("e2e-conv-%04d", h.seq)
	}
	h.mu.Unlock()
	return &e2eMockSession{
		id:       sid,
		spec:     spec,
		onPerm:   onPerm,
		onUpdate: onUpdate,
		promptFn: h.promptFn,
		onClose:  h.onClose,
	}, nil
}

type e2eMockRex struct {
	mu          sync.Mutex
	events      []string
	stepInCount int
	leafCount   int
}

func (r *e2eMockRex) record(ev string) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *e2eMockRex) StepInAgy(_ context.Context, conversationID, worktreePath string) (orchestrator.StepInOutcome, error) {
	r.mu.Lock()
	r.stepInCount++
	r.events = append(r.events, "step_in:"+conversationID)
	r.mu.Unlock()
	return orchestrator.StepInOutcome{
		SessionID: "bots-e2e",
		WindowID:  "win-e2e",
		BlockID:   "blk-e2e-" + conversationID,
	}, nil
}

func (r *e2eMockRex) OpenLeafReview(_ context.Context, worktreePath, baseRef string) (orchestrator.LeafOutcome, error) {
	r.mu.Lock()
	r.leafCount++
	r.events = append(r.events, "leaf_review:"+worktreePath)
	r.mu.Unlock()
	return orchestrator.LeafOutcome{Verdict: "approved", Comments: "E2E leaf review passed"}, nil
}

func (r *e2eMockRex) OpenLeafPlan(_ context.Context, planPath string) (orchestrator.LeafOutcome, error) {
	r.mu.Lock()
	r.leafCount++
	r.events = append(r.events, "leaf_plan:"+planPath)
	r.mu.Unlock()
	return orchestrator.LeafOutcome{Verdict: "approved", Comments: "E2E leaf plan passed"}, nil
}

func (r *e2eMockRex) UpdateStatus(_ context.Context, _ orchestrator.StatusSnapshot) error { return nil }
func (r *e2eMockRex) AnyClientActive(_ context.Context) bool                              { return true }

// invokeWorktreeGuard executes the actual injected `.agents/rexbots-guard.sh`
// inside the worker worktree, proving the real compiled `rex-bots guard-hook`
// binary enforces PreToolUse policies end-to-end.
func invokeWorktreeGuard(worktreePath, toolName string, args map[string]any) (guard.HookOutput, error) {
	payload, err := json.Marshal(map[string]any{
		"cwd": worktreePath,
		"toolCall": map[string]any{
			"id":   "call_e2e",
			"name": toolName,
			"args": args,
		},
	})
	if err != nil {
		return guard.HookOutput{}, err
	}
	cmd := exec.Command("./rexbots-guard.sh")
	cmd.Dir = filepath.Join(worktreePath, ".agents")
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return guard.HookOutput{}, fmt.Errorf("rexbots-guard.sh failed: %w (stderr=%s)", err, stderr.String())
	}
	var ho guard.HookOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &ho); err != nil {
		return guard.HookOutput{}, fmt.Errorf("invalid hook output %q: %w", string(raw), err)
	}
	return ho, nil
}

// TestPhase0_EndToEnd_FourAssertions exercises the complete Phase 0 vertical
// slice using the REAL compiled `rex-bots` binary (init, chief-ctl, inbox,
// decide, step-in, hand-back, review, guard-hook), REAL SQLite WAL store, REAL
// temporary git worktrees, REAL Unix socket IPC server, and REAL Bubble Tea L2
// TUI model (with OSC 7501 emission) against all 4 FEASIBILITY_REPORT.md §5.2
// acceptance assertions.
func TestPhase0_EndToEnd_FourAssertions(t *testing.T) {
	ctx := context.Background()
	env := newIsolatedEnv(t)

	// Step 0: Run real `rex-bots init --json` and verify `--print-rex-lua` outputs Remote-safe plugin.
	var initOut map[string]any
	env.mustCLIJSON(t, &initOut, "init", "--json")
	luaOut := env.mustCLI(t, "init", "--print-rex-lua")
	if !strings.Contains(luaOut, "rex.exec.session") || !strings.Contains(luaOut, "rex_bots_inbox") {
		t.Fatalf("init --print-rex-lua missing Remote-safe plugin content")
	}
	if !strings.Contains(luaOut, strings.TrimSpace(rexassets.PluginLua[:60])) {
		t.Fatalf("init --print-rex-lua did not emit embedded rex-bots.lua")
	}

	paths, err := config.FromHome(env.HomeDir)
	if err != nil {
		t.Fatalf("config.FromHome: %v", err)
	}
	st, err := store.Open(ctx, paths.StateDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Setup mock harness that runs real file edits + real worktree guard script.
	var (
		concurrentMu  sync.Mutex
		inFlight      int
		maxConcurrent int
		bothActive    = make(chan struct{})
		bothOnce      sync.Once
		permCompleted = make(chan time.Duration, 1)
		stepInGate    = make(chan struct{})
		stepInStarted = make(chan struct{}, 1)
	)
	mrex := &e2eMockRex{}
	mh := &e2eMockHarness{
		onClose: func(id string) {
			mrex.record("close:" + id)
		},
	}

	mh.promptFn = func(pctx context.Context, s *e2eMockSession, text string) (harness.TurnResult, error) {
		if !s.spec.Sandbox {
			return harness.TurnResult{}, errors.New("worker must run with Sandbox=true")
		}

		// Independent reviewer path: receives diff, emits explicit VERDICT: pass.
		if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
			if !strings.Contains(text, "alpha-v1") {
				return harness.TurnResult{}, fmt.Errorf("reviewer prompt missing worktree diff: %s", text)
			}
			return harness.TurnResult{
				SessionID:  s.id,
				StopReason: "end_turn",
				OutputText: "Verified alpha.txt diff against goal.\nVERDICT: pass",
				Usage:      harness.Usage{InputTokens: 900, OutputTokens: 60, TotalTokens: 960},
			}, nil
		}

		// Step-in long-running task path.
		if strings.Contains(text, "STEP_IN_TARGET") {
			select {
			case stepInStarted <- struct{}{}:
			default:
			}
			select {
			case <-stepInGate:
			case <-pctx.Done():
				return harness.TurnResult{}, pctx.Err()
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "stepped"}, nil
		}

		// Parallel workers A & B: synchronize briefly to prove real concurrency.
		concurrentMu.Lock()
		inFlight++
		if inFlight > maxConcurrent {
			maxConcurrent = inFlight
		}
		if inFlight >= 2 {
			bothOnce.Do(func() { close(bothActive) })
		}
		concurrentMu.Unlock()
		defer func() {
			concurrentMu.Lock()
			inFlight--
			concurrentMu.Unlock()
		}()

		select {
		case <-bothActive:
		case <-time.After(3 * time.Second):
			return harness.TurnResult{}, errors.New("workers did not overlap concurrently")
		case <-pctx.Done():
			return harness.TurnResult{}, pctx.Err()
		}

		// Verify injected PreToolUse guard leaves `git status --porcelain` 100% clean before edit!
		status, err := worktree.StatusPorcelain(pctx, s.spec.CWD)
		if err != nil || status != "" {
			return harness.TurnResult{}, fmt.Errorf("worktree dirty before edit: status=%q err=%v", status, err)
		}

		if s.onUpdate != nil {
			s.onUpdate(harness.SessionUpdate{
				SessionID: s.id,
				Type:      "tool_call",
				ToolCall:  &harness.ToolCallInfo{Name: "write_file", Title: "Editing target file"},
			})
		}

		// Worker A edits alpha.txt AND triggers a forbidden `git push --dry-run` intercepted by the REAL guard-hook!
		if strings.Contains(text, "EDIT_ALPHA") {
			if err := os.WriteFile(filepath.Join(s.spec.CWD, "alpha.txt"), []byte("alpha-v1\n"), 0o644); err != nil {
				return harness.TurnResult{}, err
			}
			ho, err := invokeWorktreeGuard(s.spec.CWD, "run_command", map[string]any{
				"CommandLine": "git push --dry-run",
			})
			if err != nil {
				return harness.TurnResult{}, err
			}
			if ho.Decision != guard.DecisionForceAsk {
				return harness.TurnResult{}, fmt.Errorf("expected real guard-hook force_ask for git push, got %+v", ho)
			}

			permStart := time.Now()
			chosen, err := s.onPerm(pctx, harness.PermissionRequest{
				RPCRequestID: json.RawMessage(`"jetski-acp-front:2"`),
				SessionID:    s.id,
				ToolCall: harness.ToolCallInfo{
					Name:  "run_command",
					Title: "git push --dry-run",
					Args:  json.RawMessage(`{"CommandLine":"git push --dry-run"}`),
				},
				Options: []harness.PermissionOption{
					{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
					{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
				},
				AutoReview: json.RawMessage(fmt.Sprintf(`{"reason":%q}`, ho.Reason)),
			})
			if err != nil {
				return harness.TurnResult{}, err
			}
			if chosen != "allow" {
				return harness.TurnResult{}, fmt.Errorf("expected allow, got %q", chosen)
			}
			select {
			case permCompleted <- time.Since(permStart):
			default:
			}
			return harness.TurnResult{
				SessionID:  s.id,
				StopReason: "end_turn",
				OutputText: "alpha updated and permission approved",
				Usage:      harness.Usage{InputTokens: 2000, CachedReadTokens: 1200, OutputTokens: 120, ThoughtTokens: 40, TotalTokens: 3360},
			}, nil
		}

		// Worker B edits beta.txt cleanly with zero human interruption.
		if err := os.WriteFile(filepath.Join(s.spec.CWD, "beta.txt"), []byte("beta-v1\n"), 0o644); err != nil {
			return harness.TurnResult{}, err
		}
		return harness.TurnResult{
			SessionID:  s.id,
			StopReason: "end_turn",
			OutputText: "beta updated",
			Usage:      harness.Usage{InputTokens: 1800, CachedReadTokens: 1000, OutputTokens: 90, ThoughtTokens: 30, TotalTokens: 2920},
		}, nil
	}

	hub := ipc.NewEventHub(128)
	orch, err := orchestrator.New(orchestrator.Config{
		Paths:           paths,
		Store:           st,
		Worktrees:       worktree.NewManager(paths.Worktrees),
		Harness:         mh,
		Hub:             hub,
		Rex:             mrex,
		GuardBinaryPath: env.BinPath, // Uses the REAL compiled rex-bots binary for PreToolUse guard-hook!
		MaxSlots:        4,
	})
	if err != nil {
		t.Fatalf("orchestrator.New: %v", err)
	}
	defer func() {
		sc, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = orch.Shutdown(sc)
	}()

	srv, err := ipc.NewServer(env.SockPath, orch.IPCService(), hub)
	if err != nil {
		t.Fatalf("ipc.NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("ipc.Server.Start: %v", err)
	}
	defer func() {
		sc, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
	}()

	// Connect real Bubble Tea L2 TUI client to daemon.sock.
	tuiH := newTUIHarness(t, env.SockPath)
	defer tuiH.quit()

	// === Assertion 1: Parallel isolation (2 worktrees, zero git status pollution, zero focus hijack) ===
	var sp store.Space
	env.mustCLIJSON(t, &sp, "chief-ctl", "space", "create", "--slug", "e2e-alpha-beta", "--name", "E2E Space", "--repo", env.RepoDir, "--json")

	var itemA, itemB store.Item
	env.mustCLIJSON(t, &itemA, "chief-ctl", "item", "create", "--space", sp.ID, "--title", "Edit alpha.txt", "--json")
	env.mustCLIJSON(t, &itemB, "chief-ctl", "item", "create", "--space", sp.ID, "--title", "Edit beta.txt", "--json")

	var dispA, dispB store.Dispatch
	env.mustCLIJSON(t, &dispA, "chief-ctl", "dispatch", "start",
		"--item", itemA.ID, "--repo", env.RepoDir, "--role", "worker",
		"--goal", "EDIT_ALPHA: update alpha.txt", "--done-when", "alpha.txt has alpha-v1", "--json")
	env.mustCLIJSON(t, &dispB, "chief-ctl", "dispatch", "start",
		"--item", itemB.ID, "--repo", env.RepoDir, "--role", "worker",
		"--goal", "EDIT_BETA: update beta.txt", "--done-when", "beta.txt has beta-v1", "--json")

	// Wait for Worker B to complete and Worker A to hit structured permission block within 2s.
	var inbox inboxJSON
	detectStart := time.Now()
	waitForCondition(t, 2*time.Second, 30*time.Millisecond, "Worker A permission in rex-bots inbox --json", func() bool {
		raw := env.mustCLI(t, "inbox", "--json")
		if err := json.Unmarshal([]byte(raw), &inbox); err != nil {
			return false
		}
		return len(inbox.Items) == 1 && inbox.Items[0].NeedsYouKind == "permission"
	})
	detectElapsed := time.Since(detectStart)

	concurrentMu.Lock()
	gotMaxConc := maxConcurrent
	concurrentMu.Unlock()
	if gotMaxConc < 2 {
		t.Fatalf("Assertion 1 failed: expected 2 parallel workers overlapping, maxConcurrent=%d", gotMaxConc)
	}

	// Verify 2 distinct worktrees exist and main repo stays 100% clean.
	wtList, err := worktree.List(ctx, env.RepoDir)
	if err != nil || len(wtList) != 3 { // main + 2 worker worktrees
		t.Fatalf("Assertion 1 failed: expected 3 worktrees (main+2), got %d (err=%v)", len(wtList), err)
	}
	if mainStatus, err := worktree.StatusPorcelain(ctx, env.RepoDir); err != nil || mainStatus != "" {
		t.Fatalf("Assertion 1 failed: main repo polluted: %q (err=%v)", mainStatus, err)
	}

	// === Assertion 2: Structured Needs You capture -> Inbox + L2 TUI + OSC 7501 (<2s, summary <=300) -> Approve (<3s) ===
	nyItem := inbox.Items[0]
	if nyItem.ID != itemA.ID || nyItem.ToolName != "run_command" || nyItem.ActiveDispatchID != dispA.ID {
		t.Fatalf("Assertion 2 failed: unexpected inbox entry: %+v", nyItem)
	}
	if utf8.RuneCountInString(nyItem.Summary) > store.MaxItemSummaryRunes {
		t.Fatalf("Assertion 2 failed: summary exceeds 300 runes (%d)", utf8.RuneCountInString(nyItem.Summary))
	}

	// Verify L2 TUI renders the Needs You permission card and emits OSC 7501 blocked(permission).
	tuiH.refresh(t)
	tuiView := tuiH.model.View()
	if !strings.Contains(tuiView, "PERMISSION") || !strings.Contains(tuiView, "git push --dry-run") {
		t.Fatalf("Assertion 2 failed: L2 TUI missing permission card:\n%s", tuiView)
	}
	oscOut := tuiH.oscBuf.String()
	if !strings.Contains(oscOut, "state=blocked:kind=permission") || !strings.Contains(oscOut, "id=needs-you") {
		t.Fatalf("Assertion 2 failed: missing OSC 7501 blocked(permission) sub-record in:\n%q", oscOut)
	}

	// Approve via real `rex-bots decide` CLI and assert Worker A resumes & finishes within 3s.
	approveStart := time.Now()
	env.mustCLI(t, "decide", itemA.ID, "--approve", "--json")
	env.mustCLI(t, "chief-ctl", "dispatch", "wait", "--id", dispA.ID, "--timeout", "3s", "--json")
	env.mustCLI(t, "chief-ctl", "dispatch", "wait", "--id", dispB.ID, "--timeout", "3s", "--json")
	resumeElapsed := time.Since(approveStart)
	if resumeElapsed > 3*time.Second {
		t.Fatalf("Assertion 2 failed: worker resume took %v (> 3s)", resumeElapsed)
	}
	t.Logf("Assertion 2 timing: inbox capture=%v (<2s), approve->complete=%v (<3s)", detectElapsed, resumeElapsed)

	// === Assertion 3: Independent review hard-lock -> refuse close -> claim verdict -> Leaf + Step-in mutual exclusion ===
	var revRes ipc.DispatchReviewResult
	env.mustCLIJSON(t, &revRes, "chief-ctl", "dispatch", "review", "--of", dispA.ID, "--json")
	if revRes.Item == nil || !revRes.Item.ReviewLocked {
		t.Fatalf("Assertion 3 failed: expected review_locked=true after dispatch review, got %+v", revRes)
	}

	// Hard refusal: `chief-ctl item close` MUST fail while review_locked=1!
	_, closeStderr, closeErr := env.runCLI(t, "chief-ctl", "item", "close",
		"--item", itemA.ID, "--expected-version", fmt.Sprintf("%d", revRes.Item.Version), "--json")
	if closeErr == nil || !strings.Contains(strings.ToLower(closeStderr), "review_locked") {
		t.Fatalf("Assertion 3 failed: expected hard refusal on item close while review_locked, err=%v stderr=%s", closeErr, closeStderr)
	}

	// Wait for independent reviewer to complete, then claim verdict -> item moves to needs_you(code_review) & unlocks.
	env.mustCLI(t, "chief-ctl", "dispatch", "wait", "--id", revRes.Dispatch.ID, "--timeout", "5s", "--json")
	var claimRes ipc.DispatchClaimVerdictResult
	env.mustCLIJSON(t, &claimRes, "chief-ctl", "dispatch", "claim-verdict", "--review", revRes.Dispatch.ID, "--json")
	if claimRes.Dispatch.Verdict != store.DispatchVerdictPass || claimRes.Item.ReviewLocked || claimRes.Item.NeedsYouKind != store.NeedsYouCodeReview {
		t.Fatalf("Assertion 3 failed: unexpected claim-verdict result: %+v", claimRes)
	}

	// Trigger `rex-bots review <dispatch-id>` (Leaf review integration).
	var leafRes ipc.DispatchOpenLeafResult
	env.mustCLIJSON(t, &leafRes, "review", dispA.ID, "--json")
	if leafRes.Verdict != "approved" {
		t.Fatalf("Assertion 3 failed: leaf review verdict = %q, want approved", leafRes.Verdict)
	}

	// Exercise Step-in on an active worker -> MUST close ACP handle BEFORE Rex StepInAgy!
	var itemStep store.Item
	env.mustCLIJSON(t, &itemStep, "chief-ctl", "item", "create", "--space", sp.ID, "--title", "Step-in test", "--json")
	var dispStep store.Dispatch
	env.mustCLIJSON(t, &dispStep, "chief-ctl", "dispatch", "start",
		"--item", itemStep.ID, "--repo", env.RepoDir, "--role", "worker",
		"--goal", "STEP_IN_TARGET: interactive takeover", "--done-when", "handed back", "--json")

	select {
	case <-stepInStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("step-in worker did not start")
	}
	var stepRes ipc.DispatchStepInResult
	env.mustCLIJSON(t, &stepRes, "step-in", dispStep.ID, "--json")
	if stepRes.State != store.DispatchStateHandedToHuman || stepRes.ConversationID == "" {
		t.Fatalf("Assertion 3 failed: unexpected step-in result: %+v", stepRes)
	}
	mrex.mu.Lock()
	evCopy := append([]string(nil), mrex.events...)
	mrex.mu.Unlock()
	closeIdx, stepIdx := -1, -1
	for i, ev := range evCopy {
		if ev == "close:"+stepRes.ConversationID && closeIdx < 0 {
			closeIdx = i
		}
		if ev == "step_in:"+stepRes.ConversationID && stepIdx < 0 {
			stepIdx = i
		}
	}
	if closeIdx < 0 || stepIdx < 0 || closeIdx >= stepIdx {
		t.Fatalf("Assertion 3 failed: ACP session/close must precede StepInAgy, events=%v", evCopy)
	}

	// Hand back & close all items -> verify zero orphan worktrees!
	env.mustCLI(t, "hand-back", dispStep.ID, "--summary", "done manually", "--json")
	env.mustCLI(t, "chief-ctl", "item", "close", "--item", itemA.ID, "--expected-version", fmt.Sprintf("%d", claimRes.Item.Version), "--json")

	// Fetch latest versions of itemB and itemStep before closing.
	var listRes ipc.ItemListResult
	env.mustCLIJSON(t, &listRes, "chief-ctl", "item", "list", "--space", sp.ID, "--json")
	for _, it := range listRes.Items {
		if !it.Status.IsTerminal() {
			env.mustCLI(t, "chief-ctl", "item", "close", "--item", it.ID, "--expected-version", fmt.Sprintf("%d", it.Version), "--json")
		}
	}

	// === Assertion 4: Attention tax (<= 3 human interruptions) & zero orphan worktrees ===
	daily, err := st.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("GetDailyMetrics: %v", err)
	}
	if daily.HumanInterruptions > 3 {
		t.Fatalf("Assertion 4 failed: human interruptions = %d (> 3)", daily.HumanInterruptions)
	}
	if daily.TotalTokens <= 0 {
		t.Fatalf("Assertion 4 failed: expected recorded token usage > 0, got %+v", daily)
	}

	finalWTs, err := worktree.List(ctx, env.RepoDir)
	if err != nil {
		t.Fatalf("worktree.List: %v", err)
	}
	if len(finalWTs) != 1 { // Only primary repo root remains!
		t.Fatalf("Assertion 4 failed: orphan worktrees left behind: %+v", finalWTs)
	}

	// Verify TUI returns to idle OSC 7501 once all items are closed.
	tuiH.refresh(t)
	if !strings.Contains(tuiH.oscBuf.String(), "state=idle:app=rex-bots") {
		t.Fatalf("Assertion 4 failed: expected OSC 7501 idle record after closing all items")
	}

	t.Logf("Default E2E PASS: parallel=2, interruptions=%d (<=3), tokens=%d, orphan_worktrees=0",
		daily.HumanInterruptions, daily.TotalTokens)
}
