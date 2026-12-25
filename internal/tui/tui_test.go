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
	"github.com/charmbracelet/lipgloss"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

type mockIPCClient struct {
	mu            sync.Mutex
	snapshot      *ipc.SnapshotResult
	snapshotErr   error
	subErr        error
	events        chan ipc.Event
	done          chan struct{}
	closed        bool
	decideCalls   []ipc.ItemDecideParams
	mergeCalls    []ipc.ItemMergeParams
	prCalls       []ipc.ItemCreatePRParams
	reworkCalls   []ipc.DispatchReworkParams
	stepInCalls   []string
	handBackCall  []ipc.DispatchHandBackParams
	leafCalls     []ipc.DispatchOpenLeafParams
	progressCalls []ipc.DispatchProgressParams
	progressRes   map[string]*ipc.DispatchProgressResult
	progressErr   error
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
	res := &ipc.ItemDecideResult{}
	if p.RememberRule {
		res.Rule = &store.PermissionRule{
			ID:      "rule_1",
			Scope:   store.RuleScopeSpace,
			Pattern: "npm:ci",
		}
	}
	return res, nil
}

func (c *mockIPCClient) ItemMerge(ctx context.Context, p ipc.ItemMergeParams) (*ipc.ItemMergeResult, error) {
	c.mu.Lock()
	c.mergeCalls = append(c.mergeCalls, p)
	c.mu.Unlock()
	return &ipc.ItemMergeResult{
		DispatchID:   p.DispatchID,
		TargetBranch: "main",
		SourceBranch: "rexbots/feature-1",
		MergeCommit:  "abc1234567890",
		CleanedUp:    true,
	}, nil
}

func (c *mockIPCClient) ItemCreatePR(ctx context.Context, p ipc.ItemCreatePRParams) (*ipc.ItemCreatePRResult, error) {
	c.mu.Lock()
	c.prCalls = append(c.prCalls, p)
	c.mu.Unlock()
	return &ipc.ItemCreatePRResult{
		DispatchID: p.DispatchID,
		Branch:     "rexbots/feature-1",
		PRURL:      "https://github.com/example/repo/pull/42",
	}, nil
}

func (c *mockIPCClient) DispatchRework(ctx context.Context, p ipc.DispatchReworkParams) (*store.Dispatch, error) {
	c.mu.Lock()
	c.reworkCalls = append(c.reworkCalls, p)
	c.mu.Unlock()
	return &store.Dispatch{ID: "dsp_rework_1", State: store.DispatchStateQueued}, nil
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

func (c *mockIPCClient) DispatchProgress(ctx context.Context, p ipc.DispatchProgressParams) (*ipc.DispatchProgressResult, error) {
	c.mu.Lock()
	c.progressCalls = append(c.progressCalls, p)
	err := c.progressErr
	var res *ipc.DispatchProgressResult
	if c.progressRes != nil {
		res = c.progressRes[p.DispatchID]
	}
	snap := c.snapshot
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if res != nil {
		return res, nil
	}
	var disp *store.Dispatch
	if snap != nil {
		for i := range snap.Dispatches {
			if snap.Dispatches[i].ID == p.DispatchID {
				dCopy := snap.Dispatches[i]
				disp = &dCopy
				break
			}
		}
	}
	return &ipc.DispatchProgressResult{
		Dispatch: disp,
		Events:   []ipc.DispatchProgressEvent{},
	}, nil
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
		"[●●○○ Workers 2/4]",
		"[Needs You: 1]",
		"[Today: 2 ints · 42k tok]",
		"SPACES",
		"* all (3)",
		"auth-refactor",
		"ci-flaky-fix",
		"PERMISSION  dsp_a1b2 · auth-refactor · (12s ago)",
		"run_command: git push origin rexbots/auth-a1b2",
		"Reason: irreversible remote git write",
		"WORKING  dsp_c3d4 · auth-refactor · [wt] · gemini-4-carbon (high)",
		"REVIEWING  dsp_e5f6 · ci-flaky-fix · reviewer (locked)",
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

	m, _ = updateModel(t, m, m.Init()())
	// Note: connectedMsg returns tea.Batch(waitEventCmd, elapsedTickCmd) when active dispatches exist.
	// To keep TestReconnectFlowAfterDisconnectAndFailure deterministic, test waitEventCmd directly.
	if m.connState != ConnConnected {
		t.Fatalf("expected connected, got %s", m.connState)
	}

	// 2. Drop client1 stream -> waitEventCmd yields ipcDisconnectedMsg.
	client1.dropStream()
	discMsg := waitEventCmd(client1)()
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
	m, _ = updateModel(t, m, m.Init()())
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

	evMsg := waitEventCmd(m.client)()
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
func (f *fakeDashboardService) DispatchProgress(ctx context.Context, p ipc.DispatchProgressParams) (*ipc.DispatchProgressResult, error) {
	var disp *store.Dispatch
	if f.snap != nil {
		for i := range f.snap.Dispatches {
			if f.snap.Dispatches[i].ID == p.DispatchID {
				dCopy := f.snap.Dispatches[i]
				disp = &dCopy
				break
			}
		}
	}
	return &ipc.DispatchProgressResult{
		Dispatch: disp,
		Events:   []ipc.DispatchProgressEvent{},
	}, nil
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
	if !strings.Contains(view, "[●●○○ Workers 2/4]") {
		t.Fatalf("expected [●●○○ Workers 2/4] in header, got:\n%s", view)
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
		snap := sampleSnapshot(now)
		if b.Action == ActionApproveSimilar {
			// Use a safe rememberable command (npm ci) with an attached worktree dispatch.
			snap.PendingPermissions[0].ToolTitle = "npm ci"
			snap.PendingPermissions[0].ToolArgsJSON = `{"CommandLine":"npm ci"}`
			snap.PendingPermissions[0].AutoReviewJSON = `{"reason":"requires package install approval"}`
			snap.Dispatches = append(snap.Dispatches, store.Dispatch{
				ID:           "dsp_a1b2",
				ItemID:       "it_perm",
				SpaceID:      "sp_auth",
				Role:         store.DispatchRoleWorker,
				State:        store.DispatchStateBlockedPerm,
				WorktreePath: "/tmp/wt/auth",
				UpdatedAt:    now,
			})
		}
		if b.Action == ActionMerge || b.Action == ActionCreatePR || b.Action == ActionRework {
			snap.Items = append([]store.Item{{
				ID:               "it_ready_smoke",
				SpaceID:          "sp_auth",
				Title:            "Ready feature",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouCodeReview,
				DeliveryState:    store.DeliveryStateReady,
				ActiveDispatchID: "dsp_c3d4",
				UpdatedAt:        now,
			}}, snap.Items...)
		}
		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
			OpenChief: func(ctx context.Context) (string, error) { return "Chief pane ready", nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})
		if b.Action == ActionConfirmSpace {
			m.focus = FocusSpaces
		}
		if b.Action == ActionMerge || b.Action == ActionCreatePR || b.Action == ActionRework {
			// Select the READY row (comes right after the 1 NEEDS YOU row).
			m.rowCursor = 1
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
		case ActionTogglePlanned:
			if !nm.plannedExpanded {
				t.Fatalf("key %q did not toggle plannedExpanded", b.Keys[0])
			}
		case ActionQuit:
			if !nm.quitting || cmd == nil {
				t.Fatalf("key %q did not quit", b.Keys[0])
			}
		case ActionApprove, ActionApproveSimilar, ActionDeny, ActionOpenLeaf, ActionMerge, ActionCreatePR, ActionRework, ActionStepIn, ActionHandBack, ActionOpenChief, ActionRefresh:
			if cmd == nil {
				t.Fatalf("key %q (action %d) produced nil cmd (banner=%q)", b.Keys[0], b.Action, nm.statusBanner)
			}
		case ActionToggleMouse:
			if !nm.mousePassthrough || cmd == nil {
				t.Fatalf("key %q (action %d) did not toggle mousePassthrough", b.Keys[0], b.Action)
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

	// 1. Wide and narrow footers are dynamically derived from registry and include [?] Help & [c] Chief.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 140, Height: 34})
	wideView := m.View()
	if !strings.Contains(wideView, "[?] Help") || !strings.Contains(wideView, "[c] Chief") {
		t.Fatalf("wide footer missing [?] Help or [c] Chief:\n%s", wideView)
	}
	if !strings.Contains(wideView, formatFooterFitWidth(false, 138)) {
		t.Fatalf("wide footer drifted from registry %q", formatFooterFitWidth(false, 138))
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

	// 3. While help is open, business keys MUST be intercepted with zero IPC/callback calls.
	for _, r := range []rune{'a', 'A', 'd', 'l', 'm', 'p', 'w', 's', 'h', 'c', 'r', 'P', 'M'} {
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		if cmd != nil {
			t.Fatalf("key %q triggered cmd while help overlay was open", string(r))
		}
	}
	client.mu.Lock()
	if len(client.decideCalls) != 0 || len(client.mergeCalls) != 0 || len(client.prCalls) != 0 ||
		len(client.reworkCalls) != 0 || len(client.stepInCalls) != 0 || len(client.handBackCall) != 0 || len(client.leafCalls) != 0 {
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

func TestOpenChiefKeyCallbackFallbackAndHelpInterception(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)

	t.Run("invokes_callback_and_updates_banner", func(t *testing.T) {
		client := newMockIPCClient(sampleSnapshot(now))
		called := 0
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
			OpenChief: func(ctx context.Context) (string, error) {
				called++
				return "Focused Chief pane", nil
			},
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 140, Height: 34})
		if !strings.Contains(m.View(), "[c] Chief") {
			t.Fatalf("wide footer missing [c] Chief:\n%s", m.View())
		}

		// Opening help intercepts 'c' without invoking callback.
		m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
		if cmd != nil || called != 0 {
			t.Fatalf("expected 'c' intercepted while help open, cmd=%v called=%d", cmd != nil, called)
		}
		m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})

		// Normal mode: pressing 'c' invokes OpenChief callback.
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
		if cmd == nil {
			t.Fatal("expected command from 'c'")
		}
		m, _ = updateModel(t, m, cmd())
		if called != 1 {
			t.Fatalf("expected OpenChief called once, got %d", called)
		}
		if m.statusBanner != "Focused Chief pane" || m.bannerIsErr {
			t.Fatalf("unexpected banner: %q (err=%v)", m.statusBanner, m.bannerIsErr)
		}
	})

	t.Run("error_callback_sets_error_banner", func(t *testing.T) {
		client := newMockIPCClient(sampleSnapshot(now))
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
			OpenChief: func(ctx context.Context) (string, error) {
				return "", errors.New("rex offline")
			},
		})
		m, _ = updateModel(t, m, m.Init()())
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
		if cmd == nil {
			t.Fatal("expected command from 'c'")
		}
		m, _ = updateModel(t, m, cmd())
		if !m.bannerIsErr || !strings.Contains(m.statusBanner, "rex offline") {
			t.Fatalf("expected error banner containing 'rex offline', got %q (err=%v)", m.statusBanner, m.bannerIsErr)
		}
	})

	t.Run("nil_callback_shows_friendly_hint", func(t *testing.T) {
		client := newMockIPCClient(sampleSnapshot(now))
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
		if cmd != nil {
			t.Fatal("expected nil cmd when OpenChief callback is not configured")
		}
		want := "Run 'rex-bots up' or 'rex-bots chief' to open Chief"
		if m.statusBanner != want || m.bannerIsErr {
			t.Fatalf("expected friendly banner %q, got %q (err=%v)", want, m.statusBanner, m.bannerIsErr)
		}
	})
}

