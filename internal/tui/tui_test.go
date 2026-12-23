package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

type mockIPCClient struct {
	mu           sync.Mutex
	snapshot     *ipc.SnapshotResult
	snapshotErr  error
	subErr       error
	events       chan ipc.Event
	done         chan struct{}
	closed       bool
	decideCalls  []ipc.ItemDecideParams
	stepInCalls  []string
	handBackCall []ipc.DispatchHandBackParams
	leafCalls    []ipc.DispatchOpenLeafParams
}

func newMockIPCClient(snap *ipc.SnapshotResult) *mockIPCClient {
	return &mockIPCClient{
		snapshot: snap,
		events:   make(chan ipc.Event, 32),
		done:     make(chan struct{}),
	}
}

func (c *mockIPCClient) SnapshotGet(ctx context.Context, p ipc.SnapshotParams) (*ipc.SnapshotResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshotErr != nil {
		return nil, c.snapshotErr
	}
	return c.snapshot, nil
}

func (c *mockIPCClient) SubscribeEvents(ctx context.Context, topics ...string) (*ipc.SubscribeResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.subErr != nil {
		return nil, c.subErr
	}
	return &ipc.SubscribeResult{SubscriptionID: "sub_1", HeadSeq: 1}, nil
}

func (c *mockIPCClient) Events() <-chan ipc.Event { return c.events }
func (c *mockIPCClient) Done() <-chan struct{}    { return c.done }

func (c *mockIPCClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.done)
	}
	return nil
}

func (c *mockIPCClient) dropStream() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.events)
		close(c.done)
	}
}

func (c *mockIPCClient) ItemDecide(ctx context.Context, p ipc.ItemDecideParams) (*ipc.ItemDecideResult, error) {
	c.mu.Lock()
	c.decideCalls = append(c.decideCalls, p)
	c.mu.Unlock()
	return &ipc.ItemDecideResult{}, nil
}

func (c *mockIPCClient) DispatchStepIn(ctx context.Context, dispatchID string) (*ipc.DispatchStepInResult, error) {
	c.mu.Lock()
	c.stepInCalls = append(c.stepInCalls, dispatchID)
	c.mu.Unlock()
	return &ipc.DispatchStepInResult{
		DispatchID:     dispatchID,
		ConversationID: "conv-1234",
		WorktreePath:   "/tmp/wt",
		State:          store.DispatchStateHandedToHuman,
	}, nil
}

func (c *mockIPCClient) DispatchHandBack(ctx context.Context, p ipc.DispatchHandBackParams) (*ipc.DispatchHandBackResult, error) {
	c.mu.Lock()
	c.handBackCall = append(c.handBackCall, p)
	c.mu.Unlock()
	return &ipc.DispatchHandBackResult{}, nil
}

func (c *mockIPCClient) DispatchOpenLeaf(ctx context.Context, p ipc.DispatchOpenLeafParams) (*ipc.DispatchOpenLeafResult, error) {
	c.mu.Lock()
	c.leafCalls = append(c.leafCalls, p)
	c.mu.Unlock()
	return &ipc.DispatchOpenLeafResult{Mode: p.Mode, Verdict: "approved"}, nil
}

type fakeChatPane struct {
	streamEvents []ipc.Event
	keyCount     int
}

func (f *fakeChatPane) Update(msg tea.Msg) (ChatPaneSlot, tea.Cmd) {
	if _, ok := msg.(tea.KeyMsg); ok {
		f.keyCount++
	}
	return f, nil
}

func (f *fakeChatPane) View(width, height int, focused bool) string {
	return "L3 CHIEF CHAT PANE"
}

func (f *fakeChatPane) HandleChiefStream(ev ipc.Event) tea.Cmd {
	f.streamEvents = append(f.streamEvents, ev)
	return nil
}

