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
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"rex-bots/internal/harness"
)

func hardeningMockCommandFactory() CommandFactory {
	return func(ctx context.Context, binary string, args []string) *exec.Cmd {
		cmdArgs := []string{"-test.run=^TestHelperHardeningACPProcess$", "--"}
		cmdArgs = append(cmdArgs, args...)
		return exec.CommandContext(ctx, os.Args[0], cmdArgs...)
	}
}

// TestHelperHardeningACPProcess is a dedicated mock stdio ACP server for
// testing turn-epoch fencing, 3-phase stream watchdog, structured errors,
// and bounded process-group cleanup with grandchild fd inheritance.
func TestHelperHardeningACPProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HARDENING_ACP") != "1" {
		return
	}

	scenario := os.Getenv("HARDENING_SCENARIO")
	grandchildPIDFile := os.Getenv("HARDENING_GRANDCHILD_PID_FILE")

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
	}

	cancelCh := make(chan struct{}, 4)
	permRespCh := make(chan incoming, 4)

	br := bufio.NewReaderSize(os.Stdin, 64*1024)
	sid := "22222222-3333-4444-5555-666666666666"

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			var msg incoming
			if uErr := json.Unmarshal(line, &msg); uErr != nil {
				continue
			}
			if msg.Method == "" && len(msg.ID) > 0 {
				permRespCh <- msg
				continue
			}

			switch msg.Method {
			case "initialize":
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result": map[string]any{
						"protocolVersion":   1,
						"agentCapabilities": map[string]any{},
					},
				})
			case "session/new":
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  map[string]any{"sessionId": sid},
				})
			case "session/cancel":
				select {
				case cancelCh <- struct{}{}:
				default:
				}
			case "session/close":
				if scenario == "grandchild_holds_stdout" {
					// Spawn a background grandchild inheriting os.Stdout that sleeps 30s.
					gc := exec.Command("sh", "-c", "sleep 30")
					gc.Stdout = os.Stdout
					gc.Stderr = os.Stderr
					if sErr := gc.Start(); sErr == nil && grandchildPIDFile != "" {
						_ = os.WriteFile(grandchildPIDFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
					}
					send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
					// Main child exits immediately while grandchild keeps stdout open!
					os.Exit(0)
				}
				send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
			case "session/prompt":
				reqID := cloneRaw(msg.ID)
				go func() {
					switch scenario {
					case "late_after_cancel":
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "before-cancel"},
								},
							},
						})
						<-cancelCh
						// Emit late notifications AFTER cancel was received.
						for i := 0; i < 3; i++ {
							send(map[string]any{
								"jsonrpc": "2.0",
								"method":  "session/update",
								"params": map[string]any{
									"sessionId": sid,
									"update": map[string]any{
										"sessionUpdate": "agent_message_chunk",
										"content":       map[string]any{"type": "text", "text": fmt.Sprintf("LATE-%d", i)},
									},
								},
							})
						}
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})

					case "stall_before_first_event":
						// Never send any update or response until cancelled.
						<-cancelCh
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})

					case "stall_after_first_event":
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "hello"},
								},
							},
						})
						// Stall silently after first event until cancelled.
						<-cancelCh
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})

					case "long_tool_call":
						// Emit tool_call (in_progress), sleep 220ms (> idleTimeout of 80ms),
						// then complete tool call and finish turn.
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "tool_call",
									"toolCallId":    "tc-long-1",
									"name":          "run_command",
									"title":         "go test ./...",
									"status":        "in_progress",
								},
							},
						})
						time.Sleep(220 * time.Millisecond)
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "tool_call_update",
									"toolCallId":    "tc-long-1",
									"name":          "run_command",
									"status":        "completed",
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "tool-finished-ok"},
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})

					case "slow_permission":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      "perm-slow-1",
							"method":  "session/request_permission",
							"params": map[string]any{
								"sessionId": sid,
								"toolCall": map[string]any{
									"toolCallId": "tc-perm-1",
									"name":       "run_command",
									"title":      "git push",
									"status":     "pending",
								},
								"options": []map[string]any{
									{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
								},
							},
						})
						<-permRespCh
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "perm-approved-ok"},
								},
							},
						})
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})

					case "sleep_resume_silent":
						send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content":       map[string]any{"type": "text", "text": "pre-sleep"},
								},
							},
						})
						<-cancelCh
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})

					case "rate_limit_error":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"error": map[string]any{
								"code":    429,
								"message": "RESOURCE_EXHAUSTED: rate limit exceeded",
							},
						})

					case "auth_error":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"error": map[string]any{
								"code":    401,
								"message": "UNAUTHENTICATED: invalid api key",
							},
						})

					case "upstream_error":
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"error": map[string]any{
								"code":    503,
								"message": "upstream service unavailable",
							},
						})

					default:
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}
				}()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				os.Exit(0)
			}
			os.Exit(1)
		}
	}
}

