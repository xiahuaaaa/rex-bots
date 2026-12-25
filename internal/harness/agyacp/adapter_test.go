package agyacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"rex-bots/internal/harness"
)

func mockCommandFactory(mode string) CommandFactory {
	return func(ctx context.Context, binary string, args []string) *exec.Cmd {
		cmdArgs := []string{"-test.run=TestHelperMockACPProcess", "--"}
		cmdArgs = append(cmdArgs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
		// Pass mode via an additional marker; StartSession overrides cmd.Env,
		// so we inspect args or read a dedicated test env passed through spec.Env.
		_ = mode
		return cmd
	}
}

// TestHelperMockACPProcess acts as an in-repo stdio JSON-RPC 2.0 ACP server
// when invoked with GO_WANT_MOCK_ACP=1.
func TestHelperMockACPProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MOCK_ACP") != "1" {
		return
	}

	scenario := os.Getenv("MOCK_ACP_SCENARIO")
	// Verify required idle-nudge suppression env is injected.
	if os.Getenv(IdleNudgeEnvKey) != IdleNudgeEnvValue {
		fmt.Fprintf(os.Stderr, "missing %s=%s, got %q\n", IdleNudgeEnvKey, IdleNudgeEnvValue, os.Getenv(IdleNudgeEnvKey))
		os.Exit(2)
	}

	// Capture passed CLI args after "--".
	var passedArgs []string
	for i, a := range os.Args {
		if a == "--" {
			passedArgs = os.Args[i+1:]
			break
		}
	}

	outMu := &sync.Mutex{}
	send := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			os.Exit(3)
		}
		outMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		outMu.Unlock()
	}

	type incoming struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *RPCError       `json:"error,omitempty"`
	}

	permRespCh := make(chan incoming, 4)
	cancelCh := make(chan struct{}, 4)
	permCancelledCh := make(chan struct{}, 1)

	var (
		seenMethods  []string
		seenModel    string
		seenThought  string
		seenMode     string
		seenAppend   string
		seenMCPCount int
		seenClose    bool
		promptCalls  int
		stateMu      sync.Mutex
	)

	br := bufio.NewReaderSize(os.Stdin, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var msg incoming
			if uErr := json.Unmarshal(line, &msg); uErr != nil {
				continue
			}

			// Response from host to our reverse request (session/request_permission).
			if msg.Method == "" && len(msg.ID) > 0 {
				permRespCh <- msg
				continue
			}

			stateMu.Lock()
			seenMethods = append(seenMethods, msg.Method)
			stateMu.Unlock()

			switch msg.Method {
			case "initialize":
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"protocolVersion": 1,
						"agentCapabilities": map[string]any{
							"loadSession": true,
							"mcpCapabilities": map[string]any{
								"http": true,
							},
							"_meta": map[string]any{
								"antigravity": map[string]any{
									"systemPrompt": map[string]any{"append": true},
									"autoReview":   true,
									"turnUsage":    true,
								},
							},
						},
					},
				})

			case "session/new":
				var p struct {
					CWD        string            `json:"cwd"`
					MCPServers []json.RawMessage `json:"mcpServers"`
					Meta       *struct {
						Antigravity *struct {
							SystemPrompt *struct {
								Append string `json:"append"`
							} `json:"systemPrompt"`
						} `json:"antigravity"`
					} `json:"_meta"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				stateMu.Lock()
				seenMCPCount = len(p.MCPServers)
				if p.Meta != nil && p.Meta.Antigravity != nil && p.Meta.Antigravity.SystemPrompt != nil {
					seenAppend = p.Meta.Antigravity.SystemPrompt.Append
				}
				stateMu.Unlock()

				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"sessionId": "11111111-2222-3333-4444-555555555555",
					},
				})

			case "session/resume":
				var p struct {
					SessionID string `json:"sessionId"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"sessionId": p.SessionID,
					},
				})

			case "session/set_mode":
				var p setModeParams
				_ = json.Unmarshal(msg.Params, &p)
				stateMu.Lock()
				seenMode = p.ModeID
				stateMu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

			case "session/set_config_option":
				var p setConfigOptionParams
				_ = json.Unmarshal(msg.Params, &p)
				stateMu.Lock()
				if p.ConfigID == "model" {
					seenModel = p.Value
				} else if p.ConfigID == "thought_level" {
					seenThought = p.Value
				}
				stateMu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

			case "session/cancel":
				select {
				case cancelCh <- struct{}{}:
				default:
				}

			case "session/close":
				if scenario == "close_while_perm_blocked" {
					// Simulate an ACP server that refuses to complete session/close until the
					// in-flight session/request_permission has been resolved/cancelled.
					reqID := cloneRaw(msg.ID)
					go func() {
						<-permCancelledCh
						stateMu.Lock()
						seenClose = true
						stateMu.Unlock()
						send(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{}})
					}()
					continue
				}
				stateMu.Lock()
				seenClose = true
				stateMu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})

			case "session/prompt":
				reqID := cloneRaw(msg.ID)
				go func() {
					sid := "11111111-2222-3333-4444-555555555555"
					if scenario == "cancel" {
						// Emit an initial update then wait for session/cancel.
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "starting..."},
								},
							},
						})
						<-cancelCh
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"stopReason": "cancelled",
								"usage": map[string]any{
									"inputTokens": 100,
									"totalTokens": 100,
								},
							},
						})
						return
					}

					if scenario == "max_tokens_once" || scenario == "max_tokens_twice" || scenario == "normal_end_turn" {
						stateMu.Lock()
						promptCalls++
						callNum := promptCalls
						stateMu.Unlock()

						var pReq sessionPromptParams
						_ = json.Unmarshal(msg.Params, &pReq)
						promptText := ""
						if len(pReq.Prompt) > 0 {
							promptText = pReq.Prompt[0].Text
						}

						var chunkText, stopReason string
						switch scenario {
						case "normal_end_turn":
							chunkText = fmt.Sprintf("done[%d]", callNum)
							stopReason = "end_turn"
						case "max_tokens_once":
							if callNum == 1 {
								chunkText = "part-one-"
								stopReason = "max_tokens"
							} else {
								if !strings.Contains(promptText, "Continue from where you stopped") {
									chunkText = "unexpected-prompt:" + promptText
								} else {
									chunkText = "part-two"
								}
								stopReason = "end_turn"
							}
						case "max_tokens_twice":
							chunkText = fmt.Sprintf("trunc-%d|", callNum)
							stopReason = "max_tokens"
						}

						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": chunkText},
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"stopReason": stopReason,
								"usage": map[string]any{
									"inputTokens":  10 * callNum,
									"outputTokens": 20 * callNum,
									"totalTokens":  30 * callNum,
								},
							},
						})
						return
					}

					if scenario == "large_line" {
						bigText := strings.Repeat("A", 140*1024)
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": bigText},
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"stopReason": "end_turn",
								"usage":      map[string]any{"totalTokens": 500},
							},
						})
						return
					}

					// Default / permission scenarios: send tool_call update, then reverse
					// session/request_permission with a STRING id "jetski-acp-front:2".
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "call_perm_1",
								"name":          "run_command",
								"title":         "git push origin test",
								"kind":          "execute",
								"status":        "pending",
								"args":          map[string]any{"CommandLine": "git push origin test"},
							},
						},
					})

					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      "jetski-acp-front:2",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sid,
							"toolCall": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "call_perm_1",
								"name":          "run_command",
								"title":         "git push origin test",
								"kind":          "execute",
								"status":        "pending",
								"args":          map[string]any{"CommandLine": "git push origin test"},
								"rawInput":      map[string]any{"CommandLine": "git push origin test"},
							},
							"options": []map[string]any{
								{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
								{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
							},
							"_meta": map[string]any{
								"antigravity": map[string]any{
									"autoReview": map[string]any{
										"decision": "force_ask",
										"source":   "PreToolUse",
									},
								},
							},
						},
					})

					// Also emit a usage_update while waiting to prove readLoop is not blocked!
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "usage_update",
								"usage": map[string]any{
									"inputTokens": 1200,
									"totalTokens": 1200,
								},
							},
						},
					})

					resp := <-permRespCh
					// Verify exact string JSON-RPC id was echoed back verbatim.
					if string(resp.ID) != `"jetski-acp-front:2"` {
						fmt.Fprintf(os.Stderr, "expected string id \"jetski-acp-front:2\", got %s\n", string(resp.ID))
						os.Exit(4)
					}

					var outcomeWrap struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(resp.Result, &outcomeWrap)

					if scenario == "close_while_perm_blocked" {
						if outcomeWrap.Outcome.Outcome != "cancelled" {
							fmt.Fprintf(os.Stderr, "expected cancelled outcome on Close, got %q\n", outcomeWrap.Outcome.Outcome)
							os.Exit(5)
						}
						select {
						case permCancelledCh <- struct{}{}:
						default:
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"stopReason": "cancelled",
								"usage":      map[string]any{"totalTokens": 10},
							},
						})
						return
					}

					stateMu.Lock()
					metaSummary := fmt.Sprintf("outcome=%s:%s args=%s mode=%s model=%s thought=%s append=%s mcp=%d",
						outcomeWrap.Outcome.Outcome,
						outcomeWrap.Outcome.OptionID,
						strings.Join(passedArgs, ","),
						seenMode,
						seenModel,
						seenThought,
						seenAppend,
						seenMCPCount,
					)
					stateMu.Unlock()

					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": metaSummary},
							},
						},
					})

					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"stopReason": "end_turn",
							"usage": map[string]any{
								"inputTokens":       20513,
								"cachedReadTokens":  15916,
								"cachedWriteTokens": 0,
								"outputTokens":      156,
								"thoughtTokens":     107,
								"totalTokens":       36585,
							},
						},
					})
				}()
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				stateMu.Lock()
				_ = seenClose
				_ = seenMethods
				stateMu.Unlock()
				os.Exit(0)
			}
			os.Exit(1)
		}
	}
}

