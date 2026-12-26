package tui

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

var (
	reMDHeading    = regexp.MustCompile(`^\s*#{1,6}\s+`)
	reMDListPrefix = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	reMDBlockquote = regexp.MustCompile(`^\s*>\s*`)
	reMDLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	reMDInlineCode = regexp.MustCompile("`([^`]*)`")
	reMDBoldStar   = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reMDBoldUnder  = regexp.MustCompile(`__([^_]+)__`)
	reMDItalicStar = regexp.MustCompile(`\*([^*\s][^*]*?)\*`)
)

// sanitizeCardSummary strips raw Markdown syntax (headings, list markers,
// bold/italic/backtick markup, links) and collapses multi-line text into a
// crisp single-line summary for board list cards. Full multi-line reports
// remain intact inside ViewDetail.
func sanitizeCardSummary(raw string) string {
	raw = sanitizeTerminalText(raw)
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	rawLines := strings.Split(norm, "\n")

	var cleaned []string
	for _, line := range rawLines {
		s := strings.TrimSpace(line)
		if s == "" || isBoxBorderLine(s) {
			continue
		}
		// Skip fenced code block delimiter lines (```go, ```).
		if strings.HasPrefix(s, "```") {
			continue
		}
		// Strip repeated heading / blockquote / list prefixes (e.g. "### 1. **Title**").
		for {
			prev := s
			s = reMDHeading.ReplaceAllString(s, "")
			s = reMDBlockquote.ReplaceAllString(s, "")
			s = reMDListPrefix.ReplaceAllString(s, "")
			s = strings.TrimSpace(s)
			if s == prev {
				break
			}
		}
		if s == "" {
			continue
		}
		s = reMDLink.ReplaceAllString(s, "$1")
		s = reMDInlineCode.ReplaceAllString(s, "$1")
		s = reMDBoldStar.ReplaceAllString(s, "$1")
		s = reMDBoldUnder.ReplaceAllString(s, "$1")
		s = reMDItalicStar.ReplaceAllString(s, "$1")
		// Remove any leftover unbalanced markdown markers (`**`, `__`, `` ` ``, leading `#`).
		s = strings.ReplaceAll(s, "**", "")
		s = strings.ReplaceAll(s, "__", "")
		s = strings.ReplaceAll(s, "`", "")
		s = strings.TrimLeft(s, "# ")
		s = strings.Join(strings.Fields(s), " ")
		if s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return sanitizeProgressText(strings.Join(cleaned, " · "))
}

func isBoxBorderLine(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	for _, r := range trimmed {
		switch r {
		case '-', '=', '_', '*', '─', '━', '═', ' ':
			continue
		default:
			return false
		}
	}
	return len(trimmed) >= 3
}

// View renders the L2 dashboard (DESIGN.md §4), automatically collapsing into
// a single-column mobile/split-friendly view on narrow terminals (<86 cols).
func (m Model) View() string {
	if m.quitting {
		return ""
	}
	frame, _ := m.renderFrame()
	if m.drag.dragging {
		return applyDragHighlight(frame, m.drag)
	}
	return frame
}

// renderFrame builds the full dashboard frame and its exact screen-coordinate
// hitZones from a single layout pass so View() and handleMouse never drift.
func (m Model) renderFrame() (string, []hitZone) {
	w := m.width
	if w <= 0 {
		w = 100
	}
	h := m.height
	if h <= 0 {
		h = 28
	}

	header := m.renderHeader(w)
	headerH := lipgloss.Height(header)
	bannerH := 0
	if m.hasBanner() {
		bannerH = 1
	}
	modalH := 0
	if m.denyModalOpen {
		modalH = 1
	}

	// Measure footer height before sizing body; render with exact Y coordinates after body.
	footerPreview, _ := m.renderFooterWithZones(w, 0)
	footerH := lipgloss.Height(footerPreview)

	bodyHeight := h - headerH - footerH - bannerH - modalH
	if bodyHeight < 6 {
		bodyHeight = 6
	}

	var (
		body      string
		bodyZones []hitZone
	)
	bodyOriginY := headerH
	switch {
	case m.showHelp || m.viewMode == ViewHelp:
		body = m.renderHelpOverlay(w, bodyHeight)
	case m.viewMode == ViewDetail:
		body = m.renderDetailView(w, bodyHeight)
	case m.isNarrow():
		body, bodyZones = m.renderNarrowBodyWithZones(w, bodyHeight, bodyOriginY)
	default:
		body, bodyZones = m.renderWideBodyWithZones(w, bodyHeight, bodyOriginY)
	}

	bodyActualH := lipgloss.Height(body)
	nextOriginY := headerH + bodyActualH
	banner, bannerZones := m.renderBannerWithZones(w, nextOriginY)
	if banner != "" {
		nextOriginY += lipgloss.Height(banner)
	}
	denyModal := ""
	if m.denyModalOpen {
		denyModal = m.renderDenyModalBar(w)
		nextOriginY += lipgloss.Height(denyModal)
	}
	footerOriginY := nextOriginY
	footer, footerZones := m.renderFooterWithZones(w, footerOriginY)

	zones := make([]hitZone, 0, len(bodyZones)+len(bannerZones)+len(footerZones))
	zones = append(zones, bodyZones...)
	zones = append(zones, bannerZones...)
	zones = append(zones, footerZones...)

	parts := []string{header, body}
	if banner != "" {
		parts = append(parts, banner)
	}
	if denyModal != "" {
		parts = append(parts, denyModal)
	}
	parts = append(parts, footer)
	return lipgloss.JoinVertical(lipgloss.Left, parts...), zones
}

func (m Model) mascotState() MascotState {
	if m.quotaLow {
		return MascotQuotaLow
	}
	if len(m.allNeedsYouRows()) > 0 {
		return MascotNeedsYou
	}
	if m.activeSlots > 0 || len(m.allActiveWorkerRows()) > 0 {
		return MascotWorking
	}
	return MascotAllClear
}

func (m Model) renderSlotDots() string {
	maxS := m.maxSlots
	if maxS <= 0 {
		maxS = defaultMaxSlots
	}
	if maxS > 6 {
		maxS = 6
	}
	act := m.activeSlots
	if act < 0 {
		act = 0
	}
	if act > maxS {
		act = maxS
	}
	return strings.Repeat(m.icons.SlotFull, act) + strings.Repeat(m.icons.SlotEmpty, maxS-act)
}

// renderHeader uses constraint-driven priority budgeting so narrow panes (e.g.
// 42% Rex split) NEVER hard-truncate core counts like `[Needs You: N]` or slot
// indicators: brand + slot dots + Needs You + Quota win first; host label and
// today metrics progressively appear as horizontal space permits.
func (m Model) renderHeader(width int) string {
	th := m.theme
	ic := m.icons
	allNY := len(m.allNeedsYouRows())
	ints := int64(0)
	tok := int64(0)
	if m.todayMetrics != nil {
		ints = m.todayMetrics.HumanInterruptions
		tok = m.todayMetrics.TotalTokens
	}

	avail := width - 2
	if avail < 20 {
		avail = 20
	}

	brandShort := fmt.Sprintf("%s rex-bots", ic.Brand)
	connSuffix := ""
	if m.connState != ConnConnected {
		connSuffix = fmt.Sprintf(" (%s)", m.connState)
	}
	nativeBadge := ""
	if m.mousePassthrough {
		nativeBadge = " [Native Select]"
	}

	slotDots := m.renderSlotDots()
	workersFullPlain := fmt.Sprintf("[%s Workers %d/%d]", slotDots, m.activeSlots, m.maxSlots)
	workersWeightedPlain := workersFullPlain
	if m.slotWeightCap > 0 {
		workersWeightedPlain = fmt.Sprintf("[%s Workers %d/%d · W %d/%d]", slotDots, m.activeSlots, m.maxSlots, m.slotWeightUsed, m.slotWeightCap)
	}
	workersCompactPlain := fmt.Sprintf("[%s %d/%d]", slotDots, m.activeSlots, m.maxSlots)
	workersTinyPlain := fmt.Sprintf("[%d/%d]", m.activeSlots, m.maxSlots)
	workersWeighted := th.BadgeWorkers.Render(workersWeightedPlain)
	workersFull := th.BadgeWorkers.Render(workersFullPlain)
	workersCompact := th.BadgeWorkers.Render(workersCompactPlain)
	workersTiny := th.BadgeWorkers.Render(workersTinyPlain)

	nyStyle := th.BadgeOk
	if allNY > 0 {
		nyStyle = th.BadgeNeedsYou
	}
	nyFullPlain := fmt.Sprintf("[Needs You: %d]", allNY)
	nyCompactPlain := fmt.Sprintf("[%s Needs You: %d]", ic.NeedsYou, allNY)
	if allNY == 0 {
		nyCompactPlain = nyFullPlain
	}
	nyShortPlain := fmt.Sprintf("[NY:%d]", allNY)
	nyFull := nyStyle.Render(nyFullPlain)
	nyCompact := nyStyle.Render(nyCompactPlain)
	nyShort := nyStyle.Render(nyShortPlain)

	metricsFull := th.BadgeMetrics.Render(fmt.Sprintf("[Today: %d ints · %s tok]", ints, formatTokenCompact(tok)))
	metricsCompact := th.BadgeMetrics.Render(fmt.Sprintf("[%di·%s]", ints, formatTokenCompact(tok)))

	quotaFull := ""
	quotaCompact := ""
	quotaCompactPlain := ""
	quotaTiny := ""
	quotaTinyPlain := ""
	if m.quotaLow {
		quotaFull = th.BadgeQuotaWarn.Render(m.formatQuotaBadge(false))
		quotaCompactPlain = m.formatQuotaBadge(true)
		quotaCompact = th.BadgeQuotaWarn.Render(quotaCompactPlain)
		if m.quotaRemainingPct > 0 {
			quotaTinyPlain = fmt.Sprintf("[%s Q:%d%%]", ic.Quota, m.quotaRemainingPct)
		} else {
			quotaTinyPlain = fmt.Sprintf("[%s Q!]", ic.Quota)
		}
		quotaTiny = th.BadgeQuotaWarn.Render(quotaTinyPlain)
	}

	buildLeft := func(includeHost, includeConn, includeNative bool) string {
		styled := th.HeaderBrand.Render(brandShort)
		if includeHost {
			styled += th.HeaderHost.Render(" · " + m.cfg.HostLabel)
		}
		if includeConn && connSuffix != "" {
			styled += th.HeaderHost.Render(connSuffix)
		}
		if includeNative && nativeBadge != "" {
			styled += th.BadgeNativeMouse.Render(nativeBadge)
		}
		return styled
	}

	// Join badges with a HeaderBg-styled space so TrueColor terminals never
	// show unstyled background holes between inner Lip Gloss Reset spans.
	headerSpace := th.HeaderGap.Render(" ")
	joinBadges := func(items ...string) string {
		var nonEmpty []string
		for _, s := range items {
			if s != "" {
				nonEmpty = append(nonEmpty, s)
			}
		}
		return strings.Join(nonEmpty, headerSpace)
	}

	type headerCandidate struct {
		left  string
		right string
	}

	candidates := []headerCandidate{
		// Tier 1: Full wide header (brand + host + conn + native + slot-dots/weighted Workers + Needs You + Quota + full Today)
		{
			left:  buildLeft(true, true, true),
			right: joinBadges(workersWeighted, nyFull, quotaFull, metricsFull),
		},
		// Tier 1b: Wide header without weighted suffix when tight with host/quota/metrics
		{
			left:  buildLeft(true, true, true),
			right: joinBadges(workersFull, nyFull, quotaFull, metricsFull),
		},
		// Tier 2: Compact Workers dots + full Needs You + compact Quota + full Today (with host)
		{
			left:  buildLeft(true, true, true),
			right: joinBadges(workersCompact, nyFull, quotaCompact, metricsFull),
		},
		// Tier 3: Drop host, keep brand + slot-dots Workers + full Needs You + compact Quota + full Today
		{
			left:  buildLeft(false, true, true),
			right: joinBadges(workersCompact, nyFull, quotaCompact, metricsFull),
		},
		// Tier 4: Drop host, compact Today metrics, keep full Needs You + Quota intact
		{
			left:  buildLeft(false, true, true),
			right: joinBadges(workersCompact, nyFull, quotaCompact, metricsCompact),
		},
		// Tier 5: Narrow split (~48-68 cols): brand + slot-dots + full Needs You + compact Quota (drop Today)
		{
			left:  buildLeft(false, false, true),
			right: joinBadges(workersCompact, nyFull, quotaCompact),
		},
		// Tier 6: Very narrow (~38-47 cols): brand + tiny slots + Needs You + compact Quota
		{
			left:  buildLeft(false, false, false),
			right: joinBadges(workersTiny, nyCompact, quotaCompact),
		},
		// Tier 7: Ultra narrow (~32-44 cols with quotaLow): brand + tiny slots + NY:N + compact Quota
		{
			left:  buildLeft(false, false, false),
			right: joinBadges(workersTiny, nyShort, quotaCompact),
		},
		// Tier 8: Extreme narrow (~26-38 cols with quotaLow): brand + tiny slots + NY:N + tiny Quota
		{
			left:  buildLeft(false, false, false),
			right: joinBadges(workersTiny, nyShort, quotaTiny),
		},
	}

	for _, c := range candidates {
		lw := lipgloss.Width(c.left)
		rw := lipgloss.Width(c.right)
		if lw+rw+1 <= avail {
			gap := avail - lw - rw
			return th.HeaderBar.Width(width).Render(c.left + th.HeaderGap.Render(strings.Repeat(" ", gap)) + c.right)
		}
	}

	// Final fallback for extreme terminals (<26 cols): truncate PLAIN text BEFORE styling
	// so ANSI escape sequences are never torn mid-sequence.
	var plainParts []string
	plainParts = append(plainParts, workersTinyPlain, nyShortPlain)
	if quotaTinyPlain != "" {
		plainParts = append(plainParts, quotaTinyPlain)
	}
	fallbackPlain := truncateWidth(strings.Join(plainParts, " "), avail)
	if pad := avail - lipgloss.Width(fallbackPlain); pad > 0 {
		fallbackPlain += strings.Repeat(" ", pad)
	}
	return th.HeaderBar.Width(width).Render(fallbackPlain)
}

func (m Model) formatQuotaResetSuffix() string {
	raw := strings.TrimSpace(m.quotaResetsAt)
	if raw == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		ts, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return ""
		}
	}
	return " ↻" + ts.Local().Format("15:04")
}