func TestAgyAcpAdapter_TurnEpochFenceDropsLateNotifications(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{
		CommandFactory: hardeningMockCommandFactory(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	gotBefore := make(chan struct{}, 1)
	var (
		mu       sync.Mutex
		received []string
	)

	sess, err := adapter.StartSession(ctx, harness.SessionSpec{
		CWD: t.TempDir(),
		Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=late_after_cancel"},
	}, nil, func(ev harness.SessionUpdate) {
		if ev.Type == "agent_message_chunk" {
			mu.Lock()
			received = append(received, ev.Text)
			mu.Unlock()
			if ev.Text == "before-cancel" {
				select {
				case gotBefore <- struct{}{}:
				default:
				}
			}
		}
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close(context.Background())

	type pResult struct {
		res harness.TurnResult
		err error
	}
	done := make(chan pResult, 1)
	go func() {
		r, e := sess.Prompt(ctx, "start turn")
		done <- pResult{res: r, err: e}
	}()

	select {
	case <-gotBefore:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial chunk")
	}

	// Cancel fences the turn epoch immediately.
	if err := sess.Cancel(ctx); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	var pr pResult
	select {
	case pr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Prompt to return")
	}
	if pr.err != nil {
		t.Fatalf("Prompt err after Cancel: %v", pr.err)
	}
	if pr.res.StopReason != "cancelled" {
		t.Fatalf("StopReason = %q, want cancelled", pr.res.StopReason)
	}

	// Give any async delivery a brief moment, then verify zero LATE-* chunks leaked.
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, txt := range received {
		if strings.HasPrefix(txt, "LATE-") {
			t.Fatalf("late notification %q leaked past turn-epoch fence; received=%v", txt, received)
		}
	}
	if strings.Contains(pr.res.OutputText, "LATE-") {
		t.Fatalf("late notification leaked into TurnResult.OutputText: %q", pr.res.OutputText)
	}
}

func TestAgyAcpAdapter_WatchdogPhasesAndPause(t *testing.T) {
	t.Run("first_event_timeout_fires", func(t *testing.T) {
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:    hardeningMockCommandFactory(),
			FirstEventTimeout: 80 * time.Millisecond,
			IdleTimeout:       5 * time.Second,
			WatchdogTick:      10 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=stall_before_first_event"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		_, err = sess.Prompt(ctx, "hello")
		if err == nil {
			t.Fatal("expected first_event StreamTimeout error, got nil")
		}
		if kind := harness.ErrorKindOf(err); kind != harness.StreamTimeout {
			t.Fatalf("ErrorKindOf = %q, want %q (err=%v)", kind, harness.StreamTimeout, err)
		}
		var he *harness.HarnessError
		if !errors.As(err, &he) || he.Phase != "first_event" {
			t.Fatalf("expected HarnessError phase=first_event, got %#v", he)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected Unwrap() to preserve context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("idle_timeout_fires_on_stalled_stream", func(t *testing.T) {
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:    hardeningMockCommandFactory(),
			FirstEventTimeout: 5 * time.Second,
			IdleTimeout:       80 * time.Millisecond,
			WatchdogTick:      10 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=stall_after_first_event"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		_, err = sess.Prompt(ctx, "hello")
		if err == nil {
			t.Fatal("expected idle StreamTimeout error, got nil")
		}
		if kind := harness.ErrorKindOf(err); kind != harness.StreamTimeout {
			t.Fatalf("ErrorKindOf = %q, want %q (err=%v)", kind, harness.StreamTimeout, err)
		}
		var he *harness.HarnessError
		if !errors.As(err, &he) || he.Phase != "idle" {
			t.Fatalf("expected HarnessError phase=idle, got %#v", he)
		}
	})

	t.Run("idle_watchdog_paused_during_active_tool_call", func(t *testing.T) {
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:    hardeningMockCommandFactory(),
			FirstEventTimeout: 5 * time.Second,
			IdleTimeout:       80 * time.Millisecond, // Much shorter than 220ms tool execution!
			WatchdogTick:      10 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=long_tool_call"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "run long tool")
		if err != nil {
			t.Fatalf("Prompt should NOT have been killed during active tool call: %v", err)
		}
		if res.StopReason != "end_turn" || res.OutputText != "tool-finished-ok" {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
	})

	t.Run("idle_watchdog_paused_during_pending_permission", func(t *testing.T) {
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:    hardeningMockCommandFactory(),
			FirstEventTimeout: 80 * time.Millisecond,
			IdleTimeout:       80 * time.Millisecond, // Much shorter than 220ms human approval wait!
			WatchdogTick:      10 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=slow_permission"},
		}, func(pctx context.Context, req harness.PermissionRequest) (string, error) {
			select {
			case <-time.After(220 * time.Millisecond):
				return "allow", nil
			case <-pctx.Done():
				return "", pctx.Err()
			}
		}, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		res, err := sess.Prompt(ctx, "need permission")
		if err != nil {
			t.Fatalf("Prompt should NOT have been killed while waiting for permission: %v", err)
		}
		if res.StopReason != "end_turn" || res.OutputText != "perm-approved-ok" {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
	})

	t.Run("sleep_wake_jump_triggers_resume_window_timeout", func(t *testing.T) {
		var wallOffsetNs atomic.Int64
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:     hardeningMockCommandFactory(),
			FirstEventTimeout:  10 * time.Second,
			IdleTimeout:        10 * time.Second,
			SleepJumpThreshold: 30 * time.Second,
			SleepResumeWindow:  60 * time.Millisecond,
			WatchdogTick:       10 * time.Millisecond,
			WallNowFunc: func() time.Time {
				return time.Now().Round(0).Add(time.Duration(wallOffsetNs.Load()))
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		gotPreSleep := make(chan struct{}, 1)
		sess, err := adapter.StartSession(ctx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=sleep_resume_silent"},
		}, nil, func(ev harness.SessionUpdate) {
			if ev.Text == "pre-sleep" {
				select {
				case gotPreSleep <- struct{}{}:
				default:
				}
			}
		})
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		errCh := make(chan error, 1)
		go func() {
			_, e := sess.Prompt(ctx, "before sleep")
			errCh <- e
		}()

		select {
		case <-gotPreSleep:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for pre-sleep event")
		}

		// Simulate host sleep/wake: jump wall clock forward by 2 minutes.
		wallOffsetNs.Store(int64(2 * time.Minute))

		select {
		case err = <-errCh:
		case <-time.After(3 * time.Second):
			t.Fatal("sleep_resume watchdog did not fire after wall-clock jump")
		}
		if kind := harness.ErrorKindOf(err); kind != harness.StreamTimeout {
			t.Fatalf("ErrorKindOf = %q, want %q (err=%v)", kind, harness.StreamTimeout, err)
		}
		var he *harness.HarnessError
		if !errors.As(err, &he) || he.Phase != "sleep_resume" {
			t.Fatalf("expected HarnessError phase=sleep_resume, got %#v", he)
		}
	})

	t.Run("caller_ctx_cancel_distinguished_from_watchdog_timeout", func(t *testing.T) {
		adapter := NewAdapter(AdapterConfig{
			CommandFactory:    hardeningMockCommandFactory(),
			FirstEventTimeout: 10 * time.Second,
			IdleTimeout:       10 * time.Second,
			WatchdogTick:      10 * time.Millisecond,
		})
		sessCtx, sessCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sessCancel()

		sess, err := adapter.StartSession(sessCtx, harness.SessionSpec{
			CWD: t.TempDir(),
			Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=stall_before_first_event"},
		}, nil, nil)
		if err != nil {
			t.Fatalf("StartSession: %v", err)
		}
		defer sess.Close(context.Background())

		pctx, pcancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			pcancel()
		}()

		_, err = sess.Prompt(pctx, "cancel me")
		if err == nil {
			t.Fatal("expected cancellation error, got nil")
		}
		if kind := harness.ErrorKindOf(err); kind != harness.Cancelled {
			t.Fatalf("ErrorKindOf = %q, want %q (err=%v)", kind, harness.Cancelled, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected Unwrap() to preserve context.Canceled, got %v", err)
		}
	})
}

func TestAgyAcpAdapter_StructuredErrorClassification(t *testing.T) {
	cases := []struct {
		scenario      string
		wantKind      harness.HarnessErrorKind
		wantRetryable bool
	}{
		{"rate_limit_error", harness.RateLimited, true},
		{"auth_error", harness.AuthError, false},
		{"upstream_error", harness.UpstreamError, true},
	}

	for _, tc := range cases {
		t.Run(tc.scenario, func(t *testing.T) {
			adapter := NewAdapter(AdapterConfig{
				CommandFactory: hardeningMockCommandFactory(),
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			sess, err := adapter.StartSession(ctx, harness.SessionSpec{
				CWD: t.TempDir(),
				Env: []string{"GO_WANT_HARDENING_ACP=1", "HARDENING_SCENARIO=" + tc.scenario},
			}, nil, nil)
			if err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			defer sess.Close(context.Background())

			_, err = sess.Prompt(ctx, "trigger error")
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.scenario)
			}
			if got := harness.ErrorKindOf(err); got != tc.wantKind {
				t.Fatalf("ErrorKindOf = %q, want %q (err=%v)", got, tc.wantKind, err)
			}
			var he *harness.HarnessError
			if !errors.As(err, &he) {
				t.Fatalf("expected *harness.HarnessError, got %T", err)
			}
			if he.Retryable != tc.wantRetryable {
				t.Fatalf("Retryable = %v, want %v", he.Retryable, tc.wantRetryable)
			}
			// Verify backward compatibility: underlying *RPCError is still reachable via errors.As.
			var rpcErr *RPCError
			if !errors.As(err, &rpcErr) {
				t.Fatalf("expected errors.As(*RPCError) to succeed via Unwrap(), err=%v", err)
			}
		})
	}

	// Direct unit coverage for ProcessExit and Unknown classification.
	pe := harness.ClassifyError(io.EOF, "child exited")
	if pe.Kind != harness.ProcessExit || !errors.Is(pe, io.EOF) {
		t.Fatalf("unexpected ProcessExit classification: %+v", pe)
	}
	unk := harness.ClassifyError(errors.New("some odd failure"), "")
	if unk.Kind != harness.Unknown {
		t.Fatalf("unexpected Unknown classification: %+v", unk)
	}
}

func TestAgyAcpAdapter_BoundedCloseWithGrandchildHoldingStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group grandchild test requires Unix")
	}

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "grandchild.pid")

	adapter := NewAdapter(AdapterConfig{
		CommandFactory:   hardeningMockCommandFactory(),
		CloseTimeout:     2 * time.Second,
		WaitTimeout:      500 * time.Millisecond,
		ReadDrainTimeout: 250 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := adapter.StartSession(ctx, harness.SessionSpec{
		CWD: tmpDir,
		Env: []string{
			"GO_WANT_HARDENING_ACP=1",
			"HARDENING_SCENARIO=grandchild_holds_stdout",
			"HARDENING_GRANDCHILD_PID_FILE=" + pidFile,
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	start := time.Now()
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Close took %v (>2s), likely hung on grandchild holding stdout fd", elapsed)
	}

	// Verify grandchild PID was recorded and terminated via process-group cleanup.
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid file: %v", err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || gcPID <= 0 {
		t.Fatalf("invalid grandchild pid %q", string(rawPID))
	}

	// Give the kernel a short moment to reap/mark the killed grandchild.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(gcPID, 0); err != nil {
			// ESRCH: process no longer exists.
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Clean up just in case before failing.
	_ = syscall.Kill(gcPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived Close() process-group cleanup", gcPID)
}

func TestAgyAcpAdapter_TurnEpochFenceTurnTextTOCTOURace(t *testing.T) {
	// Exercise the exact concurrent transition where handleNotification races
	// with fenceTurnEpoch() -> endTurnEpoch() -> beginTurnEpoch() across rapid
	// turn transitions, verifying zero data races and that turnTextBuf updates
	// are strictly serialized with epoch state under s.turnMu.
	sess := &agySession{
		sessionID: "test-session",
	}
	sess.updates = newUpdateQueue(nil, sess.isTurnEpochActive)
	defer sess.updates.Close()

	makeChunkParams := func(text string) json.RawMessage {
		b, err := json.Marshal(map[string]any{
			"sessionId": sess.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			},
		})
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		return b
	}

	staleParams := makeChunkParams("STALE-CHUNK")
	freshParams := makeChunkParams("FRESH-CHUNK")

	// Phase 1: deterministic fence check — after fenceTurnEpoch(), handleNotification
	// must NOT write into turnTextBuf even before a new turn begins.
	ep1 := sess.beginTurnEpoch(nil)
	sess.handleNotification("session/update", staleParams)
	sess.fenceTurnEpoch()
	sess.handleNotification("session/update", staleParams)
	sess.endTurnEpoch(ep1)

	ep2 := sess.beginTurnEpoch(nil)
	sess.handleNotification("session/update", freshParams)
	sess.endTurnEpoch(ep2)

	sess.turnMu.Lock()
	got := sess.turnTextBuf.String()
	sess.turnMu.Unlock()
	if got != "FRESH-CHUNK" {
		t.Fatalf("turn 2 turnTextBuf = %q, want %q", got, "FRESH-CHUNK")
	}

	// Phase 2: high-concurrency -race hammer across handleNotification,
	// fenceTurnEpoch, beginTurnEpoch, endTurnEpoch, and turnTextBuf reads.
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := makeChunkParams(fmt.Sprintf("chunk-%d|", id))
			for {
				select {
				case <-stop:
					return
				default:
					sess.handleNotification("session/update", payload)
				}
			}
		}(g)
	}

	for i := 0; i < 200; i++ {
		ep := sess.beginTurnEpoch(nil)
		if i%2 == 0 {
			sess.fenceTurnEpoch()
		}
		sess.endTurnEpoch(ep)
		sess.turnMu.Lock()
		_ = sess.turnTextBuf.String()
		sess.turnMu.Unlock()
	}

	close(stop)
	wg.Wait()
}

func TestAgyAcpAdapter_CloseClosesRPCWhenSessionIDEmpty(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	// Create a dummy rpcConn where readLoop blocks on pr until closed.
	rpc := newRPCConn(pr, io.Discard, nil, nil)
	sCtx, sCancel := context.WithCancel(context.Background())

	// Register a pending RPC call waiter to verify Close() fails it even when sessionID == "".
	callErrCh := make(chan error, 1)
	go func() {
		callErrCh <- rpc.Call(context.Background(), "initialize", map[string]any{}, nil)
	}()

	// Wait briefly so the pending request is registered in rpc.pending.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		rpc.mu.Lock()
		n := len(rpc.pending)
		rpc.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	waitDone := make(chan struct{})
	close(waitDone)
	sess := &agySession{
		adapter:       NewAdapter(AdapterConfig{ReadDrainTimeout: 50 * time.Millisecond}),
		stdout:        pr,
		rpc:           rpc,
		sessionCtx:    sCtx,
		sessionCancel: sCancel,
		sessionID:     "", // Simulates handshake failure before session/new completed.
		waitDone:      waitDone,
	}

	if err := sess.Close(context.Background()); err != nil {
		t.Fatalf("Close with empty sessionID returned error: %v", err)
	}

	select {
	case err := <-callErrCh:
		if !errors.Is(err, harness.ErrSessionClosed) {
			t.Fatalf("pending RPC call error = %v, want %v", err, harness.ErrSessionClosed)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("pending RPC call was not unblocked by Close() when sessionID was empty")
	}
}

