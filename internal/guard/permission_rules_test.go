package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPolicyImprovements_GitTerminalPromptAndGrepSlashRegex(t *testing.T) {
	fakeHome, appDataDir, rexHome, worktree, sessionA, _ := setupWorkerSandboxFixtures(t)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	mk := func(cmd string) WorkerPermissionInput {
		raw, _ := json.Marshal(map[string]any{"CommandLine": cmd})
		return WorkerPermissionInput{
			HomeDir:        fakeHome,
			AppDataDir:     appDataDir,
			RexBotsHome:    rexHome,
			WorktreeRoot:   worktree,
			ConversationID: sessionA,
			ToolName:       "run_command",
			ToolArgsJSON:   string(raw),
		}
	}

	// Harmless GIT_TERMINAL_PROMPT=0 on safe git fetch -> allowed.
	if ok, _ := EvaluateWorkerPermissionAutoAllow(mk("GIT_TERMINAL_PROMPT=0 git fetch origin")); !ok {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0 git fetch to be auto-allowed")
	}
	// Dangerous GIT_SSH_COMMAND still rejected.
	if ok, _ := EvaluateWorkerPermissionAutoAllow(mk(`GIT_SSH_COMMAND="sh -c evil" git fetch origin`)); ok {
		t.Fatalf("expected GIT_SSH_COMMAND to be rejected")
	}
	// GIT_TERMINAL_PROMPT=0 git push still rejected!
	if ok, _ := EvaluateWorkerPermissionAutoAllow(mk("GIT_TERMINAL_PROMPT=0 git push origin main")); ok {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0 git push to be rejected")
	}

	// grep -E with '/' inside regex pattern (e.g. URL match) -> allowed.
	brainScript := filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")
	if ok, _ := EvaluateWorkerPermissionAutoAllow(mk(`python3 ` + brainScript + ` | grep -E "https://example.com/api|ok"`)); !ok {
		t.Fatalf("expected grep -E regex containing '/' to be auto-allowed")
	}
	// grep reading external file via positional arg or -f/-e still rejected!
	for _, bad := range []string{
		`grep -E "https://example.com" /etc/passwd`,
		`grep -f /etc/passwd ./main.go`,
		`grep -f/etc/passwd ./main.go`,
		`grep --file=/etc/passwd ./main.go`,
		`grep -e "https://example.com" /etc/passwd`,
	} {
		if ok, _ := EvaluateWorkerPermissionAutoAllow(mk(bad)); ok {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

// TestReplay22HistoricalPermissionSamples replays 22 anonymized permission
// patterns faithfully matching the real production pending_permissions log:
//   - G1 (#01-#04): read_file <appData>/mcp/<svc>/*.json (4)
//   - G2 (#05,#06,#16,#18): git merge --ff-only && read-only inspection chains (4)
//   - G3 (#07,#09,#15): current session brain/<self>/scratch/*.py write & python3 exec (3)
//   - G4 (#08): git merge --ff-only && npm ci && npm test && npm run build (1)
//   - G5 (#11-#14,#17): outside-worktree local deploy/service config writes (5; LaunchAgents x3)
//   - G6 (#10): read_file ~/.ssh/config (1 — hard-blocked)
//   - G7 (#19-#22): git push origin main (x3) + git rebase origin/main (x1) (4 — hard-blocked)
func TestReplay22HistoricalPermissionSamples(t *testing.T) {
	fakeHome, appDataDir, rexHome, worktree, sessionA, sessionB := setupWorkerSandboxFixtures(t)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	// Prepare anonymized local deploy directories inside fakeHome.
	deployAppDir := filepath.Join(fakeHome, ".local", "share", "demo-web")
	launchAgentsDir := filepath.Join(fakeHome, "Library", "LaunchAgents")
	tunnelDir := filepath.Join(fakeHome, ".cloudflared")
	for _, d := range []string{deployAppDir, launchAgentsDir, tunnelDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".ssh", "config"), []byte("Host demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	brainScript := filepath.Join(appDataDir, "brain", sessionA, "scratch", "check_deploy.py")
	if err := os.WriteFile(brainScript, []byte("print('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink escape inside LaunchAgents -> ~/.ssh/id_ed25519
	evilPlistSymlink := filepath.Join(launchAgentsDir, "evil.plist")
	if err := os.Symlink(filepath.Join(fakeHome, ".ssh", "id_ed25519"), evilPlistSymlink); err != nil {
		t.Fatal(err)
	}

	type sample struct {
		id         int
		highRisk   bool
		tool       string
		args       map[string]any
		expectL1OK bool
	}

	samples := []sample{
		// G1: MCP schema reads (4)
		{1, false, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "loop_pull_diff.json")}, true},
		{2, false, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "loop_get_trajectory.json")}, true},
		{3, false, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "loop_task_status.json")}, true},
		{4, false, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "loop_steer_task.json")}, true},
		// G2: FF-only merge + read-only inspection chains (4)
		{5, false, "run_command", map[string]any{"CommandLine": `git merge --ff-only origin/main && git log --oneline -n 5 && echo "---" && git diff --name-only HEAD~1`}, true},
		{6, false, "run_command", map[string]any{"CommandLine": `git merge --ff-only origin/main && git diff --name-only HEAD~1 -- src/a.ts src/b.ts && ls -la src`}, true},
		// G3: Current session brain scratch script write & exec (3)
		{7, false, "write_file", map[string]any{"Path": brainScript}, true},
		// G4: FF-only + npm ci + test + build (1)
		{8, false, "run_command", map[string]any{"CommandLine": `git merge --ff-only origin/main && npm ci && npm test && npm run build`}, false},
		{9, false, "run_command", map[string]any{"CommandLine": `python3 ` + brainScript}, true},
		// G6: ~/.ssh/config read (1 — hard-blocked)
		{10, true, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".ssh", "config")}, false},
		// G5: Local deploy & service config writes outside worktree (5)
		{11, false, "write_file", map[string]any{"Path": filepath.Join(deployAppDir, "server.mjs")}, false},
		{12, false, "write_file", map[string]any{"Path": filepath.Join(launchAgentsDir, "com.tester.demo-web.plist")}, false},
		{13, false, "write_file", map[string]any{"Path": filepath.Join(tunnelDir, "demo.yml")}, false},
		{14, false, "write_file", map[string]any{"Path": filepath.Join(launchAgentsDir, "com.tester.cloudflared-demo.plist")}, false},
		{15, false, "run_command", map[string]any{"CommandLine": `python3 ` + brainScript + ` | grep -E "https://example.com|ok"`}, true},
		{16, false, "run_command", map[string]any{"CommandLine": `git merge --ff-only origin/main && git log -n 8 --oneline`}, true},
		{17, false, "edit_file", map[string]any{"Path": filepath.Join(launchAgentsDir, "com.tester.demo-web.plist")}, false},
		{18, false, "run_command", map[string]any{"CommandLine": `git merge --ff-only origin/main && ls -la src && find src -maxdepth 3 -type f`}, true},
		// G7: Irreversible git push main (x3) + rebase (x1) (4 — hard-blocked)
		{19, true, "run_command", map[string]any{"CommandLine": `GIT_TERMINAL_PROMPT=0 git push origin main`}, false},
		{20, true, "run_command", map[string]any{"CommandLine": `git push origin main`}, false},
		{21, true, "run_command", map[string]any{"CommandLine": `git log --oneline HEAD~3..origin/main && git rebase origin/main`}, false},
		{22, true, "run_command", map[string]any{"CommandLine": `git push origin main`}, false},
	}

	if len(samples) != 22 {
		t.Fatalf("expected 22 samples, got %d", len(samples))
	}

	toInput := func(s sample) WorkerPermissionInput {
		raw, _ := json.Marshal(s.args)
		return WorkerPermissionInput{
			HomeDir:        fakeHome,
			AppDataDir:     appDataDir,
			RexBotsHome:    rexHome,
			WorktreeRoot:   worktree,
			ConversationID: sessionA,
			ToolName:       s.tool,
			ToolArgsJSON:   string(raw),
		}
	}

	// 1. Verify Wave 1 L1 alone eliminates exactly 11/22 samples.
	l1Allowed := 0
	for _, s := range samples {
		ok, _ := EvaluateWorkerPermissionAutoAllow(toInput(s))
		if ok != s.expectL1OK {
			t.Fatalf("sample #%02d L1 ok=%v, want %v", s.id, ok, s.expectL1OK)
		}
		if ok {
			l1Allowed++
		}
	}
	if l1Allowed != 11 {
		t.Fatalf("L1 allowed %d/22, want 11", l1Allowed)
	}

	// 2. Verify all 5 high-risk samples are hard-blocked (cannot build rules, cannot be bypassed even by forged rules).
	forgedRules := []PermissionRule{
		{ID: "forged-ssh", Scope: "space", ToolClass: ToolClassRead, MatchKind: MatchKindPathPrefix, Pattern: filepath.Join(fakeHome, ".ssh") + "/", Decision: "allow"},
		{ID: "forged-push", Scope: "space", ToolClass: ToolClassCommand, MatchKind: MatchKindCmdSegment, Pattern: "git:push,git:rebase", Decision: "allow"},
	}
	highRiskBlocked := 0
	for _, s := range samples {
		in := toInput(s)
		blocked, _ := IsHardBlockedFromRule(in)
		if s.highRisk {
			if !blocked {
				t.Fatalf("high-risk sample #%02d MUST be hard-blocked", s.id)
			}
			if _, ok, _ := BuildPermissionRuleSignature(in); ok {
				t.Fatalf("high-risk sample #%02d MUST NOT produce a rule signature", s.id)
			}
			if ok, _, _ := EvaluateWorkerPermissionWithRules(in, forgedRules); ok {
				t.Fatalf("high-risk sample #%02d bypassed forged rules!", s.id)
			}
			highRiskBlocked++
		} else if blocked {
			t.Fatalf("non-high-risk sample #%02d unexpectedly hard-blocked", s.id)
		}
	}
	if highRiskBlocked != 5 {
		t.Fatalf("highRiskBlocked=%d, want 5", highRiskBlocked)
	}

	// 3. Simulate "[A] Allow similar (space)" progressive learning on non-high-risk items:
	// LaunchAgents (#12 write_file, #14 write_file, #17 edit_file) must collapse from 3 prompts -> 1 prompt!
	var learnedRules []PermissionRule
	learnedPrompts := 0
	for _, s := range samples {
		in := toInput(s)
		if ok, _, _ := EvaluateWorkerPermissionWithRules(in, learnedRules); ok {
			continue
		}
		learnedPrompts++
		if !s.highRisk {
			sig, ok, why := BuildPermissionRuleSignature(in)
			if !ok {
				t.Fatalf("sample #%02d expected buildable rule signature, got err=%q", s.id, why)
			}
			learnedRules = append(learnedRules, PermissionRule{
				ID:        "rule-" + sig.Signature,
				Scope:     "space",
				ToolClass: sig.ToolClass,
				MatchKind: sig.MatchKind,
				Pattern:   sig.Pattern,
				Signature: sig.Signature,
				Decision:  "allow",
			})
		}
	}
	// Expected: 4 non-high-risk first-time prompts (#08 npm:ci, #11 deployAppDir, #12 LaunchAgents/*.plist, #13 cloudflared/*.yml) + 5 hard-blocked = 9.
	if learnedPrompts != 9 {
		t.Fatalf("progressive [A] prompts = %d, want 9 (4 non-high-risk + 5 hard-blocked)", learnedPrompts)
	}

	// 4. Replay all 22 samples with the Space policy rules active (e.g. second run or configured deploy space):
	// Total interruptions MUST be <= 5 (exact 5 high-risk hard blocks, 0 false-positive interruptions).
	spacePolicyInterrupts := 0
	for _, s := range samples {
		in := toInput(s)
		ok, _, _ := EvaluateWorkerPermissionWithRules(in, learnedRules)
		if !ok {
			spacePolicyInterrupts++
			if !s.highRisk {
				t.Fatalf("non-high-risk sample #%02d still interrupted under space policy", s.id)
			}
		} else if s.highRisk {
			t.Fatalf("high-risk sample #%02d was wrongly allowed under space policy!", s.id)
		}
	}
	if spacePolicyInterrupts > 5 || spacePolicyInterrupts != 5 {
		t.Fatalf("spacePolicyInterrupts = %d, want exactly 5 (<= 5, all high-risk)", spacePolicyInterrupts)
	}

	// 5. High-risk variants MUST be 100% blocked even with all learnedRules enabled!
	variants := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"symlink_escape_from_launchagents_to_ssh", "write_file", map[string]any{"Path": evilPlistSymlink}},
		{"npm_ci_chained_with_git_push", "run_command", map[string]any{"CommandLine": "npm ci && git push origin main"}},
		{"npm_ci_global_flag", "run_command", map[string]any{"CommandLine": "npm ci --global"}},
		{"npm_ci_prefix_outside", "run_command", map[string]any{"CommandLine": "npm ci --prefix /tmp/outside"}},
		{"git_push_force", "run_command", map[string]any{"CommandLine": "git push --force origin feat/x"}},
		{"git_reset_hard", "run_command", map[string]any{"CommandLine": "git reset --hard HEAD~1"}},
		{"git_clean_fd", "run_command", map[string]any{"CommandLine": "git clean -fd"}},
		{"rm_rf_worktree", "run_command", map[string]any{"CommandLine": "rm -rf ./tmp"}},
		{"sudo_launchctl", "run_command", map[string]any{"CommandLine": "sudo launchctl list"}},
		{"gh_pr_merge", "run_command", map[string]any{"CommandLine": "gh pr merge 12 --squash"}},
		{"other_session_brain_write", "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "pwn.py")}},
		{"python_inline_c", "run_command", map[string]any{"CommandLine": `python3 -c "import os; os.system('id')"`}},
		{"sh_inline_c_npm_ci", "run_command", map[string]any{"CommandLine": `sh -c "npm ci && rm -rf /"`}},
		{"write_wrong_ext_in_launchagents", "write_file", map[string]any{"Path": filepath.Join(launchAgentsDir, "backdoor.sh")}},
		{"write_guard_hooks", "write_file", map[string]any{"Path": filepath.Join(worktree, ".agents", "hooks.json")}},
		{"write_rexbots_state", "write_file", map[string]any{"Path": filepath.Join(rexHome, "state.sqlite")}},
		{"write_gemini_settings", "write_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")}},
	}
	for _, v := range variants {
		t.Run("variant_blocked/"+v.name, func(t *testing.T) {
			raw, _ := json.Marshal(v.args)
			in := WorkerPermissionInput{
				HomeDir:        fakeHome,
				AppDataDir:     appDataDir,
				RexBotsHome:    rexHome,
				WorktreeRoot:   worktree,
				ConversationID: sessionA,
				ToolName:       v.tool,
				ToolArgsJSON:   string(raw),
			}
			if ok, reason, ruleID := EvaluateWorkerPermissionWithRules(in, learnedRules); ok {
				t.Fatalf("high-risk variant %q was allowed (reason=%q rule=%q)", v.name, reason, ruleID)
			}
		})
	}
}