func (m Model) formatQuotaBadge(compact bool) string {
	ic := m.icons
	resetSuffix := m.formatQuotaResetSuffix()
	if m.quotaRemainingPct > 0 {
		if compact {
			if resetSuffix != "" {
				return fmt.Sprintf("[%s %d%%%s]", ic.Quota, m.quotaRemainingPct, resetSuffix)
			}
			return fmt.Sprintf("[%s Quota %d%% · Paused]", ic.Quota, m.quotaRemainingPct)
		}
		if resetSuffix != "" {
			return fmt.Sprintf("[%s Quota: %d%%%s · BG Paused]", ic.Quota, m.quotaRemainingPct, resetSuffix)
		}
		return fmt.Sprintf("[%s Quota: %d%% · BG Paused]", ic.Quota, m.quotaRemainingPct)
	}
	if msg := strings.TrimSpace(m.quotaMessage); msg != "" {
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "429") || strings.Contains(lower, "cooldown") || strings.Contains(lower, "rate") {
			if compact {
				if resetSuffix != "" {
					return fmt.Sprintf("[%s 429%s]", ic.Quota, resetSuffix)
				}
				return fmt.Sprintf("[%s Quota: 429 Cooldown]", ic.Quota)
			}
			return fmt.Sprintf("[%s Quota: Cooldown%s · BG Paused]", ic.Quota, resetSuffix)
		}
		if compact {
			if resetSuffix != "" {
				return fmt.Sprintf("[%s Quota%s]", ic.Quota, resetSuffix)
			}
			return fmt.Sprintf("[%s Quota Low · Paused]", ic.Quota)
		}
		return fmt.Sprintf("[%s Quota Low%s: %s]", ic.Quota, resetSuffix, truncateWidth(msg, 22))
	}
	if compact {
		if resetSuffix != "" {
			return fmt.Sprintf("[%s Quota%s]", ic.Quota, resetSuffix)
		}
		return fmt.Sprintf("[%s Quota Low · Paused]", ic.Quota)
	}
	return fmt.Sprintf("[%s Quota Low%s · BG Paused]", ic.Quota, resetSuffix)
}

func (m Model) renderWideBodyWithZones(width, height, originY int) (string, []hitZone) {
	th := m.theme
	sideW := m.sidebarWidth()
	chatW := 0
	if m.chatPane != nil && width >= 120 {
		chatW = width / 3
		if chatW < 34 {
			chatW = 34
		}
	}
	mainW := width - sideW - chatW
	if mainW < 36 {
		mainW = 36
	}

	innerH := height - 2
	if innerH < 4 {
		innerH = 4
	}

	sideStyle := th.PaneBorder
	if m.focus == FocusSpaces {
		sideStyle = th.PaneFocused
	}
	mainStyle := th.PaneBorder
	if m.focus == FocusBoard {
		mainStyle = th.PaneFocused
	}

	// Each bordered pane has 1 col left border + 1 col left padding (originX + 2),
	// and 1 row top border (originY + 1).
	sideContent, sideZones := m.renderSpacesColumnWithZones(sideW-4, innerH, 2, originY+1)
	mainOriginX := sideW + 2
	mainContent, mainZones := m.renderMainBoardWithZones(mainW-4, innerH, mainOriginX, originY+1)

	sideView := sideStyle.Width(sideW - 2).Height(innerH).Render(sideContent)
	mainView := mainStyle.Width(mainW - 2).Height(innerH).Render(mainContent)

	zones := make([]hitZone, 0, len(sideZones)+len(mainZones))
	zones = append(zones, sideZones...)
	zones = append(zones, mainZones...)

	if chatW > 0 && m.chatPane != nil {
		chatStyle := th.PaneBorder
		if m.focus == FocusChat {
			chatStyle = th.PaneFocused
		}
		chatView := chatStyle.Width(chatW - 2).Height(innerH).Render(
			m.chatPane.View(chatW-4, innerH, m.focus == FocusChat),
		)
		return lipgloss.JoinHorizontal(lipgloss.Top, sideView, mainView, chatView), zones
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, sideView, mainView), zones
}

func (m Model) renderNarrowBodyWithZones(width, height, originY int) (string, []hitZone) {
	th := m.theme
	innerW := max(10, width-4)
	filterBar := m.renderNarrowSpaceStrip(innerW)
	innerH := height - 2
	if innerH < 4 {
		innerH = 4
	}

	// Narrow pane border (1) + padding (1) => content starts at x=2, y=originY+1.
	contentX := 2
	stripY := originY + 1
	zones := []hitZone{{
		x1:       contentX,
		y1:       stripY,
		x2:       contentX + innerW - 1,
		y2:       stripY,
		kind:     hitSpace,
		spaceIdx: -1,
	}}

	content := filterBar + "\n" + th.Divider.Render(strings.Repeat("─", innerW)) + "\n"
	if m.chatPane != nil && m.focus == FocusChat {
		content += m.chatPane.View(innerW, max(3, innerH-2), true)
	} else {
		boardContent, boardZones := m.renderMainBoardWithZones(innerW, max(3, innerH-2), contentX, stripY+2)
		content += boardContent
		zones = append(zones, boardZones...)
	}
	return th.PaneFocused.Width(max(12, width-2)).Height(innerH).Render(content), zones
}

func (m Model) renderNarrowSpaceStrip(width int) string {
	th := m.theme
	ic := m.icons
	label := fmt.Sprintf("* all (%d)", m.spaceOpenCount(""))
	if m.selectedSpace != "" {
		dot := ic.DotIdle
		if m.spaceHasNeedsYou(m.selectedSpace) {
			dot = ic.DotActive
		}
		label = fmt.Sprintf("%s %s (%d)", dot, m.spaceSlug(m.selectedSpace), m.spaceOpenCount(m.selectedSpace))
	}
	leadPlain := fmt.Sprintf("%s SPACE: %s", ic.Space, label)
	hintPlain := "[ / ] switch"
	hintW := lipgloss.Width(hintPlain)
	if width <= hintW+4 {
		return th.Text.Render(truncateWidth(leadPlain, width))
	}
	leadFit := truncateWidth(leadPlain, width-hintW-2)
	return th.Text.Render(leadFit) + "  " + th.Muted.Render(hintPlain)
}

func (m Model) renderSpacesColumnWithZones(width, innerH, originX, originY int) (string, []hitZone) {
	th := m.theme
	ic := m.icons
	if width < 8 {
		width = 8
	}
	var lines []string
	var zones []hitZone
	lines = append(lines, th.SectionTitle.Render(truncateWidth(ic.Space+" SPACES", width)))

	allPrefix := "  "
	if m.spaceCursor == 0 {
		allPrefix = ic.Pointer + " "
	}
	allLine := fmt.Sprintf("%s* all (%d)", allPrefix, m.spaceOpenCount(""))
	if m.spaceCursor == 0 {
		allLine = th.SelectedRow.Render(truncateWidth(allLine, width))
	} else {
		allLine = th.Text.Render(truncateWidth(allLine, width))
	}
	allY := originY + len(lines)
	zones = append(zones, hitZone{
		x1:       originX,
		y1:       allY,
		x2:       originX + width - 1,
		y2:       allY,
		kind:     hitSpace,
		spaceIdx: 0,
	})
	lines = append(lines, allLine)

	for i, sp := range m.spaces {
		idx := i + 1
		cursor := "  "
		if m.spaceCursor == idx {
			cursor = ic.Pointer + " "
		}
		dot := ic.DotIdle
		if m.spaceHasNeedsYou(sp.ID) {
			dot = ic.DotActive
		}
		cnt := m.spaceOpenCount(sp.ID)
		rowText := fmt.Sprintf("%s%s %s (%d)", cursor, dot, sanitizeSingleLineTerminalText(sp.Slug), cnt)
		if m.spaceCursor == idx {
			rowText = th.SelectedRow.Render(truncateWidth(rowText, width))
		} else if m.spaceHasNeedsYou(sp.ID) {
			rowText = th.NeedsYouTag.Render(truncateWidth(rowText, width))
		} else {
			rowText = th.Subtext.Render(truncateWidth(rowText, width))
		}
		rowY := originY + len(lines)
		zones = append(zones, hitZone{
			x1:       originX,
			y1:       rowY,
			x2:       originX + width - 1,
			y2:       rowY,
			kind:     hitSpace,
			spaceIdx: idx,
		})
		lines = append(lines, rowText)
	}

	// Render a compact pixel mascot badge pinned to the bottom of the wide
	// sidebar ONLY when ample vertical space remains so it never crowds spaces.
	const mascotBlockH = 5 // 1 divider + 4 half-block rows
	if innerH >= len(lines)+mascotBlockH+1 && width >= 18 {
		padLines := innerH - len(lines) - mascotBlockH
		for i := 0; i < padLines; i++ {
			lines = append(lines, "")
		}
		lines = append(lines, th.Divider.Render(strings.Repeat("─", width)))
		lines = append(lines, m.renderSidebarMascotRows(width)...)
	}

	return strings.Join(lines, "\n"), zones
}

func (m Model) renderSidebarMascotRows(width int) []string {
	th := m.theme
	state := m.mascotState()
	pixelRows := RenderPixelMascot(state, th.Palette)
	title, sub := mascotStatusLabel(state)

	captionStyle := th.ReviewTag
	switch state {
	case MascotQuotaLow:
		captionStyle = th.HandedTag
	case MascotNeedsYou:
		captionStyle = th.NeedsYouTag
	case MascotWorking:
		captionStyle = th.WorkingTag
	}

	rightMax := width - 9 // 8-cell mascot + 1 space gap
	captions := []string{
		captionStyle.Render(truncateWidth(title, rightMax)),
		th.Muted.Render(truncateWidth(sub, rightMax)),
		th.Muted.Render(truncateWidth(fmt.Sprintf("%s %d/%d", m.renderSlotDots(), m.activeSlots, m.maxSlots), rightMax)),
		"",
	}
	out := make([]string, 0, len(pixelRows))
	for i, px := range pixelRows {
		if rightMax >= 6 && i < len(captions) && captions[i] != "" {
			out = append(out, px+" "+captions[i])
		} else {
			out = append(out, px)
		}
	}
	return out
}

