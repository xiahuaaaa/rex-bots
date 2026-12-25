package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

func sendLeftClick(t *testing.T, m Model, x, y int) (Model, tea.Cmd) {
	t.Helper()
	m, _ = updateModel(t, m, tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	return updateModel(t, m, tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft})
}

func findZone(zones []hitZone, match func(hitZone) bool) (hitZone, bool) {
	for _, z := range zones {
		if match(z) {
			return z, true
		}
	}
	return hitZone{}, false
}

func TestMouseHitMapWideAndNarrowClicksDoubleClickRightClickAndWheel(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Dispatches[0].CreatedAt = now.Add(-45 * time.Second)
	snap.Items = append(snap.Items, store.Item{
		ID:               "it_review_card",
		SpaceID:          "sp_ci",
		Title:            "Review auth plan",
		Status:           store.ItemStatusNeedsYou,
		NeedsYouKind:     store.NeedsYouPlanReview,
		Summary:          "Review rollout plan",
		DetailPath:       "/tmp/plan.md",
		ActiveDispatchID: "dsp_e5f6",
		Version:          1,
		UpdatedAt:        now.Add(-30 * time.Second),
	})

	client := newMockIPCClient(snap)
	chiefCalled := 0
	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		OpenChief: func(ctx context.Context) (string, error) {
			chiefCalled++
			return "Focused Chief pane", nil
		},
		CopyClipboard: func(string) error { return nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 140, Height: 36})

	// 1. Wide layout: click Space item #2 (ci-flaky-fix) -> filters to sp_ci, then click * all (#0).
	_, zones := m.renderFrame()
	sp2, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitSpace && z.spaceIdx == 2 })
	if !ok {
		t.Fatal("missing hitSpace zone for space index 2 in wide layout")
	}
	m, _ = sendLeftClick(t, m, sp2.x1+1, sp2.y1)
	if m.selectedSpace != "sp_ci" || m.focus != FocusSpaces {
		t.Fatalf("expected sp_ci selected after clicking space 2, got space=%q focus=%d", m.selectedSpace, m.focus)
	}

	_, zones = m.renderFrame()
	spAll, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitSpace && z.spaceIdx == 0 })
	if !ok {
		t.Fatal("missing hitSpace zone for * all")
	}
	m, _ = sendLeftClick(t, m, spAll.x1+1, spAll.y1)
	if m.selectedSpace != "" {
		t.Fatalf("expected * all after clicking space 0, got %q", m.selectedSpace)
	}

	// 2. Inline card buttons: [a] Allow, [d] Deny, [s] Step in on row 0 (permission card), [l] Leaf on row 1 (plan review).
	_, zones = m.renderFrame()
	for _, tc := range []struct {
		name   string
		rowIdx int
		action KeyAction
	}{
		{"allow", 0, ActionApprove},
		{"deny", 0, ActionDeny},
		{"step_in", 0, ActionStepIn},
		{"leaf", 1, ActionOpenLeaf},
	} {
		z, found := findZone(zones, func(z hitZone) bool {
			return z.kind == hitAction && z.rowIdx == tc.rowIdx && z.action == tc.action
		})
		if !found {
			t.Fatalf("missing inline hitAction zone for %s (row=%d action=%d)", tc.name, tc.rowIdx, tc.action)
		}
		var cmd tea.Cmd
		m, cmd = sendLeftClick(t, m, z.x1+1, z.y1)
		if cmd == nil {
			t.Fatalf("clicking inline %s returned nil cmd", tc.name)
		}
		m, _ = updateModel(t, m, cmd())
	}

	client.mu.Lock()
	if len(client.decideCalls) != 2 || client.decideCalls[0].Action != "approve" || client.decideCalls[1].Action != "deny" {
		t.Fatalf("unexpected decideCalls from inline clicks: %+v", client.decideCalls)
	}
	if len(client.stepInCalls) != 1 || client.stepInCalls[0] != "dsp_a1b2" {
		t.Fatalf("unexpected stepInCalls from inline click: %+v", client.stepInCalls)
	}
	if len(client.leafCalls) != 1 || client.leafCalls[0].Mode != "plan" {
		t.Fatalf("unexpected leafCalls from inline click: %+v", client.leafCalls)
	}
	client.mu.Unlock()

	// 3. Footer buttons: [c] Chief and [?] Help.
	_, zones = m.renderFrame()
	chiefBtn, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitFooterAction && z.action == ActionOpenChief })
	if !ok {
		t.Fatal("missing footer [c] Chief zone")
	}
	var cmd tea.Cmd
	m, cmd = sendLeftClick(t, m, chiefBtn.x1+1, chiefBtn.y1)
	if cmd == nil {
		t.Fatal("clicking footer [c] Chief returned nil cmd")
	}
	m, _ = updateModel(t, m, cmd())
	if chiefCalled != 1 {
		t.Fatalf("expected OpenChief called once via footer click, got %d", chiefCalled)
	}

	_, zones = m.renderFrame()
	helpBtn, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitFooterAction && z.action == ActionToggleHelp })
	if !ok {
		t.Fatal("missing footer [?] Help zone")
	}
	m, _ = sendLeftClick(t, m, helpBtn.x1+1, helpBtn.y1)
	if !m.showHelp || m.viewMode != ViewHelp {
		t.Fatalf("expected ViewHelp after clicking [?] Help, got mode=%d showHelp=%v", m.viewMode, m.showHelp)
	}
	// Right-click anywhere in ViewHelp closes help and returns to ViewBoard.
	m, _ = updateModel(t, m, tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonRight})
	if m.showHelp || m.viewMode != ViewBoard {
		t.Fatalf("expected right-click in help to return to board, got mode=%d showHelp=%v", m.viewMode, m.showHelp)
	}

	// 4. Single-click vs Double-click (>350ms does NOT open detail; <=350ms opens ViewDetail).
	_, zones = m.renderFrame()
	workerRowIdx := 2 // rows: 0=it_perm, 1=it_review_card, 2=dsp_c3d4
	workerZone, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitRow && z.rowIdx == workerRowIdx })
	if !ok {
		t.Fatalf("missing hitRow zone for worker row %d", workerRowIdx)
	}
	m, _ = sendLeftClick(t, m, workerZone.x1+2, workerZone.y1)
	if m.rowCursor != workerRowIdx || m.viewMode != ViewBoard {
		t.Fatalf("first click should select row %d in ViewBoard, got row=%d mode=%d", workerRowIdx, m.rowCursor, m.viewMode)
	}
	// Advance >350ms -> second click is treated as fresh single click, not double-click.
	now = now.Add(400 * time.Millisecond)
	m, _ = sendLeftClick(t, m, workerZone.x1+2, workerZone.y1)
	if m.viewMode != ViewBoard {
		t.Fatalf("click after 400ms must not trigger double-click detail view")
	}
	// Click different row within 100ms -> must not double-click.
	now = now.Add(100 * time.Millisecond)
	row0Zone, _ := findZone(zones, func(z hitZone) bool { return z.kind == hitRow && z.rowIdx == 0 })
	m, _ = sendLeftClick(t, m, row0Zone.x1+2, row0Zone.y1)
	if m.viewMode != ViewBoard || m.rowCursor != 0 {
		t.Fatalf("click on different row within 100ms must not open detail, got row=%d mode=%d", m.rowCursor, m.viewMode)
	}
	// Now click workerZone twice within 200ms -> opens ViewDetail!
	now = now.Add(500 * time.Millisecond)
	m, _ = sendLeftClick(t, m, workerZone.x1+2, workerZone.y1)
	now = now.Add(200 * time.Millisecond)
	m, cmd = sendLeftClick(t, m, workerZone.x1+2, workerZone.y1)
	if m.viewMode != ViewDetail || m.detailDispatchID != "dsp_c3d4" || cmd == nil {
		t.Fatalf("double-click within 200ms should open ViewDetail for dsp_c3d4, got mode=%d id=%q", m.viewMode, m.detailDispatchID)
	}
	m, _ = updateModel(t, m, cmd())

	// Wheel scroll inside ViewDetail + Back via footer [Esc/Enter] Back button.
	for seq := int64(1); seq <= 25; seq++ {
		m.mergeDetailProgressEvent(ipc.DispatchProgressEvent{
			Seq: seq, Timestamp: now, DispatchID: "dsp_c3d4", Kind: "tool_call", Title: "step", Status: "completed",
		}, int(seq))
	}
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 100, Height: 18})
	m.detailScroll = m.maxDetailScroll()
	m.detailFollow = true
	// Wheel up disables follow and scrolls up.
	m, _ = updateModel(t, m, tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	if m.detailFollow || m.detailScroll != m.maxDetailScroll()-1 {
		t.Fatalf("wheel-up in detail should pause follow and decrement scroll, got follow=%v scroll=%d max=%d",
			m.detailFollow, m.detailScroll, m.maxDetailScroll())
	}
	// Wheel down reaches bottom and re-enables follow.
	m, _ = updateModel(t, m, tea.MouseMsg{X: 10, Y: 10, Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if !m.detailFollow || m.detailScroll != m.maxDetailScroll() {
		t.Fatalf("wheel-down to bottom should re-enable follow, got follow=%v scroll=%d max=%d",
			m.detailFollow, m.detailScroll, m.maxDetailScroll())
	}
	// Right-click in ViewDetail returns to ViewBoard.
	m, _ = updateModel(t, m, tea.MouseMsg{X: 20, Y: 8, Action: tea.MouseActionPress, Button: tea.MouseButtonRight})
	if m.viewMode != ViewBoard {
		t.Fatalf("right-click in ViewDetail should return to ViewBoard, got mode=%d", m.viewMode)
	}

	// 5. Right-click a worker row in ViewBoard selects and opens ViewDetail directly.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 140, Height: 36})
	_, zones = m.renderFrame()
	workerZone, _ = findZone(zones, func(z hitZone) bool { return z.kind == hitRow && z.rowIdx == workerRowIdx })
	m, cmd = updateModel(t, m, tea.MouseMsg{X: workerZone.x1 + 2, Y: workerZone.y1, Action: tea.MouseActionPress, Button: tea.MouseButtonRight})
	if m.viewMode != ViewDetail || m.detailDispatchID != "dsp_c3d4" || cmd == nil {
		t.Fatalf("right-click on worker card should open ViewDetail, got mode=%d id=%q", m.viewMode, m.detailDispatchID)
	}
	// Click footer Back button to return to ViewBoard.
	_, detailZones := m.renderFrame()
	backBtn, ok := findZone(detailZones, func(z hitZone) bool { return z.kind == hitBack })
	if !ok {
		t.Fatal("missing hitBack zone in ViewDetail footer")
	}
	m, _ = sendLeftClick(t, m, backBtn.x1+1, backBtn.y1)
	if m.viewMode != ViewBoard {
		t.Fatalf("clicking Back footer button should return to ViewBoard, got mode=%d", m.viewMode)
	}

	// 6. Narrow layout (60x24): clicking top SPACE bar cycles Spaces, clicking worker row selects it.
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 60, Height: 24})
	_, narrowZones := m.renderFrame()
	spaceBar, ok := findZone(narrowZones, func(z hitZone) bool { return z.kind == hitSpace })
	if !ok {
		t.Fatal("missing narrow SPACE bar hitZone")
	}
	m, _ = sendLeftClick(t, m, spaceBar.x1+2, spaceBar.y1)
	if m.selectedSpace != "sp_auth" {
		t.Fatalf("clicking narrow SPACE bar once should select sp_auth, got %q", m.selectedSpace)
	}
	m, _ = sendLeftClick(t, m, spaceBar.x1+2, spaceBar.y1)
	if m.selectedSpace != "sp_ci" {
		t.Fatalf("clicking narrow SPACE bar twice should select sp_ci, got %q", m.selectedSpace)
	}
	m, _ = sendLeftClick(t, m, spaceBar.x1+2, spaceBar.y1)
	if m.selectedSpace != "" {
		t.Fatalf("clicking narrow SPACE bar thrice should wrap to * all, got %q", m.selectedSpace)
	}
}

