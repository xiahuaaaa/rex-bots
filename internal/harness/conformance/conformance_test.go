package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"rex-bots/internal/harness"
	"rex-bots/internal/harness/agyacp"
	"rex-bots/internal/harness/claude"
	"rex-bots/internal/harness/codex"
	"rex-bots/internal/harness/gemini"
	"rex-bots/internal/harness/opencode"
)

// TestConformanceMockCLIHelper acts as the mock CLI binary when invoked by the
// wrapper scripts generated inside t.TempDir().
func TestConformanceMockCLIHelper(t *testing.T) {
	if os.Getenv("REX_BOTS_CONFORMANCE_MOCK") != "1" {
		return
	}
	harnessName := os.Getenv("REX_BOTS_MOCK_HARNESS")
	mode := os.Getenv("REX_BOTS_MOCK_MODE")
	argsFile := os.Getenv("REX_BOTS_MOCK_ARGS_FILE")

	// Extract CLI args passed after "--".
	var cliArgs []string
	for i, a := range os.Args {
		if a == "--" {
			cliArgs = os.Args[i+1:]
			break
		}
	}
	if argsFile != "" {
		_ = os.WriteFile(argsFile, []byte(strings.Join(cliArgs, "\n")+"\n"), 0o600)
	}

	switch harnessName {
	case "agy":
		runMockAgyACP(mode)
	case "claude":
		runMockClaude(mode, cliArgs)
	case "codex":
		runMockCodex(mode, cliArgs)
	case "gemini":
		runMockGemini(mode, cliArgs)
	case "opencode":
		runMockOpenCode(mode, cliArgs)
	default:
		fmt.Fprintf(os.Stderr, "unknown mock harness: %s\n", harnessName)
		os.Exit(2)
	}
	os.Exit(0)
}

func makeMockBinary(t *testing.T, harnessName, mode, argsFile string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "mock-"+harnessName)
	script := fmt.Sprintf(`#!/bin/sh
export REX_BOTS_CONFORMANCE_MOCK=1
export REX_BOTS_MOCK_HARNESS=%s
export REX_BOTS_MOCK_MODE=%s
export REX_BOTS_MOCK_ARGS_FILE=%s
exec %s -test.run=^TestConformanceMockCLIHelper$ -- "$@"
`, shQuote(harnessName), shQuote(mode), shQuote(argsFile), shQuote(exe))
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write mock script: %v", err)
	}
	return scriptPath
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type adapterFactory func(binary string) harness.CapableAdapter

func TestAllAdaptersConformance(t *testing.T) {
	cases := []struct {
		name               string
		factory            adapterFactory
		wantInteractiveArg string
		wantThoughtSupport bool
	}{
		{
			name: "agy",
			factory: func(bin string) harness.CapableAdapter {
				return agyacp.NewAdapter(agyacp.AdapterConfig{
					Binary:       bin,
					CloseTimeout: 2 * time.Second,
					WaitTimeout:  2 * time.Second,
				})
			},
			wantInteractiveArg: "--conversation",
			wantThoughtSupport: true,
		},
		{
			name: "claude",
			factory: func(bin string) harness.CapableAdapter {
				return claude.NewAdapter(claude.AdapterConfig{Binary: bin, CancelGrace: 500 * time.Millisecond})
			},
			wantInteractiveArg: "--resume",
			wantThoughtSupport: false,
		},
		{
			name: "codex",
			factory: func(bin string) harness.CapableAdapter {
				return codex.NewAdapter(codex.AdapterConfig{Binary: bin, CancelGrace: 500 * time.Millisecond})
			},
			wantInteractiveArg: "resume",
			wantThoughtSupport: true,
		},
		{
			name: "gemini",
			factory: func(bin string) harness.CapableAdapter {
				return gemini.NewAdapter(gemini.AdapterConfig{Binary: bin, CancelGrace: 500 * time.Millisecond})
			},
			wantInteractiveArg: "--resume",
			wantThoughtSupport: false,
		},
		{
			name: "opencode",
			factory: func(bin string) harness.CapableAdapter {
				return opencode.NewAdapter(opencode.AdapterConfig{Binary: bin, CancelGrace: 500 * time.Millisecond})
			},
			wantInteractiveArg: "-s",
			wantThoughtSupport: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runConformanceSuite(t, tc.name, tc.factory, tc.wantInteractiveArg, tc.wantThoughtSupport)
		})
	}
}

