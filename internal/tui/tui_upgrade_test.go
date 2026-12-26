package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

func TestStableEntityKeySelectionAcrossReordersAndRemovals(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	snap := &ipc.SnapshotResult{
		Spaces: []store.Space{
			{ID: "sp_a", Slug: "alpha", Name: "Alpha", Status: store.SpaceStatusActive},
		},
		Items: []store.Item{
			{
				ID: "it_p1", SpaceID: "sp_a", Title: "First perm", Status: store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouPermission, ActiveDispatchID: "dsp_1", Version: 1, UpdatedAt: now.Add(-10 * time.Second),
			},
			{
				ID: "it_p2", SpaceID: "sp_a", Title: "Second perm", Status: store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouPermission, ActiveDispatchID: "dsp_2", Version: 1, UpdatedAt: now.Add(-20 * time.Second),
			},
			{
				ID: "it_q1", SpaceID: "sp_a", Title: "Question item", Status: store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouQuestion, Question: "Proceed?", Version: 1, UpdatedAt: now.Add(-30 * time.Second),
			},
		},
		PendingPermissions: []store.PendingPermission{
			{
				ID: "perm_1", DispatchID: "dsp_1", ItemID: "it_p1", ToolName: "run_command",
				ToolArgsJSON: `{"CommandLine":"npm ci"}`, Status: store.PermissionStatusPending,
			},
			{
				ID: "perm_2", DispatchID: "dsp_2", ItemID: "it_p2", ToolName: "run_command",
				ToolArgsJSON: `{"CommandLine":"npm test"}`, Status: store.PermissionStatusPending,
			},
		},
		Dispatches: []store.Dispatch{
			{ID: "dsp_1", ItemID: "it_p1", SpaceID: "sp_a", Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm, WorktreePath: "/tmp/wt/a", UpdatedAt: now},
			{ID: "dsp_2", ItemID: "it_p2", SpaceID: "sp_a", Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm, WorktreePath: "/tmp/wt/b", UpdatedAt: now},
		},
		MaxSlots: 4,
	}

	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})

	// Move cursor to perm_2 (row 1).
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if m.rowCursor != 1 || m.selectedRowKey != "perm:perm_2" {
		t.Fatalf("expected rowCursor=1 selectedRowKey=perm:perm_2, got cursor=%d key=%q", m.rowCursor, m.selectedRowKey)
	}

	// Live IPC refresh inserts a newer item at top and reorders it_q1 above it_p2.
	reordered := *snap
	reordered.Items = append([]store.Item{
		{
			ID: "it_new", SpaceID: "sp_a", Title: "Urgent new item", Status: store.ItemStatusNeedsYou,
			NeedsYouKind: store.NeedsYouQuestion, Question: "Check?", Version: 1, UpdatedAt: now.Add(-1 * time.Second),
		},
	}, snap.Items...)
	reordered.Items[3].UpdatedAt = now.Add(-5 * time.Second) // it_q1 jumps ahead of it_p2

	m, _ = updateModel(t, m, snapshotRefreshedMsg{snapshot: &reordered, silent: true})
	if m.selectedRowKey != "perm:perm_2" {
		t.Fatalf("selectedRowKey drifted after reorder: got %q, want perm:perm_2", m.selectedRowKey)
	}
	if m.rowCursor != 3 {
		t.Fatalf("expected rowCursor to follow perm_2 to index 3, got %d", m.rowCursor)
	}

	// Pressing 'a' must approve it_p2 / perm_2, NOT a neighbor card!
	var cmd tea.Cmd
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if cmd == nil {
		t.Fatal("expected ItemDecide cmd on 'a'")
	}
	m, _ = updateModel(t, m, cmd())
	client.mu.Lock()
	if len(client.decideCalls) != 1 || client.decideCalls[0].ItemID != "it_p2" || client.decideCalls[0].PermissionID != "perm_2" {
		client.mu.Unlock()
		t.Fatalf("wrong card decided after reorder: %+v", client.decideCalls)
	}
	client.mu.Unlock()

	// Removing perm_2 and workers falls back cleanly to clamped index and updates selectedRowKey.
	removed := reordered
	removed.Items = []store.Item{reordered.Items[0], reordered.Items[1]}
	removed.PendingPermissions = []store.PendingPermission{snap.PendingPermissions[0]}
	removed.Dispatches = nil
	m, _ = updateModel(t, m, snapshotRefreshedMsg{snapshot: &removed, silent: true})
	if m.rowCursor != 1 || m.selectedRowKey != "perm:perm_1" {
		t.Fatalf("expected fallback to row 1 (perm:perm_1) after removal, got cursor=%d key=%q", m.rowCursor, m.selectedRowKey)
	}
}