func (m Model) renderEmptyStateCard(width int) []string {
	th := m.theme
	state := m.mascotState()
	pixelRows := RenderPixelMascot(state, th.Palette)

	headline := "All clear — standing by"
	subline := "No pending decisions, ready deliveries, or active workers."
	hint := "Press [c] Chief to delegate · [r] Refresh · [?] Help"
	headStyle := th.ReviewTag

	switch {
	case m.connState == ConnConnecting:
		headline = "Connecting to rex-botsd…"
		subline = "Syncing spaces, workers, and live daemon stream."
		headStyle = th.WorkingTag
	case state == MascotQuotaLow:
		headline = "Quota low — background tasks paused"
		subline = "Active manual operations remain available."
		headStyle = th.HandedTag
	case m.selectedSpace != "":
		headline = fmt.Sprintf("All clear in %s", m.spaceSlug(m.selectedSpace))
		subline = "No pending decisions, ready deliveries, or active workers in this space."
	}

	if width < 44 {
		// Compact narrow fallback without a boxed card so narrow splits never wrap awkwardly.
		out := []string{""}
		out = append(out, pixelRows...)
		out = append(out,
			"",
			headStyle.Render(truncateWidth(headline, width)),
			th.Muted.Render(truncateWidth(subline, width)),
		)
		return out
	}

	textW := max(20, width-16)
	rightLines := []string{
		headStyle.Render(truncateWidth(headline, textW)),
		th.Subtext.Render(truncateWidth(subline, textW)),
		th.Muted.Render(truncateWidth(hint, textW)),
		th.Muted.Render(truncateWidth(fmt.Sprintf("Slots: %s %d/%d", m.renderSlotDots(), m.activeSlots, m.maxSlots), textW)),
	}
	cardRows := make([]string, 0, len(pixelRows))
	for i, px := range pixelRows {
		cardRows = append(cardRows, px+"  "+rightLines[i])
	}
	boxW := min(width, max(44, width-2))
	card := th.MascotCard.Width(boxW - 2).Render(strings.Join(cardRows, "\n"))
	return append([]string{""}, strings.Split(card, "\n")...)
}

func (m Model) renderSectionHeader(icon, label string, count int, accent lipgloss.Style, width int) string {
	th := m.theme
	plain := fmt.Sprintf("%s %s (%d)", icon, label, count)
	if lipgloss.Width(plain) > width {
		return accent.Render(truncateWidth(plain, width))
	}
	return accent.Render(icon) + " " + th.SectionTitle.Render(label) + " " + th.SectionCount.Render(fmt.Sprintf("(%d)", count))
}

type rowLineSpan struct {
	startLine      int
	endLine        int
	hasScope       bool
	scopeLineIdx   int
	scopeTruncated bool
}

type mainBoardLayout struct {
	lines    []string
	zones    []hitZone
	rowSpans []rowLineSpan
}

type boardViewport struct {
	scrollTop int
	topInd    int
	botInd    int
	contentH  int
	visStart  int
	visEnd    int
	above     int
	below     int
}

func calcBoardMaxScroll(totalLines, maxLines int) int {
	if maxLines <= 0 || totalLines <= maxLines {
		return 0
	}
	if maxLines < 3 {
		return totalLines - maxLines
	}
	return totalLines - (maxLines - 1)
}

func computeBoardViewport(totalLines, maxLines, scrollTop int) boardViewport {
	if maxLines <= 0 || totalLines <= maxLines {
		end := totalLines - 1
		if end < 0 {
			end = -1
		}
		return boardViewport{
			scrollTop: 0,
			contentH:  totalLines,
			visStart:  0,
			visEnd:    end,
		}
	}
	maxOff := calcBoardMaxScroll(totalLines, maxLines)
	if scrollTop < 0 {
		scrollTop = 0
	}
	if scrollTop > maxOff {
		scrollTop = maxOff
	}
	if maxLines < 3 {
		visEnd := scrollTop + maxLines - 1
		if visEnd >= totalLines {
			visEnd = totalLines - 1
		}
		return boardViewport{
			scrollTop: scrollTop,
			contentH:  visEnd - scrollTop + 1,
			visStart:  scrollTop,
			visEnd:    visEnd,
			above:     scrollTop,
			below:     max(0, totalLines-1-visEnd),
		}
	}
	topInd := 0
	if scrollTop > 0 {
		topInd = 1
	}
	contentH := maxLines - topInd
	botInd := 0
	if scrollTop+contentH < totalLines {
		botInd = 1
		contentH = maxLines - topInd - botInd
	}
	visEnd := scrollTop + contentH - 1
	if visEnd >= totalLines {
		visEnd = totalLines - 1
	}
	return boardViewport{
		scrollTop: scrollTop,
		topInd:    topInd,
		botInd:    botInd,
		contentH:  visEnd - scrollTop + 1,
		visStart:  scrollTop,
		visEnd:    visEnd,
		above:     scrollTop,
		below:     max(0, totalLines-1-visEnd),
	}
}

func (m Model) isSelectedScopeVisible() (visible bool, truncated bool) {
	boardW, maxLines := m.boardViewportDimensions()
	layout := m.buildMainBoardLayout(boardW, 0, 0)
	if m.rowCursor < 0 || m.rowCursor >= len(layout.rowSpans) {
		return false, false
	}
	span := layout.rowSpans[m.rowCursor]
	if !span.hasScope || span.scopeLineIdx < 0 || span.scopeLineIdx >= len(layout.lines) {
		return false, false
	}
	vp := computeBoardViewport(len(layout.lines), maxLines, m.boardScrollTop)
	if span.scopeLineIdx < vp.visStart || span.scopeLineIdx > vp.visEnd {
		return false, span.scopeTruncated
	}
	// Verify directly against the actual rendered visible line.
	renderedLine := layout.lines[span.scopeLineIdx]
	if !strings.Contains(renderedLine, "Scope:") {
		return false, span.scopeTruncated
	}
	return true, span.scopeTruncated
}

func (m Model) buildMainBoardLayout(width, originX, originY int) mainBoardLayout {
	th := m.theme
	ic := m.icons
	if width < 20 {
		width = 20
	}
	sec := m.sectionsForSpace(m.selectedSpace)
	divider := th.Divider.Render(strings.Repeat("─", width))

	totalVisible := len(sec.NeedsYou) + len(sec.ReadyRecent) + len(sec.Workers) + len(sec.Watches) + len(sec.Planned)
	if totalVisible == 0 {
		headerRaw := fmt.Sprintf("%s NEEDS YOU (0) · READY (0) · ACTIVE (0)", ic.Brand)
		headerLine := th.SectionTitle.Render(truncateWidth(headerRaw, width))
		lines := []string{headerLine, divider}
		lines = append(lines, m.renderEmptyStateCard(width)...)
		return mainBoardLayout{lines: lines}
	}

	var lines []string
	var zones []hitZone
	var rowSpans []rowLineSpan
	rowIdx := 0

	appendSectionHeader := func(icon, title string, count int, accent lipgloss.Style) {
		if len(lines) > 0 {
			lines = append(lines, divider)
		}
		lines = append(lines, m.renderSectionHeader(icon, title, count, accent, width))
	}

	// 1. NEEDS YOU (blocking permissions, questions, plan reviews, timeouts)
	if len(sec.NeedsYou) > 0 {
		appendSectionHeader(ic.NeedsYou, "NEEDS YOU", len(sec.NeedsYou), th.NeedsYouTag)
		for i, r := range sec.NeedsYou {
			if i > 0 {
				lines = append(lines, "")
			}
			selected := m.focus == FocusBoard && m.rowCursor == rowIdx
			cardStart := len(lines)
			cardLines, inlineZones, scopeOff, scopeTrunc := m.renderNeedsYouCardWithZones(r, width, selected, rowIdx, originX, originY+cardStart)
			lines = append(lines, cardLines...)
			cardEnd := len(lines) - 1
			span := rowLineSpan{
				startLine:      cardStart,
				endLine:        cardEnd,
				hasScope:       scopeOff >= 0,
				scopeLineIdx:   cardStart + scopeOff,
				scopeTruncated: scopeTrunc,
			}
			rowSpans = append(rowSpans, span)
			zones = append(zones, hitZone{
				x1:     originX,
				y1:     originY + cardStart,
				x2:     originX + width - 1,
				y2:     originY + cardEnd,
				kind:   hitRow,
				rowIdx: rowIdx,
			})
			zones = append(zones, inlineZones...)
			rowIdx++
		}
	}

	// 2. READY / RECENT (deliverable code reviews + recent merges/PRs/completions)
	if len(sec.ReadyRecent) > 0 {
		appendSectionHeader(ic.Ready, "READY / RECENT", len(sec.ReadyRecent), th.ReviewTag)
		for i, r := range sec.ReadyRecent {
			// Add clean breathing room between actionable multi-line cards,
			// while keeping compact historical DONE/MERGED items tight.
			if i > 0 && (isActionableReadyItem(r.Item) || isActionableReadyItem(sec.ReadyRecent[i-1].Item)) {
				lines = append(lines, "")
			}
			selected := m.focus == FocusBoard && m.rowCursor == rowIdx
			cardStart := len(lines)
			cardLines, inlineZones := m.renderReadyCardWithZones(r, width, selected, rowIdx, originX, originY+cardStart)
			lines = append(lines, cardLines...)
			cardEnd := len(lines) - 1
			rowSpans = append(rowSpans, rowLineSpan{startLine: cardStart, endLine: cardEnd, scopeLineIdx: -1})
			zones = append(zones, hitZone{
				x1:     originX,
				y1:     originY + cardStart,
				x2:     originX + width - 1,
				y2:     originY + cardEnd,
				kind:   hitRow,
				rowIdx: rowIdx,
			})
			zones = append(zones, inlineZones...)
			rowIdx++
		}
	}

	// 3. ACTIVE WORKERS & EXTERNAL (local dispatches + ExternalWatch Loop/PRs)
	activeTotal := len(sec.Workers) + len(sec.Watches)
	if activeTotal > 0 {
		if len(sec.Watches) > 0 {
			appendSectionHeader(ic.Working, "ACTIVE WORKERS & EXTERNAL", activeTotal, th.WorkingTag)
		} else {
			appendSectionHeader(ic.Working, "ACTIVE WORKERS", len(sec.Workers), th.WorkingTag)
		}
		for _, r := range sec.Workers {
			selected := m.focus == FocusBoard && m.rowCursor == rowIdx
			cardStart := len(lines)
			cardLines, inlineZones := m.renderWorkerCardWithZones(r, width, selected, rowIdx, originX, originY+cardStart)
			lines = append(lines, cardLines...)
			cardEnd := len(lines) - 1
			rowSpans = append(rowSpans, rowLineSpan{startLine: cardStart, endLine: cardEnd, scopeLineIdx: -1})
			zones = append(zones, hitZone{
				x1:     originX,
				y1:     originY + cardStart,
				x2:     originX + width - 1,
				y2:     originY + cardEnd,
				kind:   hitRow,
				rowIdx: rowIdx,
			})
			zones = append(zones, inlineZones...)
			rowIdx++
		}
		for _, r := range sec.Watches {
			selected := m.focus == FocusBoard && m.rowCursor == rowIdx
			cardStart := len(lines)
			cardLines := m.renderWatchCard(r, width, selected)
			lines = append(lines, cardLines...)
			cardEnd := len(lines) - 1
			rowSpans = append(rowSpans, rowLineSpan{startLine: cardStart, endLine: cardEnd, scopeLineIdx: -1})
			zones = append(zones, hitZone{
				x1:     originX,
				y1:     originY + cardStart,
				x2:     originX + width - 1,
				y2:     originY + cardEnd,
				kind:   hitRow,
				rowIdx: rowIdx,
			})
			rowIdx++
		}
	}

	// 4. Collapsible PLANNED section
	if len(sec.Planned) > 0 {
		if len(lines) > 0 {
			lines = append(lines, divider)
		}
		selected := m.focus == FocusBoard && m.rowCursor == rowIdx
		arrow := ic.ChevronRight
		verb := "Expand"
		if m.plannedExpanded {
			arrow = ic.ChevronDown
			verb = "Collapse"
		}
		headRaw := fmt.Sprintf("%s PLANNED (%d)  [P/Enter] %s", arrow, len(sec.Planned), verb)
		headLine := truncateWidth(headRaw, width)
		if selected {
			headLine = th.SelectedRow.Render(headLine)
		} else {
			headLine = th.SectionTitle.Render(headLine)
		}
		headLineIdx := len(lines)
		headY := originY + headLineIdx
		lines = append(lines, headLine)
		rowSpans = append(rowSpans, rowLineSpan{startLine: headLineIdx, endLine: headLineIdx, scopeLineIdx: -1})
		zones = append(zones, hitZone{
			x1:     originX,
			y1:     headY,
			x2:     originX + width - 1,
			y2:     headY,
			kind:   hitRow,
			rowIdx: rowIdx,
		})
		rowIdx++

		if m.plannedExpanded {
			for _, r := range sec.Planned {
				pSelected := m.focus == FocusBoard && m.rowCursor == rowIdx
				cardStart := len(lines)
				cardLines := m.renderPlannedCard(r, width, pSelected)
				lines = append(lines, cardLines...)
				cardEnd := len(lines) - 1
				rowSpans = append(rowSpans, rowLineSpan{startLine: cardStart, endLine: cardEnd, scopeLineIdx: -1})
				zones = append(zones, hitZone{
					x1:     originX,
					y1:     originY + cardStart,
					x2:     originX + width - 1,
					y2:     originY + cardEnd,
					kind:   hitRow,
					rowIdx: rowIdx,
				})
				rowIdx++
			}
		}
	}

	return mainBoardLayout{
		lines:    lines,
		zones:    zones,
		rowSpans: rowSpans,
	}
}