func TestSchemeB_EnhancedWorkerRowsElapsedStepNumberAndPathSanitization(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 15, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	// Worker 1 started 3m07s ago; Reviewer started 1h05m ago.
	snap.Dispatches[0].CreatedAt = now.Add(-(3*time.Minute + 7*time.Second))
	snap.Dispatches[1].CreatedAt = now.Add(-(1*time.Hour + 5*time.Minute))

	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 32})

	// Push live event with step_count + dirty legacy relative path in tool_call.
	dirtyEv, _ := json.Marshal(map[string]any{
		"dispatch_id": "dsp_c3d4",
		"step_count":  7,
		"tool_call": map[string]any{
			"name":  "read_file",
			"title": "read_file ../../../../../.gemini/antigravity-cli/mcp/slxp/loop_pull_diff.json",
		},
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 5, Type: ipc.EventDispatchUpdated, Data: dirtyEv},
	})

	wide := m.View()
	for _, want := range []string{
		"WORKING  dsp_c3d4 · auth-refactor · [wt] · gemini-4-carbon (high) · 03:07",
		"Step #7 · read_file loop_pull_diff.json",
		"REVIEWING  dsp_e5f6 · ci-flaky-fix · reviewer (locked) · 1h05m",
	} {
		if !strings.Contains(wide, want) {
			t.Errorf("wide view missing %q\n--- VIEW ---\n%s", want, wide)
		}
	}
	if strings.Contains(wide, "../../../../../") {
		t.Errorf("raw traversal path leaked into wide view:\n%s", wide)
	}

	// Narrow viewport (<86 cols) still preserves elapsed suffix visibly.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 62, Height: 32})
	narrow := m.View()
	if !strings.Contains(narrow, "· 03:07") {
		t.Errorf("narrow view dropped elapsed suffix:\n%s", narrow)
	}
	if !strings.Contains(narrow, "Step #7 ·") {
		t.Errorf("narrow view missing Step #7 prefix:\n%s", narrow)
	}

	// Advancing clock + elapsedTickMsg keeps ticking while active dispatches exist.
	now = now.Add(5 * time.Second)
	var tickCmd tea.Cmd
	m, tickCmd = updateModel(t, m, elapsedTickMsg{})
	if tickCmd == nil {
		t.Fatal("expected next elapsedTickCmd while active dispatch exists")
	}
	if !strings.Contains(m.View(), "· 03:12") {
		t.Errorf("expected elapsed time updated to 03:12:\n%s", m.View())
	}
}

func TestSchemeA_InBoardProgressDetailViewLiveStreamScrollAndExit(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 20, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Dispatches[0].CreatedAt = now.Add(-2 * time.Minute)
	snap.Dispatches[0].DoneWhen = "All auth unit tests pass"

	client := newMockIPCClient(snap)
	t1 := now.Add(-90 * time.Second)
	t2 := now.Add(-60 * time.Second)
	t3 := now.Add(-30 * time.Second)
	client.progressRes = map[string]*ipc.DispatchProgressResult{
		"dsp_c3d4": {
			Dispatch:  &snap.Dispatches[0],
			StepCount: 2,
			DiffStat:  "2 files changed, 45 insertions(+), 8 deletions(-)",
			Events: []ipc.DispatchProgressEvent{
				{Seq: 1, Timestamp: t1, DispatchID: "dsp_c3d4", Kind: "state", Title: "Worker started", Status: "in_progress"},
				{Seq: 2, Timestamp: t2, DispatchID: "dsp_c3d4", Kind: "tool_call", Title: "read_file: internal/auth/token.go", Status: "completed"},
				{Seq: 3, Timestamp: t3, DispatchID: "dsp_c3d4", Kind: "agent_message", Title: "Inspecting refresh flow", Status: "in_progress", Detail: "Inspecting refresh flow and token rotation"},
			},
		},
	}

	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})

	// Move from row 0 (Needs You) to row 1 (Worker dsp_c3d4) and press Enter.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	var loadCmd tea.Cmd
	m, loadCmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.viewMode != ViewDetail || m.detailDispatchID != "dsp_c3d4" || !m.detailFollow || loadCmd == nil {
		t.Fatalf("expected ViewDetail loading for dsp_c3d4, got mode=%d id=%q follow=%v cmd=%v",
			m.viewMode, m.detailDispatchID, m.detailFollow, loadCmd != nil)
	}

	// Deliver RPC response.
	m, _ = updateModel(t, m, loadCmd())
	if m.detailLoading || len(m.detailEvents) != 3 {
		t.Fatalf("expected 3 loaded progress events, loading=%v len=%d", m.detailLoading, len(m.detailEvents))
	}

	detailView := m.View()
	for _, want := range []string{
		"dsp_c3d4",
		"auth-refactor",
		"gemini-4-carbon (high)",
		"Elapsed: 02:00",
		"Steps: 2",
		"Goal: Running go test ./internal/auth/...",
		"Done when: All auth unit tests pass",
		"Worktree: /tmp/wt/auth",
		"Diff: 2 files changed, 45 insertions(+), 8 deletions(-)",
		"Worker started",
		"read_file: internal/auth/token.go",
		"Inspecting refresh flow and token rotation",
	} {
		if !strings.Contains(detailView, want) {
			t.Errorf("detail view missing %q\n--- DETAIL VIEW ---\n%s", want, detailView)
		}
	}

	// Live coalescing update for existing agent_message Seq=3 replaces tail in place.
	coalescedPayload, _ := json.Marshal(map[string]any{
		"dispatch_id": "dsp_c3d4",
		"step_count":  2,
		"progress_event": ipc.DispatchProgressEvent{
			Seq:        3,
			Timestamp:  now.Add(-10 * time.Second),
			DispatchID: "dsp_c3d4",
			Kind:       "agent_message",
			Title:      "Inspecting refresh flow",
			Status:     "in_progress",
			Detail:     "Inspecting refresh flow — writing unit tests now",
		},
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 20, Type: ipc.EventDispatchUpdated, Data: coalescedPayload},
	})
	if len(m.detailEvents) != 3 {
		t.Fatalf("coalesced agent_message Seq=3 should replace in place, got len=%d", len(m.detailEvents))
	}
	if !strings.Contains(m.View(), "writing unit tests now") {
		t.Fatalf("expected updated coalesced detail in view:\n%s", m.View())
	}

	// Live new tool_call Seq=4 appends and increments step_count to 3.
	newStepPayload, _ := json.Marshal(map[string]any{
		"dispatch_id": "dsp_c3d4",
		"step_count":  3,
		"progress_event": ipc.DispatchProgressEvent{
			Seq:        4,
			Timestamp:  now,
			DispatchID: "dsp_c3d4",
			Kind:       "tool_call",
			Title:      "run_command: go test ./internal/auth/...",
			Status:     "in_progress",
		},
	})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 21, Type: ipc.EventDispatchUpdated, Data: newStepPayload},
	})
	if len(m.detailEvents) != 4 || m.detailData.StepCount != 3 {
		t.Fatalf("expected 4 events and StepCount=3, got len=%d steps=%d", len(m.detailEvents), m.detailData.StepCount)
	}

	// Add enough events to exercise scrolling (g / j / k / G) on a short narrow viewport.
	for seq := int64(5); seq <= 25; seq++ {
		p, _ := json.Marshal(map[string]any{
			"dispatch_id": "dsp_c3d4",
			"step_count":  int(seq),
			"progress_event": ipc.DispatchProgressEvent{
				Seq:        seq,
				Timestamp:  now,
				DispatchID: "dsp_c3d4",
				Kind:       "tool_call",
				Title:      "step " + string(rune('A'+(seq%26))),
				Status:     "completed",
			},
		})
		m, _ = updateModel(t, m, ipcEventMsg{
			event: ipc.Event{Seq: uint64(20 + seq), Type: ipc.EventDispatchUpdated, Data: p},
		})
	}
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 64, Height: 18})
	if m.maxDetailScroll() <= 0 {
		t.Fatalf("expected scrollable detail timeline on 64x18 viewport")
	}

	// 'g' jumps to top and pauses follow.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	if m.detailScroll != 0 || m.detailFollow {
		t.Fatalf("expected scroll=0 follow=false after 'g', got scroll=%d follow=%v", m.detailScroll, m.detailFollow)
	}
	// 'j' scrolls down 1, 'k' scrolls back up 1.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if m.detailScroll != 1 {
		t.Fatalf("expected scroll=1 after 'j', got %d", m.detailScroll)
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	if m.detailScroll != 0 {
		t.Fatalf("expected scroll=0 after 'k', got %d", m.detailScroll)
	}
	// 'G' jumps to bottom and re-enables follow.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	if !m.detailFollow || m.detailScroll != m.maxDetailScroll() {
		t.Fatalf("expected follow=true at bottom after 'G', got follow=%v scroll=%d max=%d",
			m.detailFollow, m.detailScroll, m.maxDetailScroll())
	}

	// '?' opens help from DetailView and Esc returns to DetailView (not Board).
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if m.viewMode != ViewHelp || !m.showHelp {
		t.Fatalf("expected ViewHelp from DetailView, got mode=%d showHelp=%v", m.viewMode, m.showHelp)
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.viewMode != ViewDetail || m.showHelp {
		t.Fatalf("expected Esc from help to restore ViewDetail, got mode=%d showHelp=%v", m.viewMode, m.showHelp)
	}

	// Esc from ViewDetail returns cleanly to ViewBoard without any StepIn/HandBack/Decide interruption.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.viewMode != ViewBoard || m.detailDispatchID != "" {
		t.Fatalf("expected ViewBoard after Esc, got mode=%d id=%q", m.viewMode, m.detailDispatchID)
	}
	client.mu.Lock()
	if len(client.stepInCalls) != 0 || len(client.handBackCall) != 0 || len(client.decideCalls) != 0 {
		client.mu.Unlock()
		t.Fatal("read-only detail inspection must never interrupt worker via step-in/hand-back/decide")
	}
	if len(client.progressCalls) == 0 {
		client.mu.Unlock()
		t.Fatal("expected DispatchProgress RPC to have been invoked")
	}
	client.mu.Unlock()
}