func TestMainPaneViewportScrollOverflowIndicatorsAndHitMapSync(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 5, 0, 0, time.UTC)
	snap := &ipc.SnapshotResult{
		Spaces:   []store.Space{{ID: "sp_1", Slug: "core", Name: "Core", Status: store.SpaceStatusActive}},
		MaxSlots: 4,
	}
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("it_%d", i)
		snap.Items = append(snap.Items, store.Item{
			ID:           id,
			SpaceID:      "sp_1",
			Title:        fmt.Sprintf("Decision Card %d", i),
			Status:       store.ItemStatusNeedsYou,
			NeedsYouKind: store.NeedsYouQuestion,
			Question:     fmt.Sprintf("Confirm step %d?", i),
			Version:      1,
			UpdatedAt:    now.Add(-time.Duration(i+1) * time.Minute),
		})
	}

	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	// Tight height so board overflows vertically.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 16})

	if m.maxBoardScroll() <= 0 {
		t.Fatalf("expected overflowing board at height=16, got maxBoardScroll=%d", m.maxBoardScroll())
	}
	view0 := m.View()
	if !strings.Contains(view0, "↓") {
		t.Fatalf("expected bottom overflow indicator ↓ at scrollTop=0:\n%s", view0)
	}
	if strings.Contains(view0, "↑") {
		t.Fatalf("did not expect top overflow indicator ↑ at scrollTop=0:\n%s", view0)
	}

	// Scroll down via mouse wheel; verify manual scrollTop advances and both ↑N and ↓M appear.
	for i := 0; i < 6; i++ {
		m, _ = updateModel(t, m, tea.MouseMsg{X: 50, Y: 5, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	}
	if m.boardScrollTop != 6 {
		t.Fatalf("expected boardScrollTop=6 after 6 wheel-down events, got %d", m.boardScrollTop)
	}
	viewScrolled := m.View()
	if !strings.Contains(viewScrolled, "↑6") || !strings.Contains(viewScrolled, "↓") {
		t.Fatalf("expected both ↑6 and ↓ indicators when scrolled mid-board:\n%s", viewScrolled)
	}

	// Background snapshot refresh MUST preserve manual scrollTop (must not jump back to row 0).
	m, _ = updateModel(t, m, snapshotRefreshedMsg{snapshot: snap, silent: true})
	if m.boardScrollTop != 6 {
		t.Fatalf("background snapshot refresh reset manual boardScrollTop: got %d, want 6", m.boardScrollTop)
	}

	// Hit-Map accuracy on scrolled board: click an inline [a] Approve button for a visible lower card.
	_, zones := m.renderFrame()
	var targetZone hitZone
	found := false
	for _, z := range zones {
		if z.kind == hitAction && z.action == ActionApprove && z.rowIdx >= 2 {
			targetZone = z
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected visible hitAction zone for rowIdx>=2 on scrolled board; zones=%+v", zones)
	}
	// Verify translated zone Y is strictly inside the visible board viewport.
	if targetZone.y1 < 2 || targetZone.y1 >= m.height-2 {
		t.Fatalf("translated hitZone Y=%d out of visible board bounds [2, %d)", targetZone.y1, m.height-2)
	}
	var cmd tea.Cmd
	m, cmd = sendLeftClick(t, m, targetZone.x1+1, targetZone.y1)
	if cmd == nil {
		t.Fatalf("clicking scrolled inline [a] button on row %d returned nil cmd", targetZone.rowIdx)
	}
	m, _ = updateModel(t, m, cmd())
	wantItemID := fmt.Sprintf("it_%d", targetZone.rowIdx)
	client.mu.Lock()
	if len(client.decideCalls) != 1 || client.decideCalls[0].ItemID != wantItemID {
		client.mu.Unlock()
		t.Fatalf("scrolled click dispatched wrong item: got %+v, want %s", client.decideCalls, wantItemID)
	}
	client.mu.Unlock()

	// Explicit navigation ('G' -> last row, then 'g' -> first row) auto-scrolls viewport.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	if m.rowCursor != 5 || m.boardScrollTop == 0 {
		t.Fatalf("expected G to jump to last row and auto-scroll down, got cursor=%d scroll=%d", m.rowCursor, m.boardScrollTop)
	}
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	if m.rowCursor != 0 || m.boardScrollTop > 1 {
		t.Fatalf("expected g to jump to first row and auto-scroll up, got cursor=%d scroll=%d", m.rowCursor, m.boardScrollTop)
	}
}

func TestAuditablePermissionCardScopePreviewAndConfirmationGuard(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 10, 0, 0, time.UTC)
	snap := &ipc.SnapshotResult{
		Spaces: []store.Space{{ID: "sp_1", Slug: "app", Name: "App", Status: store.SpaceStatusActive}},
		Items: []store.Item{
			{
				ID: "it_cmd", SpaceID: "sp_1", Title: "Install packages", Status: store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouPermission, ActiveDispatchID: "dsp_1", Version: 1, UpdatedAt: now.Add(-5 * time.Second),
			},
			{
				ID: "it_broad", SpaceID: "sp_1", Title: "Write config file", Status: store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouPermission, ActiveDispatchID: "dsp_2", Version: 1, UpdatedAt: now.Add(-10 * time.Second),
			},
		},
		Dispatches: []store.Dispatch{
			{ID: "dsp_1", ItemID: "it_cmd", SpaceID: "sp_1", Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm, WorktreePath: "/tmp/wt/app", UpdatedAt: now},
			{ID: "dsp_2", ItemID: "it_broad", SpaceID: "sp_1", Role: store.DispatchRoleWorker, State: store.DispatchStateBlockedPerm, WorktreePath: "/tmp/wt/app", UpdatedAt: now},
		},
		PendingPermissions: []store.PendingPermission{
			{
				ID: "perm_cmd", DispatchID: "dsp_1", ItemID: "it_cmd", ToolName: "run_command",
				ToolArgsJSON: `{"CommandLine":"npm ci"}`, Status: store.PermissionStatusPending,
			},
			{
				ID: "perm_broad", DispatchID: "dsp_2", ItemID: "it_broad", ToolName: "write_file",
				ToolArgsJSON: `{"path":"/tmp/wt/app/configs/service.yaml"}`, Status: store.PermissionStatusPending,
			},
		},
		MaxSlots: 4,
	}

	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 120, Height: 34})

	// 1. Inline Scope: preview rendered for both rememberable cards.
	view := m.View()
	if !strings.Contains(view, "Scope:") || !strings.Contains(view, "run npm:ci") {
		t.Fatalf("expected inline Scope: run npm:ci preview:\n%s", view)
	}
	if !strings.Contains(view, "write configs/*.yaml") {
		t.Fatalf("expected inline Scope: write configs/*.yaml preview:\n%s", view)
	}

	// 2. Broad-rule guard: move to row 1 (path_prefix rule) -> first 'A' enters confirmation state (zero IPC call).
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	var cmd tea.Cmd
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if cmd != nil {
		t.Fatal("first [A] on broad path_prefix rule must require confirmation, not commit immediately")
	}
	if m.confirmSimilarKey != "perm:perm_broad" {
		t.Fatalf("expected confirmSimilarKey=perm:perm_broad, got %q", m.confirmSimilarKey)
	}
	if !strings.Contains(m.View(), "Confirm [A] again") {
		t.Fatalf("expected inline confirmation prompt on card:\n%s", m.View())
	}

	// Esc cancels confirmation cleanly.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.confirmSimilarKey != "" {
		t.Fatalf("Esc must cancel confirmSimilarKey, got %q", m.confirmSimilarKey)
	}

	// Two-step [A] commits on the second press.
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if cmd != nil {
		t.Fatal("first [A] after Esc cancel must re-enter confirmation")
	}
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if cmd == nil {
		t.Fatal("second [A] must commit RememberRule decision")
	}
	m, _ = updateModel(t, m, cmd())
	client.mu.Lock()
	if len(client.decideCalls) != 1 || !client.decideCalls[0].RememberRule || client.decideCalls[0].PermissionID != "perm_broad" {
		client.mu.Unlock()
		t.Fatalf("expected committed RememberRule for perm_broad, got %+v", client.decideCalls)
	}
	client.mu.Unlock()

	// 3. Viewport visibility guard: scroll row 0's Scope: line off-screen in a tiny viewport -> first [A] must guard.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 10})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	m.scrollBoard(m.maxBoardScroll()) // manually scroll away so row 0's Scope: is off-screen
	if vis, _ := m.isSelectedScopeVisible(); vis {
		t.Fatal("expected row 0 Scope: line to be clipped off-screen after scrolling to bottom")
	}
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}})
	if cmd != nil {
		t.Fatal("first [A] with clipped Scope: line must enter confirmation state instead of committing")
	}
	if m.confirmSimilarKey != "perm:perm_cmd" {
		t.Fatalf("expected confirmSimilarKey=perm:perm_cmd, got %q", m.confirmSimilarKey)
	}
	// Guard auto-scrolled to reveal Scope: so the user can inspect before confirming.
	if vis, _ := m.isSelectedScopeVisible(); !vis {
		t.Fatal("expected confirmation guard to scroll Scope: line into view")
	}
}