func TestNormalizeModelAndThoughtLevel(t *testing.T) {
	cases := []struct {
		inModel, inThought     string
		wantModel, wantThought string
	}{
		{"gemini-4-carbon-low", "", "gemini-4-carbon", "low"},
		{"gemini-4-carbon-xhigh", "", "gemini-4-carbon", "xhigh"},
		{"gemini-4-carbon-high", "medium", "gemini-4-carbon", "medium"},
		{"claude-sonnet-5-5", "high", "claude-sonnet-5-5", "high"},
		{"gemini-4-neon", "", "gemini-4-neon", ""},
	}
	for _, tc := range cases {
		gm, gt := NormalizeModelAndThoughtLevel(tc.inModel, tc.inThought)
		if gm != tc.wantModel || gt != tc.wantThought {
			t.Fatalf("(%q,%q) -> (%q,%q), want (%q,%q)", tc.inModel, tc.inThought, gm, gt, tc.wantModel, tc.wantThought)
		}
	}
}

func TestAgyAcpAdapter_PermissionAllowAndUsage(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: mockCommandFactory("perm"),
	})

	permReceived := make(chan harness.PermissionRequest, 1)
	releasePerm := make(chan string, 1)

	var (
		mu      sync.Mutex
		updates []harness.SessionUpdate
	)

	spec := harness.SessionSpec{
		CWD:          t.TempDir(),
		Model:        "gemini-4-carbon-low", // Tests automatic suffix stripping.
		ThoughtLevel: "high",                // Explicit thought level takes precedence.
		Mode:         "auto",
		Sandbox:      true,
		SystemAppend: "CONSTRAINT: never touch prod",
		MCPServers: []harness.MCPServerSpec{
			{
				Type: "http",
				Name: "relay",
				URL:  "http://127.0.0.1:19999/mcp",
				Headers: []harness.MCPHeader{
					{Name: "Authorization", Value: "Bearer tok"},
				},
			},
		},
		Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=perm"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := adapter.StartSession(ctx, spec,
		func(pctx context.Context, req harness.PermissionRequest) (string, error) {
			permReceived <- req
			select {
			case opt := <-releasePerm:
				return opt, nil
			case <-pctx.Done():
				return "", pctx.Err()
			}
		},
		func(ev harness.SessionUpdate) {
			mu.Lock()
			updates = append(updates, ev)
			mu.Unlock()
		},
	)
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}
	defer sess.Close(context.Background())

	if sess.SessionID() != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("unexpected sessionID: %q", sess.SessionID())
	}

	type promptRes struct {
		res harness.TurnResult
		err error
	}
	done := make(chan promptRes, 1)
	go func() {
		r, e := sess.Prompt(ctx, "please run test")
		done <- promptRes{res: r, err: e}
	}()

	// Wait for reverse permission request with string ID.
	var permReq harness.PermissionRequest
	select {
	case permReq = <-permReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PermissionRequest")
	}

	if string(permReq.RPCRequestID) != `"jetski-acp-front:2"` {
		t.Fatalf("got RPCRequestID=%s, want \"jetski-acp-front:2\"", string(permReq.RPCRequestID))
	}
	if permReq.ToolCall.Name != "run_command" || permReq.ToolCall.Title != "git push origin test" {
		t.Fatalf("unexpected ToolCall: %+v", permReq.ToolCall)
	}
	if len(permReq.Options) != 2 || permReq.Options[0].OptionID != "allow" || permReq.Options[1].OptionID != "deny" {
		t.Fatalf("unexpected Options: %+v", permReq.Options)
	}
	if !strings.Contains(string(permReq.AutoReview), `"force_ask"`) {
		t.Fatalf("expected _meta.antigravity.autoReview to be preserved, got %s", string(permReq.AutoReview))
	}

	// Verify concurrent Prompt while one is in progress fails fast.
	if _, err := sess.Prompt(ctx, "concurrent"); !errors.Is(err, harness.ErrPromptInProgress) {
		t.Fatalf("expected ErrPromptInProgress, got %v", err)
	}

	// Verify usage_update arrived while PermissionHandler was blocked (proving non-blocking readLoop).
	deadline := time.Now().Add(2 * time.Second)
	sawUsage := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, u := range updates {
			if u.Type == "usage_update" && u.Usage != nil && u.Usage.InputTokens == 1200 {
				sawUsage = true
			}
		}
		mu.Unlock()
		if sawUsage {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawUsage {
		t.Fatal("expected usage_update notification while permission handler was blocked")
	}

	// Approve the permission request.
	releasePerm <- "allow"

	var pr promptRes
	select {
	case pr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Prompt completion")
	}
	if pr.err != nil {
		t.Fatalf("Prompt failed: %v", pr.err)
	}

	if pr.res.StopReason != "end_turn" {
		t.Fatalf("got stopReason=%q, want end_turn", pr.res.StopReason)
	}
	wantUsage := harness.Usage{
		InputTokens:       20513,
		CachedReadTokens:  15916,
		CachedWriteTokens: 0,
		OutputTokens:      156,
		ThoughtTokens:     107,
		TotalTokens:       36585,
	}
	if pr.res.Usage != wantUsage {
		t.Fatalf("got usage=%+v, want %+v", pr.res.Usage, wantUsage)
	}

	// Verify handshake flags & config options echoed back by mock subprocess.
	for _, substr := range []string{
		"outcome=selected:allow",
		"args=acp,--stdio,--process-per-session,--sandbox",
		"mode=auto",
		"model=gemini-4-carbon",
		"thought=high",
		"append=CONSTRAINT: never touch prod",
		"mcp=1",
	} {
		if !strings.Contains(pr.res.OutputText, substr) {
			t.Fatalf("expected %q in outputText %q", substr, pr.res.OutputText)
		}
	}

	// Close is idempotent and prevents further Prompt calls.
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := sess.Prompt(ctx, "after close"); !errors.Is(err, harness.ErrSessionClosed) {
		t.Fatalf("expected ErrSessionClosed after Close, got %v", err)
	}
}

