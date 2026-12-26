package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const doubleClickWindow = 350 * time.Millisecond

// hitKind classifies clickable UI regions registered during frame layout.
type hitKind int

const (
	hitNone hitKind = iota
	hitSpace
	hitRow
	hitAction
	hitBack
	hitFooterAction
	hitSectionToggle
)

// hitZone is an inclusive rectangular bounding box (`[x1, x2]` × `[y1, y2]`)
// registered by renderFrame so mouse click dispatch shares the exact layout
// geometry with View() with zero duplicated row math.
type hitZone struct {
	x1, y1   int
	x2, y2   int
	kind     hitKind
	spaceIdx int
	rowIdx   int
	action   KeyAction
}

func (z hitZone) contains(x, y int) bool {
	return x >= z.x1 && x <= z.x2 && y >= z.y1 && y <= z.y2
}

// hitTest returns the highest-priority hitZone covering (x, y). Inline action
// buttons and footer buttons take precedence over their enclosing card zones;
// otherwise the most recently registered zone wins.
func hitTest(zones []hitZone, x, y int) (hitZone, bool) {
	bestPriority := -1
	var best hitZone
	found := false
	for _, z := range zones {
		if !z.contains(x, y) {
			continue
		}
		prio := hitKindPriority(z.kind)
		if !found || prio >= bestPriority {
			best = z
			bestPriority = prio
			found = true
		}
	}
	return best, found
}

func hitKindPriority(k hitKind) int {
	switch k {
	case hitAction, hitFooterAction, hitBack, hitSectionToggle:
		return 3
	case hitSpace:
		return 2
	case hitRow:
		return 1
	default:
		return 0
	}
}

// collectInlineActionZones scans a rendered hint line at screen coordinate
// (originX, screenY) and registers clickable hitZones for every `[k] Label`
// segment present on that line.
func collectInlineActionZones(plainHint string, originX, screenY, rowIdx int, kind hitKind, specs []inlineButtonSpec) []hitZone {
	var zones []hitZone
	for _, sp := range specs {
		idx := strings.Index(plainHint, sp.token)
		if idx < 0 {
			continue
		}
		x1 := originX + lipgloss.Width(plainHint[:idx])
		w := lipgloss.Width(sp.token)
		if w <= 0 {
			continue
		}
		zones = append(zones, hitZone{
			x1:     x1,
			y1:     screenY,
			x2:     x1 + w - 1,
			y2:     screenY,
			kind:   kind,
			rowIdx: rowIdx,
			action: sp.action,
		})
	}
	return zones
}

type inlineButtonSpec struct {
	token  string
	action KeyAction
}

// handleMouse routes wheel scroll, right-click open/back, left-button drag
// selection with auto-copy, and single/double-click Hit-Map interaction.
func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.denyModalOpen {
		return m, nil
	}
	// Wheel events work immediately on press regardless of drag state.
	if msg.Action == tea.MouseActionPress {
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.handleWheel(-1)
			return m, nil
		case tea.MouseButtonWheelDown:
			m.handleWheel(1)
			return m, nil
		case tea.MouseButtonRight:
			m.drag = dragState{}
			return m.handleRightClick(msg.X, msg.Y)
		case tea.MouseButtonLeft:
			m.drag = dragState{
				active:   true,
				dragging: false,
				anchorX:  msg.X,
				anchorY:  msg.Y,
				curX:     msg.X,
				curY:     msg.Y,
			}
			return m, nil
		}
		return m, nil
	}

	if msg.Action == tea.MouseActionMotion {
		if m.drag.active {
			m.drag.curX = msg.X
			m.drag.curY = msg.Y
			if !m.drag.dragging && m.drag.manhattanDistance(msg.X, msg.Y) >= dragMotionThreshold {
				m.drag.dragging = true
			}
			m.drag.clipMinX, m.drag.clipMaxX = m.dragPaneClipBounds(m.drag.anchorX, m.drag.curX)
		}
		return m, nil
	}

	if msg.Action == tea.MouseActionRelease {
		if !m.drag.active {
			return m, nil
		}
		d := m.drag
		d.curX = msg.X
		d.curY = msg.Y
		if !d.dragging && d.manhattanDistance(msg.X, msg.Y) >= dragMotionThreshold {
			d.dragging = true
		}
		d.clipMinX, d.clipMaxX = m.dragPaneClipBounds(d.anchorX, d.curX)
		m.drag = dragState{}

		if d.dragging {
			frame, _ := m.renderFrame()
			selected := extractSelectionFromFrame(frame, d)
			if selected == "" {
				return m, nil
			}
			if err := m.copyToClipboard(selected); err != nil {
				m.statusBanner = fmt.Sprintf("Copy failed: %v", err)
				m.bannerIsErr = true
				return m, nil
			}
			m.statusBanner = fmt.Sprintf("Copied %d chars", utf8.RuneCountInString(selected))
			m.bannerIsErr = false
			return m, nil
		}

		// Micro-jitter (<2 cells) or stationary click -> dispatch via single-source Hit-Map.
		return m.handleLeftClick(msg.X, msg.Y)
	}

	return m, nil
}

func (m *Model) handleWheel(delta int) {
	if m.denyModalOpen {
		return
	}
	switch {
	case m.showHelp || m.viewMode == ViewHelp:
		m.scrollHelp(delta)
	case m.viewMode == ViewDetail:
		m.scrollDetail(delta)
	default:
		if m.maxBoardScroll() > 0 {
			m.scrollBoard(delta)
		} else {
			m.moveRowCursor(delta)
		}
	}
}

