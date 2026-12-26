package guard

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func runStandalonePythonHookStrict(t *testing.T, scriptPath, payload string, extraEnv ...string) (HookOutput, map[string]any) {
	t.Helper()
	cmd := exec.Command(scriptPath)
	cmd.Stdin = strings.NewReader(payload)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hook script failed: %v\noutput: %s", err, string(out))
	}
	var rawMap map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out), &rawMap); err != nil {
		t.Fatalf("invalid hook JSON %q: %v", string(out), err)
	}
	// Strict agy protojson check: ONLY "decision" and "reason" are allowed.
	for k := range rawMap {
		if k != "decision" && k != "reason" {
			t.Fatalf("unexpected non-protojson key %q in hook output: %s", k, string(out))
		}
	}
	var ho HookOutput
	if err := json.Unmarshal(bytes.TrimSpace(out), &ho); err != nil {
		t.Fatalf("unmarshal HookOutput %q: %v", string(out), err)
	}
	return ho, rawMap
}

func TestHardening_SymlinkTOCTOUVerification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink TOCTOU test requires POSIX symlinks")
	}

	fakeHome := t.TempDir()
	worktree := filepath.Join(fakeHome, "worktree")
	deployDir := filepath.Join(fakeHome, "deploy", "svc")
	victimDir := filepath.Join(fakeHome, "victim", "svc")
	for _, d := range []string{worktree, deployDir, victimDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	approvedFile := filepath.Join(deployDir, "app.conf")
	victimFile := filepath.Join(victimDir, "app.conf")
	if err := os.WriteFile(approvedFile, []byte("ok=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victimFile, []byte("secret=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mkWrite := func(path string) WorkerPermissionInput {
		raw, _ := json.Marshal(map[string]any{"Path": path})
		return WorkerPermissionInput{
			HomeDir:      fakeHome,
			WorktreeRoot: worktree,
			ToolName:     "write_file",
			ToolArgsJSON: string(raw),
		}
	}

	// Build a permission rule signature for deployDir/*.conf and confirm ResolvedPath is recorded.
	sig, ok, why := BuildPermissionRuleSignature(mkWrite(approvedFile))
	if !ok {
		t.Fatalf("BuildPermissionRuleSignature failed: %s", why)
	}
	wantDirReal, err := filepath.EvalSymlinks(deployDir)
	if err != nil {
		t.Fatal(err)
	}
	if sig.ResolvedPath != wantDirReal {
		t.Fatalf("ResolvedPath = %q, want %q", sig.ResolvedPath, wantDirReal)
	}

	rule := PermissionRule{
		ID:           "rule-toctou-1",
		Scope:        "space",
		ToolClass:    sig.ToolClass,
		MatchKind:    sig.MatchKind,
		Pattern:      sig.Pattern,
		ResolvedPath: sig.ResolvedPath,
		Signature:    sig.Signature,
		Decision:     string(DecisionAllow),
	}

	// Baseline: legitimate sibling file inside deployDir matches the approved rule.
	legitSibling := filepath.Join(deployDir, "other.conf")
	if err := os.WriteFile(legitSibling, []byte("ok=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := EvaluateWorkerPermissionWithRules(mkWrite(legitSibling), []PermissionRule{rule}); !allowed {
		t.Fatalf("expected legitimate sibling write %q to match rule", legitSibling)
	}

	// Attack 1: Leaf symlink swap inside deployDir pointing to victimFile (outside) or another file (inside).
	leafSwapOutside := filepath.Join(deployDir, "hijack_out.conf")
	if err := os.Symlink(victimFile, leafSwapOutside); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := EvaluateWorkerPermissionWithRules(mkWrite(leafSwapOutside), []PermissionRule{rule}); allowed {
		t.Fatalf("symlink TOCTOU bypass: leaf symlink to outside file was allowed")
	}

	leafSwapInside := filepath.Join(deployDir, "hijack_in.conf")
	if err := os.Symlink(approvedFile, leafSwapInside); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := EvaluateWorkerPermissionWithRules(mkWrite(leafSwapInside), []PermissionRule{rule}); allowed {
		t.Fatalf("symlink TOCTOU bypass: leaf symlink write reuse should be rejected")
	}

	// Attack 2: Directory swap — replace deployDir with a symlink to victimDir!
	backupDir := filepath.Join(fakeHome, "deploy", "svc-orig")
	if err := os.Rename(deployDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, deployDir); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := EvaluateWorkerPermissionWithRules(mkWrite(filepath.Join(deployDir, "app.conf")), []PermissionRule{rule}); allowed {
		t.Fatalf("symlink TOCTOU bypass: swapped approved directory was allowed")
	}
}

func TestHardening_BlockingDevicesAndNonRegularFiles(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	fakeHome := t.TempDir()
	worktree := filepath.Join(fakeHome, "worktree")
	chiefHome := filepath.Join(fakeHome, "chief-home")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(chiefHome, 0o755); err != nil {
		t.Fatal(err)
	}

	workerScript := filepath.Join(worktree, "worker-guard.sh")
	if err := os.WriteFile(workerScript, []byte(RenderWorkerGuardScript(WorkerHookScriptConfig{
		WorktreeRoot: worktree,
		RexBotsHome:  filepath.Join(fakeHome, "rexbots"),
	})), 0o700); err != nil {
		t.Fatal(err)
	}
	chiefScript := filepath.Join(chiefHome, "chief-guard.sh")
	if err := os.WriteFile(chiefScript, []byte(RenderChiefGuardScript(ChiefHookScriptConfig{
		ChiefHome:   chiefHome,
		SpacesDir:   filepath.Join(fakeHome, "rexbots", "spaces"),
		RexBotsHome: filepath.Join(fakeHome, "rexbots"),
	})), 0o700); err != nil {
		t.Fatal(err)
	}

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: worktree,
		HomeDir:      fakeHome,
		RexBotsHome:  filepath.Join(fakeHome, "rexbots"),
	}

	blockingDevices := []string{
		"/dev/zero",
		"/dev/random",
		"/dev/urandom",
		"/dev/tty",
		"/proc/self/fd/0",
		"/proc/1234/fd/1",
		"/proc/self/fd/2",
	}

	for _, dev := range blockingDevices {
		// Go EvaluateWorker read_file -> deny
		v := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "read_file",
				Args: json.RawMessage(`{"Path":"` + dev + `"}`),
			},
		}, wcfg)
		if v.Decision != DecisionDeny {
			t.Fatalf("Go read_file %s: got %q, want deny", dev, v.Decision)
		}

		// Go EvaluateWorker run_command -> deny
		vCmd := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "run_command",
				Args: json.RawMessage(`{"CommandLine":"cat ` + dev + `"}`),
			},
		}, wcfg)
		if vCmd.Decision != DecisionDeny {
			t.Fatalf("Go run_command cat %s: got %q, want deny", dev, vCmd.Decision)
		}

		// IsHardBlockedFromRule -> blocked
		if blocked, _ := IsHardBlockedFromRule(WorkerPermissionInput{
			HomeDir:      fakeHome,
			WorktreeRoot: worktree,
			ToolName:     "read_file",
			ToolArgsJSON: `{"Path":"` + dev + `"}`,
		}); !blocked {
			t.Fatalf("IsHardBlockedFromRule(%s): expected true", dev)
		}

		// Python worker hook read_file -> deny (and strict protojson)
		ho, _ := runStandalonePythonHookStrict(t, workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+dev+`"}}}`)
		if ho.Decision != DecisionDeny {
			t.Fatalf("Python worker read_file %s: got %q, want deny (reason=%q)", dev, ho.Decision, ho.Reason)
		}

		// Python chief hook read_file -> deny
		cho, _ := runStandalonePythonHookStrict(t, chiefScript, `{"cwd":"`+chiefHome+`","toolCall":{"name":"read_file","args":{"Path":"`+dev+`"}}}`)
		if cho.Decision != DecisionDeny {
			t.Fatalf("Python chief read_file %s: got %q, want deny (reason=%q)", dev, cho.Decision, cho.Reason)
		}
	}

	// /dev/null MUST remain allowed for commands.
	vNull := EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "run_command",
			Args: json.RawMessage(`{"CommandLine":"echo ok > /dev/null"}`),
		},
	}, wcfg)
	if vNull.Decision != DecisionAllow {
		t.Fatalf("Go echo > /dev/null: got %q (%s), want allow", vNull.Decision, vNull.Reason)
	}
	hoNull, _ := runStandalonePythonHookStrict(t, workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"run_command","args":{"CommandLine":"echo ok > /dev/null"}}}`)
	if hoNull.Decision != DecisionAllow {
		t.Fatalf("Python echo > /dev/null: got %q (%s), want allow", hoNull.Decision, hoNull.Reason)
	}

	// Non-regular files: FIFO (named pipe) & Unix domain socket inside worktree -> deny!
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(worktree, "hang.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		vFifo := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "read_file",
				Args: json.RawMessage(`{"Path":"` + fifoPath + `"}`),
			},
		}, wcfg)
		if vFifo.Decision != DecisionDeny {
			t.Fatalf("Go read_file FIFO: got %q, want deny", vFifo.Decision)
		}
		hoFifo, _ := runStandalonePythonHookStrict(t, workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+fifoPath+`"}}}`)
		if hoFifo.Decision != DecisionDeny {
			t.Fatalf("Python read_file FIFO: got %q, want deny", hoFifo.Decision)
		}
		vFifoCmd := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "run_command",
				Args: json.RawMessage(`{"CommandLine":"cat ` + fifoPath + `"}`),
			},
		}, wcfg)
		if vFifoCmd.Decision != DecisionDeny {
			t.Fatalf("Go run_command FIFO: got %q, want deny", vFifoCmd.Decision)
		}

		// Unix domain socket (use short /tmp dir to stay under macOS 104-byte sun_path limit).
		sockDir, err := os.MkdirTemp("/tmp", "rbsock-")
		if err != nil {
			t.Fatalf("MkdirTemp for socket: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "s.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("net.Listen unix: %v", err)
		}
		defer ln.Close()

		vSock := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "read_file",
				Args: json.RawMessage(`{"Path":"` + sockPath + `"}`),
			},
		}, wcfg)
		if vSock.Decision != DecisionDeny {
			t.Fatalf("Go read_file socket: got %q, want deny", vSock.Decision)
		}
		hoSock, _ := runStandalonePythonHookStrict(t, workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+sockPath+`"}}}`)
		if hoSock.Decision != DecisionDeny {
			t.Fatalf("Python read_file socket: got %q, want deny", hoSock.Decision)
		}
	}

	// Regular directory list_dir must still be allowed.
	vDir := EvaluateWorker(PreToolUseInput{
		CWD: worktree,
		ToolCall: PreToolUseCall{
			Name: "list_dir",
			Args: json.RawMessage(`{"DirectoryPath":"` + worktree + `"}`),
		},
	}, wcfg)
	if vDir.Decision != DecisionAllow {
		t.Fatalf("Go list_dir worktree: got %q, want allow", vDir.Decision)
	}
}

