package orchestrator

import (
	"context"
	"os/exec"
	"reflect"
	"sync"
	"testing"
	"time"

	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

type capableMockHarness struct {
	name      string
	caps      harness.HarnessCaps
	cmdPrefix []string
	sessionID string
	blockCh   chan struct{}

	mu        sync.Mutex
	lastSpec  harness.SessionSpec
	startCnt  int
	closedCnt int
}

var _ harness.CapableAdapter = (*capableMockHarness)(nil)

func (m *capableMockHarness) Name() string               { return m.name }
func (m *capableMockHarness) Capabilities() harness.HarnessCaps { return m.caps }
func (m *capableMockHarness) InteractiveCommand(sessionID, _ string) []string {
	out := append([]string(nil), m.cmdPrefix...)
	return append(out, sessionID)
}
func (m *capableMockHarness) StartSession(_ context.Context, spec harness.SessionSpec, _ harness.PermissionHandler, _ harness.UpdateHandler) (harness.SessionHandle, error) {
	m.mu.Lock()
	m.lastSpec = spec
	m.startCnt++
	m.mu.Unlock()
	return &capableMockHandle{parent: m, sid: m.sessionID}, nil
}

type capableMockHandle struct {
	parent *capableMockHarness
	sid    string
}

func (h *capableMockHandle) SessionID() string { return h.sid }
func (h *capableMockHandle) Prompt(ctx context.Context, _ string) (harness.TurnResult, error) {
	if h.parent.blockCh != nil {
		select {
		case <-h.parent.blockCh:
		case <-ctx.Done():
			return harness.TurnResult{}, ctx.Err()
		}
	}
	return harness.TurnResult{
		SessionID:  h.sid,
		StopReason: "end_turn",
		OutputText: "done via " + h.parent.name,
	}, nil
}
func (h *capableMockHandle) Cancel(context.Context) error { return nil }
func (h *capableMockHandle) Close(context.Context) error {
	h.parent.mu.Lock()
	h.parent.closedCnt++
	h.parent.mu.Unlock()
	return nil
}

type stepInCmdMockRex struct {
	mockRex
	mu         sync.Mutex
	lastHarness string
	lastCmd    []string
}

var _ RexStepInCommandController = (*stepInCmdMockRex)(nil)

func (r *stepInCmdMockRex) StepInCommand(_ context.Context, harnessName, conversationID, worktreePath string, command []string) (StepInOutcome, error) {
	r.mu.Lock()
	r.lastHarness = harnessName
	r.lastCmd = append([]string(nil), command...)
	r.mu.Unlock()
	return StepInOutcome{SessionID: "bots", WindowID: "win_1", BlockID: "blk_" + harnessName}, nil
}

func TestMultiHarnessDispatchAndStepInCommand(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	blockCh := make(chan struct{})
	claudeMock := &capableMockHarness{
		name: "claude",
		caps: harness.HarnessCaps{
			SupportsPreToolHooks: true,
			SupportsResume:       true,
			SupportsSandbox:      true,
			SupportsThoughtLevel: false,
			SupportsModelSelect:  true,
			BinaryName:           "claude",
		},
		cmdPrefix: []string{"claude", "--resume"},
		sessionID: "claude-conv-99",
		blockCh:   blockCh,
	}
	codexMock := &capableMockHarness{
		name: "codex",
		caps: harness.HarnessCaps{
			SupportsPreToolHooks: false,
			SupportsResume:       true,
			SupportsSandbox:      true,
			SupportsThoughtLevel: true,
			SupportsModelSelect:  true,
			BinaryName:           "codex",
		},
		cmdPrefix: []string{"codex", "resume"},
		sessionID: "codex-conv-77",
	}

	reg := harness.NewRegistry(harness.WithLookPath(func(bin string) (string, error) {
		if bin == "claude" || bin == "codex" {
			return "/usr/local/bin/" + bin, nil
		}
		return "", exec.ErrNotFound
	}))
	_ = reg.Register(claudeMock)
	_ = reg.Register(codexMock)

	rex := &stepInCmdMockRex{}
	orch, _, _ := newTestOrchestrator(t, nil, nil, func(cfg *Config) {
		cfg.HarnessRegistry = reg
		cfg.Rex = rex
	})

	sp, err := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{
		Slug:      "mh-test",
		Name:      "Multi Harness",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatal(err)
	}
	it, err := orch.ItemCreate(ctx, ipc.ItemCreateParams{
		SpaceID: sp.ID,
		Title:   "Run on claude",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unknown harness must fail fast.
	if _, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		Harness:  "unknown-cli",
		Goal:     "test",
		DoneWhen: "done",
	}); err == nil {
		t.Fatal("expected error for unknown harness")
	}

	// Dispatch explicitly to claude with ThoughtLevel=high (must degrade gracefully to "").
	disp, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:       it.ID,
		Harness:      "claude",
		ThoughtLevel: store.ThoughtLevelHigh,
		NoReview:     true,
		Goal:         "implement feature",
		DoneWhen:     "tests pass",
	})
	if err != nil {
		t.Fatalf("DispatchStart(claude) error: %v", err)
	}
	if disp.Harness != "claude" {
		t.Fatalf("disp.Harness = %q, want claude", disp.Harness)
	}

	// Wait for session to start and persist conversation_id.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d, _ := orch.store.GetDispatch(ctx, disp.ID)
		if d != nil && d.ConversationID == "claude-conv-99" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	claudeMock.mu.Lock()
	gotThought := claudeMock.lastSpec.ThoughtLevel
	claudeMock.mu.Unlock()
	if gotThought != "" {
		t.Fatalf("expected unsupported ThoughtLevel to degrade to empty string for claude, got %q", gotThought)
	}

	// Step-in must invoke StepInCommand with claude's InteractiveCommand.
	stepRes, err := orch.DispatchStepIn(ctx, ipc.DispatchStepInParams{DispatchID: disp.ID})
	close(blockCh)
	if err != nil {
		t.Fatalf("DispatchStepIn error: %v", err)
	}
	wantCmd := []string{"claude", "--resume", "claude-conv-99"}
	if !reflect.DeepEqual(stepRes.Command, wantCmd) {
		t.Fatalf("stepRes.Command = %v, want %v", stepRes.Command, wantCmd)
	}
	rex.mu.Lock()
	gotRexHarness := rex.lastHarness
	gotRexCmd := rex.lastCmd
	rex.mu.Unlock()
	if gotRexHarness != "claude" || !reflect.DeepEqual(gotRexCmd, wantCmd) {
		t.Fatalf("StepInCommand called with harness=%q cmd=%v, want claude %v", gotRexHarness, gotRexCmd, wantCmd)
	}
}