func TestShellLexicalHighlighterTrueColorAndNoTornCSI(t *testing.T) {
	origProfile := lipgloss.ColorProfile()
	origDark := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(0) // TrueColor
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(origProfile)
		lipgloss.SetHasDarkBackground(origDark)
	})

	raw := `run_command: ENV=1 npm ci && go test ./... | grep "FAIL" 2>&1 > out.log`
	out := highlightShellPreview(raw, 90, defaultTheme)

	// Must emit 24-bit TrueColor sequences and zero raw ANSI 256.
	if !strings.Contains(out, "\x1b[38;2;") {
		t.Fatalf("expected 24-bit TrueColor SGR in highlighted shell preview, got %q", out)
	}
	if strings.Contains(out, "\x1b[38;5;") || strings.Contains(out, "\x1b[48;5;") {
		t.Fatalf("forbidden ANSI 256 sequence in highlighted shell preview: %q", out)
	}
	// Plain text round-trip matches exact command tokens.
	cells := parseStyledLine(out)
	var plain strings.Builder
	for _, c := range cells {
		plain.WriteString(c.text)
	}
	if plain.String() != raw {
		t.Fatalf("highlighted plain text mismatch:\ngot:  %q\nwant: %q", plain.String(), raw)
	}

	// Bounded input & narrow truncation must never produce torn CSI sequences.
	huge := "run_command: " + strings.Repeat("echo hello && ", 200)
	bounded := highlightShellPreview(huge, 40, defaultTheme)
	if lipgloss.Width(bounded) > 40 {
		t.Fatalf("truncated shell preview exceeded width 40: got %d", lipgloss.Width(bounded))
	}
	assertNoTornCSI(t, bounded)
}