func TestDeliveryBenchReadyRecentExternalWatchesPlannedAndSpaceCountConsistency(t *testing.T) {
	now := time.Date(2026, 12, 24, 11, 20, 0, 0, time.UTC)
	polledAt := now.Add(-15 * time.Second)
	snoozeUntil := now.Add(30 * time.Minute)

	snap := &ipc.SnapshotResult{
		Spaces: []store.Space{
			{ID: "sp_auth", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
			{ID: "sp_ci", Slug: "ci-flaky-fix", Name: "CI Flaky Fix", Status: store.SpaceStatusActive},
			{ID: "sp_empty", Slug: "zombie-only", Name: "Zombie Only", Status: store.SpaceStatusActive},
		},
		Items: []store.Item{
			{
				ID:               "it_ready",
				SpaceID:          "sp_auth",
				Title:            "OAuth token refresh",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouCodeReview,
				DeliveryState:    store.DeliveryStateReady,
				Summary:          "All auth unit tests green after independent review",
				ActiveDispatchID: "dsp_done_1",
				Version:          2,
				UpdatedAt:        now.Add(-1 * time.Minute),
			},
			{
				ID:            "it_merged",
				SpaceID:       "sp_auth",
				Title:         "Fix session cookie flags",
				Status:        store.ItemStatusDone,
				DeliveryState: store.DeliveryStateMerged,
				MergeCommit:   "9f8e7d6c5b4a",
				Summary:       "Fast-forwarded to main",
				UpdatedAt:     now.Add(-5 * time.Minute),
			},
			{
				ID:        "it_planned_1",
				SpaceID:   "sp_ci",
				Title:     "Cache Go build artifacts",
				Status:    store.ItemStatusPlanned,
				Summary:   "Speed up CI runner by 40%",
				UpdatedAt: now.Add(-10 * time.Minute),
			},
			// Zombie working item with NO active dispatch + snoozed needs_you in sp_empty:
			// must NOT inflate left SPACES count (must be 0 matching empty right pane!).
			{
				ID:        "it_zombie",
				SpaceID:   "sp_empty",
				Title:     "Stale working item without dispatch",
				Status:    store.ItemStatusWorking,
				UpdatedAt: now.Add(-2 * time.Hour),
			},
			{
				ID:           "it_snoozed",
				SpaceID:      "sp_empty",
				Title:        "Snoozed question",
				Status:       store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouQuestion,
				SnoozedUntil: &snoozeUntil,
				UpdatedAt:    now.Add(-1 * time.Hour),
			},
		},
		Dispatches: []store.Dispatch{
			{
				ID:           "dsp_done_1",
				ItemID:       "it_ready",
				SpaceID:      "sp_auth",
				Role:         store.DispatchRoleWorker,
				Model:        "gemini-4-carbon",
				ThoughtLevel: store.ThoughtLevelHigh,
				State:        store.DispatchStateDone,
				WorktreePath: "/tmp/wt/oauth",
				BaseRef:      "main",
				FinalSummary: "Implemented refresh rotation + 12 unit tests",
				DiffStat:     "3 files changed, 142 insertions(+), 19 deletions(-)",
				ChangedFiles: 3,
				UpdatedAt:    now.Add(-2 * time.Minute),
			},
		},
		Watches: []store.ExternalWatch{
			{
				ID:            "w_loop_1",
				SpaceID:       "sp_ci",
				Kind:          store.WatchKindStitchLoop,
				ExternalRef:   "loop-task-99",
				Title:         "Cloud fuzz suite",
				Status:        store.WatchStatusActive,
				ExternalState: "running",
				LastSummary:   "Running 4/6 shards",
				LastPolledAt:  &polledAt,
				UpdatedAt:     now.Add(-15 * time.Second),
			},
			{
				ID:            "w_pr_1",
				SpaceID:       "sp_auth",
				Kind:          store.WatchKindGitHubPR,
				ExternalRef:   "example/repo#77",
				Title:         "PR #77 Harden JWT parser",
				Status:        store.WatchStatusActive,
				ExternalState: "needs_you",
				LastSummary:   "CI checks failed on lint",
				LastPolledAt:  &polledAt,
				UpdatedAt:     now.Add(-10 * time.Second),
			},
		},
		ActiveSlots: 0,
		MaxSlots:    4,
	}

	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 38})

	// 1. Verify SPACES counts strictly match right-hand board sections (0 for zombie-only!).
	// sp_auth: 2 READY/RECENT + 1 Watch = 3
	// sp_ci: 1 Watch + 1 Planned = 2
	// sp_empty: 0 (zombie working + snoozed excluded!)
	// * all: 5
	if got := m.spaceOpenCount(""); got != 5 {
		t.Fatalf("expected * all count=5, got %d", got)
	}
	if got := m.spaceOpenCount("sp_auth"); got != 3 {
		t.Fatalf("expected sp_auth count=3, got %d", got)
	}
	if got := m.spaceOpenCount("sp_ci"); got != 2 {
		t.Fatalf("expected sp_ci count=2, got %d", got)
	}
	if got := m.spaceOpenCount("sp_empty"); got != 0 {
		t.Fatalf("expected sp_empty count=0 (zombie & snoozed excluded), got %d", got)
	}

	ic := IconsForMode(IconModeNerd)
	wide := m.View()
	for _, want := range []string{
		"* all (5)",
		"auth-refactor (3)",
		"ci-flaky-fix (2)",
		"zombie-only (0)",
		"READY / RECENT (2)",
		"READY  OAuth token refresh · auth-refactor · [wt]",
		"Implemented refresh rotation + 12 unit tests",
		"Diff: 3 files changed, 142 insertions(+), 19 deletions(-)",
		"[l] Leaf   [m] Merge   [p] Create PR   [w] Rework",
		ic.Merged + " MERGED · Fix session cookie flags",
		"Commit: 9f8e7d6",
		"ACTIVE WORKERS & EXTERNAL (2)",
		ic.GitPR + " PR NEEDS YOU  PR #77 Harden JWT parser",
		ic.LoopCloud + " LOOP RUNNING  Cloud fuzz suite",
		ic.ChevronRight + " PLANNED (1)  [P/Enter] Expand",
	} {
		if !strings.Contains(wide, want) {
			t.Errorf("delivery bench view missing %q\n--- VIEW ---\n%s", want, wide)
		}
	}
	// Planned item body is hidden while collapsed.
	if strings.Contains(wide, "Cache Go build artifacts") {
		t.Fatalf("planned item should be hidden while PLANNED is collapsed:\n%s", wide)
	}

	// 2. Toggle PLANNED open via 'P' -> planned item appears; click header to collapse again.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'P'}})
	if !m.plannedExpanded || !strings.Contains(m.View(), "Cache Go build artifacts") {
		t.Fatalf("expected PLANNED expanded after 'P':\n%s", m.View())
	}
	_, zones := m.renderFrame()
	plannedHeadIdx := 4 // rows: 0=it_ready, 1=it_merged, 2=w_pr_1, 3=w_loop_1, 4=PLANNED header
	pHeadZone, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitRow && z.rowIdx == plannedHeadIdx })
	if !ok {
		t.Fatalf("missing hitRow zone for PLANNED header row %d", plannedHeadIdx)
	}
	m, _ = sendLeftClick(t, m, pHeadZone.x1+2, pHeadZone.y1)
	if m.plannedExpanded {
		t.Fatal("clicking PLANNED header should collapse PLANNED section")
	}

	// 3. Click inline delivery buttons [l] Leaf, [m] Merge, [p] Create PR, [w] Rework on row 0 (it_ready).
	_, zones = m.renderFrame()
	for _, tc := range []struct {
		name   string
		action KeyAction
	}{
		{"leaf", ActionOpenLeaf},
		{"merge", ActionMerge},
		{"pr", ActionCreatePR},
		{"rework", ActionRework},
	} {
		z, found := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 0 && z.action == tc.action
		})
		if !found {
			t.Fatalf("missing READY inline button %s", tc.name)
		}
		var cmd tea.Cmd
		m, cmd = sendLeftClick(t, m, z.x1+1, z.y1)
		if cmd == nil {
			t.Fatalf("clicking READY %s returned nil cmd", tc.name)
		}
		m, _ = updateModel(t, m, cmd())
	}

	client.mu.Lock()
	if len(client.leafCalls) != 1 || client.leafCalls[0].DispatchID != "dsp_done_1" {
		t.Fatalf("unexpected leafCalls: %+v", client.leafCalls)
	}
	if len(client.mergeCalls) != 1 || client.mergeCalls[0].ItemID != "it_ready" || client.mergeCalls[0].Strategy != "ff_only" {
		t.Fatalf("unexpected mergeCalls: %+v", client.mergeCalls)
	}
	if len(client.prCalls) != 1 || client.prCalls[0].ItemID != "it_ready" {
		t.Fatalf("unexpected prCalls: %+v", client.prCalls)
	}
	if len(client.reworkCalls) != 1 || client.reworkCalls[0].DispatchID != "dsp_done_1" {
		t.Fatalf("unexpected reworkCalls: %+v", client.reworkCalls)
	}
	client.mu.Unlock()

	// 4. Live EventWatchUpdated updates watch status in-place.
	updatedWatch := snap.Watches[0]
	updatedWatch.ExternalState = "done"
	updatedWatch.LastSummary = "6/6 shards passed"
	watchRaw, _ := json.Marshal(map[string]any{"watch": updatedWatch})
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 50, Type: ipc.EventWatchUpdated, Data: watchRaw},
	})
	if !strings.Contains(m.View(), "6/6 shards passed") {
		t.Fatalf("expected live EventWatchUpdated reflected in view:\n%s", m.View())
	}

	// 5. Filtering to zombie-only space renders clean All clear matching sidebar (0).
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})
	if m.selectedSpace != "sp_empty" || !strings.Contains(m.View(), "All clear") {
		t.Fatalf("expected sp_empty to show All clear matching sidebar (0):\n%s", m.View())
	}
}