func runConformanceSuite(
	t *testing.T,
	name string,
	factory adapterFactory,
	wantInteractiveArg string,
	wantThoughtSupport bool,
) {
	t.Helper()

	t.Run("capabilities_and_interactive_command", func(t *testing.T) {
		a := factory(name)
		if a.Name() != name {
			t.Fatalf("Name() = %q, want %q", a.Name(), name)
		}
		caps := a.Capabilities()
		if caps.BinaryName == "" {
			t.Fatal("Capabilities().BinaryName must be non-empty")
		}
		if !caps.SupportsResume {
			t.Fatal("expected SupportsResume=true")
		}
		if !caps.SupportsModelSelect {
			t.Fatal("expected SupportsModelSelect=true")
		}
		if caps.SupportsThoughtLevel != wantThoughtSupport {
			t.Fatalf("SupportsThoughtLevel = %v, want %v", caps.SupportsThoughtLevel, wantThoughtSupport)
		}

		cmd := a.InteractiveCommand("sess-abc-123", "/tmp/work")
		if len(cmd) < 2 || !slices.Contains(cmd, wantInteractiveArg) || !slices.Contains(cmd, "sess-abc-123") {
			t.Fatalf("InteractiveCommand = %v, expected %q and session ID", cmd, wantInteractiveArg)
		}
	})

	t.Run("stream_updates_and_token_usage", func(t *testing.T) {
		cwd := t.TempDir()
		argsFile := filepath.Join(t.TempDir(), "args.txt")
		bin := makeMockBinary(t, name, "normal", argsFile)
		a := factory(bin)

		var (
			mu      sync.Mutex
			updates []harness.SessionUpdate
		)
		handle, err := a.StartSession(context.Background(), harness.SessionSpec{
			CWD:          cwd,
			Model:        "test-model",
			ThoughtLevel: "high", // Must degrade gracefully when unsupported.
			Mode:         "plan",
			Sandbox:      true,
			SystemAppend: "Follow strict rules.",
		}, nil, func(ev harness.SessionUpdate) {
			mu.Lock()
			updates = append(updates, ev)
			mu.Unlock()
		})
		if err != nil {
			t.Fatalf("StartSession error: %v", err)
		}
		defer func() { _ = handle.Close(context.Background()) }()

		res, err := handle.Prompt(context.Background(), "hello world")
		if err != nil {
			t.Fatalf("Prompt error: %v", err)
		}
		if res.SessionID == "" || handle.SessionID() == "" {
			t.Fatalf("expected non-empty SessionID, got res=%q handle=%q", res.SessionID, handle.SessionID())
		}
		if res.StopReason != "end_turn" {
			t.Fatalf("StopReason = %q, want end_turn", res.StopReason)
		}
		if !strings.Contains(res.OutputText, "Hello from "+name) {
			t.Fatalf("OutputText = %q, expected greeting for %s", res.OutputText, name)
		}
		if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 45 || res.Usage.CachedReadTokens != 30 {
			t.Fatalf("unexpected usage: %+v", res.Usage)
		}
		if res.Usage.TotalTokens <= 0 {
			t.Fatalf("expected TotalTokens > 0, got %+v", res.Usage)
		}

		mu.Lock()
		gotUpdates := append([]harness.SessionUpdate(nil), updates...)
		mu.Unlock()

		hasText := false
		hasToolCall := false
		hasToolUpdate := false
		for _, u := range gotUpdates {
			switch u.Type {
			case "agent_message_chunk":
				if u.Text != "" {
					hasText = true
				}
			case "tool_call":
				if u.ToolCall != nil && u.ToolCall.Name != "" {
					hasToolCall = true
				}
			case "tool_call_update":
				if u.ToolCall != nil && u.ToolCall.Status == "completed" {
					hasToolUpdate = true
				}
			}
		}
		if !hasText || !hasToolCall || !hasToolUpdate {
			t.Fatalf("missing expected streaming updates (text=%v tool_call=%v tool_call_update=%v): %+v",
				hasText, hasToolCall, hasToolUpdate, gotUpdates)
		}
	})

	t.Run("session_resume", func(t *testing.T) {
		cwd := t.TempDir()
		argsFile := filepath.Join(t.TempDir(), "resume_args.txt")
		bin := makeMockBinary(t, name, "normal", argsFile)
		a := factory(bin)

		const resumeID = "sess-resume-42"
		handle, err := a.StartSession(context.Background(), harness.SessionSpec{
			CWD:             cwd,
			ResumeSessionID: resumeID,
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession(resume) error: %v", err)
		}
		defer func() { _ = handle.Close(context.Background()) }()

		if handle.SessionID() != resumeID {
			t.Fatalf("SessionID() = %q, want %q", handle.SessionID(), resumeID)
		}
		res, err := handle.Prompt(context.Background(), "continue work")
		if err != nil {
			t.Fatalf("Prompt(resume) error: %v", err)
		}
		if res.SessionID != resumeID {
			t.Fatalf("res.SessionID = %q, want %q", res.SessionID, resumeID)
		}
	})

	t.Run("cancel_and_close_cleanup", func(t *testing.T) {
		cwd := t.TempDir()
		bin := makeMockBinary(t, name, "slow", "")
		a := factory(bin)

		handle, err := a.StartSession(context.Background(), harness.SessionSpec{CWD: cwd}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession(slow) error: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, pErr := handle.Prompt(context.Background(), "take forever")
			errCh <- pErr
		}()

		// Give the subprocess a brief moment to start.
		time.Sleep(150 * time.Millisecond)
		if err := handle.Cancel(context.Background()); err != nil {
			t.Fatalf("Cancel() error: %v", err)
		}

		select {
		case pErr := <-errCh:
			if pErr == nil && name != "agy" {
				t.Fatalf("expected error after Cancel on %s", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Prompt did not unblock after Cancel() on %s", name)
		}

		if err := handle.Close(context.Background()); err != nil {
			t.Fatalf("Close() error: %v", err)
		}
		if _, err := handle.Prompt(context.Background(), "after close"); !errors.Is(err, harness.ErrSessionClosed) {
			t.Fatalf("expected ErrSessionClosed after Close(), got %v", err)
		}
	})

	t.Run("error_on_nonzero_exit", func(t *testing.T) {
		cwd := t.TempDir()
		bin := makeMockBinary(t, name, "nonzero", "")
		a := factory(bin)

		handle, err := a.StartSession(context.Background(), harness.SessionSpec{CWD: cwd}, nil, nil)
		if err != nil {
			// agy fails during StartSession handshake on immediate non-zero exit.
			if !strings.Contains(err.Error(), "boom-stderr") {
				t.Fatalf("expected stderr context in StartSession error, got: %v", err)
			}
			return
		}
		defer func() { _ = handle.Close(context.Background()) }()

		_, err = handle.Prompt(context.Background(), "trigger failure")
		if err == nil {
			t.Fatal("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "boom-stderr") {
			t.Fatalf("expected stderr context in error, got: %v", err)
		}
	})

	t.Run("error_on_malformed_json", func(t *testing.T) {
		cwd := t.TempDir()
		bin := makeMockBinary(t, name, "malformed", "")
		a := factory(bin)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		handle, err := a.StartSession(ctx, harness.SessionSpec{CWD: cwd}, nil, nil)
		if err != nil {
			return
		}
		defer func() { _ = handle.Close(context.Background()) }()

		_, err = handle.Prompt(ctx, "trigger malformed")
		if err == nil {
			t.Fatal("expected error on malformed JSON output")
		}
	})
}

// --- Mock CLI Implementations ---

func waitForSignalOrSleep() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
		os.Exit(130)
	case <-time.After(15 * time.Second):
		os.Exit(1)
	}
}

func extractArgValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func runMockClaude(mode string, args []string) {
	switch mode {
	case "nonzero":
		fmt.Fprintln(os.Stderr, "boom-stderr: claude failed")
		os.Exit(1)
	case "malformed":
		fmt.Println("{not valid json")
		return
	case "slow":
		fmt.Println(`{"type":"system","subtype":"init","session_id":"claude-slow-1"}`)
		waitForSignalOrSleep()
		return
	}

	sid := extractArgValue(args, "--resume")
	if sid == "" {
		sid = "claude-sess-1"
	}
	fmt.Printf(`{"type":"system","subtype":"init","session_id":%q}`+"\n", sid)
	fmt.Printf(`{"type":"assistant","session_id":%q,"message":{"content":[{"type":"tool_use","id":"tc1","name":"Bash","input":{"command":"ls"}}]}}`+"\n", sid)
	fmt.Printf(`{"type":"user","session_id":%q,"message":{"content":[{"type":"tool_result","tool_use_id":"tc1","content":"ok"}]}}`+"\n", sid)
	fmt.Printf(`{"type":"assistant","session_id":%q,"message":{"content":[{"type":"text","text":"Hello from claude"}]}}`+"\n", sid)
	fmt.Printf(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"stop_reason":"end_turn","result":"Hello from claude","usage":{"input_tokens":120,"cache_read_input_tokens":30,"output_tokens":45}}`+"\n", sid)
}

func runMockCodex(mode string, args []string) {
	switch mode {
	case "nonzero":
		fmt.Fprintln(os.Stderr, "boom-stderr: codex failed")
		os.Exit(1)
	case "malformed":
		fmt.Println("{broken codex json")
		return
	case "slow":
		fmt.Println(`{"type":"thread.started","thread_id":"codex-slow-1"}`)
		waitForSignalOrSleep()
		return
	}

	sid := "codex-sess-1"
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "resume" {
			sid = args[i+1]
			break
		}
	}
	fmt.Printf(`{"type":"thread.started","thread_id":%q}`+"\n", sid)
	fmt.Println(`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"go test"}}`)
	fmt.Println(`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"go test","status":"completed"}}`)
	fmt.Println(`{"type":"item.completed","item":{"id":"msg1","type":"agent_message","text":"Hello from codex"}}`)
	fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":30,"output_tokens":45}}`)
}