func TestAgyAcpAdapter_PermissionDenyAndFailClosed(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: mockCommandFactory("perm"),
	})

	t.Run("explicit_deny", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD:     t.TempDir(),
			Sandbox: false,
			Env:     []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=perm"},
		}, func(ctx context.Context, req harness.PermissionRequest) (string, error) {
			return "deny", nil
		}, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "try")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if !strings.Contains(res.OutputText, "outcome=selected:deny") {
			t.Fatalf("expected selected:deny, got %q", res.OutputText)
		}
		if strings.Contains(res.OutputText, "--sandbox") {
			t.Fatalf("expected no --sandbox flag when Sandbox=false, got %q", res.OutputText)
		}
	})

	t.Run("nil_handler_fails_closed_cancelled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=perm"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "try")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if !strings.Contains(res.OutputText, "outcome=cancelled:") {
			t.Fatalf("expected cancelled outcome when onPerm is nil, got %q", res.OutputText)
		}
	})
}

func TestAgyAcpAdapter_ResumeCancelAndLargePayload(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: mockCommandFactory(""),
	})

	t.Run("resume_and_cancel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		gotChunk := make(chan struct{}, 1)
		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD:             t.TempDir(),
			ResumeSessionID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
			Env:             []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=cancel"},
		}, nil, func(ev harness.SessionUpdate) {
			if ev.Type == "agent_message_chunk" {
				select {
				case gotChunk <- struct{}{}:
				default:
				}
			}
		})
		if err != nil {
			t.Fatalf("StartSession resume: %v", err)
		}
		defer sess.Close(context.Background())

		if sess.SessionID() != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
			t.Fatalf("unexpected resumed sessionID: %q", sess.SessionID())
		}

		resCh := make(chan harness.TurnResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := sess.Prompt(ctx, "long task")
			resCh <- r
			errCh <- e
		}()

		<-gotChunk
		if err := sess.Cancel(ctx); err != nil {
			t.Fatalf("Cancel failed: %v", err)
		}

		if err := <-errCh; err != nil {
			t.Fatalf("Prompt returned err after Cancel: %v", err)
		}
		res := <-resCh
		if res.StopReason != "cancelled" {
			t.Fatalf("got stopReason=%q, want cancelled", res.StopReason)
		}
	})

	t.Run("large_line_over_64kb", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=large_line"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "big output")
		if err != nil {
			t.Fatalf("Prompt large_line: %v", err)
		}
		if len(res.OutputText) != 140*1024 {
			t.Fatalf("got len=%d, want %d", len(res.OutputText), 140*1024)
		}
	})
}