func sampleSnapshot(now time.Time) *ipc.SnapshotResult {
	return &ipc.SnapshotResult{
		Spaces: []store.Space{
			{ID: "sp_auth", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
			{ID: "sp_ci", Slug: "ci-flaky-fix", Name: "CI Flaky Fix", Status: store.SpaceStatusActive},
		},
		Items: []store.Item{
			{
				ID:               "it_perm",
				SpaceID:          "sp_auth",
				Title:            "Push auth branch",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouPermission,
				Summary:          "irreversible remote git write",
				ActiveDispatchID: "dsp_a1b2",
				Version:          3,
				UpdatedAt:        now.Add(-12 * time.Second),
			},
			{
				ID:               "it_work",
				SpaceID:          "sp_auth",
				Title:            "Implement OAuth refresh",
				Status:           store.ItemStatusWorking,
				ActiveDispatchID: "dsp_c3d4",
				Version:          1,
				UpdatedAt:        now.Add(-2 * time.Minute),
			},
			{
				ID:               "it_rev",
				SpaceID:          "sp_ci",
				Title:            "Fix race in CI runner",
				Status:           store.ItemStatusReviewing,
				ActiveDispatchID: "dsp_e5f6",
				ReviewLocked:     true,
				Version:          2,
				UpdatedAt:        now.Add(-1 * time.Minute),
			},
		},
		Dispatches: []store.Dispatch{
			{
				ID:           "dsp_c3d4",
				ItemID:       "it_work",
				SpaceID:      "sp_auth",
				Role:         store.DispatchRoleWorker,
				Model:        "gemini-4-carbon",
				ThoughtLevel: store.ThoughtLevelHigh,
				State:        store.DispatchStateRunning,
				WorktreePath: "/tmp/wt/auth",
				BaseRef:      "main",
				Goal:         "Running go test ./internal/auth/...",
				UpdatedAt:    now.Add(-20 * time.Second),
			},
			{
				ID:           "dsp_e5f6",
				ItemID:       "it_rev",
				SpaceID:      "sp_ci",
				Role:         store.DispatchRoleReviewer,
				Model:        "gemini-4-carbon",
				ThoughtLevel: store.ThoughtLevelMedium,
				State:        store.DispatchStateRunning,
				WorktreePath: "/tmp/wt/ci",
				BaseRef:      "main",
				Goal:         "Verify CI race fix",
				UpdatedAt:    now.Add(-30 * time.Second),
			},
		},
		PendingPermissions: []store.PendingPermission{
			{
				ID:             "perm_1",
				DispatchID:     "dsp_a1b2",
				ItemID:         "it_perm",
				RPCRequestID:   `"jetski-acp-front:2"`,
				ToolName:       "run_command",
				ToolTitle:      "git push origin rexbots/auth-a1b2",
				ToolArgsJSON:   `{"CommandLine":"git push origin rexbots/auth-a1b2"}`,
				OptionsJSON:    `[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]`,
				AutoReviewJSON: `{"reason":"irreversible remote git write"}`,
				Status:         store.PermissionStatusPending,
			},
		},
		TodayMetrics: &store.DailyMetricsSummary{
			Date:               "2026-12-23",
			HumanInterruptions: 2,
			TotalTokens:        42000,
		},
		ActiveSlots:  2,
		MaxSlots:     4,
		HeadEventSeq: 1,
		GeneratedAt:  now,
	}
}

func updateModel(t *testing.T, m Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	nm, ok := next.(Model)
	if !ok {
		t.Fatalf("expected Model, got %T", next)
	}
	return nm, cmd
}

func TestWideAndNarrowViewsWithOSC7501Sync(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	client := newMockIPCClient(snap)
	var oscBuf bytes.Buffer

	m := NewModel(Config{
		HostLabel:    "Mac mini",
		StatusWriter: &oscBuf,
		Now:          func() time.Time { return now },
		Dial: func(ctx context.Context) (Client, error) {
			return client, nil
		},
	})

	// Connect via Init() command.
	initCmd := m.Init()
	if initCmd == nil {
		t.Fatal("expected Init cmd")
	}
	m, _ = updateModel(t, m, initCmd())

	// Wide screen rendering (120x32).
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 32})
	wide := m.View()

	wantWide := []string{
		"rex-bots · Mac mini",
		"[Workers 2/4]",
		"[Needs You: 1]",
		"[Today: 2 ints · 42k tok]",
		"SPACES",
		"* all (3)",
		"auth-refactor",
		"ci-flaky-fix",
		"PERMISSION · dsp_a1b2 · auth-refactor (12s ago)",
		"run_command: git push origin rexbots/auth-a1b2",
		"Reason: irreversible remote git write",
		"WORKING · dsp_c3d4 · auth-refactor · gemini-4-carbon (high)",
		"REVIEWING · dsp_e5f6 · ci-flaky-fix · reviewer (locked)",
	}
	for _, s := range wantWide {
		if !strings.Contains(wide, s) {
			t.Errorf("wide view missing %q\n--- VIEW ---\n%s", s, wide)
		}
	}

	// Verify OSC 7501 sequences emitted for workers + needs-you.
	oscOut := oscBuf.String()
	if !strings.Contains(oscOut, "state=working:app=rex-bots:id=workers") {
		t.Errorf("expected workers OSC 7501 record, got %q", oscOut)
	}
	if !strings.Contains(oscOut, "state=blocked:kind=permission:app=rex-bots:id=needs-you") {
		t.Errorf("expected blocked needs-you OSC 7501 record, got %q", oscOut)
	}

	// Narrow screen rendering (60x28 — iOS / split pane) collapses Spaces column.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 60, Height: 28})
	narrow := m.View()
	if !m.isNarrow() {
		t.Fatal("expected narrow mode at width 60")
	}
	if strings.Contains(narrow, "SPACES\n") {
		t.Errorf("narrow view should collapse left SPACES column:\n%s", narrow)
	}
	if !strings.Contains(narrow, "SPACE: * all (3)") {
		t.Errorf("narrow view should show compact SPACE filter bar:\n%s", narrow)
	}
	if !strings.Contains(narrow, "NEEDS YOU (1)") {
		t.Errorf("narrow view missing main board content:\n%s", narrow)
	}
}