func runMockGemini(mode string, args []string) {
	switch mode {
	case "nonzero":
		fmt.Fprintln(os.Stderr, "boom-stderr: gemini failed")
		os.Exit(1)
	case "malformed":
		fmt.Println("not-json-at-all")
		return
	case "slow":
		fmt.Println(`{"type":"init","session_id":"gemini-slow-1"}`)
		waitForSignalOrSleep()
		return
	}

	sid := extractArgValue(args, "--resume")
	if sid == "" {
		sid = "gemini-sess-1"
	}
	fmt.Printf(`{"type":"init","session_id":%q}`+"\n", sid)
	fmt.Printf(`{"type":"tool_use","session_id":%q,"tool_id":"gt1","tool_name":"read_file","parameters":{"path":"README.md"}}`+"\n", sid)
	fmt.Printf(`{"type":"tool_result","session_id":%q,"tool_id":"gt1","tool_name":"read_file","status":"success"}`+"\n", sid)
	fmt.Printf(`{"type":"message","session_id":%q,"role":"assistant","content":"Hello from gemini"}`+"\n", sid)
	fmt.Printf(`{"type":"result","session_id":%q,"status":"success","stats":{"input_tokens":120,"cached":30,"output_tokens":45,"total_tokens":195}}`+"\n", sid)
}