func TestAgyAcpAdapter_CloseWhileBlockedOnPermission(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: mockCommandFactory("close_while_perm_blocked"),
		CloseTimeout:   5 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	inPerm := make(chan struct{}, 1)
	permExited := make(chan error, 1)

	sess, err := adapter.StartSession(ctx, harness.SessionSpec{
		CWD: t.TempDir(),
		Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=close_while_perm_blocked"},
	}, func(pctx context.Context, req harness.PermissionRequest) (string, error) {
		inPerm <- struct{}{}
		<-pctx.Done()
		permExited <- pctx.Err()
		return "", pctx.Err()
	}, nil)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	promptDone := make(chan error, 1)
	go func() {
		_, err := sess.Prompt(ctx, "trigger permission")
		promptDone <- err
	}()

	select {
	case <-inPerm:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PermissionHandler to block")
	}

	// Simulate Step-in calling Close() while Worker is blocked on PermissionHandler.
	// Close must cancel sessionCtx BEFORE sending session/close so it completes rapidly.
	start := time.Now()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close while blocked on permission failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Close took %v (>2s), likely stalled waiting on session/close before cancelling onPerm", elapsed)
	}

	select {
	case pErr := <-permExited:
		if !errors.Is(pErr, context.Canceled) {
			t.Fatalf("expected context.Canceled in onPerm, got %v", pErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PermissionHandler did not exit after Close")
	}

	select {
	case <-promptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Prompt goroutine did not terminate after Close")
	}
}

func TestAgyAcpAdapter_MaxTokensSingleAutoContinuation(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: mockCommandFactory("max_tokens"),
	})

	t.Run("continues_once_and_concatenates_output_and_usage", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=max_tokens_once"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "write long response")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if res.StopReason != "end_turn" {
			t.Fatalf("StopReason = %q, want end_turn", res.StopReason)
		}
		if res.OutputText != "part-one-part-two" {
			t.Fatalf("OutputText = %q, want %q", res.OutputText, "part-one-part-two")
		}
		if !res.ContinuedFromMaxTokens || res.ContinuationCount != 1 {
			t.Fatalf("expected ContinuedFromMaxTokens=true ContinuationCount=1, got %+v", res)
		}
		// Usage should sum call 1 (10/20/30) + call 2 (20/40/60) = (30/60/90).
		if res.Usage.InputTokens != 30 || res.Usage.OutputTokens != 60 || res.Usage.TotalTokens != 90 {
			t.Fatalf("unexpected summed usage: %+v", res.Usage)
		}
	})

	t.Run("bounded_at_one_continuation_when_still_truncated", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=max_tokens_twice"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "still truncated")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if res.StopReason != "max_tokens" {
			t.Fatalf("StopReason = %q, want max_tokens", res.StopReason)
		}
		if res.OutputText != "trunc-1|trunc-2|" {
			t.Fatalf("OutputText = %q, want %q (strictly 2 calls total)", res.OutputText, "trunc-1|trunc-2|")
		}
		if !res.ContinuedFromMaxTokens || res.ContinuationCount != 1 {
			t.Fatalf("expected bounded ContinuationCount=1, got %+v", res)
		}
	})

	t.Run("normal_end_turn_never_continues", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_MOCK_ACP=1", "MOCK_ACP_SCENARIO=normal_end_turn"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "short reply")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if res.StopReason != "end_turn" || res.OutputText != "done[1]" {
			t.Fatalf("unexpected normal result: %+v", res)
		}
		if res.ContinuedFromMaxTokens || res.ContinuationCount != 0 {
			t.Fatalf("normal end_turn must not continue, got %+v", res)
		}
	})
}