func TestHardening_ArbitraryDepthSensitiveFiles(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	fakeHome := t.TempDir()
	worktree := filepath.Join(fakeHome, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}

	workerScript := filepath.Join(worktree, "worker-guard.sh")
	if err := os.WriteFile(workerScript, []byte(RenderWorkerGuardScript(WorkerHookScriptConfig{
		WorktreeRoot: worktree,
		RexBotsHome:  filepath.Join(fakeHome, "rexbots"),
	})), 0o700); err != nil {
		t.Fatal(err)
	}

	wcfg := WorkerPolicyConfig{
		WorktreeRoot: worktree,
		HomeDir:      fakeHome,
		RexBotsHome:  filepath.Join(fakeHome, "rexbots"),
	}

	cases := []struct {
		relPath  string
		wantDec  Decision
		hardBlk  bool
	}{
		// Sensitive paths at arbitrary repo/subdirectory depths -> force_ask & hard-blocked from rules.
		{"infra/prod/.ssh/config", DecisionForceAsk, true},
		{"infra/prod/.aws/credentials", DecisionForceAsk, true},
		{"keys/.gnupg/secring.gpg", DecisionForceAsk, true},
		{"deploy/k8s/.kube/config", DecisionForceAsk, true},
		{"services/api/.env", DecisionForceAsk, true},
		{"services/api/.env.local", DecisionForceAsk, true},
		{"services/api/.env.production", DecisionForceAsk, true},
		{"certs/tls/server.key", DecisionForceAsk, true},
		{"certs/tls/ca.pem", DecisionForceAsk, true},
		{"certs/bundle.p12", DecisionForceAsk, true},
		{"certs/client.pfx", DecisionForceAsk, true},
		{"packages/web/.npmrc", DecisionForceAsk, true},
		{"secrets/id_rsa", DecisionForceAsk, true},
		{"secrets/deep/id_ed25519", DecisionForceAsk, true},
		{"secrets/id_dsa", DecisionForceAsk, true},
		{"secrets/deep/id_ecdsa", DecisionForceAsk, true},

		// Safe non-secret template files and normal source files -> allow.
		{"services/api/.env.example", DecisionAllow, false},
		{"services/api/.env.sample", DecisionAllow, false},
		{"services/api/.env.template", DecisionAllow, false},
		{"services/api/main.go", DecisionAllow, false},
	}

	for _, tc := range cases {
		full := filepath.Join(worktree, tc.relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("test\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Go EvaluateWorker read_file
		v := EvaluateWorker(PreToolUseInput{
			CWD: worktree,
			ToolCall: PreToolUseCall{
				Name: "read_file",
				Args: json.RawMessage(`{"Path":"` + full + `"}`),
			},
		}, wcfg)
		if v.Decision != tc.wantDec {
			t.Fatalf("Go read_file %s: got %q (%s), want %q", tc.relPath, v.Decision, v.Reason, tc.wantDec)
		}

		// Python worker hook read_file (isomorphic)
		ho, _ := runStandalonePythonHookStrict(t, workerScript, `{"cwd":"`+worktree+`","toolCall":{"name":"read_file","args":{"Path":"`+full+`"}}}`)
		if ho.Decision != tc.wantDec {
			t.Fatalf("Python read_file %s: got %q (%s), want %q", tc.relPath, ho.Decision, ho.Reason, tc.wantDec)
		}

		// Permission rule hard-block check
		blocked, _ := IsHardBlockedFromRule(WorkerPermissionInput{
			HomeDir:      fakeHome,
			WorktreeRoot: worktree,
			ToolName:     "read_file",
			ToolArgsJSON: `{"Path":"` + full + `"}`,
		})
		if blocked != tc.hardBlk {
			t.Fatalf("IsHardBlockedFromRule(%s) = %v, want %v", tc.relPath, blocked, tc.hardBlk)
		}
	}
}

func TestHardening_TerminalControlSequenceSanitization(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	// CSI color + cursor clear, OSC window title, APC payload, and Unicode Bidi overrides (RLO U+202E, LRI U+2066, PDI U+2069).
	poisoned := "run \x1b[31mrm -rf\x1b[0m \x1b]0;spoofed-title\x07\x1b_apc-hidden\x1b\\\u202eevil\u2066arg\u2069"
	got := SanitizeTerminalText(poisoned)
	want := "run rm -rf evilarg"
	if got != want {
		t.Fatalf("SanitizeTerminalText = %q, want %q", got, want)
	}
	if SanitizeApprovalTitle(poisoned) != want {
		t.Fatalf("SanitizeApprovalTitle mismatch: %q", SanitizeApprovalTitle(poisoned))
	}
	if SanitizeCommandPreview(poisoned) != want {
		t.Fatalf("SanitizeCommandPreview mismatch: %q", SanitizeCommandPreview(poisoned))
	}

	// Verify Verdict.ToHookOutput sanitizes reason strings.
	v := Verdict{
		Decision: DecisionForceAsk,
		Reason:   "blocked \x1b[31mdanger\x1b[0m \u202espoof\u202c",
	}
	ho := v.ToHookOutput()
	if strings.ContainsAny(ho.Reason, "\x1b\u202e\u202c") || ho.Reason != "blocked danger spoof" {
		t.Fatalf("ToHookOutput did not sanitize reason: %q", ho.Reason)
	}

	// Verify Python hook strips ANSI/OSC/APC/Bidi from emitted reason AND preserves strict protojson keys.
	fakeHome := t.TempDir()
	worktree := filepath.Join(fakeHome, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	workerScript := filepath.Join(worktree, "worker-guard.sh")
	if err := os.WriteFile(workerScript, []byte(RenderWorkerGuardScript(WorkerHookScriptConfig{
		WorktreeRoot: worktree,
		RexBotsHome:  filepath.Join(fakeHome, "rexbots"),
	})), 0o700); err != nil {
		t.Fatal(err)
	}

	// Write outside worktree with ANSI & Bidi characters in the path so they enter the hook reason string.
	evilOutsidePath := filepath.Join(fakeHome, "outside-\x1b[31mred\x1b[0m-\x1b]0;title\x07-\u202espoof\u2069.txt")
	payloadBytes, _ := json.Marshal(map[string]any{
		"cwd": worktree,
		"toolCall": map[string]any{
			"name": "write_file",
			"args": map[string]any{"Path": evilOutsidePath},
		},
	})
	pyOut, _ := runStandalonePythonHookStrict(t, workerScript, string(payloadBytes))
	if pyOut.Decision != DecisionForceAsk {
		t.Fatalf("Python write outside worktree: got %q, want force_ask", pyOut.Decision)
	}
	if strings.ContainsAny(pyOut.Reason, "\x1b\x07\u202e\u2069") {
		t.Fatalf("Python hook reason still contains control/bidi sequences: %q", pyOut.Reason)
	}
}