func TestSpaceFilteringAndLiveEventUpdates(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	client := newMockIPCClient(snap)
	chat := &fakeChatPane{}

	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		ChatPane:  chat,
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 130, Height: 32})

	// Filter to second space ("ci-flaky-fix") using `]` twice.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	if m.selectedSpace != "sp_auth" {
		t.Fatalf("expected sp_auth, got %q", m.selectedSpace)
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	if m.selectedSpace != "sp_ci" {
		t.Fatalf("expected sp_ci, got %q", m.selectedSpace)
	}

	viewCI := m.View()
	if strings.Contains(viewCI, "dsp_a1b2") || strings.Contains(viewCI, "dsp_c3d4") {
		t.Errorf("ci-flaky-fix filter leaked auth-refactor rows:\n%s", viewCI)
	}
	if !strings.Contains(viewCI, "dsp_e5f6") {
		t.Errorf("ci-flaky-fix filter missing reviewer dsp_e5f6:\n%s", viewCI)
	}
	if !strings.Contains(viewCI, "L3 CHIEF CHAT PANE") {
		t.Errorf("expected mounted L3 ChatPaneSlot to render on wide screen:\n%s", viewCI)
	}

	// Switch back to * all via `[` twice.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'['}})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'['}})
	if m.selectedSpace != "" {
		t.Fatalf("expected * all filter, got %q", m.selectedSpace)
	}

	// Push live dispatch progress event (step + tokens) & L3 chief.stream event.
	progData, _ := json.Marshal(map[string]any{
		"dispatch_id":  "dsp_c3d4",
		"current_step": "Running go test ./internal/auth/...",
		"tokens":       18400,
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 2, Type: ipc.EventDispatchUpdated, Data: progData},
	})
	if !strings.Contains(m.View(), "18.4k tok") {
		t.Errorf("expected live token update in view:\n%s", m.View())
	}

	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 3, Type: ipc.EventChiefStream, Data: json.RawMessage(`{"chunk":"hello"}`)},
	})
	if len(chat.streamEvents) != 1 || chat.streamEvents[0].Seq != 3 {
		t.Fatalf("expected L3 chat slot to receive chief.stream event, got %+v", chat.streamEvents)
	}
}

func TestSingleKeyApprovalDenyStepInHandBackAndLeaf(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	client := newMockIPCClient(snap)

	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 30})

	// Row 0 is the permission Needs You item -> press 'a' (Allow).
	var cmd tea.Cmd
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if cmd == nil {
		t.Fatal("expected ItemDecide command on 'a'")
	}
	resMsg := cmd()
	m, _ = updateModel(t, m, resMsg)

	// Press 'd' (Deny) on same selected item.
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if cmd == nil {
		t.Fatal("expected ItemDecide command on 'd'")
	}
	m, _ = updateModel(t, m, cmd())

	// Press 's' (Step in) on selected item's active dispatch.
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	if cmd == nil {
		t.Fatal("expected StepIn command on 's'")
	}
	m, _ = updateModel(t, m, cmd())

	// Move down to worker row dsp_c3d4 -> press 'h' (Hand back) and 'l' (Leaf).
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	if cmd == nil {
		t.Fatal("expected HandBack command on 'h'")
	}
	m, _ = updateModel(t, m, cmd())

	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	if cmd == nil {
		t.Fatal("expected OpenLeaf command on 'l'")
	}
	m, _ = updateModel(t, m, cmd())

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.decideCalls) != 2 {
		t.Fatalf("expected 2 decide calls, got %d", len(client.decideCalls))
	}
	if client.decideCalls[0].Action != "approve" || client.decideCalls[0].OptionID != "allow" || client.decideCalls[0].PermissionID != "perm_1" {
		t.Fatalf("unexpected allow call: %+v", client.decideCalls[0])
	}
	if client.decideCalls[1].Action != "deny" || client.decideCalls[1].OptionID != "deny" {
		t.Fatalf("unexpected deny call: %+v", client.decideCalls[1])
	}
	if len(client.stepInCalls) != 1 || client.stepInCalls[0] != "dsp_a1b2" {
		t.Fatalf("unexpected stepInCalls: %+v", client.stepInCalls)
	}
	if len(client.handBackCall) != 1 || client.handBackCall[0].DispatchID != "dsp_c3d4" {
		t.Fatalf("unexpected handBackCall: %+v", client.handBackCall)
	}
	if len(client.leafCalls) != 1 || client.leafCalls[0].Mode != "review" || client.leafCalls[0].DispatchID != "dsp_c3d4" {
		t.Fatalf("unexpected leafCalls: %+v", client.leafCalls)
	}
}