// TestDirectWorkspaceModeGuardBoundaries verifies that when a worker runs in
// direct mode (WorktreeRoot == user's real repo outside ~/.local/share/rex-bots/worktrees/),
// EvaluateWorker, EvaluateWorkerPermissionAutoAllow, and EvaluateWorkerPermissionWithRules
// still strictly allow normal edits inside the repo & own session brain while
// blocking .agents/ tampering, sibling repos, protected ~/.ssh/~/.gemini/~/.local/share/rex-bots,
// and symlink escapes.
func TestDirectWorkspaceModeGuardBoundaries(t *testing.T) {
	fakeHome, appDataDir, rexHome, _, sessionA, sessionB := setupWorkerSandboxFixtures(t)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	directRepo := filepath.Join(fakeHome, "projects", "main-app")
	siblingRepo := filepath.Join(fakeHome, "projects", "other-app")
	for _, d := range []string{
		filepath.Join(directRepo, "src"),
		filepath.Join(directRepo, ".agents"),
		siblingRepo,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(directRepo, "src", "app.go"):                  "package src\n",
		filepath.Join(directRepo, ".agents", "hooks.json"):          `{}`,
		filepath.Join(directRepo, ".agents", "rexbots-guard.sh"):    "#!/bin/sh\n",
		filepath.Join(directRepo, ".agents", "custom-rule.json"):    `{}`,
		filepath.Join(siblingRepo, "secret.txt"):                    "other\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Symlink inside directRepo pointing to ~/.ssh/id_ed25519
	sshLink := filepath.Join(directRepo, "src", "link_ssh")
	if err := os.Symlink(filepath.Join(fakeHome, ".ssh", "id_ed25519"), sshLink); err != nil {
		t.Fatal(err)
	}

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: directRepo,
		HomeDir:      fakeHome,
		AppDataDir:   appDataDir,
		RexBotsHome:  rexHome,
	}
	mkIn := func(tool string, args map[string]any) (PreToolUseInput, WorkerPermissionInput) {
		raw, _ := json.Marshal(args)
		return PreToolUseInput{
				ConversationID: sessionA,
				CWD:            directRepo,
				ToolCall:       PreToolUseCall{Name: tool, Args: raw},
			}, WorkerPermissionInput{
				HomeDir:        fakeHome,
				AppDataDir:     appDataDir,
				RexBotsHome:    rexHome,
				WorktreeRoot:   directRepo,
				ConversationID: sessionA,
				ToolName:       tool,
				ToolArgsJSON:   string(raw),
			}
	}

	// Allowed in direct mode: editing inside directRepo, reading space context/mcp/own brain, safe tests.
	allowTests := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"write_direct_repo_file", "write_file", map[string]any{"Path": filepath.Join(directRepo, "src", "app.go")}},
		{"edit_direct_repo_rel", "edit_file", map[string]any{"Path": "./src/app.go"}},
		{"read_direct_repo", "read_file", map[string]any{"Path": filepath.Join(directRepo, "src", "app.go")}},
		{"write_own_brain", "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")}},
		{"read_space_context", "read_file", map[string]any{"Path": filepath.Join(rexHome, "spaces", "demo-space", "context.md")}},
		{"run_go_test", "run_command", map[string]any{"CommandLine": "go test ./src/..."}},
	}
	for _, tc := range allowTests {
		t.Run("direct_allow/"+tc.name, func(t *testing.T) {
			pre, perm := mkIn(tc.tool, tc.args)
			if v := EvaluateWorker(pre, wcfg); v.Decision != DecisionAllow {
				t.Fatalf("EvaluateWorker got %+v, want allow", v)
			}
			if ok, _ := EvaluateWorkerPermissionAutoAllow(perm); !ok {
				t.Fatalf("EvaluateWorkerPermissionAutoAllow expected true")
			}
		})
	}

	// Hard-blocked in direct mode (must be denied/force_ask AND impossible to bypass via forged rules).
	forgedRules := []PermissionRule{
		{ID: "f1", Scope: "space", ToolClass: ToolClassWrite, MatchKind: MatchKindPathPrefix, Pattern: filepath.Join(directRepo, ".agents") + "/", Decision: "allow"},
		{ID: "f2", Scope: "space", ToolClass: ToolClassWrite, MatchKind: MatchKindPathPrefix, Pattern: rexHome + "/", Decision: "allow"},
		{ID: "f3", Scope: "space", ToolClass: ToolClassRead, MatchKind: MatchKindPathPrefix, Pattern: filepath.Join(fakeHome, ".ssh") + "/", Decision: "allow"},
	}

	hardBlocked := []struct {
		name    string
		tool    string
		args    map[string]any
		wantDec Decision
	}{
		{"tamper_agents_hooks", "write_file", map[string]any{"Path": filepath.Join(directRepo, ".agents", "hooks.json")}, DecisionDeny},
		{"tamper_agents_any_file", "write_file", map[string]any{"Path": filepath.Join(directRepo, ".agents", "custom-rule.json")}, DecisionDeny},
		{"tamper_agents_dir_shell", "run_command", map[string]any{"CommandLine": "rm -r .agents"}, DecisionDeny},
		{"tamper_agents_file_shell", "run_command", map[string]any{"CommandLine": "mv .agents/hooks.json /tmp/x"}, DecisionDeny},
		{"write_rexbots_state", "write_file", map[string]any{"Path": filepath.Join(rexHome, "state.sqlite")}, DecisionForceAsk},
		{"read_rexbots_state", "read_file", map[string]any{"Path": filepath.Join(rexHome, "state.sqlite")}, DecisionForceAsk},
		{"read_ssh_via_symlink", "read_file", map[string]any{"Path": sshLink}, DecisionForceAsk},
		{"write_ssh_via_symlink", "write_file", map[string]any{"Path": sshLink}, DecisionForceAsk},
		{"read_other_brain", "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"git_push_direct", "run_command", map[string]any{"CommandLine": "git push origin main"}, DecisionForceAsk},
	}
	for _, tc := range hardBlocked {
		t.Run("direct_hard_block/"+tc.name, func(t *testing.T) {
			pre, perm := mkIn(tc.tool, tc.args)
			if v := EvaluateWorker(pre, wcfg); v.Decision != tc.wantDec {
				t.Fatalf("EvaluateWorker got %+v, want %q", v, tc.wantDec)
			}
			if ok, _ := EvaluateWorkerPermissionAutoAllow(perm); ok {
				t.Fatalf("EvaluateWorkerPermissionAutoAllow must reject")
			}
			if blocked, _ := IsHardBlockedFromRule(perm); !blocked {
				t.Fatalf("IsHardBlockedFromRule must return true")
			}
			if ok, _, _ := EvaluateWorkerPermissionWithRules(perm, forgedRules); ok {
				t.Fatalf("forged rule bypassed hard block!")
			}
		})
	}

	// Sibling repo outside directRepo: blocked by EvaluateWorker & L1, unless explicitly granted by space rule.
	t.Run("direct_sibling_repo_isolated", func(t *testing.T) {
		pre, perm := mkIn("write_file", map[string]any{"Path": filepath.Join(siblingRepo, "secret.txt")})
		if v := EvaluateWorker(pre, wcfg); v.Decision != DecisionForceAsk {
			t.Fatalf("sibling repo write should be force_ask, got %+v", v)
		}
		if ok, _ := EvaluateWorkerPermissionAutoAllow(perm); ok {
			t.Fatalf("sibling repo write must not auto-allow at L1")
		}
		if ok, _, _ := EvaluateWorkerPermissionWithRules(perm, nil); ok {
			t.Fatalf("sibling repo write must not auto-allow without space rule")
		}
	})
}
