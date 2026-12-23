package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// KeyAction uniquely identifies every interactive shortcut supported by the
// rex-bots L2 dashboard panel itself (excluding external Rex global bindings).
type KeyAction int

const (
	ActionUnknown KeyAction = iota
	ActionMoveDown
	ActionMoveUp
	ActionJumpTop
	ActionJumpBottom
	ActionFocusNext
	ActionFocusPrev
	ActionPrevSpace
	ActionNextSpace
	ActionConfirmSpace
	ActionApprove
	ActionDeny
	ActionOpenLeaf
	ActionStepIn
	ActionHandBack
	ActionRefresh
	ActionToggleHelp
	ActionQuit
	actionSentinel // Keep last; used by drift-prevention tests.
)

// KeyGroup classifies shortcuts for display in the `?` help panel.
type KeyGroup string

const (
	KeyGroupNavigation KeyGroup = "Navigation"
	KeyGroupActions    KeyGroup = "Actions"
	KeyGroupGeneral    KeyGroup = "General"
)

// KeyGroupOrder defines the stable display order of groups in the help view.
var KeyGroupOrder = []KeyGroup{
	KeyGroupNavigation,
	KeyGroupActions,
	KeyGroupGeneral,
}

// KeyBinding is the single declarative source of truth for a board shortcut:
// key dispatch (`handleKey`), the footer bar (`renderFooter`), and the `?`
// help overlay (`renderHelpOverlay`) all derive exclusively from this table.
type KeyBinding struct {
	Action             KeyAction
	Keys               []string // Exact tea.KeyMsg.String() tokens handled by this action.
	KeyLabel           string   // Display key badge shown in `?` help panel (e.g. "j / ↓").
	FooterKey          string   // Compact key token shown in footer brackets; falls back to KeyLabel.
	ShortLabel         string   // Footer label (wide screen).
	NarrowLabel        string   // Compact footer label (narrow screen); falls back to ShortLabel.
	Description        string   // Full explanation shown in `?` help panel.
	Group              KeyGroup
	ShowInWideFooter   bool
	ShowInNarrowFooter bool
	WideOnly           bool
}

