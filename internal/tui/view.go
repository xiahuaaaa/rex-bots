package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"rex-bots/internal/store"
)

var (
	styleHeaderBar = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("230")).
			Background(lipgloss.Color("24")).
			Padding(0, 1)

	styleBadgeWorkers = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("117"))

	styleBadgeNeedsYou = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("203"))

	styleBadgeOk = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("114"))

	styleBadgeMetrics = lipgloss.NewStyle().
				Foreground(lipgloss.Color("222"))

	stylePaneBorder = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).
			Padding(0, 1)

	stylePaneFocused = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("75")).
				Padding(0, 1)

	styleSectionTitle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("252"))

	styleSelectedRow = lipgloss.NewStyle().
				Background(lipgloss.Color("237")).
				Foreground(lipgloss.Color("230")).
				Bold(true)

	styleNeedsYouTag = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("203"))

	styleWorkingTag = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("117"))

	styleReviewTag = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("114"))

	styleHandedTag = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("214"))

	styleMuted = lipgloss.NewStyle().
			Foreground(lipgloss.Color("245"))

	styleBannerInfo = lipgloss.NewStyle().
			Foreground(lipgloss.Color("114")).
			Padding(0, 1)

	styleBannerErr = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("203")).
			Padding(0, 1)

	styleFooter = lipgloss.NewStyle().
			Foreground(lipgloss.Color("248")).
			Background(lipgloss.Color("235")).
			Padding(0, 1)
)

// View renders the L2 dashboard (DESIGN.md §4), automatically collapsing into
// a single-column mobile/split-friendly view on narrow terminals (<86 cols).
func (m Model) View() string {
	if m.quitting {
		return ""
	}
	w := m.width
	if w <= 0 {
		w = 100
	}
	h := m.height
	if h <= 0 {
		h = 28
	}

	header := m.renderHeader(w)
	footer := m.renderFooter(w)
	banner := m.renderBanner(w)

	bodyHeight := h - lipgloss.Height(header) - lipgloss.Height(footer)
	if banner != "" {
		bodyHeight -= lipgloss.Height(banner)
	}
	if bodyHeight < 6 {
		bodyHeight = 6
	}

	var body string
	if m.showHelp {
		body = m.renderHelpOverlay(w, bodyHeight)
	} else if m.isNarrow() {
		body = m.renderNarrowBody(w, bodyHeight)
	} else {
		body = m.renderWideBody(w, bodyHeight)
	}

	parts := []string{header, body}
	if banner != "" {
		parts = append(parts, banner)
	}
	parts = append(parts, footer)
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

func (m Model) renderHeader(width int) string {
	allNY := len(m.allNeedsYouRows())
	ints := int64(0)
	tok := int64(0)
	if m.todayMetrics != nil {
		ints = m.todayMetrics.HumanInterruptions
		tok = m.todayMetrics.TotalTokens
	}

	left := fmt.Sprintf("rex-bots · %s", m.cfg.HostLabel)
	if m.connState != ConnConnected {
		left += fmt.Sprintf(" (%s)", m.connState)
	}

	nyBadge := styleBadgeOk.Render(fmt.Sprintf("[Needs You: %d]", allNY))
	if allNY > 0 {
		nyBadge = styleBadgeNeedsYou.Render(fmt.Sprintf("[Needs You: %d]", allNY))
	}
	workersBadge := styleBadgeWorkers.Render(fmt.Sprintf("[Workers %d/%d]", m.activeSlots, m.maxSlots))
	metricsBadge := styleBadgeMetrics.Render(fmt.Sprintf("[Today: %d ints · %s tok]", ints, formatTokenCompact(tok)))

	right := strings.Join([]string{workersBadge, nyBadge, metricsBadge}, " ")
	avail := width - 2
	if avail < 20 {
		avail = 20
	}
	gap := avail - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		line := truncateWidth(left+"  "+right, avail)
		return styleHeaderBar.Width(width).Render(line)
	}
	return styleHeaderBar.Width(width).Render(left + strings.Repeat(" ", gap) + right)
}