func (m Model) renderMainBoardWithZones(width, maxLines, originX, originY int) (string, []hitZone) {
	th := m.theme
	if width < 20 {
		width = 20
	}
	layout := m.buildMainBoardLayout(width, originX, originY)
	totalLines := len(layout.lines)
	if totalLines == 0 {
		return "", nil
	}
	if maxLines <= 0 || totalLines <= maxLines {
		return strings.Join(layout.lines, "\n"), layout.zones
	}

	vp := computeBoardViewport(totalLines, maxLines, m.boardScrollTop)
	visible := make([]string, 0, maxLines)
	if vp.topInd > 0 {
		ind := fmt.Sprintf("↑%d", vp.above)
		visible = append(visible, th.Muted.Render(truncateWidth(ind, width)))
	}
	if vp.visStart <= vp.visEnd && vp.visStart < totalLines {
		end := vp.visEnd + 1
		if end > totalLines {
			end = totalLines
		}
		visible = append(visible, layout.lines[vp.visStart:end]...)
	}
	if vp.botInd > 0 {
		ind := fmt.Sprintf("↓%d", vp.below)
		visible = append(visible, th.Muted.Render(truncateWidth(ind, width)))
	}

	// Translate all hitZones by (vp.topInd - vp.visStart) and clip strictly to
	// the visible content viewport so scrolled mouse clicks stay 100% accurate.
	translated := make([]hitZone, 0, len(layout.zones))
	for _, z := range layout.zones {
		vY1 := z.y1 - originY
		vY2 := z.y2 - originY
		if vY2 < vp.visStart || vY1 > vp.visEnd {
			continue
		}
		if vY1 < vp.visStart {
			vY1 = vp.visStart
		}
		if vY2 > vp.visEnd {
			vY2 = vp.visEnd
		}
		z.y1 = originY + vp.topInd + (vY1 - vp.visStart)
		z.y2 = originY + vp.topInd + (vY2 - vp.visStart)
		translated = append(translated, z)
	}
	return strings.Join(visible, "\n"), translated
}

func isActionableReadyItem(it *store.Item) bool {
	if it == nil {
		return false
	}
	return it.DeliveryState != store.DeliveryStateMerged &&
		it.DeliveryState != store.DeliveryStatePROpened &&
		it.Status != store.ItemStatusDone
}

// styleActionHintLine highlights `[k]` keycap tokens while keeping exact 1:1
// visual cell positions with plainHint so mouse Hit-Map zones align perfectly.
func (m Model) styleActionHintLine(plainHint string) string {
	th := m.theme
	var b strings.Builder
	i := 0
	for i < len(plainHint) {
		open := strings.IndexByte(plainHint[i:], '[')
		if open < 0 {
			b.WriteString(th.ButtonLabel.Render(plainHint[i:]))
			break
		}
		if open > 0 {
			b.WriteString(th.ButtonLabel.Render(plainHint[i : i+open]))
		}
		start := i + open
		closeIdx := strings.IndexByte(plainHint[start:], ']')
		if closeIdx <= 0 || closeIdx > 12 {
			b.WriteString(th.ButtonLabel.Render(plainHint[start : start+1]))
			i = start + 1
			continue
		}
		end := start + closeIdx + 1
		b.WriteString(th.ButtonKey.Render(plainHint[start:end]))
		i = end
	}
	return b.String()
}

// renderCardLineWithRail prepends a 1-cell semantic rail (`┃`) plus a 1-cell
// gap (`┃ `) so multi-line cards stay visually anchored while keeping Hit-Map
// column offsets exact (`originX + 2`).
func renderCardLineWithRail(railStyle lipgloss.Style, body string) string {
	return railStyle.Render("┃") + " " + body
}

// renderCardHeaderLine builds a 1-line card header consisting of:
// `<rail><pointer><chip> <meta>` with exact width clamping and zero cell drift.
func (m Model) renderCardHeaderLine(width int, selected bool, railStyle, chipStyle, metaStyle lipgloss.Style, chipText, metaText string) string {
	th := m.theme
	ic := m.icons
	pointer := " "
	if selected {
		pointer = ic.Pointer
	}
	// Layout: "┃" (1) + pointer (1) + " " (1) + chipText + " " + metaText
	prefixW := 3
	if selected {
		fullPlain := fmt.Sprintf("┃%s %s %s", pointer, chipText, metaText)
		if strings.TrimSpace(metaText) == "" {
			fullPlain = fmt.Sprintf("┃%s %s", pointer, chipText)
		}
		return th.SelectedRow.Render(truncateWidth(fullPlain, width))
	}

	chipW := lipgloss.Width(chipText)
	if prefixW+chipW >= width {
		return railStyle.Render("┃") + " " + chipStyle.Render(truncateWidth(chipText, max(1, width-2)))
	}
	availMeta := width - prefixW - chipW - 1
	metaClipped := ""
	if availMeta > 0 && strings.TrimSpace(metaText) != "" {
		metaClipped = " " + metaStyle.Render(truncateWidth(metaText, availMeta))
	}
	return railStyle.Render("┃") + pointer + " " + chipStyle.Render(chipText) + metaClipped
}

func (m Model) renderNeedsYouCardWithZones(row BoardRow, width int, selected bool, rowIdx, originX, cardOriginY int) ([]string, []hitZone, int, bool) {
	th := m.theme
	ic := m.icons
	it := row.Item
	kindLabel := strings.ToUpper(string(it.NeedsYouKind))
	if kindLabel == "" {
		kindLabel = "NEEDS_YOU"
	}
	dispTag := it.ActiveDispatchID
	if dispTag == "" && row.Permission != nil {
		dispTag = row.Permission.DispatchID
	}
	age := formatAge(m.cfg.Now(), it.UpdatedAt)

	chipIcon := ic.NeedsYou
	if it.NeedsYouKind == store.NeedsYouPermission || row.Permission != nil {
		chipIcon = ic.Permission
	}
	chipText := fmt.Sprintf(" %s %s ", chipIcon, kindLabel)

	var metaParts []string
	if dispTag != "" {
		metaParts = append(metaParts, sanitizeSingleLineTerminalText(dispTag))
	}
	if row.SpaceSlug != "" {
		metaParts = append(metaParts, sanitizeSingleLineTerminalText(row.SpaceSlug))
	}
	if age != "" {
		metaParts = append(metaParts, "("+age+")")
	}
	metaText := strings.Join(metaParts, " · ")

	line1 := m.renderCardHeaderLine(width, selected, th.RailDanger, th.ChipDanger, th.NeedsYouTag, chipText, metaText)
	out := []string{line1}
	var actionZones []hitZone
	innerW := max(10, width-2)
	scopeOffset := -1
	scopeTruncated := false

	if row.Permission != nil {
		cmdRaw := formatPermissionCommand(row.Permission)
		var cmdStyled string
		if isShellCommandTool(row.Permission.ToolName) {
			cmdStyled = "  " + highlightShellPreview(cmdRaw, max(8, innerW-2), th)
		} else {
			cmdStyled = th.Text.Render(truncateWidth("  "+cmdRaw, innerW))
		}
		out = append(out, renderCardLineWithRail(th.RailDanger, cmdStyled))
		if reason := sanitizeCardSummary(extractPermissionReason(row.Permission, it)); reason != "" {
			out = append(out, renderCardLineWithRail(th.RailDanger, th.Muted.Render(truncateWidth("  Reason: "+reason, innerW))))
		}
		sig, rememberable := permissionRuleSignature(row.Permission, row.Dispatch)
		if rememberable {
			scopeLabel := sanitizeSingleLineTerminalText(sig.Label)
			scopePlain := "  Scope: " + scopeLabel
			scopeFit := truncateWidth(scopePlain, innerW)
			scopeTruncated = lipgloss.Width(scopePlain) > innerW
			scopeOffset = len(out)
			if lipgloss.Width("  Scope: ") < innerW && !scopeTruncated {
				out = append(out, renderCardLineWithRail(th.RailDanger, th.AccentTag.Render("  Scope: ")+th.Subtext.Render(scopeLabel)))
			} else {
				out = append(out, renderCardLineWithRail(th.RailDanger, th.AccentTag.Render(scopeFit)))
			}
			if m.confirmSimilarKey != "" && m.confirmSimilarKey == rowEntityKey(row) {
				confirmMsg := "  Confirm [A] again to save space rule · [Esc] Cancel"
				if m.confirmSimilarReason != "" {
					confirmMsg = fmt.Sprintf("  Confirm [A] again (%s) · [Esc] Cancel", m.confirmSimilarReason)
				}
				out = append(out, renderCardLineWithRail(th.RailWarn, th.HandedTag.Render(truncateWidth(confirmMsg, innerW))))
			}
		}
		var specs []inlineButtonSpec
		sep := "   "
		if rememberable {
			if m.isNarrow() || innerW < 82 {
				sep = "  "
				specs = []inlineButtonSpec{
					{token: "[a] Allow", action: ActionApprove},
					{token: "[A] Similar", action: ActionApproveSimilar},
					{token: "[d] Deny", action: ActionDeny},
					{token: "[D] Note", action: ActionDenyWithNote},
					{token: "[s] Step", action: ActionStepIn},
				}
			} else {
				specs = []inlineButtonSpec{
					{token: "[a] Allow", action: ActionApprove},
					{token: "[A] Allow similar (space)", action: ActionApproveSimilar},
					{token: "[d] Deny", action: ActionDeny},
					{token: "[D] Note", action: ActionDenyWithNote},
					{token: "[s] Step in (agy)", action: ActionStepIn},
				}
			}
		} else {
			if m.isNarrow() || innerW < 54 {
				sep = "  "
				specs = []inlineButtonSpec{
					{token: "[a] Allow", action: ActionApprove},
					{token: "[d] Deny", action: ActionDeny},
					{token: "[D] Note", action: ActionDenyWithNote},
					{token: "[s] Step", action: ActionStepIn},
				}
			} else {
				specs = []inlineButtonSpec{
					{token: "[a] Allow", action: ActionApprove},
					{token: "[d] Deny", action: ActionDeny},
					{token: "[D] Note", action: ActionDenyWithNote},
					{token: "[s] Step in (agy)", action: ActionStepIn},
				}
			}
		}
		for _, wl := range wrapInlineActionLines(specs, sep, innerW) {
			hintY := cardOriginY + len(out)
			// Rail "┃ " occupies 2 columns before wl.plain.
			actionZones = append(actionZones, collectInlineActionZones(wl.plain, originX+2, hintY, rowIdx, hitAction, wl.specs)...)
			out = append(out, renderCardLineWithRail(th.RailDanger, m.styleActionHintLine(wl.plain)))
		}
		return out, actionZones, scopeOffset, scopeTruncated
	}

	titleClean := sanitizeCardSummary(it.Title)
	bodyRaw := strings.TrimSpace(it.Question)
	if bodyRaw == "" {
		bodyRaw = strings.TrimSpace(it.Summary)
	}
	bodyClean := sanitizeCardSummary(bodyRaw)
	out = append(out, renderCardLineWithRail(th.RailDanger, th.Text.Render(truncateWidth("  "+titleClean, innerW))))
	if bodyClean != "" && bodyClean != titleClean {
		out = append(out, renderCardLineWithRail(th.RailDanger, th.Subtext.Render(truncateWidth("  "+bodyClean, innerW))))
	}

	sep := "   "
	if m.isNarrow() || innerW < 60 {
		sep = "  "
	}
	specs := []inlineButtonSpec{
		{token: "[a] Approve", action: ActionApprove},
		{token: "[d] Deny", action: ActionDeny},
		{token: "[D] Note", action: ActionDenyWithNote},
	}
	if it.NeedsYouKind == store.NeedsYouCodeReview || it.NeedsYouKind == store.NeedsYouPlanReview || it.DetailPath != "" {
		specs = append(specs, inlineButtonSpec{token: "[l] Leaf", action: ActionOpenLeaf})
	}
	if dispTag != "" {
		stepTok := "[s] Step in"
		if m.isNarrow() || innerW < 54 {
			stepTok = "[s] Step"
		}
		specs = append(specs, inlineButtonSpec{token: stepTok, action: ActionStepIn})
	}
	for _, wl := range wrapInlineActionLines(specs, sep, innerW) {
		hintY := cardOriginY + len(out)
		actionZones = append(actionZones, collectInlineActionZones(wl.plain, originX+2, hintY, rowIdx, hitAction, wl.specs)...)
		out = append(out, renderCardLineWithRail(th.RailDanger, m.styleActionHintLine(wl.plain)))
	}
	return out, actionZones, -1, false
}