func TestDenyWithNoteModalZeroHeightInactiveAndSubmitsReplyText(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 15, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 26})

	// Inactive modal occupies zero height and does not render prompt.
	if m.denyModalOpen {
		t.Fatal("denyModalOpen must default to false")
	}
	if strings.Contains(m.View(), "[Enter] Send") {
		t.Fatal("inactive deny modal must not render")
	}

	// Press 'D' to open on-demand deny note modal.
	m, cmd := updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'D'}})
	if cmd != nil || !m.denyModalOpen {
		t.Fatalf("expected denyModalOpen=true with nil cmd on 'D', got open=%v cmd=%v", m.denyModalOpen, cmd != nil)
	}
	modalView := m.View()
	if !strings.Contains(modalView, "[Enter] Send") || !strings.Contains(modalView, "[Esc] Cancel") {
		t.Fatalf("expected deny modal prompt in view:\n%s", modalView)
	}

	// Type note, backspace, then Esc -> cancels with zero IPC call.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("no force push!")})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyBackspace})
	if m.denyModalInput != "no force push" {
		t.Fatalf("expected denyModalInput='no force push', got %q", m.denyModalInput)
	}
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.denyModalOpen || cmd != nil {
		t.Fatalf("Esc must close deny modal with nil cmd, got open=%v cmd=%v", m.denyModalOpen, cmd != nil)
	}

	// Open again, type note, press Enter -> submits ItemDecideParams with ReplyText.
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'D'}})
	m, _ = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("use a feature branch")})
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.denyModalOpen || cmd == nil {
		t.Fatalf("Enter must close deny modal and return ItemDecide cmd, got open=%v cmd=%v", m.denyModalOpen, cmd != nil)
	}
	m, _ = updateModel(t, m, cmd())
	client.mu.Lock()
	if len(client.decideCalls) != 1 || client.decideCalls[0].Action != "deny" || client.decideCalls[0].ReplyText != "use a feature branch" {
		client.mu.Unlock()
		t.Fatalf("unexpected deny-with-note IPC call: %+v", client.decideCalls)
	}
	client.mu.Unlock()

	// Instant one-key [d] still denies immediately with empty ReplyText.
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if m.denyModalOpen || cmd == nil {
		t.Fatalf("[d] must deny immediately without modal, got open=%v cmd=%v", m.denyModalOpen, cmd != nil)
	}
	m, _ = updateModel(t, m, cmd())
	client.mu.Lock()
	if len(client.decideCalls) != 2 || client.decideCalls[1].Action != "deny" || client.decideCalls[1].ReplyText != "" {
		client.mu.Unlock()
		t.Fatalf("unexpected instant [d] IPC call: %+v", client.decideCalls)
	}
	client.mu.Unlock()
}