func (m Model) handleRightClick(x, y int) (tea.Model, tea.Cmd) {
	if m.showHelp || m.viewMode == ViewHelp {
		m.closeHelp()
		return m, nil
	}
	if m.viewMode == ViewDetail {
		m.closeDetail()
		return m, nil
	}

	_, zones := m.renderFrame()
	z, ok := hitTest(zones, x, y)
	if !ok {
		return m, nil
	}
	if z.kind == hitRow || z.kind == hitAction {
		rows := m.visibleRows()
		if z.rowIdx >= 0 && z.rowIdx < len(rows) {
			m.focus = FocusBoard
			m.setRowCursor(z.rowIdx, false)
			if m.selectedDispatchID() != "" {
				return m.openSelectedDetail()
			}
		}
	}
	return m, nil
}

func (m Model) handleLeftClick(x, y int) (tea.Model, tea.Cmd) {
	_, zones := m.renderFrame()
	z, ok := hitTest(zones, x, y)
	if !ok {
		return m, nil
	}

	switch z.kind {
	case hitBack:
		if m.showHelp || m.viewMode == ViewHelp {
			m.closeHelp()
		} else if m.viewMode == ViewDetail {
			m.closeDetail()
		}
		return m, nil

	case hitFooterAction:
		if m.showHelp || m.viewMode == ViewHelp {
			if z.action == ActionToggleHelp {
				m.closeHelp()
				return m, nil
			}
			if z.action == ActionQuit {
				m.quitting = true
				m.cleanup()
				return m, tea.Quit
			}
			return m, nil
		}
		if m.viewMode == ViewDetail {
			return m.handleDetailKey("", z.action, z.action != ActionUnknown)
		}
		return m.dispatchKeyAction(z.action)

	case hitSpace:
		if m.showHelp || m.viewMode != ViewBoard {
			return m, nil
		}
		m.resetClickTracking()
		if m.isNarrow() {
			// Clicking the narrow SPACE bar cycles through * all -> space 1 -> ... -> * all.
			total := len(m.spaces) + 1
			if total > 1 {
				m.spaceCursor = (m.spaceCursor + 1) % total
				m.syncSelectedSpace()
			}
			m.focus = FocusBoard
			return m, nil
		}
		if z.spaceIdx >= 0 && z.spaceIdx <= len(m.spaces) {
			m.focus = FocusSpaces
			m.spaceCursor = z.spaceIdx
			m.syncSelectedSpace()
		}
		return m, nil

	case hitAction:
		if m.showHelp || m.viewMode != ViewBoard {
			return m, nil
		}
		rows := m.visibleRows()
		if z.rowIdx < 0 || z.rowIdx >= len(rows) {
			return m, nil
		}
		m.focus = FocusBoard
		m.setRowCursor(z.rowIdx, false)
		m.resetClickTracking()
		return m.dispatchKeyAction(z.action)

	case hitSectionToggle:
		if m.showHelp || m.viewMode != ViewBoard {
			return m, nil
		}
		m.resetClickTracking()
		if z.action == ActionTogglePlanned {
			m.plannedExpanded = !m.plannedExpanded
			m.syncRowSelection()
		}
		return m, nil

	case hitRow:
		if m.showHelp || m.viewMode != ViewBoard {
			return m, nil
		}
		rows := m.visibleRows()
		if z.rowIdx < 0 || z.rowIdx >= len(rows) {
			return m, nil
		}
		m.focus = FocusBoard
		m.setRowCursor(z.rowIdx, false)
		if rows[z.rowIdx].Kind == RowPlannedHeader {
			m.resetClickTracking()
			m.plannedExpanded = !m.plannedExpanded
			m.syncRowSelection()
			return m, nil
		}

		now := m.cfg.Now()
		isDouble := m.lastClickRow == z.rowIdx && !m.lastClickAt.IsZero() && now.Sub(m.lastClickAt) <= doubleClickWindow
		if isDouble {
			m.resetClickTracking()
			if m.selectedDispatchID() != "" {
				return m.openSelectedDetail()
			}
			return m, nil
		}
		m.lastClickRow = z.rowIdx
		m.lastClickAt = now
		return m, nil
	}

	return m, nil
}

func (m *Model) resetClickTracking() {
	m.lastClickRow = -1
	m.lastClickAt = time.Time{}
}

// dragPaneClipBounds returns horizontal column bounds [minX, maxX] when both
// drag endpoints fall inside the same side-by-side pane of wide ViewBoard, so
// multi-line selection inside Main Board never pulls in left SPACES sidebar
// text (and vice versa). Returns (0, 0) for single-pane or cross-pane drags.
func (m Model) dragPaneClipBounds(xA, xB int) (int, int) {
	if m.showHelp || m.viewMode != ViewBoard || m.isNarrow() {
		return 0, 0
	}
	w := m.width
	if w <= 0 {
		w = 100
	}
	sideW := m.sidebarWidth()
	chatW := 0
	if m.chatPane != nil && w >= 120 {
		chatW = w / 3
		if chatW < 34 {
			chatW = 34
		}
	}
	mainEnd := w - chatW - 1

	// Both endpoints in left SPACES pane [0, sideW-1]
	if xA < sideW && xB < sideW {
		return 0, sideW - 1
	}
	// Both endpoints in middle/right Main Board pane [sideW, mainEnd]
	if xA >= sideW && xB >= sideW && xA <= mainEnd && xB <= mainEnd {
		return sideW, mainEnd
	}
	// Both endpoints in L3 Chat pane [mainEnd+1, w-1]
	if chatW > 0 && xA > mainEnd && xB > mainEnd {
		return mainEnd + 1, w - 1
	}
	return 0, 0
}