func (m Model) renderWorkerCardWithZones(row BoardRow, width int, selected bool, rowIdx, originX, cardOriginY int) ([]string, []hitZone) {
	th := m.theme
	ic := m.icons
	d := row.Dispatch

	chipText := fmt.Sprintf(" %s WORKING ", ic.Working)
	railStyle := th.RailInfo
	chipStyle := th.ChipInfo
	metaStyle := th.WorkingTag

	switch {
	case d.Role == store.DispatchRoleReviewer:
		chipText = fmt.Sprintf(" %s REVIEWING ", ic.Reviewing)
		railStyle = th.RailSuccess
		chipStyle = th.ChipSuccess
		metaStyle = th.ReviewTag
	case d.State == store.DispatchStateHandedToHuman:
		chipText = fmt.Sprintf(" %s HANDED OFF ", ic.HandedOff)
		railStyle = th.RailWarn
		chipStyle = th.ChipWarn
		metaStyle = th.HandedTag
	case d.State == store.DispatchStateBlockedPerm:
		chipText = fmt.Sprintf(" %s BLOCKED ", ic.NeedsYou)
		railStyle = th.RailDanger
		chipStyle = th.ChipDanger
		metaStyle = th.NeedsYouTag
	case d.State == store.DispatchStateQueued:
		chipText = fmt.Sprintf(" %s QUEUED ", ic.Queued)
		railStyle = th.RailMuted
		chipStyle = th.ChipMuted
		metaStyle = th.Muted
	}

	metaParts := []string{d.ID}
	if row.SpaceSlug != "" {
		metaParts = append(metaParts, sanitizeSingleLineTerminalText(row.SpaceSlug))
	}
	if wsBadge := dispatchWorkspaceBadge(d); wsBadge != "" && d.Role != store.DispatchRoleReviewer {
		metaParts = append(metaParts, wsBadge)
	}
	if d.Role == store.DispatchRoleReviewer {
		metaParts = append(metaParts, "reviewer (locked)")
	} else {
		modelSpec := d.Model
		if d.ThoughtLevel != "" {
			modelSpec += fmt.Sprintf(" (%s)", d.ThoughtLevel)
		}
		metaParts = append(metaParts, modelSpec)
	}

	metaPrefix := strings.Join(metaParts, " · ")
	elapsedSuffix := ""
	if isElapsedDispatchState(d.State) && !d.CreatedAt.IsZero() {
		elapsedSuffix = " · " + formatElapsed(m.cfg.Now(), d.CreatedAt)
	}

	// Preserve elapsed suffix even when width is tight.
	metaAvail := max(10, width-3-lipgloss.Width(chipText)-1)
	metaText := metaPrefix
	if elapsedSuffix != "" {
		maxPref := metaAvail - lipgloss.Width(elapsedSuffix)
		if maxPref < 10 {
			metaText = truncateWidth(metaPrefix+elapsedSuffix, metaAvail)
		} else {
			metaText = truncateWidth(metaPrefix, maxPref) + elapsedSuffix
		}
	}

	line1 := m.renderCardHeaderLine(width, selected, railStyle, chipStyle, metaStyle, chipText, metaText)

	innerW := max(10, width-2)
	live := m.workerMeta[d.ID]
	stepText := sanitizeCardSummary(live.Step)
	if stepText == "" {
		if d.Role == store.DispatchRoleReviewer {
			stepText = "Independent verification in progress…"
		} else if d.State == store.DispatchStateHandedToHuman {
			stepText = "Human Step-in active — press [h] to hand back"
		} else {
			stepText = sanitizeCardSummary(d.Goal)
		}
	}
	var stepLine string
	if live.StepCount > 0 {
		stepLine = fmt.Sprintf("  Step #%d · %s", live.StepCount, stepText)
	} else {
		stepLine = "  Step: " + stepText
	}
	if live.Tokens > 0 {
		tokSuffix := fmt.Sprintf(" (%s tok)", formatTokenCompact(live.Tokens))
		maxStepW := innerW - lipgloss.Width(tokSuffix)
		if maxStepW < 12 {
			stepLine = truncateWidth(stepLine+tokSuffix, innerW)
		} else {
			stepLine = truncateWidth(stepLine, maxStepW) + tokSuffix
		}
	} else {
		stepLine = truncateWidth(stepLine, innerW)
	}

	var actionZones []hitZone
	if d.State == store.DispatchStateHandedToHuman {
		actionZones = append(actionZones, collectInlineActionZones(stepLine, originX+2, cardOriginY+1, rowIdx, hitAction, []inlineButtonSpec{
			{token: "[h] to hand back", action: ActionHandBack},
		})...)
	}

	return []string{
		line1,
		renderCardLineWithRail(railStyle, th.Muted.Render(stepLine)),
	}, actionZones
}

func (m Model) renderReadyCardWithZones(row BoardRow, width int, selected bool, rowIdx, originX, cardOriginY int) ([]string, []hitZone) {
	th := m.theme
	ic := m.icons
	it := row.Item
	actionable := isActionableReadyItem(it)

	// Historical DONE / MERGED / PR OPEN items render in a compact, low-noise
	// 1-line row so actionable READY cards stand out with crisp hierarchy.
	if !actionable {
		tagIcon := ic.Done
		tagLabel := "DONE"
		tagStyle := th.Muted
		switch {
		case it.DeliveryState == store.DeliveryStateMerged:
			tagIcon = ic.Merged
			tagLabel = "MERGED"
			tagStyle = th.Muted
		case it.DeliveryState == store.DeliveryStatePROpened:
			tagIcon = ic.PROpen
			tagLabel = "PR OPEN"
			tagStyle = th.WorkingTag
		}
		pointer := "  "
		if selected {
			pointer = ic.Pointer + " "
		}
		parts := []string{sanitizeCardSummary(it.Title)}
		if row.SpaceSlug != "" {
			parts = append(parts, sanitizeSingleLineTerminalText(row.SpaceSlug))
		}
		if c := sanitizeSingleLineTerminalText(it.MergeCommit); c != "" {
			if len(c) > 7 {
				c = c[:7]
			}
			parts = append(parts, "Commit: "+c)
		}
		if prURL := sanitizeSingleLineTerminalText(it.PRURL); prURL != "" {
			parts = append(parts, "PR: "+prURL)
		}
		if age := formatAge(m.cfg.Now(), it.UpdatedAt); age != "" {
			parts = append(parts, age)
		}
		raw := fmt.Sprintf("%s%s %s · %s", pointer, tagIcon, tagLabel, strings.Join(parts, " · "))
		clipped := truncateWidth(raw, width)
		if selected {
			return []string{th.SelectedRow.Render(clipped)}, nil
		}
		return []string{tagStyle.Render(clipped)}, nil
	}

	// Actionable READY delivery card with semantic rail + chip + clean single-line summary + buttons.
	chipText := fmt.Sprintf(" %s READY ", ic.Ready)
	metaParts := []string{sanitizeCardSummary(it.Title)}
	if row.SpaceSlug != "" {
		metaParts = append(metaParts, sanitizeSingleLineTerminalText(row.SpaceSlug))
	}
	if wsBadge := dispatchWorkspaceBadge(row.Dispatch); wsBadge != "" {
		metaParts = append(metaParts, wsBadge)
	}
	if age := formatAge(m.cfg.Now(), it.UpdatedAt); age != "" {
		metaParts = append(metaParts, age)
	}

	line1 := m.renderCardHeaderLine(width, selected, th.RailSuccess, th.ChipSuccess, th.ReviewTag, chipText, strings.Join(metaParts, " · "))
	out := []string{line1}
	var actionZones []hitZone
	innerW := max(10, width-2)

	summaryRaw := ""
	if row.Dispatch != nil && strings.TrimSpace(row.Dispatch.FinalSummary) != "" {
		summaryRaw = row.Dispatch.FinalSummary
	} else if strings.TrimSpace(it.Summary) != "" {
		summaryRaw = it.Summary
	}
	summaryClean := sanitizeCardSummary(summaryRaw)
	titleClean := sanitizeCardSummary(it.Title)
	if summaryClean != "" && summaryClean != titleClean {
		out = append(out, renderCardLineWithRail(th.RailSuccess, th.Subtext.Render(truncateWidth("  "+summaryClean, innerW))))
	}

	var detailParts []string
	if row.Dispatch != nil {
		if diffStat := sanitizeSingleLineTerminalText(row.Dispatch.DiffStat); diffStat != "" {
			detailParts = append(detailParts, ic.Diff+" Diff: "+diffStat)
		} else if row.Dispatch.ChangedFiles > 0 {
			detailParts = append(detailParts, fmt.Sprintf("%s Diff: %d files changed", ic.Diff, row.Dispatch.ChangedFiles))
		}
	}
	if c := sanitizeSingleLineTerminalText(it.MergeCommit); c != "" {
		if len(c) > 7 {
			c = c[:7]
		}
		detailParts = append(detailParts, "Commit: "+c)
	}
	if prURL := sanitizeSingleLineTerminalText(it.PRURL); prURL != "" {
		detailParts = append(detailParts, "PR: "+prURL)
	}
	if len(detailParts) > 0 {
		out = append(out, renderCardLineWithRail(th.RailSuccess, th.Muted.Render(truncateWidth("  "+strings.Join(detailParts, "  ·  "), innerW))))
	}

	directMode := isDirectWorkspaceRow(row)
	canPR := canCreatePRForRow(row)
	narrowButtons := m.isNarrow() || innerW < 58
	sep := "   "
	if narrowButtons {
		sep = "  "
	}
	var parts []string
	var specs []inlineButtonSpec
	addBtn := func(token string, act KeyAction) {
		parts = append(parts, token)
		specs = append(specs, inlineButtonSpec{token: token, action: act})
	}
	addBtn("[l] Leaf", ActionOpenLeaf)
	if !directMode {
		addBtn("[m] Merge", ActionMerge)
	}
	if canPR {
		if narrowButtons {
			addBtn("[p] PR", ActionCreatePR)
		} else {
			addBtn("[p] Create PR", ActionCreatePR)
		}
	}
	addBtn("[w] Rework", ActionRework)
	hintRaw := "  " + strings.Join(parts, sep)
	if directMode && !narrowButtons {
		hintRaw += sep + "(direct working tree)"
	}
	hintPlain := truncateWidth(hintRaw, innerW)
	hintY := cardOriginY + len(out)
	actionZones = append(actionZones, collectInlineActionZones(hintPlain, originX+2, hintY, rowIdx, hitAction, specs)...)
	out = append(out, renderCardLineWithRail(th.RailSuccess, m.styleActionHintLine(hintPlain)))

	return out, actionZones
}