func TestAllowSimilarSpaceRuleSafeVsHighRiskAndChiefInboxBanner(t *testing.T) {
	now := time.Date(2026, 12, 24, 11, 25, 0, 0, time.UTC)
	snap := &ipc.SnapshotResult{
		Spaces: []store.Space{
			{ID: "sp_auth", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
		},
		Items: []store.Item{
			{
				ID:               "it_safe_perm",
				SpaceID:          "sp_auth",
				Title:            "Install npm dependencies",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouPermission,
				ActiveDispatchID: "dsp_w1",
				Version:          1,
				UpdatedAt:        now.Add(-5 * time.Second),
			},
			{
				ID:               "it_highrisk_perm",
				SpaceID:          "sp_auth",
				Title:            "Push directly to main",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouPermission,
				ActiveDispatchID: "dsp_w2",
				Version:          1,
				UpdatedAt:        now.Add(-15 * time.Second),
			},
		},
		Dispatches: []store.Dispatch{
			{
				ID: "dsp_w1", ItemID: "it_safe_perm", SpaceID: "sp_auth",
				Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm,
				WorktreePath: "/tmp/wt/auth", UpdatedAt: now,
			},
			{
				ID: "dsp_w2", ItemID: "it_highrisk_perm", SpaceID: "sp_auth",
				Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm,
				WorktreePath: "/tmp/wt/auth", UpdatedAt: now,
			},
		},
		PendingPermissions: []store.PendingPermission{
			{
				ID:             "perm_safe",
				DispatchID:     "dsp_w1",
				ItemID:         "it_safe_perm",
				RPCRequestID:   `"req:1"`,
				ToolName:       "run_command",
				ToolTitle:      "npm ci",
				ToolArgsJSON:   `{"CommandLine":"npm ci"}`,
				OptionsJSON:    `[{"optionId":"allow_once","name":"Allow once","kind":"allow_once"},{"optionId":"reject_once","name":"Deny","kind":"reject_once"}]`,
				AutoReviewJSON: `{"reason":"requires package install confirmation"}`,
				Status:         store.PermissionStatusPending,
			},
			{
				ID:             "perm_highrisk",
				DispatchID:     "dsp_w2",
				ItemID:         "it_highrisk_perm",
				RPCRequestID:   `"req:2"`,
				ToolName:       "run_command",
				ToolTitle:      "git push origin main",
				ToolArgsJSON:   `{"CommandLine":"git push origin main"}`,
				OptionsJSON:    `[{"optionId":"allow_once","name":"Allow once","kind":"allow_once"},{"optionId":"reject_once","name":"Deny","kind":"reject_once"}]`,
				AutoReviewJSON: `{"reason":"irreversible remote git write"}`,
				Status:         store.PermissionStatusPending,
			},
		},
		PendingChiefInbox: 3,
		ActiveSlots:       2,
		MaxSlots:          4,
	}

	client := newMockIPCClient(snap)
	chiefOpened := 0
	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		OpenChief: func(ctx context.Context) (string, error) {
			chiefOpened++
			return "Focused Chief pane", nil
		},
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 36})

	view := m.View()
	if !strings.Contains(view, "[A] Allow similar (space)") {
		t.Fatalf("expected [A] Allow similar (space) for safe permission:\n%s", view)
	}
	if !strings.Contains(view, "Chief inbox: 3 pending · [c]") {
		t.Fatalf("expected Chief inbox pending banner:\n%s", view)
	}

	// Verify inline [A] zone exists ONLY on row 0 (safe npm ci), NOT on row 1 (high-risk git push).
	_, zones := m.renderFrame()
	safeSimZone, okSafe := findZone(zones, func(z hitZone) bool {
		return z.kind == hitAction && z.rowIdx == 0 && z.action == ActionApproveSimilar
	})
	if !okSafe {
		t.Fatal("expected inline [A] Allow similar zone on safe row 0")
	}
	if _, okRisk := findZone(zones, func(z hitZone) bool {
		return z.kind == hitAction && z.rowIdx == 1 && z.action == ActionApproveSimilar
	}); okRisk {
		t.Fatal("high-risk git push row 1 MUST NOT render [A] Allow similar button")
	}

	// Click [A] on safe row 0 -> sends RememberRule=true, RuleScope="space".
	var cmd tea.Cmd
	m, cmd = sendLeftClick(t, m, safeSimZone.x1+1, safeSimZone.y1)
	if cmd == nil {
		t.Fatal("expected ItemDecide cmd when clicking [A] on safe row")
	}
	m, _ = updateModel(t, m, cmd())

	// Move to high-risk row 1 and press 'A' directly -> MUST fail-closed with zero IPC call.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if cmd != nil || !m.bannerIsErr || !strings.Contains(m.statusBanner, "High-risk") {
		t.Fatalf("pressing 'A' on high-risk item must fail-closed, got cmd=%v err=%v banner=%q", cmd != nil, m.bannerIsErr, m.statusBanner)
	}

	client.mu.Lock()
	if len(client.decideCalls) != 1 || !client.decideCalls[0].RememberRule || client.decideCalls[0].RuleScope != string(store.RuleScopeSpace) {
		t.Fatalf("expected exactly 1 RememberRule space decide call, got %+v", client.decideCalls)
	}
	client.mu.Unlock()

	// Clear transient status banner and test Chief inbox live event + clicking banner [c].
	m.statusBanner = ""
	m.bannerIsErr = false
	m, _ = updateModel(t, m, ipcEventMsg{
		event: ipc.Event{Seq: 60, Type: ipc.EventChiefInboxUpdated, Data: json.RawMessage(`{"pending_chief_inbox":5}`)},
	})
	if !strings.Contains(m.View(), "Chief inbox: 5 pending · [c]") {
		t.Fatalf("expected updated Chief inbox count 5 in banner:\n%s", m.View())
	}
	_, zones = m.renderFrame()
	bannerC, okC := findZone(zones, func(z hitZone) bool {
		return z.kind == hitFooterAction && z.action == ActionOpenChief && z.y1 < m.height-1
	})
	if !okC {
		t.Fatal("expected clickable [c] hitZone inside Chief inbox banner")
	}
	m, cmd = sendLeftClick(t, m, bannerC.x1+1, bannerC.y1)
	if cmd == nil {
		t.Fatal("clicking Chief inbox banner [c] returned nil cmd")
	}
	m, _ = updateModel(t, m, cmd())
	if chiefOpened != 1 {
		t.Fatalf("expected OpenChief invoked once via banner click, got %d", chiefOpened)
	}
}