func runMockOpenCode(mode string, args []string) {
	switch mode {
	case "nonzero":
		fmt.Fprintln(os.Stderr, "boom-stderr: opencode failed")
		os.Exit(1)
	case "malformed":
		fmt.Println("{bad opencode json")
		return
	case "slow":
		fmt.Println(`{"type":"step_start","sessionID":"opencode-slow-1"}`)
		waitForSignalOrSleep()
		return
	}

	sid := extractArgValue(args, "-s")
	if sid == "" {
		sid = "opencode-sess-1"
	}
	fmt.Printf(`{"type":"step_start","sessionID":%q}`+"\n", sid)
	fmt.Printf(`{"type":"tool_use","sessionID":%q,"part":{"callID":"oc1","tool":"bash","state":{"status":"running","title":"run tests","input":{"cmd":"go test"}}}}`+"\n", sid)
	fmt.Printf(`{"type":"tool_use","sessionID":%q,"part":{"callID":"oc1","tool":"bash","state":{"status":"completed","title":"run tests"}}}`+"\n", sid)
	fmt.Printf(`{"type":"text","sessionID":%q,"part":{"type":"text","text":"Hello from opencode"}}`+"\n", sid)
	fmt.Printf(`{"type":"step_finish","sessionID":%q,"part":{"reason":"stop","tokens":{"input":120,"output":45,"cache":{"read":30}}}}`+"\n", sid)
}