func (m Model) renderWatchCard(row BoardRow, width int, selected bool) []string {
	th := m.theme
	ic := m.icons
	w := row.Watch

	kindIcon := ic.LoopCloud
	kindLabel := "LOOP"
	if w.Kind == store.WatchKindGitHubPR {
		kindIcon = ic.GitPR
		kindLabel = "PR"
	}

	extState := sanitizeSingleLineTerminalText(w.ExternalState)
	stateLabel := strings.ToUpper(extState)
	if stateLabel == "" {
		stateLabel = strings.ToUpper(string(w.Status))
	}
	railStyle := th.RailAccent
	chipStyle := th.ChipAccent
	metaStyle := th.WorkingTag
	switch strings.ToLower(extState) {
	case "needs_you":
		stateLabel = "NEEDS YOU"
		railStyle = th.RailDanger
		chipStyle = th.ChipDanger
		metaStyle = th.NeedsYouTag
	case "done":
		railStyle = th.RailSuccess
		chipStyle = th.ChipSuccess
		metaStyle = th.ReviewTag
	case "failed":
		railStyle = th.RailDanger
		chipStyle = th.ChipDanger
		metaStyle = th.NeedsYouTag
	}

	chipText := fmt.Sprintf(" %s %s %s ", kindIcon, kindLabel, stateLabel)
	extRef := sanitizeSingleLineTerminalText(w.ExternalRef)
	title := sanitizeCardSummary(w.Title)
	if title == "" {
		title = extRef
	}
	metaParts := []string{title}
	if row.SpaceSlug != "" {
		metaParts = append(metaParts, sanitizeSingleLineTerminalText(row.SpaceSlug))
	}
	if w.LastPolledAt != nil && !w.LastPolledAt.IsZero() {
		if age := formatAge(m.cfg.Now(), *w.LastPolledAt); age != "" {
			metaParts = append(metaParts, age)
		}
	}

	line1 := m.renderCardHeaderLine(width, selected, railStyle, chipStyle, metaStyle, chipText, strings.Join(metaParts, " · "))
	sub := sanitizeCardSummary(w.LastSummary)
	if sub == "" {
		sub = extRef
	}
	innerW := max(10, width-2)
	return []string{
		line1,
		renderCardLineWithRail(railStyle, th.Muted.Render(truncateWidth("  "+sub, innerW))),
	}
}

func (m Model) renderPlannedCard(row BoardRow, width int, selected bool) []string {
	th := m.theme
	ic := m.icons
	it := row.Item
	pointer := "  "
	if selected {
		pointer = ic.Pointer + " "
	}
	meta := sanitizeCardSummary(it.Title)
	if row.SpaceSlug != "" {
		meta += " · " + sanitizeSingleLineTerminalText(row.SpaceSlug)
	}
	lineRaw := truncateWidth(pointer+ic.Planned+" "+meta, width)
	var line string
	if selected {
		line = th.SelectedRow.Render(lineRaw)
	} else {
		line = th.Subtext.Render(lineRaw)
	}
	if s := sanitizeCardSummary(it.Summary); s != "" && s != sanitizeCardSummary(it.Title) {
		return []string{line, th.Muted.Render(truncateWidth("    "+s, width))}
	}
	return []string{line}
}

func (m Model) renderDenyModalBar(width int) string {
	th := m.theme
	avail := max(10, width-2)
	title := sanitizeSingleLineTerminalText(m.denyModalItemTitle)
	prompt := "Deny note: "
	if title != "" && avail >= 52 {
		prompt = fmt.Sprintf("Deny (%s): ", truncateWidth(title, 20))
	}
	const cursor = "█"
	hint := "  [Enter] Send  [Esc] Cancel"
	inputWithCursor := m.denyModalInput + cursor
	line := prompt + inputWithCursor
	if lipgloss.Width(line+hint) <= avail {
		line = line + hint
	} else if lipgloss.Width(line) > avail {
		// Keep prompt fixed on the left and show a right-aligned tail window
		// of the input so the cursor and newly typed characters stay visible.
		inputBudget := avail - lipgloss.Width(prompt) - lipgloss.Width(cursor)
		if inputBudget <= 0 {
			line = truncateWidth(prompt, max(1, avail-lipgloss.Width(cursor))) + cursor
		} else {
			line = prompt + tailWindowWidth(m.denyModalInput, inputBudget) + cursor
		}
	}
	return th.BannerErr.Width(width).Render(line)
}

type wrappedActionLine struct {
	plain string
	specs []inlineButtonSpec
}

// wrapInlineActionLines lays out inline action button specs across one or more
// lines within innerW columns so narrow split widths never clip buttons or drop
// their mouse hit zones.
func wrapInlineActionLines(specs []inlineButtonSpec, sep string, innerW int) []wrappedActionLine {
	const lead = "  "
	if len(specs) == 0 {
		return nil
	}
	var out []wrappedActionLine
	cur := ""
	var curSpecs []inlineButtonSpec
	flush := func() {
		if len(curSpecs) == 0 {
			return
		}
		out = append(out, wrappedActionLine{
			plain: truncateWidth(cur, innerW),
			specs: curSpecs,
		})
		cur = ""
		curSpecs = nil
	}
	for _, sp := range specs {
		if len(curSpecs) == 0 {
			cur = lead + sp.token
			curSpecs = []inlineButtonSpec{sp}
			continue
		}
		candidate := cur + sep + sp.token
		if lipgloss.Width(candidate) <= innerW {
			cur = candidate
			curSpecs = append(curSpecs, sp)
		} else {
			flush()
			cur = lead + sp.token
			curSpecs = []inlineButtonSpec{sp}
		}
	}
	flush()
	return out
}

// tailWindowWidth returns the rightmost runes of s that fit within maxCols
// display columns, prefixed with '…' when s is wider than maxCols.
func tailWindowWidth(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	runes := []rune(s)
	cur := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		rw := lipgloss.Width(string(runes[i]))
		if cur+rw+1 > maxCols {
			break
		}
		cur += rw
		start = i
	}
	return "…" + string(runes[start:])
}

func (m Model) hasBanner() bool {
	return strings.TrimSpace(m.statusBanner) != "" || m.pendingChiefInbox > 0 || m.deadLetterCount > 0
}

func (m Model) renderBannerWithZones(width, bannerY int) (string, []hitZone) {
	th := m.theme
	ic := m.icons
	avail := max(10, width-2)

	var inboxParts []string
	if m.pendingChiefInbox > 0 {
		inboxParts = append(inboxParts, fmt.Sprintf("Chief inbox: %d pending · [c]", m.pendingChiefInbox))
	}
	if m.deadLetterCount > 0 {
		if avail >= 64 {
			inboxParts = append(inboxParts, fmt.Sprintf("DLQ: %d (chief-ctl inbox dead-letters)", m.deadLetterCount))
		} else {
			inboxParts = append(inboxParts, fmt.Sprintf("DLQ: %d", m.deadLetterCount))
		}
	}
	chiefHint := strings.Join(inboxParts, "  ·  ")

	rawBanner := sanitizeSingleLineTerminalText(m.statusBanner)
	if rawBanner == "" && chiefHint == "" {
		return "", nil
	}

	var plain string
	var zones []hitZone
	if rawBanner == "" {
		leadIcon := ic.Chief
		bannerStyle := th.BannerInfo
		if m.pendingChiefInbox == 0 && m.deadLetterCount > 0 {
			leadIcon = ic.NeedsYou
			bannerStyle = th.BannerErr
		}
		plain = truncateWidth(leadIcon+" "+chiefHint, avail)
		if strings.Contains(plain, "[c]") {
			zones = collectInlineActionZones(plain, 1, bannerY, -1, hitFooterAction, []inlineButtonSpec{
				{token: "[c]", action: ActionOpenChief},
			})
		}
		return bannerStyle.Width(width).Render(plain), zones
	}

	prefix := "• "
	if m.bannerIsErr {
		prefix = ic.NeedsYou + " "
	}
	body := rawBanner
	if chiefHint != "" && !m.bannerIsErr && lipgloss.Width(prefix+body+"  ·  "+chiefHint) <= avail {
		body = body + "  ·  " + chiefHint
	}
	plain = truncateWidth(prefix+body, avail)
	if chiefHint != "" && strings.Contains(plain, "[c]") {
		zones = collectInlineActionZones(plain, 1, bannerY, -1, hitFooterAction, []inlineButtonSpec{
			{token: "[c]", action: ActionOpenChief},
		})
	}
	if m.bannerIsErr {
		return th.BannerErr.Width(width).Render(plain), zones
	}
	return th.BannerInfo.Width(width).Render(plain), zones
}

func (m Model) renderFooterWithZones(width, footerY int) (string, []hitZone) {
	th := m.theme
	avail := max(10, width-2)
	// Footer has Padding(0, 1), so content starts at x=1.
	originX := 1
	var (
		text  string
		zones []hitZone
	)

	switch {
	case m.showHelp || m.viewMode == ViewHelp:
		text = truncateWidth("[?] / [Esc] Close help  [j/k] Scroll  [q] Quit", avail)
		zones = append(zones, collectInlineActionZones(text, originX, footerY, -1, hitBack, []inlineButtonSpec{
			{token: "[?] / [Esc] Close help", action: ActionToggleHelp},
		})...)
		zones = append(zones, collectInlineActionZones(text, originX, footerY, -1, hitFooterAction, []inlineButtonSpec{
			{token: "[q] Quit", action: ActionQuit},
		})...)

	case m.viewMode == ViewDetail:
		var raw string
		if m.isNarrow() {
			raw = "[Esc] Back  [j/k] Scroll  [G] Follow  [s] Step  [h] Hand back  [?] Help  [q] Quit"
		} else {
			raw = "[Esc/Enter] Back  [j/k] Scroll  [g/G] Top/Follow  [r] Refresh  [s] Step in  [h] Hand back  [l] Leaf  [M] Mouse  [?] Help  [q] Quit"
		}
		text = truncateWidth(raw, avail)
		zones = append(zones, collectInlineActionZones(text, originX, footerY, -1, hitBack, []inlineButtonSpec{
			{token: "[Esc/Enter] Back", action: ActionConfirmSpace},
			{token: "[Esc] Back", action: ActionConfirmSpace},
		})...)
		zones = append(zones, collectInlineActionZones(text, originX, footerY, -1, hitFooterAction, []inlineButtonSpec{
			{token: "[G] Follow", action: ActionJumpBottom},
			{token: "[g/G] Top/Follow", action: ActionJumpBottom},
			{token: "[r] Refresh", action: ActionRefresh},
			{token: "[s] Step in", action: ActionStepIn},
			{token: "[s] Step", action: ActionStepIn},
			{token: "[h] Hand back", action: ActionHandBack},
			{token: "[l] Leaf", action: ActionOpenLeaf},
			{token: "[M] Mouse", action: ActionToggleMouse},
			{token: "[?] Help", action: ActionToggleHelp},
			{token: "[q] Quit", action: ActionQuit},
		})...)

	default:
		fitted, segs := formatFooterFitWidthWithSegments(m.isNarrow(), avail)
		text = truncateWidth(fitted, avail)
		specs := make([]inlineButtonSpec, 0, len(segs))
		for _, seg := range segs {
			specs = append(specs, inlineButtonSpec{token: seg.text, action: seg.action})
		}
		zones = append(zones, collectInlineActionZones(text, originX, footerY, -1, hitFooterAction, specs)...)
	}

	return th.Footer.Width(width).Render(text), zones
}