func TestReconnectFlowAfterDisconnectAndFailure(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap1 := sampleSnapshot(now)
	snap2 := sampleSnapshot(now)
	snap2.Items[0].Status = store.ItemStatusDone // cleared on reconnect

	client1 := newMockIPCClient(snap1)
	client2 := newMockIPCClient(snap2)

	var (
		mu      sync.Mutex
		attempt int
	)
	var oscBuf bytes.Buffer
	m := NewModel(Config{
		HostLabel:      "Mac mini",
		StatusWriter:   &oscBuf,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     40 * time.Millisecond,
		Now:            func() time.Time { return now },
		Dial: func(ctx context.Context) (Client, error) {
			mu.Lock()
			defer mu.Unlock()
			attempt++
			switch attempt {
			case 1:
				return client1, nil
			case 2:
				return nil, errors.New("daemon restarting")
			default:
				return client2, nil
			}
		},
	})

	// 1. Initial connect succeeds -> waitEventCmd blocks on client1.
	m, waitCmd := updateModel(t, m, m.Init()())
	if m.connState != ConnConnected {
		t.Fatalf("expected connected, got %s", m.connState)
	}

	// 2. Drop client1 stream -> waitEventCmd yields ipcDisconnectedMsg.
	client1.dropStream()
	discMsg := waitCmd()
	if _, ok := discMsg.(ipcDisconnectedMsg); !ok {
		t.Fatalf("expected ipcDisconnectedMsg, got %T", discMsg)
	}

	m, tickCmd := updateModel(t, m, discMsg)
	if m.connState != ConnReconnecting || tickCmd == nil {
		t.Fatalf("expected reconnecting state with retry cmd, got state=%s", m.connState)
	}

	// 3. First reconnect attempt fails -> backoff doubles, remains reconnecting.
	m, retryDialCmd := updateModel(t, m, reconnectTickMsg{})
	if retryDialCmd == nil {
		t.Fatal("expected dial cmd on reconnectTickMsg")
	}
	errMsg := retryDialCmd()
	if _, ok := errMsg.(connectErrMsg); !ok {
		t.Fatalf("expected connectErrMsg, got %T", errMsg)
	}
	m, _ = updateModel(t, m, errMsg)
	if m.connState != ConnReconnecting || m.backoff != 40*time.Millisecond {
		t.Fatalf("expected backoff doubled to 40ms, got state=%s backoff=%v", m.connState, m.backoff)
	}

	// 4. Second reconnect attempt succeeds -> connected, backoff reset, OSC 7501 clears needs-you.
	oscBuf.Reset()
	m, retryDialCmd2 := updateModel(t, m, reconnectTickMsg{})
	connMsg2 := retryDialCmd2()
	m, _ = updateModel(t, m, connMsg2)
	if m.connState != ConnConnected || m.backoff != 10*time.Millisecond {
		t.Fatalf("expected reconnected with reset backoff, got state=%s backoff=%v", m.connState, m.backoff)
	}
	if len(m.allNeedsYouRows()) != 0 {
		t.Fatalf("expected 0 needs-you rows after fresh snapshot, got %d", len(m.allNeedsYouRows()))
	}
	if !strings.Contains(oscBuf.String(), "state=clear:id=needs-you") {
		t.Fatalf("expected OSC 7501 needs-you cleared after reconnect, got %q", oscBuf.String())
	}

	// Ensure BoardStatusSummary matches expected clear state.
	sum := m.BoardStatusSummary()
	if sum.NeedsYouCount != 0 || sum.RunningWorkers != 2 {
		t.Fatalf("unexpected BoardStatusSummary: %+v", sum)
	}
	_ = rexbridge.OSCStateIdle
}