func runMockAgyACP(mode string) {
	if mode == "nonzero" {
		fmt.Fprintln(os.Stderr, "boom-stderr: agy failed")
		os.Exit(1)
	}
	if mode == "malformed" {
		fmt.Println("{not valid rpc json")
		os.Exit(1)
	}

	var (
		writeMu   sync.Mutex
		sessionID = "agy-sess-1"
		cancelCh  = make(chan struct{}, 1)
	)
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	br := bufio.NewReader(os.Stdin)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if jErr := json.Unmarshal(line, &req); jErr == nil {
				switch req.Method {
				case "initialize":
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}},
					})
				case "session/new":
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"sessionId": sessionID},
					})
				case "session/resume":
					var p struct {
						SessionID string `json:"sessionId"`
					}
					_ = json.Unmarshal(req.Params, &p)
					if p.SessionID != "" {
						sessionID = p.SessionID
					}
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"sessionId": sessionID},
					})
				case "session/set_mode", "session/set_config_option":
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
				case "session/cancel":
					select {
					case cancelCh <- struct{}{}:
					default:
					}
				case "session/prompt":
					idCopy := append(json.RawMessage(nil), req.ID...)
					if mode == "slow" {
						go func() {
							select {
							case <-cancelCh:
								writeJSON(map[string]any{
									"jsonrpc": "2.0",
									"id":      idCopy,
									"result":  map[string]any{"stopReason": "cancelled"},
								})
							case <-time.After(10 * time.Second):
							}
						}()
					} else {
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sessionID,
								"update": map[string]any{
									"sessionUpdate": "tool_call",
									"toolCallId":    "at1",
									"name":          "run_command",
									"title":         "go test",
									"status":        "in_progress",
								},
							},
						})
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sessionID,
								"update": map[string]any{
									"sessionUpdate": "tool_call_update",
									"toolCallId":    "at1",
									"name":          "run_command",
									"status":        "completed",
								},
							},
						})
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sessionID,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "Hello from agy"},
								},
							},
						})
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      idCopy,
							"result": map[string]any{
								"stopReason": "end_turn",
								"usage": map[string]any{
									"inputTokens":      120,
									"cachedReadTokens": 30,
									"outputTokens":     45,
									"totalTokens":      195,
								},
							},
						})
					}
				case "session/close":
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}