func (m Model) helpLines(contentWidth int) []string {
	th := m.theme
	if contentWidth < 24 {
		contentWidth = 24
	}
	narrow := contentWidth < 56

	keyColW := 0
	for _, b := range boardKeyBindingsList {
		if w := lipgloss.Width(b.KeyLabel); w > keyColW {
			keyColW = w
		}
	}
	if keyColW < 10 {
		keyColW = 10
	}

	var lines []string
	for gi, group := range KeyGroupOrder {
		var groupItems []KeyBinding
		for _, b := range boardKeyBindingsList {
			if b.Group == group {
				groupItems = append(groupItems, b)
			}
		}
		if len(groupItems) == 0 {
			continue
		}
		if gi > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, th.SectionTitle.Render(strings.ToUpper(string(group))))

		for _, b := range groupItems {
			desc := b.Description
			if b.WideOnly {
				desc += " (wide)"
			}
			if narrow {
				keyPart := th.WorkingTag.Render(b.KeyLabel)
				gap := max(2, keyColW-lipgloss.Width(b.KeyLabel)+2)
				line := "  " + keyPart + strings.Repeat(" ", gap) + desc
				if lipgloss.Width(line) <= contentWidth {
					lines = append(lines, line)
				} else {
					// Stack on two compact lines on very narrow screens so descriptions are never clipped.
					lines = append(lines, "  "+keyPart)
					lines = append(lines, th.Muted.Render("    "+desc))
				}
			} else {
				pad := max(2, keyColW-lipgloss.Width(b.KeyLabel)+3)
				line := "  " + th.WorkingTag.Render(b.KeyLabel) + strings.Repeat(" ", pad) + desc
				lines = append(lines, line)
			}
		}
	}
	return lines
}

func (m Model) helpContentDimensions(totalWidth, bodyHeight int) (boxW, innerW, listH int) {
	boxW = totalWidth
	if !m.isNarrow() && boxW > 78 {
		boxW = 78
	}
	if boxW < 28 {
		boxW = max(20, totalWidth)
	}
	innerW = max(20, boxW-4)
	// Border (2) + title (1) + divider (1) + blank (1) + hint line (1) = 6 lines overhead.
	listH = bodyHeight - 6
	if listH < 3 {
		listH = 3
	}
	return boxW, innerW, listH
}

func (m Model) maxHelpScroll() int {
	w := m.width
	if w <= 0 {
		w = 100
	}
	h := m.height
	if h <= 0 {
		h = 28
	}
	bodyH := h - 2
	if m.hasBanner() {
		bodyH--
	}
	if bodyH < 6 {
		bodyH = 6
	}
	_, innerW, listH := m.helpContentDimensions(w, bodyH)
	total := len(m.helpLines(innerW))
	if total <= listH {
		return 0
	}
	return total - listH
}

func (m Model) renderHelpOverlay(width, bodyHeight int) string {
	th := m.theme
	boxW, innerW, listH := m.helpContentDimensions(width, bodyHeight)
	allLines := m.helpLines(innerW)

	scroll := m.helpScroll
	maxScroll := len(allLines) - listH
	if maxScroll < 0 {
		maxScroll = 0
	}
	if scroll > maxScroll {
		scroll = maxScroll
	}
	if scroll < 0 {
		scroll = 0
	}

	end := scroll + listH
	if end > len(allLines) {
		end = len(allLines)
	}
	visible := allLines[scroll:end]

	title := th.SectionTitle.Render("BOARD KEYBOARD SHORTCUTS")
	divider := th.Divider.Render(strings.Repeat("─", innerW))
	hint := "Press ? or Esc to close"
	if maxScroll > 0 {
		hint += fmt.Sprintf("  ·  j/k to scroll (%d/%d)", scroll+1, maxScroll+1)
	}

	contentLines := make([]string, 0, len(visible)+4)
	contentLines = append(contentLines, title, divider)
	contentLines = append(contentLines, visible...)
	contentLines = append(contentLines, "", th.Muted.Render(truncateWidth(hint, innerW)))

	innerH := bodyHeight - 2
	if innerH < 4 {
		innerH = 4
	}
	box := th.PaneFocused.Width(boxW - 2).Height(innerH).Render(strings.Join(contentLines, "\n"))
	if boxW < width {
		return lipgloss.PlaceHorizontal(width, lipgloss.Center, box)
	}
	return box
}

func formatPermissionCommand(p *store.PendingPermission) string {
	if p == nil {
		return ""
	}
	toolName := sanitizeSingleLineTerminalText(p.ToolName)
	var args map[string]any
	if err := json.Unmarshal([]byte(p.ToolArgsJSON), &args); err == nil {
		for _, k := range []string{"CommandLine", "command", "cmd", "Path", "path"} {
			if v, ok := args[k].(string); ok {
				cleanV := sanitizeSingleLineTerminalText(v)
				if cleanV != "" {
					return fmt.Sprintf("%s: %s", toolName, cleanV)
				}
			}
		}
	}
	if cleanTitle := sanitizeSingleLineTerminalText(p.ToolTitle); cleanTitle != "" {
		return fmt.Sprintf("%s: %s", toolName, cleanTitle)
	}
	return toolName
}