func (m Model) renderWideBody(width, height int) string {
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

	sideStyle := stylePaneBorder
	if m.focus == FocusSpaces {
		sideStyle = stylePaneFocused
	}
	mainStyle := stylePaneBorder
	if m.focus == FocusBoard {
		mainStyle = stylePaneFocused
	}

	sideView := sideStyle.Width(sideW - 2).Height(innerH).Render(m.renderSpacesColumn(sideW - 4))
	mainView := mainStyle.Width(mainW - 2).Height(innerH).Render(m.renderMainBoard(mainW-4, innerH))

	if chatW > 0 && m.chatPane != nil {
		chatStyle := stylePaneBorder
		if m.focus == FocusChat {
			chatStyle = stylePaneFocused
		}
		chatView := chatStyle.Width(chatW - 2).Height(innerH).Render(
			m.chatPane.View(chatW-4, innerH, m.focus == FocusChat),
		)
		return lipgloss.JoinHorizontal(lipgloss.Top, sideView, mainView, chatView)
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, sideView, mainView)
}

func (m Model) renderNarrowBody(width, height int) string {
	filterBar := m.renderNarrowSpaceStrip(width - 4)
	innerH := height - 2
	if innerH < 4 {
		innerH = 4
	}

	content := filterBar + "\n" + strings.Repeat("─", max(10, width-4)) + "\n"
	if m.chatPane != nil && m.focus == FocusChat {
		content += m.chatPane.View(width-4, max(3, innerH-2), true)
	} else {
		content += m.renderMainBoard(width-4, max(3, innerH-2))
	}
	return stylePaneFocused.Width(max(12, width-2)).Height(innerH).Render(content)
}

func (m Model) renderNarrowSpaceStrip(width int) string {
	label := fmt.Sprintf("* all (%d)", m.spaceOpenCount(""))
	if m.selectedSpace != "" {
		label = fmt.Sprintf("● %s (%d)", m.spaceSlug(m.selectedSpace), m.spaceOpenCount(m.selectedSpace))
	}
	line := fmt.Sprintf("SPACE: %s  %s", label, styleMuted.Render("[ / ] switch"))
	return truncateWidth(line, width)
}

func (m Model) renderSpacesColumn(width int) string {
	var lines []string
	lines = append(lines, styleSectionTitle.Render("SPACES"))

	allPrefix := "  "
	if m.spaceCursor == 0 {
		allPrefix = "▸ "
	}
	allLine := fmt.Sprintf("%s* all (%d)", allPrefix, m.spaceOpenCount(""))
	if m.spaceCursor == 0 {
		allLine = styleSelectedRow.Render(truncateWidth(allLine, width))
	} else {
		allLine = truncateWidth(allLine, width)
	}
	lines = append(lines, allLine)

	for i, sp := range m.spaces {
		idx := i + 1
		cursor := "  "
		if m.spaceCursor == idx {
			cursor = "▸ "
		}
		dot := "○"
		if m.spaceHasNeedsYou(sp.ID) {
			dot = "●"
		}
		cnt := m.spaceOpenCount(sp.ID)
		rowText := fmt.Sprintf("%s%s %s (%d)", cursor, dot, sp.Slug, cnt)
		if m.spaceCursor == idx {
			rowText = styleSelectedRow.Render(truncateWidth(rowText, width))
		} else {
			rowText = truncateWidth(rowText, width)
		}
		lines = append(lines, rowText)
	}

	return strings.Join(lines, "\n")
}