func TestDragSelectionCJKANSIStrippingBorderCleanupAndJitterThreshold(t *testing.T) {
	now := time.Date(2026, 12, 23, 17, 5, 0, 0, time.UTC)
	snap := sampleSnapshot(now)
	snap.Dispatches[0].Goal = "中文进度测试: running auth checks"

	client := newMockIPCClient(snap)
	var copied []string
	m := NewModel(Config{
		HostLabel: "Mac mini",
		Now:       func() time.Time { return now },
		Dial:      func(ctx context.Context) (Client, error) { return client, nil },
		CopyClipboard: func(text string) error {
			copied = append(copied, text)
			return nil
		},
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 110, Height: 30})

	// Locate exact rows for worker dsp_c3d4 in the rendered frame.
	frame, zones := m.renderFrame()
	workerZone, ok := findZone(zones, func(z hitZone) bool { return z.kind == hitRow && z.rowIdx == 1 })
	if !ok {
		t.Fatalf("missing hitRow zone for worker row 1")
	}

	// Verify micro-jitter (Manhattan distance 1 < 2) is treated as a click, NOT a drag copy.
	m, _ = updateModel(t, m, tea.MouseMsg{X: workerZone.x1 + 2, Y: workerZone.y1, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: workerZone.x1 + 3, Y: workerZone.y1, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft})
	if m.drag.dragging {
		t.Fatal("1-cell micro-jitter must not enter dragging state")
	}
	m, _ = updateModel(t, m, tea.MouseMsg{X: workerZone.x1 + 3, Y: workerZone.y1, Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft})
	if len(copied) != 0 || m.rowCursor != 1 {
		t.Fatalf("micro-jitter should act as click on row 1 with 0 copies, got copied=%v row=%d", copied, m.rowCursor)
	}

	// Cross-line drag inside the right-hand Main Board pane spanning CJK text (`中文进度测试`),
	// ANSI colors, and `✓` icon on the next card — must NOT sweep in left SPACES sidebar text!
	startX := workerZone.x1 - 2 // left border `│` of Main Board pane (still >= sideW)
	startY := workerZone.y1
	endX := workerZone.x2 + 2 // right border `│` of Main Board pane
	endY := workerZone.y2 + 1 // spans into REVIEWING (`[✓]`) line

	m, _ = updateModel(t, m, tea.MouseMsg{X: startX, Y: startY, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: endX, Y: endY, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft})
	if !m.drag.dragging {
		t.Fatal("expected dragging=true after cross-line motion")
	}

	// While dragging inside Main Board, View() must overlay reverse-video `\x1b[7m...\x1b[27m`
	// ONLY on Main Board cells, never highlighting left SPACES sidebar entries.
	highlighted := m.View()
	if !strings.Contains(highlighted, "\x1b[7m") || !strings.Contains(highlighted, "\x1b[27m") {
		t.Fatal("expected reverse-video ANSI highlight in View() while dragging")
	}
	if !strings.Contains(highlighted, "中文进度测试") {
		t.Fatal("CJK text corrupted by drag highlight overlay")
	}
	if strings.Contains(highlighted, "\x1b[7m") {
		for _, line := range strings.Split(highlighted, "\n") {
			if strings.Contains(line, "ci-flaky-fix (1)") && strings.Contains(line, "\x1b[7m") {
				// Ensure the reverse-video span starts AFTER the left sidebar entry.
				if strings.Index(line, "\x1b[7m") < strings.Index(line, "ci-flaky-fix (1)") {
					t.Fatalf("left SPACES sidebar should not be highlighted during Main Board drag:\n%q", line)
				}
			}
		}
	}

	// Release copies clean text to clipboard and updates banner.
	m, _ = updateModel(t, m, tea.MouseMsg{X: endX, Y: endY, Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft})
	if m.drag.active || m.drag.dragging {
		t.Fatal("drag state must reset on mouse release")
	}
	if len(copied) != 1 {
		t.Fatalf("expected 1 clipboard copy, got %d", len(copied))
	}
	got := copied[0]
	if strings.Contains(got, "\x1b") {
		t.Fatalf("copied text contains raw ANSI escape sequence: %q", got)
	}
	for _, border := range []string{"│", "╭", "╮", "╰", "╯"} {
		if strings.Contains(got, border) {
			t.Fatalf("copied text leaked box border %q: %q", border, got)
		}
	}
	// Verify zero left-sidebar SPACES contamination on lines 2 & 3!
	for _, sidebarLeak := range []string{"* all", "auth-refactor (2)", "ci-flaky-fix (1)", "SPACES"} {
		if strings.Contains(got, sidebarLeak) {
			t.Fatalf("Main Board multi-line drag leaked left sidebar text %q:\n--- COPIED ---\n%q", sidebarLeak, got)
		}
	}
	ic := IconsForMode(IconModeNerd)
	wantExactMulti := strings.Join([]string{
		"▸  " + ic.Working + " WORKING  dsp_c3d4 · auth-refactor · [wt] · gemini-4-carbon (high)",
		"Step: 中文进度测试: running auth checks",
		ic.Reviewing + " REVIEWING  dsp_e5f6 · ci-flaky-fix · reviewer (locked)",
	}, "\n")
	if got != wantExactMulti {
		t.Fatalf("exact Main Board multi-line copy mismatch:\ngot:  %q\nwant: %q", got, wantExactMulti)
	}
	if !strings.HasPrefix(m.statusBanner, "Copied ") || !strings.HasSuffix(m.statusBanner, " chars") || m.bannerIsErr {
		t.Fatalf("expected 'Copied N chars' banner, got %q (err=%v)", m.statusBanner, m.bannerIsErr)
	}

	// Reverse drag (bottom-right -> top-left) inside Main Board must produce the exact same clean copy
	// with zero sidebar leakage.
	m, _ = updateModel(t, m, tea.MouseMsg{X: endX, Y: endY, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: startX, Y: startY, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: startX, Y: startY, Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft})
	if len(copied) != 2 {
		t.Fatalf("expected 2nd clipboard copy from reverse drag, got %d", len(copied))
	}
	if copied[1] != wantExactMulti {
		t.Fatalf("reverse drag copy mismatch:\ngot:  %q\nwant: %q", copied[1], wantExactMulti)
	}

	// Also verify multi-line drag inside the left SPACES sidebar clips cleanly to SPACES only.
	sp0, ok0 := findZone(zones, func(z hitZone) bool { return z.kind == hitSpace && z.spaceIdx == 0 })
	sp2, ok2 := findZone(zones, func(z hitZone) bool { return z.kind == hitSpace && z.spaceIdx == 2 })
	if !ok0 || !ok2 {
		t.Fatal("missing hitSpace zones 0 and 2")
	}
	m, _ = updateModel(t, m, tea.MouseMsg{X: sp0.x1, Y: sp0.y1, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: sp2.x2, Y: sp2.y1, Action: tea.MouseActionMotion, Button: tea.MouseButtonLeft})
	m, _ = updateModel(t, m, tea.MouseMsg{X: sp2.x2, Y: sp2.y1, Action: tea.MouseActionRelease, Button: tea.MouseButtonLeft})
	if len(copied) != 3 {
		t.Fatalf("expected 3rd clipboard copy from Spaces drag, got %d", len(copied))
	}
	if strings.Contains(copied[2], "PERMISSION") || strings.Contains(copied[2], "dsp_a1b2") {
		t.Fatalf("left SPACES drag leaked right Main Board text: %q", copied[2])
	}
	if !strings.Contains(copied[2], "* all (3)") || !strings.Contains(copied[2], "ci-flaky-fix (1)") {
		t.Fatalf("left SPACES drag missing expected space lines: %q", copied[2])
	}

	// Direct unit check on exact single-line CJK + ANSI + border extraction (byte-for-byte).
	styled := "│ " + defaultTheme.WorkingTag.Render("▸ 中文进度测试 ✓ ok") + "   │"
	// Visual columns: 0:'│', 1:' ', 2:'▸', 3:' ', 4-5:'中', 6-7:'文', 8-9:'进', 10-11:'度', 12-13:'测', 14-15:'试', 16:' ', 17:'✓', 18:' ', 19:'o', 20:'k'
	exact := extractSelectionFromFrame(styled, dragState{active: true, dragging: true, anchorX: 4, anchorY: 0, curX: 20, curY: 0})
	if exact != "中文进度测试 ✓ ok" {
		t.Fatalf("exact CJK extraction mismatch: got %q, want %q", exact, "中文进度测试 ✓ ok")
	}
	// Clicking right half of double-width rune '中' (col 5) through left half of '文' (col 6) includes both cleanly.
	halfHit := extractSelectionFromFrame(styled, dragState{active: true, dragging: true, anchorX: 5, anchorY: 0, curX: 6, curY: 0})
	if halfHit != "中文" {
		t.Fatalf("half-cell CJK boundary extraction mismatch: got %q, want %q", halfHit, "中文")
	}
	// Highlighting across the half-cell CJK boundary must never split UTF-8 bytes.
	hl := applyDragHighlight(styled, dragState{active: true, dragging: true, anchorX: 5, anchorY: 0, curX: 6, curY: 0})
	if !strings.Contains(hl, "\x1b[7m中文\x1b[27m") {
		t.Fatalf("expected intact CJK reverse highlight, got %q", hl)
	}
	_ = frame
	_ = lipgloss.Width
}