func TestLiveIPCServerRoundTripWithTUI(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap := sampleSnapshot(now)

	svc := ipc.Service{
		Dashboard: &fakeDashboardService{snap: snap},
	}
	tmpDir, err := os.MkdirTemp("/tmp", "rbtui-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	sockPath := filepath.Join(tmpDir, "d.sock")
	hub := ipc.NewEventHub(32)
	srv, err := ipc.NewServer(sockPath, svc, hub)
	if err != nil {
		t.Fatalf("ipc.NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	var oscBuf bytes.Buffer
	m := NewModel(Config{
		HostLabel:    "Mac mini",
		Dial:         DefaultDialer(sockPath),
		StatusWriter: &oscBuf,
		Now:          func() time.Time { return now },
	})
	defer m.cleanup()

	// Connect over real Unix socket -> SubscribeEvents + SnapshotGet.
	m, waitCmd := updateModel(t, m, m.Init()())
	if m.connState != ConnConnected {
		t.Fatalf("expected connected over real Unix socket, got %s (err=%s)", m.connState, m.lastConnErr)
	}
	if len(m.allNeedsYouRows()) != 1 {
		t.Fatalf("expected 1 needs_you row from live ipc server, got %d", len(m.allNeedsYouRows()))
	}

	// Publish a real-time item.updated event resolving the Needs You item.
	resolved := snap.Items[0]
	resolved.Status = store.ItemStatusWorking
	resolved.NeedsYouKind = ""
	if _, err := hub.Publish(ipc.EventItemUpdated, resolved); err != nil {
		t.Fatalf("hub.Publish: %v", err)
	}

	evMsg := waitCmd()
	m, _ = updateModel(t, m, evMsg)
	if len(m.allNeedsYouRows()) != 0 {
		t.Fatalf("expected live item.updated event to clear needs_you, got %d", len(m.allNeedsYouRows()))
	}
	if !strings.Contains(oscBuf.String(), "state=clear:id=needs-you") {
		t.Fatalf("expected OSC 7501 needs-you clear after live event, got %q", oscBuf.String())
	}
}

type fakeDashboardService struct {
	snap *ipc.SnapshotResult
}

func (f *fakeDashboardService) SnapshotGet(ctx context.Context, p ipc.SnapshotParams) (*ipc.SnapshotResult, error) {
	return f.snap, nil
}
func (f *fakeDashboardService) ItemDecide(ctx context.Context, p ipc.ItemDecideParams) (*ipc.ItemDecideResult, error) {
	return &ipc.ItemDecideResult{}, nil
}
func (f *fakeDashboardService) DispatchStepIn(ctx context.Context, p ipc.DispatchStepInParams) (*ipc.DispatchStepInResult, error) {
	return &ipc.DispatchStepInResult{DispatchID: p.DispatchID, State: store.DispatchStateHandedToHuman}, nil
}
func (f *fakeDashboardService) DispatchHandBack(ctx context.Context, p ipc.DispatchHandBackParams) (*ipc.DispatchHandBackResult, error) {
	return &ipc.DispatchHandBackResult{}, nil
}
func (f *fakeDashboardService) DispatchOpenLeaf(ctx context.Context, p ipc.DispatchOpenLeafParams) (*ipc.DispatchOpenLeafResult, error) {
	return &ipc.DispatchOpenLeafResult{Mode: p.Mode, Verdict: "approved"}, nil
}

func TestOrchestratorContractToolCallMetricsQueuedSlotsAndSnooze(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 30, 0, 0, time.UTC)
	snap := sampleSnapshot(now)

	// Add 2 queued dispatches -> 2 running + 2 queued = 4 visible workers, but activeSlots must stay 2/4!
	snap.Dispatches = append(snap.Dispatches,
		store.Dispatch{
			ID: "dsp_q1", ItemID: "it_work", SpaceID: "sp_auth",
			Role: store.DispatchRoleWorker, Model: "gemini-4-carbon", ThoughtLevel: store.ThoughtLevelLow,
			State: store.DispatchStateQueued, Goal: "Queued task 1", UpdatedAt: now,
		},
		store.Dispatch{
			ID: "dsp_q2", ItemID: "it_work", SpaceID: "sp_auth",
			Role: store.DispatchRoleWorker, Model: "gemini-4-carbon", ThoughtLevel: store.ThoughtLevelLow,
			State: store.DispatchStateQueued, Goal: "Queued task 2", UpdatedAt: now,
		},
	)
	// Add a snoozed Needs You item (snoozed until now+20m) and an expired snooze (now-5m).
	futureSnooze := now.Add(20 * time.Minute)
	pastSnooze := now.Add(-5 * time.Minute)
	snap.Items = append(snap.Items,
		store.Item{
			ID: "it_snoozed", SpaceID: "sp_ci", Title: "Snoozed question",
			Status: store.ItemStatusNeedsYou, NeedsYouKind: store.NeedsYouQuestion,
			SnoozedUntil: &futureSnooze, UpdatedAt: now,
		},
		store.Item{
			ID: "it_unsnoozed", SpaceID: "sp_ci", Title: "Expired snooze question",
			Status: store.ItemStatusNeedsYou, NeedsYouKind: store.NeedsYouQuestion,
			SnoozedUntil: &pastSnooze, UpdatedAt: now.Add(-1 * time.Second),
		},
	)

	client := newMockIPCClient(snap)
	var oscBuf bytes.Buffer
	m := NewModel(Config{
		HostLabel:    "Mac mini",
		StatusWriter: &oscBuf,
		Now:          func() time.Time { return now },
		Dial:         func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})

	// 1. Queued dispatches are shown in ACTIVE WORKERS (4 total), but header slot count is 2/4.
	if m.activeSlots != 2 {
		t.Fatalf("expected activeSlots=2 (excluding queued), got %d", m.activeSlots)
	}
	if len(m.allActiveWorkerRows()) != 4 {
		t.Fatalf("expected 4 visible worker rows (2 running + 2 queued), got %d", len(m.allActiveWorkerRows()))
	}
	view := m.View()
	if !strings.Contains(view, "[Workers 2/4]") {
		t.Fatalf("expected [Workers 2/4] in header, got:\n%s", view)
	}

	// 2. Snoozed item is hidden from Needs You & OSC 7501 count, while expired snooze is shown.
	ny := m.allNeedsYouRows()
	if len(ny) != 2 {
		t.Fatalf("expected 2 non-snoozed needs_you rows, got %d", len(ny))
	}
	if strings.Contains(view, "Snoozed question") {
		t.Fatalf("snoozed item must not appear in view:\n%s", view)
	}
	if !strings.Contains(view, "Expired snooze question") {
		t.Fatalf("expired snooze item should appear in view:\n%s", view)
	}
	// Snooze all items in sp_ci -> spaceHasNeedsYou("sp_ci") becomes false.
	snap.Items[len(snap.Items)-1].SnoozedUntil = &futureSnooze
	m.applySnapshot(snap)
	if m.spaceHasNeedsYou("sp_ci") {
		t.Fatal("expected spaceHasNeedsYou=false when all needs_you items in space are snoozed")
	}

	// 3. Orchestrator tool_call payload format (title priority, fallback to name).
	tcWithTitle, _ := json.Marshal(map[string]any{
		"dispatch_id": "dsp_c3d4",
		"item_id":     "it_work",
		"update_type": "tool_call",
		"tool_call": map[string]any{
			"name":   "run_command",
			"title":  "go test ./internal/tui/...",
			"status": "running",
		},
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 10, Type: ipc.EventDispatchUpdated, Data: tcWithTitle},
	})
	if m.workerMeta["dsp_c3d4"].Step != "go test ./internal/tui/..." {
		t.Fatalf("expected tool_call.title as step, got %q", m.workerMeta["dsp_c3d4"].Step)
	}

	tcNameOnly, _ := json.Marshal(map[string]any{
		"dispatch_id": "dsp_e5f6",
		"update_type": "tool_call_update",
		"tool_call": map[string]any{
			"name":   "read_file",
			"status": "completed",
		},
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 11, Type: ipc.EventDispatchUpdated, Data: tcNameOnly},
	})
	if m.workerMeta["dsp_e5f6"].Step != "read_file" {
		t.Fatalf("expected tool_call.name fallback as step, got %q", m.workerMeta["dsp_e5f6"].Step)
	}

	// 4. Lightweight EventMetricsUpdated ({"dispatch_id": ...}) triggers silent snapshot refresh.
	updatedSnap := sampleSnapshot(now)
	updatedSnap.TodayMetrics = &store.DailyMetricsSummary{
		Date:               "2026-12-23",
		HumanInterruptions: 3,
		TotalTokens:        99500,
	}
	client.mu.Lock()
	client.snapshot = updatedSnap
	client.mu.Unlock()

	var batchCmd tea.Cmd
	m, batchCmd = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{
			Seq:  12,
			Type: ipc.EventMetricsUpdated,
			Data: json.RawMessage(`{"dispatch_id":"dsp_c3d4"}`),
		},
	})
	if batchCmd == nil {
		t.Fatal("expected refresh command on lightweight metrics.updated event")
	}
	// Execute batch commands and feed snapshotRefreshedMsg back into Update.
	// Note: batchCmd contains waitEventCmd (blocks until event/close) + refreshSnapshotSilentCmd;
	// verify applyEvent directly returns the silent refresh cmd cleanly.
	refreshCmd := m.applyEvent(ipc.Event{
		Seq:  13,
		Type: ipc.EventMetricsUpdated,
		Data: json.RawMessage(`{"dispatch_id":"dsp_c3d4"}`),
	})
	if refreshCmd == nil {
		t.Fatal("expected applyEvent to return silent snapshot refresh cmd")
	}
	refMsg := refreshCmd()
	m, _ = updateModel(t, m, refMsg)
	if m.todayMetrics == nil || m.todayMetrics.HumanInterruptions != 3 || m.todayMetrics.TotalTokens != 99500 {
		t.Fatalf("expected metrics refreshed to 3 ints / 99500 tok, got %+v", m.todayMetrics)
	}
	if !strings.Contains(m.View(), "[Today: 3 ints · 99.5k tok]") {
		t.Fatalf("expected refreshed metrics in header, got:\n%s", m.View())
	}
	if m.statusBanner == "Snapshot refreshed" {
		t.Fatal("silent metrics refresh should not spam status banner")
	}
}

