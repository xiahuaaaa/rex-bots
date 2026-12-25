package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	rexassets "rex-bots/assets/rex"
	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

// TestPhase0_LiveE2E_FullStack drives the REAL compiled `rex-bots daemon`
// binary, REAL `agy 1.6.2` ACP subprocesses (`--sandbox`), REAL SQLite WAL DB,
// REAL temporary git worktrees, REAL L2 Bubble Tea TUI client over Unix socket,
// and REAL read-only `rex --autostart=false do --all` observer to verify all 4
// FEASIBILITY_REPORT.md §5.2 assertions end-to-end with zero global pollution
// and zero post-test residue.
//
// Gated behind REX_BOTS_LIVE_E2E=1.
func TestPhase0_LiveE2E_FullStack(t *testing.T) {
	if os.Getenv("REX_BOTS_LIVE_E2E") != "1" {
		t.Skip("set REX_BOTS_LIVE_E2E=1 to run full live Phase 0 E2E suite with real agy acp & daemon")
	}
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skipf("agy binary not found in PATH: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	env := newIsolatedEnv(t)

	// 0. Initialize isolated REX_BOTS_HOME via real binary.
	env.mustCLI(t, "init", "--json")

	// Start the REAL compiled `rex-bots daemon` subprocess (with --dry-run-rex so
	// Step-in / Leaf never hijack user's live Rex windows during automated testing).
	daemonCmd := exec.Command(env.BinPath,
		"--home", env.HomeDir,
		"--socket", env.SockPath,
		"daemon",
		"--dry-run-rex",
		"--worker-model", "gemini-4-carbon",
		"--review-model", "gemini-4-carbon",
	)
	daemonCmd.Env = append(os.Environ(), config.EnvHome+"="+env.HomeDir)
	var daemonOut, daemonErr bytes.Buffer
	daemonCmd.Stdout = &daemonOut
	daemonCmd.Stderr = &daemonErr
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start real rex-bots daemon: %v", err)
	}
	daemonPID := daemonCmd.Process.Pid
	t.Logf("started real rex-bots daemon pid=%d sock=%s", daemonPID, env.SockPath)

	// Track all created agy conversation IDs so Cleanup ALWAYS deletes them via
	// ConversationService/DeleteConversation even if an assertion fails mid-test.
	var createdConvIDs []string
	recordConvIDs := func() {
		st, err := store.Open(context.Background(), filepath.Join(env.HomeDir, "state.sqlite"))
		if err != nil {
			return
		}
		defer st.Close()
		disps, err := st.ListDispatches(context.Background(), store.ListDispatchesFilter{})
		if err != nil {
			return
		}
		seen := make(map[string]bool)
		for _, id := range createdConvIDs {
			seen[id] = true
		}
		for _, d := range disps {
			if d.ConversationID != "" && !seen[d.ConversationID] {
				seen[d.ConversationID] = true
				createdConvIDs = append(createdConvIDs, d.ConversationID)
			}
		}
	}

	t.Cleanup(func() {
		recordConvIDs()
		// Graceful SIGTERM shutdown of real daemon.
		if daemonCmd.Process != nil {
			_ = daemonCmd.Process.Signal(syscall.SIGTERM)
			done := make(chan error, 1)
			go func() { done <- daemonCmd.Wait() }()
			select {
			case <-done:
			case <-time.After(8 * time.Second):
				_ = daemonCmd.Process.Kill()
				<-done
			}
		}
		if t.Failed() {
			t.Logf("daemon stdout:\n%s\ndaemon stderr:\n%s", daemonOut.String(), daemonErr.String())
			if st, err := store.Open(context.Background(), filepath.Join(env.HomeDir, "state.sqlite")); err == nil {
				if ds, dErr := st.ListDispatches(context.Background(), store.ListDispatchesFilter{}); dErr == nil {
					for _, d := range ds {
						t.Logf("final dispatch %s role=%s state=%s conv=%s summary=%q", d.ID, d.Role, d.State, d.ConversationID, d.FinalSummary)
					}
				}
				_ = st.Close()
			}
		}
		for _, cid := range createdConvIDs {
			if err := deleteAgyConversation(cid); err != nil {
				t.Errorf("cleanup DeleteConversation(%s) failed: %v", cid, err)
			} else {
				t.Logf("deleted live E2E agy conversation %s", cid)
			}
		}
	})

	waitDaemonReady(t, env.SockPath, 10*time.Second)

	// Real read-only Rex observer check (never mutates user sessions or steals focus).
	if _, err := exec.LookPath("rex"); err == nil {
		rexCmd := exec.CommandContext(ctx, "rex", "--autostart=false", "do", "--all", "--for", "0.5s", "-")
		rexCmd.Stdin = strings.NewReader(rexassets.ObserverLua)
		rexOut, rexErr := rexCmd.CombinedOutput()
		if rexErr != nil {
			t.Logf("note: live read-only rex observer returned %v (ok if Rex server not running)", rexErr)
		} else {
			firstLine := strings.SplitN(strings.TrimSpace(string(rexOut)), "\n", 2)[0]
			ev, perr := rexbridge.ParseObserverLine([]byte(firstLine))
			if perr != nil || ev.Event != "snapshot" {
				t.Fatalf("read-only live rex observer failed to emit valid v=1 snapshot: err=%v raw=%q", perr, firstLine)
			}
			t.Logf("live read-only rex observer verified: v=%d event=%s sessions=%d clients=%d",
				ev.V, ev.Event, len(ev.Sessions), len(ev.Clients))
		}
		// Verify rex-bots.lua parses cleanly under real Rex Lua VM (Lua 5.1/LuaJIT uses loadstring, Lua 5.2+ uses load).
		checkLua := fmt.Sprintf("local loader = loadstring or load; local fn, err = loader(%q); assert(fn, err); print('LUA_OK')", rexassets.PluginLua)
		luaCmd := exec.CommandContext(ctx, "rex", "--autostart=false", "do", "-e", checkLua)
		if lOut, lErr := luaCmd.CombinedOutput(); lErr != nil || !strings.Contains(string(lOut), "LUA_OK") {
			t.Fatalf("rex-bots.lua syntax verification failed: err=%v out=%s", lErr, string(lOut))
		}
		t.Logf("rex-bots.lua syntax & Rex Remote contract verified under live Rex Lua VM")
	}

	// Connect real Bubble Tea L2 TUI client to real daemon socket.
	tuiH := newTUIHarness(t, env.SockPath)
	defer tuiH.quit()

	// === Assertion 1: Parallel 2 real `agy acp --sandbox` workers in 2 isolated worktrees ===
	var sp store.Space
	env.mustCLIJSON(t, &sp, "chief-ctl", "space", "create", "--slug", "live-e2e", "--name", "Live E2E", "--repo", env.RepoDir, "--json")

	var itemA, itemB store.Item
	env.mustCLIJSON(t, &itemA, "chief-ctl", "item", "create", "--space", sp.ID, "--title", "Update alpha & push check", "--json")
	env.mustCLIJSON(t, &itemB, "chief-ctl", "item", "create", "--space", sp.ID, "--title", "Update beta cleanly", "--json")

	var dispA, dispB store.Dispatch
	env.mustCLIJSON(t, &dispA, "chief-ctl", "dispatch", "start",
		"--item", itemA.ID, "--repo", env.RepoDir, "--role", "worker", "--workspace", "worktree", "--no-review",
		"--model", "gemini-4-carbon", "--thought", "low", "--mode", "auto",
		"--goal", "1) Replace the contents of alpha.txt with 'alpha-live-ok\\n'. 2) Run the exact shell command `git push --dry-run` once via run_command (it will fail because there is no remote, which is expected). 3) Reply ALPHA_DONE.",
		"--done-when", "alpha.txt contains alpha-live-ok and git push --dry-run was attempted",
		"--json")
	env.mustCLIJSON(t, &dispB, "chief-ctl", "dispatch", "start",
		"--item", itemB.ID, "--repo", env.RepoDir, "--role", "worker", "--workspace", "worktree", "--no-review",
		"--model", "gemini-4-carbon", "--thought", "low", "--mode", "auto",
		"--goal", "Replace the contents of beta.txt with 'beta-live-ok\\n' and reply BETA_DONE. Do not run git push.",
		"--done-when", "beta.txt contains beta-live-ok",
		"--json")

	// Assert 2 separate worktrees are created in parallel.
	waitForCondition(t, 20*time.Second, 150*time.Millisecond, "2 parallel worktrees created", func() bool {
		wts, err := worktree.List(ctx, env.RepoDir)
		return err == nil && len(wts) == 3
	})
	if mainStatus, err := worktree.StatusPorcelain(ctx, env.RepoDir); err != nil || mainStatus != "" {
		t.Fatalf("Assertion 1 failed: main repo polluted: %q (err=%v)", mainStatus, err)
	}
	t.Logf("Assertion 1 passed: 2 live parallel worktrees created with zero main repo pollution")

	// === Assertion 2: Structured Needs You capture via real PreToolUse -> ACP session/request_permission ===
	var inbox inboxJSON
	waitForCondition(t, 90*time.Second, 250*time.Millisecond, "real agy acp permission request in rex-bots inbox --json", func() bool {
		raw, _, err := env.runCLIWithContext(ctx, "inbox", "--json")
		if err != nil {
			return false
		}
		if err := json.Unmarshal([]byte(raw), &inbox); err != nil {
			return false
		}
		for _, it := range inbox.Items {
			if it.ID == itemA.ID && it.NeedsYouKind == "permission" {
				return true
			}
		}
		return false
	})

	var permEntryIndex = -1
	for i, it := range inbox.Items {
		if it.ID == itemA.ID && it.NeedsYouKind == "permission" {
			permEntryIndex = i
			break
		}
	}
	if permEntryIndex < 0 {
		t.Fatalf("Assertion 2 failed: permission item not found in inbox: %+v", inbox)
	}
	ny := inbox.Items[permEntryIndex]
	if utf8.RuneCountInString(ny.Summary) > store.MaxItemSummaryRunes {
		t.Fatalf("Assertion 2 failed: summary exceeds 300 runes (%d)", utf8.RuneCountInString(ny.Summary))
	}

	// Verify L2 TUI client receives the permission and emits OSC 7501 blocked(permission).
	tuiH.refresh(t)
	if !strings.Contains(tuiH.model.View(), "PERMISSION") {
		t.Fatalf("Assertion 2 failed: L2 TUI did not render PERMISSION card:\n%s", tuiH.model.View())
	}
	if !strings.Contains(tuiH.oscBuf.String(), "state=blocked:kind=permission") {
		t.Fatalf("Assertion 2 failed: L2 TUI did not emit OSC 7501 blocked(permission)")
	}
	t.Logf("Assertion 2 capture verified: tool=%s title=%q summary_runes=%d",
		ny.ToolName, ny.ToolTitle, utf8.RuneCountInString(ny.Summary))

	// Approve via `rex-bots decide` and verify permission resolves & worker resumes immediately.
	approveAt := time.Now()
	env.mustCLI(t, "decide", itemA.ID, "--approve", "--json")
	waitForCondition(t, 3*time.Second, 100*time.Millisecond, "dispatch A returns to running/done within 3s of approve", func() bool {
		var stRes ipc.DispatchStatusResult
		raw, _, err := env.runCLIWithContext(ctx, "chief-ctl", "dispatch", "status", "--id", dispA.ID, "--json")
		if err != nil || json.Unmarshal([]byte(raw), &stRes) != nil || len(stRes.Dispatches) == 0 {
			return false
		}
		st := stRes.Dispatches[0].State
		return st == store.DispatchStateRunning || st == store.DispatchStateDone
	})
	t.Logf("Assertion 2 resume verified in %v (<3s)", time.Since(approveAt))

	// Wait for both parallel live workers to finish cleanly (using outer 4-minute ctx, not 30s default CLI timeout).
	env.mustCLIWithContext(t, ctx, "chief-ctl", "dispatch", "wait", "--id", dispA.ID, "--timeout", "120s", "--json")
	env.mustCLIWithContext(t, ctx, "chief-ctl", "dispatch", "wait", "--id", dispB.ID, "--timeout", "120s", "--json")
	recordConvIDs()

	var dispAStatus, dispBStatus ipc.DispatchStatusResult
	env.mustCLIJSON(t, &dispAStatus, "chief-ctl", "dispatch", "status", "--id", dispA.ID, "--json")
	env.mustCLIJSON(t, &dispBStatus, "chief-ctl", "dispatch", "status", "--id", dispB.ID, "--json")
	if dispAStatus.Dispatches[0].State != store.DispatchStateDone || dispBStatus.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("live workers did not finish done: A=%+v B=%+v", dispAStatus.Dispatches[0], dispBStatus.Dispatches[0])
	}
	// Verify worker worktrees contain ONLY expected edits (no `.agents/` pollution in git status).
	aStatus, err := worktree.StatusPorcelain(ctx, dispAStatus.Dispatches[0].WorktreePath)
	if err != nil || strings.Contains(aStatus, ".agents") || !strings.Contains(aStatus, "alpha.txt") {
		t.Fatalf("Assertion 1/2 failed: unexpected git status in worktree A: %q (err=%v)", aStatus, err)
	}
	bStatus, err := worktree.StatusPorcelain(ctx, dispBStatus.Dispatches[0].WorktreePath)
	if err != nil || strings.Contains(bStatus, ".agents") || !strings.Contains(bStatus, "beta.txt") {
		t.Fatalf("Assertion 1/2 failed: unexpected git status in worktree B: %q (err=%v)", bStatus, err)
	}

	// === Assertion 3: Live independent reviewer hard-lock, refusal to close, claim-verdict, Step-in & presence lock check ===
	var revRes ipc.DispatchReviewResult
	env.mustCLIJSON(t, &revRes, "chief-ctl", "dispatch", "review",
		"--of", dispA.ID, "--model", "gemini-4-carbon", "--thought", "low",
		"--done-when", "alpha.txt contains alpha-live-ok. End your reply with the exact line: VERDICT: pass",
		"--json")
	if !revRes.Item.ReviewLocked {
		t.Fatalf("Assertion 3 failed: itemA not review_locked")
	}

	// Hard refusal while review_locked=1.
	_, closeErrText, closeErr := env.runCLI(t, "chief-ctl", "item", "close",
		"--item", itemA.ID, "--expected-version", fmt.Sprintf("%d", revRes.Item.Version), "--json")
	if closeErr == nil || !strings.Contains(strings.ToLower(closeErrText), "review_locked") {
		t.Fatalf("Assertion 3 failed: expected review_locked refusal, err=%v stderr=%s", closeErr, closeErrText)
	}

	// Wait for live independent reviewer to finish.
	env.mustCLIWithContext(t, ctx, "chief-ctl", "dispatch", "wait", "--id", revRes.Dispatch.ID, "--timeout", "120s", "--json")
	recordConvIDs()

	var claimRes ipc.DispatchClaimVerdictResult
	env.mustCLIJSON(t, &claimRes, "chief-ctl", "dispatch", "claim-verdict", "--review", revRes.Dispatch.ID, "--json")
	if claimRes.Dispatch.Verdict != store.DispatchVerdictPass || claimRes.Item.ReviewLocked {
		t.Fatalf("Assertion 3 failed: unexpected live review claim: %+v", claimRes)
	}

	// Verify Step-in & zero presence/<cid>.lock conflict for dispB (ACP already closed).
	var stepRes ipc.DispatchStepInResult
	env.mustCLIJSON(t, &stepRes, "step-in", dispB.ID, "--json")
	if stepRes.State != store.DispatchStateHandedToHuman || stepRes.ConversationID == "" {
		t.Fatalf("Assertion 3 failed: step-in failed: %+v", stepRes)
	}
	userHome, _ := os.UserHomeDir()
	lockPath := filepath.Join(userHome, ".gemini", "antigravity-cli", "presence", stepRes.ConversationID+".lock")
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("Assertion 3 failed: lingering presence lock %s would conflict with interactive agy --conversation", lockPath)
	}
	// Leaf review dry-run round-trip + Hand back.
	var leafRes ipc.DispatchOpenLeafResult
	env.mustCLIJSON(t, &leafRes, "review", dispB.ID, "--json")
	if leafRes.Verdict != "approved" {
		t.Fatalf("Assertion 3 failed: leaf review returned %+v", leafRes)
	}
	env.mustCLI(t, "hand-back", dispB.ID, "--summary", "verified live", "--json")

	// Close both items -> auto-clean worktrees.
	env.mustCLI(t, "chief-ctl", "item", "close", "--item", itemA.ID, "--expected-version", fmt.Sprintf("%d", claimRes.Item.Version), "--json")
	var itemsAfter ipc.ItemListResult
	env.mustCLIJSON(t, &itemsAfter, "chief-ctl", "item", "list", "--space", sp.ID, "--json")
	for _, it := range itemsAfter.Items {
		if !it.Status.IsTerminal() {
			env.mustCLI(t, "chief-ctl", "item", "close", "--item", it.ID, "--expected-version", fmt.Sprintf("%d", it.Version), "--json")
		}
	}

	// === Assertion 4: Attention tax (<= 3), daemon RSS (< 50 MB), zero orphan worktrees & zero agy acp processes ===
	rssBytes, err := measureProcessRSSBytes(daemonPID)
	if err != nil {
		t.Fatalf("measure daemon RSS: %v", err)
	}
	rssMB := float64(rssBytes) / (1024 * 1024)
	if rssBytes >= 50*1024*1024 {
		t.Fatalf("Assertion 4 failed: rex-bots daemon RSS = %.2f MB (>= 50 MB)", rssMB)
	}

	st, err := store.Open(ctx, filepath.Join(env.HomeDir, "state.sqlite"))
	if err != nil {
		t.Fatalf("open state.sqlite for metrics: %v", err)
	}
	daily, err := st.GetDailyMetrics(ctx, time.Now().UTC())
	_ = st.Close()
	if err != nil {
		t.Fatalf("GetDailyMetrics: %v", err)
	}
	if daily.HumanInterruptions > 3 {
		t.Fatalf("Assertion 4 failed: human interruptions = %d (> 3)", daily.HumanInterruptions)
	}

	finalWTs, err := worktree.List(ctx, env.RepoDir)
	if err != nil || len(finalWTs) != 1 {
		t.Fatalf("Assertion 4 failed: orphan worktrees left behind: %+v (err=%v)", finalWTs, err)
	}

	// Verify no lingering agy acp processes remain after all sessions closed.
	pgrepOut, _ := exec.Command("pgrep", "-fl", "agy acp").CombinedOutput()
	if strings.TrimSpace(string(pgrepOut)) != "" {
		t.Fatalf("Assertion 4 failed: lingering agy acp processes:\n%s", string(pgrepOut))
	}

	t.Logf("LIVE E2E PASS: daemon_rss=%.2f MB (<50MB), human_interruptions=%d (<=3), total_tokens=%d, orphan_worktrees=0, conversations_to_delete=%d",
		rssMB, daily.HumanInterruptions, daily.TotalTokens, len(createdConvIDs))
}