var boardKeyBindingsList = []KeyBinding{
	{
		Action:             ActionMoveDown,
		Keys:               []string{"j", "down"},
		KeyLabel:           "j / ↓",
		FooterKey:          "j/k",
		ShortLabel:         "Move",
		NarrowLabel:        "Move",
		Description:        "Move selection down",
		Group:              KeyGroupNavigation,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:      ActionMoveUp,
		Keys:        []string{"k", "up"},
		KeyLabel:    "k / ↑",
		Description: "Move selection up",
		Group:       KeyGroupNavigation,
	},
	{
		Action:      ActionJumpTop,
		Keys:        []string{"g", "home"},
		KeyLabel:    "g / Home",
		Description: "Jump to first row",
		Group:       KeyGroupNavigation,
	},
	{
		Action:      ActionJumpBottom,
		Keys:        []string{"G", "end"},
		KeyLabel:    "G / End",
		Description: "Jump to last row",
		Group:       KeyGroupNavigation,
	},
	{
		Action:           ActionFocusNext,
		Keys:             []string{"tab"},
		KeyLabel:         "Tab",
		FooterKey:        "Tab",
		ShortLabel:       "Pane",
		Description:      "Switch focus to next pane",
		Group:            KeyGroupNavigation,
		ShowInWideFooter: true,
		WideOnly:         true,
	},
	{
		Action:      ActionFocusPrev,
		Keys:        []string{"shift+tab"},
		KeyLabel:    "Shift+Tab",
		Description: "Switch focus to previous pane",
		Group:       KeyGroupNavigation,
		WideOnly:    true,
	},
	{
		Action:             ActionPrevSpace,
		Keys:               []string{"["},
		KeyLabel:           "[",
		FooterKey:          "[ / ]",
		ShortLabel:         "Space",
		NarrowLabel:        "Space",
		Description:        "Switch to previous Space filter",
		Group:              KeyGroupNavigation,
		ShowInNarrowFooter: true,
	},
	{
		Action:      ActionNextSpace,
		Keys:        []string{"]"},
		KeyLabel:    "]",
		Description: "Switch to next Space filter",
		Group:       KeyGroupNavigation,
	},
	{
		Action:      ActionConfirmSpace,
		Keys:        []string{"enter"},
		KeyLabel:    "Enter",
		Description: "Apply Space filter and focus board",
		Group:       KeyGroupNavigation,
		WideOnly:    true,
	},
	{
		Action:             ActionApprove,
		Keys:               []string{"a"},
		KeyLabel:           "a",
		ShortLabel:         "Allow",
		NarrowLabel:        "Allow",
		Description:        "Allow / approve selected Needs You item",
		Group:              KeyGroupActions,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:             ActionDeny,
		Keys:               []string{"d"},
		KeyLabel:           "d",
		ShortLabel:         "Deny",
		NarrowLabel:        "Deny",
		Description:        "Deny / reject selected Needs You item",
		Group:              KeyGroupActions,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:             ActionOpenLeaf,
		Keys:               []string{"l"},
		KeyLabel:           "l",
		ShortLabel:         "Leaf",
		NarrowLabel:        "Leaf",
		Description:        "Open selected diff or plan in Leaf",
		Group:              KeyGroupActions,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:             ActionStepIn,
		Keys:               []string{"s"},
		KeyLabel:           "s",
		ShortLabel:         "Step in",
		NarrowLabel:        "Step",
		Description:        "Step into selected dispatch in agy",
		Group:              KeyGroupActions,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:             ActionHandBack,
		Keys:               []string{"h"},
		KeyLabel:           "h",
		ShortLabel:         "Hand back",
		NarrowLabel:        "Back",
		Description:        "Hand dispatch back to daemon",
		Group:              KeyGroupActions,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:           ActionRefresh,
		Keys:             []string{"r"},
		KeyLabel:         "r",
		ShortLabel:       "Refresh",
		Description:      "Refresh snapshot / reconnect daemon",
		Group:            KeyGroupGeneral,
		ShowInWideFooter: true,
	},
	{
		Action:             ActionToggleHelp,
		Keys:               []string{"?"},
		KeyLabel:           "?",
		ShortLabel:         "Help",
		NarrowLabel:        "Help",
		Description:        "Toggle this keyboard shortcuts help",
		Group:              KeyGroupGeneral,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
	{
		Action:             ActionQuit,
		Keys:               []string{"q", "ctrl+c"},
		KeyLabel:           "q / Ctrl+C",
		FooterKey:          "q",
		ShortLabel:         "Quit",
		NarrowLabel:        "Quit",
		Description:        "Quit rex-bots board",
		Group:              KeyGroupGeneral,
		ShowInWideFooter:   true,
		ShowInNarrowFooter: true,
	},
}

var keyActionLookup = buildKeyActionLookup(boardKeyBindingsList)

func buildKeyActionLookup(bindings []KeyBinding) map[string]KeyAction {
	m := make(map[string]KeyAction, len(bindings)*2)
	for _, b := range bindings {
		for _, k := range b.Keys {
			m[k] = b.Action
		}
	}
	return m
}

// BoardKeyBindings returns a copy of the ordered single-source-of-truth
// shortcut registry for the dashboard panel.
func BoardKeyBindings() []KeyBinding {
	out := make([]KeyBinding, len(boardKeyBindingsList))
	for i, b := range boardKeyBindingsList {
		b.Keys = append([]string(nil), b.Keys...)
		out[i] = b
	}
	return out
}

// lookupKeyAction resolves a tea.KeyMsg.String() token to its registered KeyAction in O(1).
func lookupKeyAction(key string) (KeyAction, bool) {
	act, ok := keyActionLookup[key]
	return act, ok
}

// formatFooterFromBindings dynamically constructs the footer hint line from
// boardKeyBindingsList so footer hints never drift from actual key handling.
func formatFooterFromBindings(narrow bool) string {
	return strings.Join(footerSegmentsFromBindings(narrow), "  ")
}

// formatFooterFitWidth renders footer hints derived from boardKeyBindingsList
// while keeping the high-priority trailing hints (`[?] Help` and `[q] Quit`)
// visible even on narrow split panes or mobile terminals.
func formatFooterFitWidth(narrow bool, maxWidth int) string {
	segs := footerSegmentsFromBindings(narrow)
	full := strings.Join(segs, "  ")
	if maxWidth <= 0 || len(segs) <= 2 || displayWidth(full) <= maxWidth {
		return full
	}

	// Preserve trailing general hints (Help, Quit) while filling leading hints that fit.
	tail := strings.Join(segs[len(segs)-2:], "  ")
	if displayWidth(tail) >= maxWidth {
		return tail
	}
	var kept []string
	used := displayWidth(tail)
	for _, seg := range segs[:len(segs)-2] {
		need := displayWidth(seg) + 2
		if used+need > maxWidth {
			break
		}
		kept = append(kept, seg)
		used += need
	}
	kept = append(kept, segs[len(segs)-2:]...)
	return strings.Join(kept, "  ")
}

func footerSegmentsFromBindings(narrow bool) []string {
	var parts []string
	for _, b := range boardKeyBindingsList {
		if narrow {
			if !b.ShowInNarrowFooter {
				continue
			}
		} else {
			if !b.ShowInWideFooter {
				continue
			}
		}
		fk := b.FooterKey
		if fk == "" {
			fk = b.KeyLabel
		}
		label := b.ShortLabel
		if narrow && b.NarrowLabel != "" {
			label = b.NarrowLabel
		}
		if strings.HasPrefix(fk, "[") && strings.HasSuffix(fk, "]") {
			parts = append(parts, fmt.Sprintf("%s %s", fk, label))
		} else {
			parts = append(parts, fmt.Sprintf("[%s] %s", fk, label))
		}
	}
	return parts
}

func displayWidth(s string) int {
	return lipgloss.Width(s)
}