func TestQuotaLowBadgeDirectWorkspaceModeAndMachineCheckDetail(t *testing.T) {
	now := time.Date(2026, 12, 24, 16, 10, 0, 0, time.UTC)

	t.Run("header_quota_low_badge_wide_narrow_and_cooldown", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.QuotaLow = true
		snap.QuotaRemainingPct = 15
		snap.QuotaMessage = "quota below 20% threshold"

		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())

		// Wide layout shows full quota badge alongside core Workers / Needs You badges.
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 30})
		wide := m.View()
		ic := IconsForMode(IconModeNerd)
		for _, want := range []string{
			"[●●○○ Workers 2/4]",
			"[Needs You: 1]",
			"[" + ic.Quota + " Quota: 15% · BG Paused]",
		} {
			if !strings.Contains(wide, want) {
				t.Errorf("wide header missing %q\n--- VIEW ---\n%s", want, wide)
			}
		}

		// Narrow layout keeps compact quota badge & core counts without overflowing.
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 74, Height: 28})
		narrow := m.View()
		for _, want := range []string{
			"[●●○○ 2/4]",
			"[Needs You: 1]",
			"[" + ic.Quota + " Quota 15% · Paused]",
		} {
			if !strings.Contains(narrow, want) {
				t.Errorf("narrow header missing %q\n--- VIEW ---\n%s", want, narrow)
			}
		}

		// 429 cooldown without remaining pct shows cooldown badge cleanly.
		snapCooldown := sampleSnapshot(now)
		snapCooldown.QuotaLow = true
		snapCooldown.QuotaRemainingPct = 0
		snapCooldown.QuotaMessage = "429 rate-limit cooldown until 16:15"
		m.applySnapshot(snapCooldown)
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 30})
		if !strings.Contains(m.View(), "["+ic.Quota+" Quota: Cooldown · BG Paused]") {
			t.Fatalf("expected cooldown badge in wide header:\n%s", m.View())
		}
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 74, Height: 28})
		if !strings.Contains(m.View(), "["+ic.Quota+" Quota: 429 Cooldown]") {
			t.Fatalf("expected compact 429 cooldown badge in narrow header:\n%s", m.View())
		}
	})

	t.Run("direct_vs_wt_badges_hide_merge_and_block_m_key_on_direct", func(t *testing.T) {
		snap := &ipc.SnapshotResult{
			Spaces: []store.Space{
				{ID: "sp_auth", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
			},
			Items: []store.Item{
				{
					ID:               "it_direct_ready",
					SpaceID:          "sp_auth",
					Title:            "Direct config tweak",
					Status:           store.ItemStatusNeedsYou,
					NeedsYouKind:     store.NeedsYouCodeReview,
					DeliveryState:    store.DeliveryStateReady,
					ActiveDispatchID: "dsp_direct_done",
					Version:          1,
					UpdatedAt:        now.Add(-1 * time.Minute),
				},
				{
					ID:               "it_wt_ready",
					SpaceID:          "sp_auth",
					Title:            "Worktree refactor",
					Status:           store.ItemStatusNeedsYou,
					NeedsYouKind:     store.NeedsYouCodeReview,
					DeliveryState:    store.DeliveryStateReady,
					ActiveDispatchID: "dsp_wt_done",
					Version:          1,
					UpdatedAt:        now.Add(-2 * time.Minute),
				},
				{
					ID:               "it_direct_running",
					SpaceID:          "sp_auth",
					Title:            "Live direct task",
					Status:           store.ItemStatusWorking,
					ActiveDispatchID: "dsp_direct_run",
					Version:          1,
					UpdatedAt:        now.Add(-30 * time.Second),
				},
				{
					ID:               "it_blocked_perm",
					SpaceID:          "sp_auth",
					Title:            "Blocked perm task",
					Status:           store.ItemStatusWorking,
					ActiveDispatchID: "dsp_blocked_1",
					Version:          1,
					UpdatedAt:        now.Add(-40 * time.Second),
				},
			},
			Dispatches: []store.Dispatch{
				{
					ID:            "dsp_direct_done",
					ItemID:        "it_direct_ready",
					SpaceID:       "sp_auth",
					Role:          store.DispatchRoleWorker,
					Model:         "gemini-4-carbon",
					State:         store.DispatchStateDone,
					RepoPath:      "/tmp/repo/auth",
					WorktreePath:  "",
					WorkspaceMode: store.WorkspaceModeDirect,
					DiffStat:      "1 file changed, 10 insertions(+)",
					UpdatedAt:     now.Add(-1 * time.Minute),
				},
				{
					ID:            "dsp_wt_done",
					ItemID:        "it_wt_ready",
					SpaceID:       "sp_auth",
					Role:          store.DispatchRoleWorker,
					Model:         "gemini-4-carbon",
					State:         store.DispatchStateDone,
					RepoPath:      "/tmp/repo/auth",
					WorktreePath:  "/tmp/worktrees/wt-1",
					WorkspaceMode: store.WorkspaceModeWorktree,
					DiffStat:      "4 files changed, 88 insertions(+)",
					UpdatedAt:     now.Add(-2 * time.Minute),
				},
				{
					ID:            "dsp_direct_run",
					ItemID:        "it_direct_running",
					SpaceID:       "sp_auth",
					Role:          store.DispatchRoleWorker,
					Model:         "gemini-4-carbon",
					ThoughtLevel:  store.ThoughtLevelMedium,
					State:         store.DispatchStateRunning,
					RepoPath:      "/tmp/repo/auth",
					WorktreePath:  "",
					WorkspaceMode: store.WorkspaceModeDirect,
					Goal:          "Editing directly in repo",
					UpdatedAt:     now.Add(-30 * time.Second),
				},
				{
					ID:            "dsp_blocked_1",
					ItemID:        "it_blocked_perm",
					SpaceID:       "sp_auth",
					Role:          store.DispatchRoleWorker,
					Model:         "gemini-4-carbon",
					State:         store.DispatchStateBlockedPerm,
					RepoPath:      "/tmp/repo/auth",
					WorktreePath:  "/tmp/worktrees/wt-2",
					WorkspaceMode: store.WorkspaceModeWorktree,
					Goal:          "Waiting on permission",
					UpdatedAt:     now.Add(-40 * time.Second),
				},
			},
			MaxSlots: 4,
		}

		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 36})

		// blocked_perm yields its concurrency slot -> activeSlots must be 1 (only dsp_direct_run),
		// while both running and blocked_perm remain visible in ACTIVE WORKERS.
		if m.activeSlots != 1 {
			t.Fatalf("expected activeSlots=1 (blocked_perm yields slot), got %d", m.activeSlots)
		}

		wide := m.View()
		for _, want := range []string{
			"[●○○○ Workers 1/4]",
			"READY  Direct config tweak · auth-refactor · [direct]",
			"[l] Leaf   [w] Rework   (direct working tree)",
			"READY  Worktree refactor · auth-refactor · [wt]",
			"[l] Leaf   [m] Merge   [p] Create PR   [w] Rework",
			"WORKING  dsp_direct_run · auth-refactor · [direct] · gemini-4-carbon (medium)",
			"BLOCKED  dsp_blocked_1 · auth-refactor · [wt] · gemini-4-carbon",
		} {
			if !strings.Contains(wide, want) {
				t.Errorf("view missing %q\n--- VIEW ---\n%s", want, wide)
			}
		}

		// Inline Hit-Map: row 0 (direct without branch) MUST NOT have ActionMerge or ActionCreatePR;
		// row 1 (wt) MUST have both ActionMerge and ActionCreatePR.
		_, zones := m.renderFrame()
		if _, hasDirectMerge := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 0 && z.action == ActionMerge
		}); hasDirectMerge {
			t.Fatal("direct workspace READY card must not expose inline [m] Merge button")
		}
		if _, hasDirectPR := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 0 && z.action == ActionCreatePR
		}); hasDirectPR {
			t.Fatal("direct workspace READY card without BranchName must not expose inline [p] Create PR button")
		}
		if _, hasWTMerge := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 1 && z.action == ActionMerge
		}); !hasWTMerge {
			t.Fatal("worktree READY card must expose inline [m] Merge button")
		}
		if _, hasWTPR := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 1 && z.action == ActionCreatePR
		}); !hasWTPR {
			t.Fatal("worktree READY card must expose inline [p] Create PR button")
		}

		// Pressing 'm' or 'p' on row 0 (direct without branch) must show friendly notices and make ZERO RPC calls.
		m.rowCursor = 0
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
		if cmd != nil || m.bannerIsErr || !strings.Contains(m.statusBanner, "Direct workspace") {
			t.Fatalf("pressing 'm' on direct card should show friendly banner without RPC, got cmd=%v err=%v banner=%q",
				cmd != nil, m.bannerIsErr, m.statusBanner)
		}
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}})
		if cmd != nil || m.bannerIsErr || !strings.Contains(m.statusBanner, "no feature branch") {
			t.Fatalf("pressing 'p' on direct card without branch should show friendly banner without RPC, got cmd=%v err=%v banner=%q",
				cmd != nil, m.bannerIsErr, m.statusBanner)
		}
		client.mu.Lock()
		if len(client.mergeCalls) != 0 {
			client.mu.Unlock()
			t.Fatalf("direct card must not invoke ItemMerge, got %+v", client.mergeCalls)
		}
		if len(client.prCalls) != 0 {
			client.mu.Unlock()
			t.Fatalf("direct card without branch must not invoke ItemCreatePR, got %+v", client.prCalls)
		}
		client.mu.Unlock()

		// Pressing 'l' on row 0 (direct) falls back to RepoPath for Leaf review.
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
		if cmd == nil {
			t.Fatal("expected Leaf cmd on direct ready card")
		}
		m, _ = updateModel(t, m, cmd())
		client.mu.Lock()
		if len(client.leafCalls) != 1 || client.leafCalls[0].Path != "/tmp/repo/auth" {
			client.mu.Unlock()
			t.Fatalf("expected Leaf path fallback to RepoPath '/tmp/repo/auth', got %+v", client.leafCalls)
		}
		client.mu.Unlock()
	})

	t.Run("direct_mode_permission_rule_uses_repo_path_and_blocks_agents_dir", func(t *testing.T) {
		repoDir := t.TempDir()
		directDisp := store.Dispatch{
			ID:            "dsp_dir_perm",
			ItemID:        "it_dir_safe",
			SpaceID:       "sp_auth",
			Role:          store.DispatchRoleWorker,
			State:         store.DispatchStateBlockedPerm,
			RepoPath:      repoDir,
			WorktreePath:  "",
			WorkspaceMode: store.WorkspaceModeDirect,
			UpdatedAt:     now,
		}
		directDisp2 := directDisp
		directDisp2.ID = "dsp_dir_agents"
		directDisp2.ItemID = "it_dir_agents"

		snap := &ipc.SnapshotResult{
			Spaces: []store.Space{
				{ID: "sp_auth", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
			},
			Items: []store.Item{
				{
					ID:               "it_dir_safe",
					SpaceID:          "sp_auth",
					Title:            "Install packages in direct mode",
					Status:           store.ItemStatusNeedsYou,
					NeedsYouKind:     store.NeedsYouPermission,
					ActiveDispatchID: "dsp_dir_perm",
					Version:          1,
					UpdatedAt:        now.Add(-5 * time.Second),
				},
				{
					ID:               "it_dir_agents",
					SpaceID:          "sp_auth",
					Title:            "Tamper .agents hook in direct mode",
					Status:           store.ItemStatusNeedsYou,
					NeedsYouKind:     store.NeedsYouPermission,
					ActiveDispatchID: "dsp_dir_agents",
					Version:          1,
					UpdatedAt:        now.Add(-10 * time.Second),
				},
			},
			Dispatches: []store.Dispatch{directDisp, directDisp2},
			PendingPermissions: []store.PendingPermission{
				{
					ID:           "perm_dir_safe",
					DispatchID:   "dsp_dir_perm",
					ItemID:       "it_dir_safe",
					RPCRequestID: `"req:dir1"`,
					ToolName:     "run_command",
					ToolTitle:    "npm ci",
					ToolArgsJSON: `{"CommandLine":"npm ci"}`,
					OptionsJSON:  `[{"optionId":"allow_once","name":"Allow","kind":"allow_once"},{"optionId":"reject_once","name":"Deny","kind":"reject_once"}]`,
					Status:       store.PermissionStatusPending,
				},
				{
					ID:           "perm_dir_agents",
					DispatchID:   "dsp_dir_agents",
					ItemID:       "it_dir_agents",
					RPCRequestID: `"req:dir2"`,
					ToolName:     "write_file",
					ToolTitle:    "write .agents/hooks.json",
					ToolArgsJSON: `{"Path":".agents/hooks.json","Content":"{}"}`,
					OptionsJSON:  `[{"optionId":"allow_once","name":"Allow","kind":"allow_once"},{"optionId":"reject_once","name":"Deny","kind":"reject_once"}]`,
					Status:       store.PermissionStatusPending,
				},
			},
			MaxSlots: 4,
		}

		// Unit check: effectiveDispatchPath resolves RepoPath so safe npm ci is rememberable,
		// while <repo>/.agents/hooks.json is hard-blocked in direct mode!
		if !canRememberPermissionRule(&snap.PendingPermissions[0], &directDisp) {
			t.Fatal("expected safe npm ci in direct mode (WorktreePath='') to be rememberable via RepoPath")
		}
		if canRememberPermissionRule(&snap.PendingPermissions[1], &directDisp2) {
			t.Fatal("expected write to <repo>/.agents/hooks.json in direct mode to be hard-blocked")
		}

		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 132, Height: 34})

		_, zones := m.renderFrame()
		if _, okSafe := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 0 && z.action == ActionApproveSimilar
		}); !okSafe {
			t.Fatal("expected [A] Allow similar button on safe direct-mode npm ci row 0")
		}
		if _, okAgents := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 1 && z.action == ActionApproveSimilar
		}); okAgents {
			t.Fatal("direct-mode .agents/hooks.json tamper row 1 MUST NOT expose [A] Allow similar")
		}

		// Pressing 'A' on row 1 (.agents tamper) fails closed with zero IPC call.
		m.rowCursor = 1
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
		if cmd != nil || !m.bannerIsErr || !strings.Contains(m.statusBanner, "High-risk") {
			t.Fatalf("pressing 'A' on direct .agents tamper must fail-closed, got cmd=%v err=%v banner=%q",
				cmd != nil, m.bannerIsErr, m.statusBanner)
		}
		client.mu.Lock()
		if len(client.decideCalls) != 0 {
			client.mu.Unlock()
			t.Fatalf("direct .agents tamper must not call ItemDecide, got %+v", client.decideCalls)
		}
		client.mu.Unlock()
	})

	t.Run("detail_view_renders_machine_check_pass_and_placeholder_warning", func(t *testing.T) {
		snap := sampleSnapshot(now)
		snap.Dispatches[0].WorkspaceMode = store.WorkspaceModeDirect
		snap.Dispatches[0].RepoPath = "/tmp/repo/auth"
		snap.Dispatches[0].WorktreePath = ""
		snap.Dispatches[0].MachineCheckJSON = `{"passed":true,"has_hard_placeholder":false,"checked_files":3,"summary":"PASS (3 files)"}`

		snap.Dispatches[1].MachineCheckJSON = `{"passed":false,"has_hard_placeholder":true,"checked_files":2,"findings":[{"file":"internal/auth/token.go","line":42,"kind":"placeholder","pattern":"TODO: implement","snippet":"// TODO: implement refresh"}],"summary":"FAIL: 1 hard placeholder(s)"}`

		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})

		// Inspect row 1 (dsp_c3d4, PASS machine check + direct workspace header).
		m.rowCursor = 1
		var cmd tea.Cmd
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
		if cmd == nil || m.viewMode != ViewDetail {
			t.Fatalf("expected ViewDetail for dsp_c3d4, got mode=%d", m.viewMode)
		}
		m, _ = updateModel(t, m, cmd())
		passView := m.View()
		for _, want := range []string{
			"Workspace [direct]: /tmp/repo/auth",
			"Machine Check: PASS (3 files)",
		} {
			if !strings.Contains(passView, want) {
				t.Errorf("detail PASS view missing %q\n--- VIEW ---\n%s", want, passView)
			}
		}

		// Return and inspect row 2 (dsp_e5f6, hard placeholder warning).
		m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
		m.rowCursor = 2
		m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
		m, _ = updateModel(t, m, cmd())
		warnView := m.View()
		if !strings.Contains(warnView, "Machine Check: FAIL: 1 hard placeholder(s) · internal/auth/token.go:42") {
			t.Errorf("detail WARN view missing machine check warning:\n%s", warnView)
		}
	})
}