func TestKeymapSingleSourceOfTruthAndNoDrift(t *testing.T) {
	bindings := BoardKeyBindings()
	if len(bindings) == 0 {
		t.Fatal("BoardKeyBindings must not be empty")
	}

	seenKeys := make(map[string]KeyAction)
	seenActions := make(map[KeyAction]bool)

	for _, b := range bindings {
		if b.Action <= ActionUnknown || b.Action >= actionSentinel {
			t.Fatalf("invalid KeyAction %d in binding %+v", b.Action, b)
		}
		if seenActions[b.Action] {
			t.Fatalf("duplicate KeyAction %d in BoardKeyBindings", b.Action)
		}
		seenActions[b.Action] = true

		if len(b.Keys) == 0 {
			t.Fatalf("binding for action %d has empty Keys", b.Action)
		}
		if strings.TrimSpace(b.KeyLabel) == "" {
			t.Fatalf("binding for action %d has empty KeyLabel", b.Action)
		}
		if strings.TrimSpace(b.Description) == "" {
			t.Fatalf("binding for action %d has empty Description", b.Action)
		}
		if b.Group == "" {
			t.Fatalf("binding for action %d has empty Group", b.Action)
		}

		// Ensure every group is listed in KeyGroupOrder.
		groupListed := false
		for _, g := range KeyGroupOrder {
			if g == b.Group {
				groupListed = true
				break
			}
		}
		if !groupListed {
			t.Fatalf("binding group %q is not present in KeyGroupOrder", b.Group)
		}

		// Ensure no conflicting key tokens and O(1) lookup matches every key.
		for _, k := range b.Keys {
			if prev, dup := seenKeys[k]; dup {
				t.Fatalf("key %q conflicts between actions %d and %d", k, prev, b.Action)
			}
			seenKeys[k] = b.Action
			got, ok := lookupKeyAction(k)
			if !ok || got != b.Action {
				t.Fatalf("lookupKeyAction(%q) = (%d, %v), want (%d, true)", k, got, ok, b.Action)
			}
		}

		// Footer-enabled entries must have a non-empty label.
		if b.ShowInWideFooter && strings.TrimSpace(b.ShortLabel) == "" {
			t.Fatalf("wide footer binding %+v has empty ShortLabel", b)
		}
		if b.ShowInNarrowFooter && strings.TrimSpace(b.ShortLabel) == "" && strings.TrimSpace(b.NarrowLabel) == "" {
			t.Fatalf("narrow footer binding %+v has empty label", b)
		}
	}

	// Every KeyAction enum constant must have a registered binding AND be handled by dispatchKeyAction.
	for act := ActionUnknown + 1; act < actionSentinel; act++ {
		if !seenActions[act] {
			t.Fatalf("KeyAction %d is missing from BoardKeyBindings()", act)
		}
	}

	// Smoke-dispatch every registered action through Model.handleKey via its primary key
	// to verify no registered key panics or falls through unhandled.
	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	for _, b := range bindings {
		client := newMockIPCClient(sampleSnapshot(now))
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})
		if b.Action == ActionConfirmSpace {
			m.focus = FocusSpaces
		}
		if b.Action == ActionMoveUp || b.Action == ActionJumpTop {
			m.rowCursor = 1
		}
		if b.Action == ActionPrevSpace {
			m.spaceCursor = 1
			m.syncSelectedSpace()
		}

		keyMsg := parseTestKeyMsg(b.Keys[0])
		nm, cmd := updateModel(t, m, keyMsg)
		switch b.Action {
		case ActionToggleHelp:
			if !nm.showHelp {
				t.Fatalf("key %q did not open help", b.Keys[0])
			}
		case ActionQuit:
			if !nm.quitting || cmd == nil {
				t.Fatalf("key %q did not quit", b.Keys[0])
			}
		case ActionApprove, ActionDeny, ActionOpenLeaf, ActionStepIn, ActionHandBack, ActionRefresh:
			if cmd == nil {
				t.Fatalf("key %q (action %d) produced nil cmd", b.Keys[0], b.Action)
			}
		case ActionFocusNext, ActionFocusPrev:
			if nm.focus == m.focus {
				t.Fatalf("key %q (action %d) did not change focus", b.Keys[0], b.Action)
			}
		case ActionMoveDown, ActionMoveUp, ActionJumpTop, ActionJumpBottom:
			if nm.rowCursor == m.rowCursor && len(m.visibleRows()) > 1 {
				t.Fatalf("key %q (action %d) did not move rowCursor", b.Keys[0], b.Action)
			}
		case ActionNextSpace, ActionPrevSpace:
			if nm.spaceCursor == m.spaceCursor {
				t.Fatalf("key %q (action %d) did not move spaceCursor", b.Keys[0], b.Action)
			}
		case ActionConfirmSpace:
			if nm.focus != FocusBoard {
				t.Fatalf("key %q (action %d) did not focus board", b.Keys[0], b.Action)
			}
		}
	}
}