func (m Model) renderMainBoard(width, maxLines int) string {
	if width < 20 {
		width = 20
	}
	nyRows, workerRows := m.filteredRows()
	divider := styleMuted.Render(strings.Repeat("─", width))

	headerLine := styleSectionTitle.Render(
		fmt.Sprintf("NEEDS YOU (%d) & ACTIVE WORKERS (%d)", len(nyRows), len(workerRows)),
	)
	lines := []string{truncateWidth(headerLine, width), divider}

	if len(nyRows) == 0 && len(workerRows) == 0 {
		if m.connState == ConnConnecting {
			lines = append(lines, styleMuted.Render("Connecting to rex-botsd…"))
		} else {
			lines = append(lines, styleMuted.Render("All clear — no pending decisions or active workers."))
		}
		return strings.Join(lines, "\n")
	}

	rowIdx := 0
	for _, r := range nyRows {
		selected := m.focus == FocusBoard && m.rowCursor == rowIdx
		lines = append(lines, m.renderNeedsYouCard(r, width, selected)...)
		rowIdx++
	}

	if len(nyRows) > 0 && len(workerRows) > 0 {
		lines = append(lines, divider)
	}

	for _, r := range workerRows {
		selected := m.focus == FocusBoard && m.rowCursor == rowIdx
		lines = append(lines, m.renderWorkerCard(r, width, selected)...)
		rowIdx++
	}

	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderNeedsYouCard(row BoardRow, width int, selected bool) []string {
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

	headMeta := kindLabel
	if dispTag != "" {
		headMeta += " · " + dispTag
	}
	if row.SpaceSlug != "" {
		headMeta += " · " + row.SpaceSlug
	}
	if age != "" {
		headMeta += " (" + age + ")"
	}

	pointer := "  "
	if selected {
		pointer = "▸ "
	}
	line1 := fmt.Sprintf("%s[!] %s", pointer, headMeta)
	if selected {
		line1 = styleSelectedRow.Render(truncateWidth(line1, width))
	} else {
		line1 = styleNeedsYouTag.Render(truncateWidth(line1, width))
	}

	out := []string{line1}

	if row.Permission != nil {
		cmdLine := formatPermissionCommand(row.Permission)
		out = append(out, truncateWidth("    "+cmdLine, width))
		if reason := extractPermissionReason(row.Permission, it); reason != "" {
			out = append(out, styleMuted.Render(truncateWidth("    Reason: "+reason, width)))
		}
		out = append(out, styleMuted.Render(truncateWidth("    [a] Allow   [d] Deny   [s] Step in (agy)", width)))
		return out
	}

	body := strings.TrimSpace(it.Question)
	if body == "" {
		body = strings.TrimSpace(it.Summary)
	}
	if body == "" {
		body = it.Title
	}
	out = append(out, truncateWidth("    "+it.Title, width))
	if body != it.Title && body != "" {
		out = append(out, styleMuted.Render(truncateWidth("    "+body, width)))
	}

	hint := "    [a] Approve   [d] Deny"
	if it.NeedsYouKind == store.NeedsYouCodeReview || it.NeedsYouKind == store.NeedsYouPlanReview || it.DetailPath != "" {
		hint += "   [l] Leaf"
	}
	if dispTag != "" {
		hint += "   [s] Step in"
	}
	out = append(out, styleMuted.Render(truncateWidth(hint, width)))
	return out
}

func (m Model) renderWorkerCard(row BoardRow, width int, selected bool) []string {
	d := row.Dispatch
	pointer := "  "
	if selected {
		pointer = "▸ "
	}

	tag := "[~] WORKING"
	tagStyle := styleWorkingTag
	if d.Role == store.DispatchRoleReviewer {
		tag = "[✓] REVIEWING"
		tagStyle = styleReviewTag
	} else if d.State == store.DispatchStateHandedToHuman {
		tag = "[H] HANDED OFF"
		tagStyle = styleHandedTag
	} else if d.State == store.DispatchStateBlockedPerm {
		tag = "[!] BLOCKED"
		tagStyle = styleNeedsYouTag
	} else if d.State == store.DispatchStateQueued {
		tag = "[·] QUEUED"
		tagStyle = styleMuted
	}

	metaParts := []string{d.ID}
	if row.SpaceSlug != "" {
		metaParts = append(metaParts, row.SpaceSlug)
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

	line1 := fmt.Sprintf("%s%s · %s", pointer, tag, strings.Join(metaParts, " · "))
	if selected {
		line1 = styleSelectedRow.Render(truncateWidth(line1, width))
	} else {
		line1 = tagStyle.Render(truncateWidth(line1, width))
	}

	live := m.workerMeta[d.ID]
	stepText := live.Step
	if stepText == "" {
		if d.Role == store.DispatchRoleReviewer {
			stepText = "Independent verification in progress…"
		} else if d.State == store.DispatchStateHandedToHuman {
			stepText = "Human Step-in active — press [h] to hand back"
		} else {
			stepText = d.Goal
		}
	}
	stepLine := "    Step: " + stepText
	if live.Tokens > 0 {
		tokSuffix := fmt.Sprintf(" (%s tok)", formatTokenCompact(live.Tokens))
		maxStepW := width - lipgloss.Width(tokSuffix)
		if maxStepW < 12 {
			stepLine = truncateWidth(stepLine+tokSuffix, width)
		} else {
			stepLine = truncateWidth(stepLine, maxStepW) + tokSuffix
		}
	} else {
		stepLine = truncateWidth(stepLine, width)
	}

	return []string{
		line1,
		styleMuted.Render(stepLine),
	}
}

func (m Model) renderBanner(width int) string {
	if strings.TrimSpace(m.statusBanner) == "" {
		return ""
	}
	text := truncateWidth(m.statusBanner, max(10, width-2))
	if m.bannerIsErr {
		return styleBannerErr.Width(width).Render("! " + text)
	}
	return styleBannerInfo.Width(width).Render("• " + text)
}

func (m Model) renderFooter(width int) string {
	avail := max(10, width-2)
	var text string
	if m.showHelp {
		text = "[?] / [Esc] Close help  [j/k] Scroll  [q] Quit"
	} else {
		text = formatFooterFitWidth(m.isNarrow(), avail)
	}
	return styleFooter.Width(width).Render(truncateWidth(text, avail))
}

func (m Model) helpLines(contentWidth int) []string {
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
		lines = append(lines, styleSectionTitle.Render(strings.ToUpper(string(group))))

		for _, b := range groupItems {
			desc := b.Description
			if b.WideOnly {
				desc += " (wide)"
			}
			if narrow {
				keyPart := styleWorkingTag.Render(b.KeyLabel)
				gap := max(2, keyColW-lipgloss.Width(b.KeyLabel)+2)
				line := "  " + keyPart + strings.Repeat(" ", gap) + desc
				if lipgloss.Width(line) <= contentWidth {
					lines = append(lines, line)
				} else {
					// Stack on two compact lines on very narrow screens so descriptions are never clipped.
					lines = append(lines, "  "+keyPart)
					lines = append(lines, styleMuted.Render("    "+desc))
				}
			} else {
				pad := max(2, keyColW-lipgloss.Width(b.KeyLabel)+3)
				line := "  " + styleWorkingTag.Render(b.KeyLabel) + strings.Repeat(" ", pad) + desc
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
	if strings.TrimSpace(m.statusBanner) != "" {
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

	title := styleSectionTitle.Render("BOARD KEYBOARD SHORTCUTS")
	divider := styleMuted.Render(strings.Repeat("─", innerW))
	hint := "Press ? or Esc to close"
	if maxScroll > 0 {
		hint += fmt.Sprintf("  ·  j/k to scroll (%d/%d)", scroll+1, maxScroll+1)
	}

	contentLines := make([]string, 0, len(visible)+4)
	contentLines = append(contentLines, title, divider)
	contentLines = append(contentLines, visible...)
	contentLines = append(contentLines, "", styleMuted.Render(truncateWidth(hint, innerW)))

	innerH := bodyHeight - 2
	if innerH < 4 {
		innerH = 4
	}
	box := stylePaneFocused.Width(boxW - 2).Height(innerH).Render(strings.Join(contentLines, "\n"))
	if boxW < width {
		return lipgloss.PlaceHorizontal(width, lipgloss.Center, box)
	}
	return box
}

func formatPermissionCommand(p *store.PendingPermission) string {
	if p == nil {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(p.ToolArgsJSON), &args); err == nil {
		for _, k := range []string{"CommandLine", "command", "cmd", "Path", "path"} {
			if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
				return fmt.Sprintf("%s: %s", p.ToolName, strings.TrimSpace(v))
			}
		}
	}
	if strings.TrimSpace(p.ToolTitle) != "" {
		return fmt.Sprintf("%s: %s", p.ToolName, strings.TrimSpace(p.ToolTitle))
	}
	return p.ToolName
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