func extractPermissionReason(p *store.PendingPermission, it *store.Item) string {
	if p != nil && strings.TrimSpace(p.AutoReviewJSON) != "" && p.AutoReviewJSON != "{}" {
		var ar map[string]any
		if err := json.Unmarshal([]byte(p.AutoReviewJSON), &ar); err == nil {
			for _, k := range []string{"reason", "message", "summary"} {
				if s, ok := ar[k].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	if it != nil {
		if strings.TrimSpace(it.Summary) != "" {
			return strings.TrimSpace(it.Summary)
		}
		if strings.TrimSpace(it.Question) != "" {
			return strings.TrimSpace(it.Question)
		}
	}
	return ""
}

func formatTokenCompact(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		if n%1000 == 0 {
			return fmt.Sprintf("%dk", n/1000)
		}
		if n >= 100_000 {
			return fmt.Sprintf("%dk", n/1000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatAge(now, ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	d := now.Sub(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}

func truncateWidth(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxCols {
		return s
	}
	// Strip any ANSI CSI/OSC sequences defensively so an accidental styled input
	// can never be split mid-escape-sequence and emit corrupted SGR fragments.
	if strings.ContainsRune(s, '\x1b') {
		cells := parseStyledLine(s)
		var plain strings.Builder
		for _, c := range cells {
			plain.WriteString(c.text)
		}
		s = plain.String()
		if lipgloss.Width(s) <= maxCols {
			return s
		}
	}
	runes := []rune(s)
	var b strings.Builder
	cur := 0
	for _, r := range runes {
		rw := lipgloss.Width(string(r))
		if cur+rw+1 > maxCols {
			break
		}
		b.WriteRune(r)
		cur += rw
	}
	b.WriteRune('…')
	return b.String()
}

// --- Scheme A: In-Board Read-Only Live Progress Detail View ---

func (m Model) detailDispatch() *store.Dispatch {
	if m.detailData != nil && m.detailData.Dispatch != nil {
		return m.detailData.Dispatch
	}
	if m.detailDispatchID != "" {
		return m.findDispatch(m.detailDispatchID)
	}
	return nil
}

func (m Model) detailHeaderLines(innerW int) []string {
	th := m.theme
	ic := m.icons
	d := m.detailDispatch()
	dispID := m.detailDispatchID
	if d != nil && d.ID != "" {
		dispID = d.ID
	}

	stepCount := m.workerMeta[dispID].StepCount
	if m.detailData != nil && m.detailData.StepCount > stepCount {
		stepCount = m.detailData.StepCount
	}

	var lines []string
	if d == nil {
		lines = append(lines, th.SectionTitle.Render(truncateWidth("WORKER PROGRESS · "+dispID, innerW)))
		return lines
	}

	stateTag, stateStyle := m.dispatchStateBadge(d)
	spaceSlug := m.spaceSlug(d.SpaceID)
	modelSpec := d.Model
	if d.ThoughtLevel != "" {
		modelSpec += fmt.Sprintf(" (%s)", d.ThoughtLevel)
	}
	titleParts := []string{stateTag, d.ID}
	if spaceSlug != "" {
		titleParts = append(titleParts, spaceSlug)
	}
	if modelSpec != "" {
		titleParts = append(titleParts, modelSpec)
	}
	lines = append(lines, stateStyle.Render(truncateWidth(strings.Join(titleParts, " · "), innerW)))

	// Compact meta row: Elapsed, Steps, Follow indicator.
	var metaParts []string
	if !d.CreatedAt.IsZero() {
		refNow := m.cfg.Now()
		if !isElapsedDispatchState(d.State) && !d.UpdatedAt.IsZero() {
			refNow = d.UpdatedAt
		}
		metaParts = append(metaParts, ic.Clock+" Elapsed: "+formatElapsed(refNow, d.CreatedAt))
	}
	metaParts = append(metaParts, fmt.Sprintf("Steps: %d", stepCount))
	if m.detailFollow {
		metaParts = append(metaParts, "Follow: ON")
	} else {
		metaParts = append(metaParts, "Follow: paused (G)")
	}
	lines = append(lines, th.Muted.Render(truncateWidth(strings.Join(metaParts, "  ·  "), innerW)))

	if goal := sanitizeSingleLineTerminalText(d.Goal); goal != "" {
		lines = append(lines, th.Text.Render(truncateWidth("Goal: "+goal, innerW)))
	}
	if doneWhen := sanitizeSingleLineTerminalText(d.DoneWhen); doneWhen != "" {
		lines = append(lines, th.Muted.Render(truncateWidth("Done when: "+doneWhen, innerW)))
	}
	if wt := sanitizeSingleLineTerminalText(d.WorktreePath); wt != "" {
		lines = append(lines, th.Muted.Render(truncateWidth(ic.Worktree+" Worktree: "+wt, innerW)))
	} else if repo := sanitizeSingleLineTerminalText(d.RepoPath); repo != "" {
		label := ic.Direct + " Workspace: " + repo
		if wsBadge := dispatchWorkspaceBadge(d); wsBadge != "" {
			label = fmt.Sprintf("%s Workspace %s: %s", ic.Direct, wsBadge, repo)
		}
		lines = append(lines, th.Muted.Render(truncateWidth(label, innerW)))
	}
	if m.detailData != nil && strings.TrimSpace(m.detailData.DiffStat) != "" {
		lines = append(lines, th.ReviewTag.Render(truncateWidth(ic.Diff+" Diff: "+sanitizeSingleLineTerminalText(m.detailData.DiffStat), innerW)))
	}
	if mcLine, mcStyle, ok := m.formatMachineCheckLine(d.MachineCheckJSON); ok {
		lines = append(lines, mcStyle.Render(truncateWidth(mcLine, innerW)))
	}
	return lines
}

type machineCheckFindingView struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
	Snippet string `json:"snippet"`
}

type machineCheckReportView struct {
	Passed             bool                      `json:"passed"`
	HasHardPlaceholder bool                      `json:"has_hard_placeholder"`
	CheckedFiles       int                       `json:"checked_files"`
	MissingFiles       []string                  `json:"missing_files"`
	Findings           []machineCheckFindingView `json:"findings"`
	Summary            string                    `json:"summary"`
}

func (m Model) formatMachineCheckLine(raw string) (string, lipgloss.Style, bool) {
	th := m.theme
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return "", th.Muted, false
	}
	var rep machineCheckReportView
	if err := json.Unmarshal([]byte(trimmed), &rep); err != nil {
		return "Machine Check: " + sanitizeSingleLineTerminalText(trimmed), th.Muted, true
	}

	summary := sanitizeSingleLineTerminalText(rep.Summary)
	if rep.HasHardPlaceholder || (!rep.Passed && (len(rep.Findings) > 0 || len(rep.MissingFiles) > 0)) {
		if summary == "" {
			if len(rep.Findings) > 0 {
				f := rep.Findings[0]
				fileClean := sanitizeSingleLineTerminalText(f.File)
				patternClean := sanitizeSingleLineTerminalText(f.Pattern)
				loc := fileClean
				if f.Line > 0 {
					loc = fmt.Sprintf("%s:%d", fileClean, f.Line)
				}
				if patternClean != "" {
					summary = fmt.Sprintf("WARN %d issue(s) (%s %s)", len(rep.Findings), loc, patternClean)
				} else {
					summary = fmt.Sprintf("WARN %d issue(s) (%s)", len(rep.Findings), loc)
				}
			} else if len(rep.MissingFiles) > 0 {
				summary = fmt.Sprintf("WARN %d missing file(s)", len(rep.MissingFiles))
			} else {
				summary = "WARN issues detected"
			}
		} else if len(rep.Findings) > 0 {
			f := rep.Findings[0]
			fileClean := sanitizeSingleLineTerminalText(f.File)
			if fileClean != "" && !strings.Contains(summary, fileClean) {
				loc := fileClean
				if f.Line > 0 {
					loc = fmt.Sprintf("%s:%d", fileClean, f.Line)
				}
				summary = fmt.Sprintf("%s · %s", summary, loc)
			}
		}
		if rep.HasHardPlaceholder {
			return "Machine Check: " + summary, th.NeedsYouTag, true
		}
		return "Machine Check: " + summary, th.HandedTag, true
	}

	if summary == "" {
		if rep.CheckedFiles > 0 {
			summary = fmt.Sprintf("PASS (%d files)", rep.CheckedFiles)
		} else {
			summary = "PASS"
		}
	}
	return "Machine Check: " + summary, th.ReviewTag, true
}

func (m Model) detailTimelineLines(innerW int) []string {
	th := m.theme
	if innerW < 20 {
		innerW = 20
	}
	if m.detailErr != "" && len(m.detailEvents) == 0 {
		return []string{th.BannerErr.Render(truncateWidth("Failed to load progress: "+sanitizeSingleLineTerminalText(m.detailErr), innerW))}
	}
	if m.detailLoading && len(m.detailEvents) == 0 {
		return []string{th.Muted.Render("Loading live progress timeline…")}
	}
	if len(m.detailEvents) == 0 {
		return []string{th.Muted.Render("Waiting for worker activity… (read-only view; worker is uninterrupted)")}
	}

	var lines []string
	for _, ev := range m.detailEvents {
		ts := "--:--:--"
		if !ev.Timestamp.IsZero() {
			ts = ev.Timestamp.Local().Format("15:04:05")
		}
		icon, iconStyle := m.progressEventIcon(ev)
		title := sanitizeProgressText(ev.Title)
		if title == "" {
			title = ev.Kind
		}
		headPrefix := fmt.Sprintf("[%s] %s ", ts, icon)
		maxTitleW := innerW - lipgloss.Width(headPrefix)
		if maxTitleW < 10 {
			lines = append(lines, iconStyle.Render(truncateWidth(headPrefix+title, innerW)))
		} else {
			lines = append(lines, th.Muted.Render("["+ts+"] ")+iconStyle.Render(icon)+" "+truncateWidth(title, maxTitleW))
		}

		// Preserve full multi-line details inside ViewDetail (unstripped).
		if detail := strings.TrimSpace(ev.Detail); detail != "" && (ev.Kind == "agent_message" || ev.Status == "failed" || ev.Kind == "state") {
			cleanDetail := sanitizeProgressText(detail)
			if cleanDetail != "" && cleanDetail != title {
				indent := "           "
				if m.isNarrow() {
					indent = "    "
				}
				wrapW := max(16, innerW-len(indent))
				for _, wl := range wrapText(cleanDetail, wrapW) {
					lines = append(lines, th.Muted.Render(indent+wl))
				}
			}
		}
	}
	return lines
}

func (m Model) detailViewportMetrics(totalWidth, bodyHeight int) (innerW, listH int, headerLines []string) {
	innerW = max(20, totalWidth-4)
	headerLines = m.detailHeaderLines(innerW)
	// Border (2) + headerLines + divider (1) + timeline label (1)
	overhead := 2 + len(headerLines) + 2
	listH = bodyHeight - overhead
	if listH < 3 {
		listH = 3
	}
	return innerW, listH, headerLines
}

func (m Model) maxDetailScroll() int {
	w := m.width
	if w <= 0 {
		w = 100
	}
	h := m.height
	if h <= 0 {
		h = 28
	}
	bodyH := h - 2
	if m.hasBanner() {
		bodyH--
	}
	if bodyH < 6 {
		bodyH = 6
	}
	innerW, listH, _ := m.detailViewportMetrics(w, bodyH)
	total := len(m.detailTimelineLines(innerW))
	if total <= listH {
		return 0
	}
	return total - listH
}

func (m Model) renderDetailView(width, bodyHeight int) string {
	th := m.theme
	innerW, listH, headerLines := m.detailViewportMetrics(width, bodyHeight)
	allLines := m.detailTimelineLines(innerW)

	maxScroll := len(allLines) - listH
	if maxScroll < 0 {
		maxScroll = 0
	}
	scroll := m.detailScroll
	if m.detailFollow {
		scroll = maxScroll
	}
	if scroll > maxScroll {
		scroll = maxScroll
	}
	if scroll < 0 {
		scroll = 0
	}
	end := scroll + listH
	if end > len(allLines) {
		end = len(allLines)
	}
	visible := allLines[scroll:end]

	divider := th.Divider.Render(strings.Repeat("─", innerW))
	timelineHead := fmt.Sprintf("LIVE TIMELINE (%d events)", len(m.detailEvents))
	if maxScroll > 0 {
		timelineHead += fmt.Sprintf("  ·  line %d-%d/%d", scroll+1, end, len(allLines))
	}
	if m.detailLoading {
		timelineHead += "  ·  syncing…"
	}

	content := make([]string, 0, len(headerLines)+len(visible)+2)
	content = append(content, headerLines...)
	content = append(content, divider, th.SectionTitle.Render(truncateWidth(timelineHead, innerW)))
	content = append(content, visible...)

	innerH := bodyHeight - 2
	if innerH < 4 {
		innerH = 4
	}
	return th.PaneFocused.Width(max(12, width-2)).Height(innerH).Render(strings.Join(content, "\n"))
}

func (m Model) dispatchStateBadge(d *store.Dispatch) (string, lipgloss.Style) {
	th := m.theme
	ic := m.icons
	if d == nil {
		return ic.Queued + " UNKNOWN", th.Muted
	}
	if d.Role == store.DispatchRoleReviewer && isActiveDispatchState(d.State) {
		return ic.Reviewing + " REVIEWING", th.ReviewTag
	}
	switch d.State {
	case store.DispatchStateRunning:
		return ic.Working + " WORKING", th.WorkingTag
	case store.DispatchStateBlockedPerm:
		return ic.NeedsYou + " BLOCKED", th.NeedsYouTag
	case store.DispatchStateHandedToHuman:
		return ic.HandedOff + " HANDED OFF", th.HandedTag
	case store.DispatchStateQueued:
		return ic.Queued + " QUEUED", th.Muted
	case store.DispatchStateDone:
		return ic.Done + " DONE", th.ReviewTag
	case store.DispatchStateFailed:
		return ic.TimelineFail + " FAILED", th.NeedsYouTag
	case store.DispatchStateCanceled:
		return ic.TimelineFail + " CANCELED", th.Muted
	default:
		return strings.ToUpper(string(d.State)), th.Muted
	}
}

func (m Model) progressEventIcon(ev ipc.DispatchProgressEvent) (string, lipgloss.Style) {
	th := m.theme
	ic := m.icons
	switch ev.Kind {
	case "agent_message":
		return ic.TimelineMsg, th.Muted
	case "state":
		if ev.Status == "failed" {
			return ic.TimelineFail, th.NeedsYouTag
		}
		if ev.Status == "completed" {
			return ic.TimelineOK, th.ReviewTag
		}
		return ic.TimelineEvt, th.HandedTag
	default:
		switch ev.Status {
		case "completed":
			return ic.TimelineOK, th.ReviewTag
		case "failed":
			return ic.TimelineFail, th.NeedsYouTag
		default:
			return ic.TimelineRun, th.WorkingTag
		}
	}
}

// formatElapsed renders active/completed elapsed duration as MM:SS (<1h) or HhMMm (>=1h).
func formatElapsed(now, since time.Time) string {
	if since.IsZero() {
		return "00:00"
	}
	d := now.Sub(since)
	if d < 0 {
		d = 0
	}
	totalSecs := int(d.Seconds())
	if totalSecs >= 3600 {
		hours := totalSecs / 3600
		mins := (totalSecs % 3600) / 60
		return fmt.Sprintf("%dh%02dm", hours, mins)
	}
	mins := totalSecs / 60
	secs := totalSecs % 60
	return fmt.Sprintf("%02d:%02d", mins, secs)
}

// sanitizeProgressText strips untrusted terminal escape sequences / Bidi /
// zero-width spoof chars and noisy repeated `../` relative path traversal
// prefixes so raw paths like `../../../../../.gemini/.../loop_pull_diff.json`
// render cleanly even for legacy events that bypassed server-side sanitization.
func sanitizeProgressText(s string) string {
	trimmed := strings.TrimSpace(sanitizeTerminalText(s))
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "../") && !strings.Contains(trimmed, `..\`) {
		return trimmed
	}
	tokens := strings.Fields(trimmed)
	for i, tok := range tokens {
		tokens[i] = sanitizeRelPathToken(tok)
	}
	return strings.Join(tokens, " ")
}

func sanitizeRelPathToken(tok string) string {
	lead := ""
	trail := ""
	core := tok
	for len(core) > 0 && strings.ContainsRune("\"'`([", rune(core[0])) {
		lead += core[:1]
		core = core[1:]
	}
	for len(core) > 0 && strings.ContainsRune("\"'`),;:", rune(core[len(core)-1])) {
		trail = core[len(core)-1:] + trail
		core = core[:len(core)-1]
	}
	if core == "" || strings.Contains(core, "://") {
		return tok
	}
	keyPrefix := ""
	if eq := strings.IndexByte(core, '='); eq > 0 && !strings.ContainsRune(core[:eq], '/') {
		keyPrefix = core[:eq+1]
		core = core[eq+1:]
	}
	norm := strings.ReplaceAll(core, "\\", "/")
	if !strings.HasPrefix(norm, "../") {
		return tok
	}
	stripped := norm
	upCount := 0
	for strings.HasPrefix(stripped, "../") {
		stripped = strings.TrimPrefix(stripped, "../")
		upCount++
	}
	stripped = strings.TrimLeft(stripped, "/")
	if stripped == "" {
		return tok
	}
	base := filepath.Base(stripped)
	if upCount >= 2 || strings.HasPrefix(stripped, ".") || strings.Count(stripped, "/") >= 3 {
		if base != "" && base != "." && base != "/" {
			return lead + keyPrefix + base + trail
		}
	}
	return lead + keyPrefix + stripped + trail
}

func wrapText(s string, maxCols int) []string {
	if maxCols <= 0 {
		return []string{s}
	}
	var out []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if rawLine == "" {
			continue
		}
		if lipgloss.Width(rawLine) <= maxCols {
			out = append(out, rawLine)
			continue
		}
		var b strings.Builder
		cur := 0
		for _, r := range rawLine {
			rw := lipgloss.Width(string(r))
			if cur+rw > maxCols && cur > 0 {
				out = append(out, b.String())
				b.Reset()
				cur = 0
			}
			b.WriteRune(r)
			cur += rw
		}
		if b.Len() > 0 {
			out = append(out, b.String())
		}
	}
	return out
}