func TestOSC52FormatAndMousePassthroughToggle(t *testing.T) {
	// Verify OSC 52 sequence encoding.
	seq := formatOSC52("hello 中文")
	want := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte("hello 中文")) + "\a"
	if seq != want {
		t.Fatalf("formatOSC52 mismatch: got %q want %q", seq, want)
	}

	now := time.Date(2026, 12, 23, 17, 10, 0, 0, time.UTC)
	client := newMockIPCClient(sampleSnapshot(now))
	var oscBuf bytes.Buffer
	m := NewModel(Config{
		HostLabel:    "Mac mini",
		StatusWriter: &oscBuf,
		Now:          func() time.Time { return now },
		Dial:         func(ctx context.Context) (Client, error) { return client, nil },
	})
	m, _ = updateModel(t, m, m.Init()())
	m, _ = updateModel(t, m, tea.WindowSizeMsg{Width: 140, Height: 34})

	// Press 'M' -> enables Rex native select mode, emits tea.DisableMouse, shows header badge & banner.
	var cmd tea.Cmd
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'M'}})
	if !m.mousePassthrough || cmd == nil {
		t.Fatalf("expected mousePassthrough=true and DisableMouse cmd, got pass=%v cmd=%v", m.mousePassthrough, cmd != nil)
	}
	if cmd() != tea.DisableMouse() {
		t.Fatalf("expected tea.DisableMouse msg, got %T", cmd())
	}
	if m.statusBanner != "Mouse: Rex native select mode (press M to restore board clicks)" {
		t.Fatalf("unexpected disable banner: %q", m.statusBanner)
	}
	if !strings.Contains(m.View(), "[Native Select]") {
		t.Fatalf("expected [Native Select] indicator in header:\n%s", m.View())
	}

	// Press 'M' again -> restores interactive board mouse mode, emits tea.EnableMouseCellMotion.
	m, cmd = updateModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'M'}})
	if m.mousePassthrough || cmd == nil {
		t.Fatalf("expected mousePassthrough=false and EnableMouseCellMotion cmd, got pass=%v cmd=%v", m.mousePassthrough, cmd != nil)
	}
	if cmd() != tea.EnableMouseCellMotion() {
		t.Fatalf("expected tea.EnableMouseCellMotion msg, got %T", cmd())
	}
	if m.statusBanner != "Mouse: interactive board mode" {
		t.Fatalf("unexpected restore banner: %q", m.statusBanner)
	}
	if strings.Contains(m.View(), "[Native Select]") {
		t.Fatalf("[Native Select] indicator should disappear when interactive mouse is restored")
	}
}