func TestHelpOverlayToggleInterceptionAndFooterSync(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	client := newMockIPCClient(snap)

	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())

	// 1. Wide and narrow footers are dynamically derived from registry and include [?] Help.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})
	wideView := m.View()
	if !strings.Contains(wideView, "[?] Help") {
		t.Fatalf("wide footer missing [?] Help:\n%s", wideView)
	}
	if !strings.Contains(wideView, formatFooterFromBindings(false)) {
		t.Fatalf("wide footer drifted from registry %q", formatFooterFromBindings(false))
	}

	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 72, Height: 34})
	narrowView := m.View()
	if !strings.Contains(narrowView, "[?] Help") {
		t.Fatalf("narrow footer missing [?] Help:\n%s", narrowView)
	}
	if !strings.Contains(narrowView, formatFooterFitWidth(true, 70)) {
		t.Fatalf("narrow footer drifted from registry %q", formatFooterFitWidth(true, 70))
	}
	if strings.Contains(narrowView, "[[/]]") {
		t.Fatalf("narrow footer must not double-bracket space switch key:\n%s", narrowView)
	}

	// Switch back to wide screen, move cursor to row 1 and focus Spaces to verify state restoration.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyTab})
	savedRow := m.rowCursor
	savedFocus := m.focus

	// 2. Press '?' to open help panel; assert EVERY registered binding's KeyLabel & Description renders.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if !m.showHelp {
		t.Fatal("expected showHelp=true after pressing '?'")
	}
	helpWide := m.View()
	if !strings.Contains(helpWide, "Press ? or Esc to close") {
		t.Fatalf("help panel missing close hint:\n%s", helpWide)
	}
	for _, g := range KeyGroupOrder {
		if !strings.Contains(helpWide, strings.ToUpper(string(g))) {
			t.Errorf("help panel missing group heading %q", g)
		}
	}
	for _, b := range BoardKeyBindings() {
		if !strings.Contains(helpWide, b.KeyLabel) {
			t.Errorf("help panel missing KeyLabel %q for action %d", b.KeyLabel, b.Action)
		}
		if !strings.Contains(helpWide, b.Description) {
			t.Errorf("help panel missing Description %q for action %d", b.Description, b.Action)
		}
	}
	// Ensure no Rex global shortcuts leaked into the panel-only help overlay.
	for _, forbidden := range []string{"alt+cmd+b", "alt+cmd+g", "alt+cmd+t", "rex_bots_inbox"} {
		if strings.Contains(helpWide, forbidden) {
			t.Errorf("panel help must not include external Rex global shortcut %q", forbidden)
		}
	}

	// 3. While help is open, business keys a/d/l/s/h/r MUST be intercepted with zero IPC calls.
	for _, r := range []rune{'a', 'd', 'l', 's', 'h', 'r'} {
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		if cmd != nil {
			t.Fatalf("key %q triggered cmd while help overlay was open", string(r))
		}
	}
	client.mu.Lock()
	if len(client.decideCalls) != 0 || len(client.stepInCalls) != 0 || len(client.handBackCall) != 0 || len(client.leafCalls) != 0 {
		client.mu.Unlock()
		t.Fatal("business IPC actions were invoked while help overlay was open")
	}
	client.mu.Unlock()

	// 4. Short narrow viewport supports scrolling via j/k without clipping descriptions.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 52, Height: 14})
	if m.maxHelpScroll() == 0 {
		t.Fatal("expected scrollable help on short 52x14 viewport")
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if m.helpScroll != 1 {
		t.Fatalf("expected helpScroll=1 after pressing j, got %d", m.helpScroll)
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if m.helpScroll != 0 {
		t.Fatalf("expected helpScroll=0 after pressing k, got %d", m.helpScroll)
	}

	// 5. Esc closes help and restores original selection & focus (restore wide width first).
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	m.focus = savedFocus
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.showHelp {
		t.Fatal("expected Esc to close help")
	}
	if m.rowCursor != savedRow || m.focus != savedFocus {
		t.Fatalf("expected cursor=%d focus=%d restored after Esc, got cursor=%d focus=%d",
			savedRow, savedFocus, m.rowCursor, m.focus)
	}

	// 6. '?' toggles open and '?' toggles closed again; 'q' still quits while help is open.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if !m.showHelp {
		t.Fatal("expected '?' to reopen help")
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if m.showHelp {
		t.Fatal("expected second '?' to close help")
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	var quitCmd tea.Cmd
	m, quitCmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if !m.quitting || quitCmd == nil {
		t.Fatal("expected 'q' to quit even while help overlay is open")
	}
}

func parseTestKeyMsg(token string) tea.KeyMsg {
	switch token {
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		return tea.KeyMsg{Type: tea.KeyShiftTab}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "home":
		return tea.KeyMsg{Type: tea.KeyHome}
	case "end":
		return tea.KeyMsg{Type: tea.KeyEnd}
	case "ctrl+c":
		return tea.KeyMsg{Type: tea.KeyCtrlC}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(token)}
	}
}