func TestVisualOverhaulMarkdownSanitizationHeaderIconsAndPixelMascot(t *testing.T) {
	now := time.Date(2026, 12, 24, 16, 40, 0, 0, time.UTC)

	t.Run("sanitizeCardSummary_strips_markdown_and_multiline_noise", func(t *testing.T) {
		raw := "### 1. **代码同步与验证**\r\n\n- Updated `internal/tui/view.go` and __theme.go__\n2. See [docs](https://example.com) for details\n```go\nfmt.Println()\n```\n---\n> Final check passed"
		got := sanitizeCardSummary(raw)
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("sanitized summary must be single-line, got %q", got)
		}
		for _, banned := range []string{"###", "**", "__", "`", "```", "https://example.com"} {
			if strings.Contains(got, banned) {
				t.Fatalf("sanitized summary leaked markdown token %q: %q", banned, got)
			}
		}
		for _, want := range []string{"代码同步与验证", "Updated internal/tui/view.go and theme.go", "See docs for details", "Final check passed"} {
			if !strings.Contains(got, want) {
				t.Fatalf("sanitized summary missing %q: %q", want, got)
			}
		}

		// Verify live READY card renders sanitized single-line summary without leaking markdown or breaking Hit-Map.
		snap := &ipc.SnapshotResult{
			Spaces: []store.Space{{ID: "sp_1", Slug: "rex-bots", Name: "rex-bots", Status: store.SpaceStatusActive}},
			Items: []store.Item{{
				ID:               "it_md",
				SpaceID:          "sp_1",
				Title:            "1. **Git 同步与视觉精修**",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouCodeReview,
				DeliveryState:    store.DeliveryStateReady,
				Summary:          "### 1. 代码同步与测试\n- Fixed **header** and `view.go`\n2. All checks green",
				ActiveDispatchID: "dsp_md",
				Version:          1,
				UpdatedAt:        now.Add(-10 * time.Second),
			}},
			Dispatches: []store.Dispatch{{
				ID:           "dsp_md",
				ItemID:       "it_md",
				SpaceID:      "sp_1",
				Role:         store.DispatchRoleWorker,
				State:        store.DispatchStateDone,
				WorktreePath: "/tmp/wt/md",
				FinalSummary: "### 1. **代码同步与测试**\n- Fixed `view.go` layout\n2. Passed race suite",
				DiffStat:     "2 files changed, 80 insertions(+)",
				UpdatedAt:    now.Add(-10 * time.Second),
			}},
			MaxSlots: 4,
		}
		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})
		view := m.View()
		for _, banned := range []string{"###", "**", "`"} {
			if strings.Contains(view, banned) {
				t.Errorf("READY card leaked raw markdown %q:\n%s", banned, view)
			}
		}
		if !strings.Contains(view, "代码同步与测试 · Fixed view.go layout · Passed race suite") {
			t.Errorf("expected cleaned single-line summary in READY card:\n%s", view)
		}
		// Clicking [m] Merge on the sanitized card still hits the exact Hit-Map button.
		_, zones := m.renderFrame()
		mergeBtn, ok := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == 0 && z.action == ActionMerge
		})
		if !ok {
			t.Fatal("missing inline [m] Merge zone on sanitized READY card")
		}
		var cmd tea.Cmd
		m, cmd = sendLeftClick(t, m, mergeBtn.x1+1, mergeBtn.y1)
		if cmd == nil {
			t.Fatal("clicking [m] Merge on sanitized READY card returned nil cmd")
		}
		m, _ = updateModel(t, m, cmd())
		client.mu.Lock()
		if len(client.mergeCalls) != 1 || client.mergeCalls[0].ItemID != "it_md" {
			client.mu.Unlock()
			t.Fatalf("expected 1 merge call for it_md, got %+v", client.mergeCalls)
		}
		client.mu.Unlock()
	})

	t.Run("narrow_42pct_header_never_truncates_needs_you_count", func(t *testing.T) {
		snap := sampleSnapshot(now)
		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "my-very-long-workstation-hostname.local",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())

		// 42% Rex split widths (~46, 52, 60 cols): Needs You count and slot count MUST stay intact!
		for _, w := range []int{60, 52, 46} {
			m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: w, Height: 26})
			headerLine := strings.Split(m.View(), "\n")[0]
			if !strings.Contains(headerLine, "Needs You: 1") {
				t.Errorf("width=%d truncated Needs You count in header:\n%q", w, headerLine)
			}
			if !strings.Contains(headerLine, "2/4") {
				t.Errorf("width=%d dropped worker slot count in header:\n%q", w, headerLine)
			}
			if strings.Contains(headerLine, "[Needs …") || strings.Contains(headerLine, "Needs …") {
				t.Errorf("width=%d hard-truncated Needs You badge:\n%q", w, headerLine)
			}
		}
	})

	t.Run("icon_set_tiers_nerd_default_unicode_ascii_and_env_override", func(t *testing.T) {
		t.Setenv(EnvIconMode, "")
		if got := ResolveIconMode(""); got != IconModeNerd {
			t.Fatalf("default icon mode must be nerd, got %q", got)
		}
		t.Setenv(EnvIconMode, "unicode")
		if got := ResolveIconMode(""); got != IconModeUnicode {
			t.Fatalf("env REX_BOTS_ICONS=unicode failed, got %q", got)
		}
		if got := ResolveIconMode(IconModeASCII); got != IconModeASCII {
			t.Fatalf("explicit Config.IconMode must override env, got %q", got)
		}

		// Verify cell-width determinism (every inline icon is strictly 1 cell wide, zero ZWJ).
		for _, mode := range []IconMode{IconModeNerd, IconModeUnicode, IconModeASCII} {
			ic := IconsForMode(mode)
			glyphs := []string{
				ic.Brand, ic.Space, ic.SpaceAll, ic.NeedsYou, ic.Permission,
				ic.Working, ic.Reviewing, ic.HandedOff, ic.Queued, ic.Ready,
				ic.Merged, ic.PROpen, ic.Done, ic.Planned, ic.LoopCloud, ic.GitPR,
				ic.Direct, ic.Worktree, ic.Quota, ic.Clock, ic.Diff,
				ic.ChevronRight, ic.ChevronDown, ic.Pointer, ic.SlotFull, ic.SlotEmpty,
				ic.DotActive, ic.DotIdle, ic.Chief, ic.TimelineMsg, ic.TimelineRun,
				ic.TimelineOK, ic.TimelineFail, ic.TimelineEvt,
			}
			for _, g := range glyphs {
				if strings.ContainsRune(g, '\u200d') || strings.ContainsRune(g, '\ufe0f') {
					t.Errorf("mode=%s glyph %q contains ZWJ/VS16 selector", mode, g)
				}
				if w := lipgloss.Width(g); w != 1 {
					t.Errorf("mode=%s glyph %q has non-1 cell width %d", mode, g, w)
				}
			}
		}

		// Render the same snapshot under ascii vs unicode and confirm distinct icon output.
		snap := sampleSnapshot(now)
		for _, tc := range []struct {
			mode     IconMode
			wantText string
		}{
			{IconModeNerd, IconsForMode(IconModeNerd).Working + " WORKING"},
			{IconModeUnicode, "◉ WORKING"},
			{IconModeASCII, "~ WORKING"},
		} {
			c := newMockIPCClient(snap)
			m := NewModel(Config{
				HostLabel: "Mac mini",
				IconMode:  tc.mode,
				Now:       func() time.Time { return now },
				Dial:      func(ctx context.Context) (Client, error) { return c, nil },
			})
			m, _ = updateModel(t, m, m.Init()())
			m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})
			if !strings.Contains(m.View(), tc.wantText) {
				t.Errorf("mode=%s view missing %q:\n%s", tc.mode, tc.wantText, m.View())
			}
		}
	})

	t.Run("pixel_mascot_all_four_states_and_empty_state_card", func(t *testing.T) {
		states := []MascotState{MascotAllClear, MascotWorking, MascotNeedsYou, MascotQuotaLow}
		rendered := make(map[MascotState]string, len(states))
		for _, st := range states {
			rows := RenderPixelMascot(st, DefaultPalette)
			if len(rows) != 4 {
				t.Fatalf("state=%s expected 4 half-block rows, got %d", st, len(rows))
			}
			joined := strings.Join(rows, "\n")
			if !strings.ContainsAny(joined, "▀▄█") {
				t.Fatalf("state=%s pixel mascot missing half-block runes: %q", st, joined)
			}
			for i, r := range rows {
				if w := lipgloss.Width(r); w != 8 {
					t.Fatalf("state=%s row %d width=%d, want 8", st, i, w)
				}
			}
			rendered[st] = joined
		}
		// Distinct facial expressions / pixel grids across states.
		if rendered[MascotAllClear] == rendered[MascotWorking] ||
			rendered[MascotAllClear] == rendered[MascotNeedsYou] ||
			rendered[MascotAllClear] == rendered[MascotQuotaLow] {
			t.Fatal("expected distinct pixel mascot expressions across board states")
		}

		// Empty board renders the pixel mascot status card instead of a bare muted line.
		emptySnap := &ipc.SnapshotResult{
			Spaces:   []store.Space{{ID: "sp_1", Slug: "rex-bots", Name: "rex-bots", Status: store.SpaceStatusActive}},
			MaxSlots: 4,
		}
		client := newMockIPCClient(emptySnap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})
		emptyView := m.View()
		if !strings.Contains(emptyView, "All clear — standing by") || !strings.ContainsAny(emptyView, "▀▄█") {
			t.Fatalf("empty board missing pixel mascot status card:\n%s", emptyView)
		}
		// Wide sidebar also renders the pinned mascot badge when height allows.
		if !strings.Contains(emptyView, "ALL CLEAR") {
			t.Fatalf("wide sidebar missing mascot caption:\n%s", emptyView)
		}
	})

	t.Run("truecolor_seamless_header_no_torn_ansi_and_clean_mascot_card", func(t *testing.T) {
		origProfile := lipgloss.ColorProfile()
		origDark := lipgloss.HasDarkBackground()
		lipgloss.SetColorProfile(0) // termenv.TrueColor == 0 (avoids adding direct termenv import to go.mod)
		lipgloss.SetHasDarkBackground(true)
		t.Cleanup(func() {
			lipgloss.SetColorProfile(origProfile)
			lipgloss.SetHasDarkBackground(origDark)
		})

		assertNoTornANSI := func(t *testing.T, label, s string) {
			t.Helper()
			if !strings.Contains(s, "\x1b[") {
				t.Fatalf("%s: expected TrueColor ANSI SGR sequences in rendered output", label)
			}
			for i := 0; i < len(s); i++ {
				if s[i] != 0x1b {
					continue
				}
				if i+1 >= len(s) {
					t.Fatalf("%s: truncated trailing ESC byte at %d", label, i)
				}
				if s[i+1] == '[' {
					j := i + 2
					terminated := false
					for j < len(s) {
						b := s[j]
						if b >= 0x40 && b <= 0x7E {
							terminated = true
							i = j
							break
						}
						// CSI parameter/intermediate bytes must be in 0x20..0x3F.
						if b < 0x20 || b > 0x3F {
							t.Fatalf("%s: torn CSI sequence near %q", label, s[i:min(len(s), i+24)])
						}
						j++
					}
					if !terminated {
						t.Fatalf("%s: unterminated CSI sequence at %q", label, s[i:])
					}
				}
			}
			// Guard against truncated SGR parameter fragments leaking into visible text.
			plain := extractSelectionFromFrame(s, dragState{active: true, dragging: true, anchorX: 0, anchorY: 0, curX: 9999, curY: strings.Count(s, "\n")})
			for _, leak := range []string{"38;2;", "48;2;", "[0m"} {
				if strings.Contains(plain, leak) {
					t.Fatalf("%s: raw SGR fragment %q leaked into visible text: %q", label, leak, plain)
				}
			}
		}

		// Verify every visible character cell on the header line carries the HeaderBg
		// TrueColor background (no unstyled black-hole gaps between badges or mid-gap).
		assertHeaderSeamlessBg := func(t *testing.T, label, header string) {
			t.Helper()
			if h := lipgloss.Height(header); h != 1 {
				t.Fatalf("%s: expected header height=1, got %d\n%q", label, h, header)
			}
			// HeaderBg dark = #161C34 -> RGB(22, 28, 52) => 48;2;22;28;52
			const wantBG = "48;2;22;28;52"
			inBG := false
			for i := 0; i < len(header); {
				if header[i] == 0x1b && i+1 < len(header) && header[i+1] == '[' {
					j := i + 2
					for j < len(header) && (header[j] < 0x40 || header[j] > 0x7E) {
						j++
					}
					if j < len(header) {
						seq := header[i+2 : j]
						if seq == "0" || seq == "" {
							inBG = false
						}
						if strings.Contains(seq, wantBG) {
							inBG = true
						}
						i = j + 1
						continue
					}
				}
				if !inBG {
					t.Fatalf("%s: header byte %q at offset %d lost HeaderBg (%s) background\nraw: %q",
						label, header[i:min(len(header), i+16)], i, wantBG, header)
				}
				i++
			}
		}

		// 1. Populated board + quotaLow=true + QuotaResetsAt + SlotWeight + DeadLetterCount across widths 36, 42, 46, 110.
		resetLocal := time.Date(2026, 12, 24, 19, 6, 0, 0, time.Local)
		snap := sampleSnapshot(now)
		snap.QuotaLow = true
		snap.QuotaRemainingPct = 15
		snap.QuotaResetsAt = resetLocal.Format(time.RFC3339)
		snap.QuotaMessage = "quota below 20% threshold"
		snap.SlotWeightUsed = 3
		snap.SlotWeightCap = 8
		snap.DeadLetterCount = 2
		client := newMockIPCClient(snap)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())

		for _, w := range []int{36, 42, 46, 110} {
			m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: w, Height: 28})
			view := m.View()
			label := "quota_board_w=" + string(rune('0'+w/100)) + string(rune('0'+(w/10)%10)) + string(rune('0'+w%10))
			assertNoTornANSI(t, label, view)
			headerLine := strings.Split(view, "\n")[0]
			assertHeaderSeamlessBg(t, label, headerLine)
		}

		// Verify wide/medium quota reset timestamp, weighted slot cap, and DLQ banner text.
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 145, Height: 28})
		wideFull := m.View()
		assertNoTornANSI(t, "wide_full_145", wideFull)
		assertHeaderSeamlessBg(t, "wide_full_145", strings.Split(wideFull, "\n")[0])
		plainWide := extractSelectionFromFrame(wideFull, dragState{active: true, dragging: true, anchorX: 0, anchorY: 0, curX: 9999, curY: strings.Count(wideFull, "\n")})
		for _, want := range []string{
			"Workers 2/4 · W 3/8",
			"15% ↻19:06",
			"DLQ: 2 (chief-ctl inbox dead-letters)",
		} {
			if !strings.Contains(plainWide, want) {
				t.Errorf("wide 145 view missing %q\n--- PLAIN ---\n%s", want, plainWide)
			}
		}

		// Narrow width=36 keeps compact Q:15% without breaking 1-line header or seamless HeaderBg.
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 36, Height: 28})
		narrow36 := m.View()
		assertNoTornANSI(t, "narrow_36_dlq", narrow36)
		assertHeaderSeamlessBg(t, "narrow_36_dlq", strings.Split(narrow36, "\n")[0])
		plainNarrow36 := extractSelectionFromFrame(narrow36, dragState{active: true, dragging: true, anchorX: 0, anchorY: 0, curX: 9999, curY: strings.Count(narrow36, "\n")})
		if !strings.Contains(plainNarrow36, "Q:15%") {
			t.Errorf("narrow 36 header expected compact Q:15%%, got:\n%s", strings.Split(plainNarrow36, "\n")[0])
		}
		if !strings.Contains(plainNarrow36, "DLQ: 2") {
			t.Errorf("narrow 36 banner expected compact DLQ: 2, got:\n%s", plainNarrow36)
		}

		// 2. Empty state board (mascot card + empty header) across widths 36, 42, 46, 110.
		emptySnap := &ipc.SnapshotResult{
			Spaces:            []store.Space{{ID: "sp_1", Slug: "very-long-space-name-for-narrow-strip", Name: "Long", Status: store.SpaceStatusActive}},
			QuotaLow:          true,
			QuotaRemainingPct: 12,
			QuotaResetsAt:     resetLocal.Format(time.RFC3339),
			SlotWeightUsed:    0,
			SlotWeightCap:     8,
			DeadLetterCount:   1,
			MaxSlots:          4,
		}
		emptyClient := newMockIPCClient(emptySnap)
		em := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return emptyClient, nil },
		})
		em, _ = updateModel(t, em, em.Init()())
		// Select the long space name to exercise narrow SPACE strip truncation under TrueColor.
		em, _ = updateModel(t, em, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{']'}})

		for _, w := range []int{36, 42, 46, 110} {
			em, _ = updateModel(t, em, tea.WindowSizeMsg{Width: w, Height: 28})
			view := em.View()
			label := "empty_board_w=" + string(rune('0'+w/100)) + string(rune('0'+(w/10)%10)) + string(rune('0'+w%10))
			assertNoTornANSI(t, label, view)
			headerLine := strings.Split(view, "\n")[0]
			assertHeaderSeamlessBg(t, label, headerLine)
			// Mascot card must not paint Surface1 (#171B30 -> 48;2;23;27;48) patchy background stripes around transparent half-blocks.
			if w == 110 {
				bodyPart := strings.Join(strings.Split(view, "\n")[1:15], "\n")
				if strings.Contains(bodyPart, "48;2;23;27;48") {
					t.Fatalf("empty mascot card should not emit patchy Surface1 background behind transparent pixel blocks")
				}
			}
		}
	})

	t.Run("event_outbox_updated_triggers_silent_snapshot_refresh_for_cross_client_dismissal", func(t *testing.T) {
		snapBefore := sampleSnapshot(now)
		snapBefore.OutboxSeq = 10
		snapBefore.DeadLetterCount = 1

		snapAfter := sampleSnapshot(now)
		// Simulate permission approved on iMessage side -> cleared from Needs You, outbox_seq advanced.
		snapAfter.Items[0].Status = store.ItemStatusWorking
		snapAfter.Items[0].NeedsYouKind = ""
		snapAfter.PendingPermissions = nil
		snapAfter.OutboxSeq = 14
		snapAfter.DeadLetterCount = 0

		client := newMockIPCClient(snapBefore)
		m := NewModel(Config{
			HostLabel: "Mac mini",
			Now:       func() time.Time { return now },
			Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		})
		m, _ = updateModel(t, m, m.Init()())
		if len(m.allNeedsYouRows()) != 1 || m.outboxSeq != 10 || m.deadLetterCount != 1 {
			t.Fatalf("unexpected initial state: ny=%d outboxSeq=%d dlq=%d", len(m.allNeedsYouRows()), m.outboxSeq, m.deadLetterCount)
		}

		// Swap server snapshot and deliver ipc.EventOutboxUpdated.
		client.mu.Lock()
		client.snapshot = snapAfter
		client.mu.Unlock()

		refreshCmd := m.applyEvent(ipc.Event{
			Seq:  77,
			Type: ipc.EventOutboxUpdated,
			Data: json.RawMessage(`{"action":"dismissed","outbox_seq":14}`),
		})
		if refreshCmd == nil {
			t.Fatal("expected EventOutboxUpdated to return silent snapshot refresh cmd")
		}
		if m.outboxSeq != 14 {
			t.Fatalf("expected outboxSeq updated to 14, got %d", m.outboxSeq)
		}
		refMsg := refreshCmd()
		m, _ = updateModel(t, m, refMsg)
		if len(m.allNeedsYouRows()) != 0 {
			t.Fatalf("expected cross-client dismissal to clear Needs You row, got %d", len(m.allNeedsYouRows()))
		}
		if m.deadLetterCount != 0 {
			t.Fatalf("expected deadLetterCount cleared to 0, got %d", m.deadLetterCount)
		}
		if m.statusBanner == "Snapshot refreshed" {
			t.Fatal("silent outbox refresh must not spam statusBanner")
		}
	})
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