func TestSanitizeTerminalTextCompleteUnterminatedBidiAndZeroWidth(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"csi_complete", "\x1b[31mred\x1b[0m text", "red text"},
		{"csi_unterminated", "safe\x1b[38;2;255;0", "safe"},
		{"osc_bel", "ok\x1b]52;c;cHdu\x07done", "okdone"},
		{"osc_st", "ok\x1b]0;spoof\x1b\\done", "okdone"},
		{"osc_unterminated", "ok\x1b]0;unterminated title", "ok"},
		{"dcs_complete", "a\x1bP1$r0m\x1b\\b", "ab"},
		{"dcs_unterminated", "a\x1bPunterminated dcs", "a"},
		{"apc_complete", "a\x1b_Gpayload\x1b\\b", "ab"},
		{"apc_unterminated", "a\x1b_unterminated apc", "a"},
		{"c1_csi_and_osc", "x\u009b31my\u009d0;bad\u009cz\u009b38;2", "xyz"},
		{"bidi_overrides_and_isolates", "safe\u202eevil\u202c\u2066iso\u2069", "safeeviliso"},
		{"zero_width_spoof", "rm\u200b -rf\u200d\ufeff /tmp", "rm -rf /tmp"},
		{"preserves_cjk_and_newlines", "代码检查\n第二行", "代码检查\n第二行"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeTerminalText(tc.in)
			if got != tc.want {
				t.Fatalf("sanitizeTerminalText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// Verify untrusted payloads in permission preview, card summary, and ViewDetail are stripped.
	now := time.Date(2026, 12, 26, 10, 20, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.PendingPermissions[0].ToolArgsJSON = `{"CommandLine":"echo \u001b]52;c;evil\u0007\u202eok\u001b[31"}`
	snap.Dispatches[0].Goal = "Fix \u202e\u200bauth\x1b_Gsecret\x1b\\"
	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 28})
	view := m.View()
	for _, forbidden := range []string{"\x1b]52;", "\u202e", "\u200b", "\x1b_G"} {
		if strings.Contains(view, forbidden) {
			t.Fatalf("board view leaked untrusted sequence %q", forbidden)
		}
	}
}

func TestHeaderInvariantsAcrossRequiredWidths(t *testing.T) {
	origProfile := lipgloss.ColorProfile()
	origDark := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(0) // TrueColor
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(origProfile)
		lipgloss.SetHasDarkBackground(origDark)
	})

	now := time.Date(2026, 12, 26, 10, 25, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.QuotaLow = true
	snap.QuotaRemainingPct = 15
	client := newMockIPCClient(snap)
	m := NewModel(Config{
		HostLabel: "test-host",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())

	for _, w := range []int{36, 42, 46, 110, 145} {
		m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: w, Height: 26})
		header := m.renderHeader(w)
		if h := lipgloss.Height(header); h != 1 {
			t.Errorf("width=%d: lipgloss.Height(header)=%d, want 1\n%q", w, h, header)
		}
		if strings.Contains(header, "\x1b[38;5;") || strings.Contains(header, "\x1b[48;5;") {
			t.Errorf("width=%d: header contains raw ANSI 256 sequence: %q", w, header)
		}
		assertNoTornCSI(t, header)
	}
}

func assertNoTornCSI(t *testing.T, s string) {
	t.Helper()
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			continue
		}
		if i+1 >= len(s) {
			t.Fatalf("dangling trailing ESC in %q", s)
		}
		if s[i+1] == '[' {
			closed := false
			for j := i + 2; j < len(s); j++ {
				if s[j] >= 0x40 && s[j] <= 0x7e {
					closed = true
					i = j
					break
				}
			}
			if !closed {
				t.Fatalf("torn/unterminated CSI sequence at offset %d in %q", i, s)
			}
		}
	}
}
