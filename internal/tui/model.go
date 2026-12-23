package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

const (
	defaultRPCTimeout     = 10 * time.Second
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 10 * time.Second
	narrowWidthThreshold  = 86
	defaultMaxSlots       = 4
)

// FocusPane identifies which pane currently receives navigation keys.
type FocusPane int

const (
	FocusBoard FocusPane = iota
	FocusSpaces
	FocusChat // Phase 2 L3 ChatPaneSlot
)

// ConnectionState tracks the IPC socket lifecycle.
type ConnectionState string

const (
	ConnConnecting   ConnectionState = "connecting"
	ConnConnected    ConnectionState = "connected"
	ConnReconnecting ConnectionState = "reconnecting"
	ConnDisconnected ConnectionState = "disconnected"
)

// BoardRowKind distinguishes actionable Needs You cards from Active Worker cards.
type BoardRowKind int

const (
	RowNeedsYou BoardRowKind = iota
	RowWorker
)

// BoardRow is a single selectable entry in the main board pane.
type BoardRow struct {
	Kind       BoardRowKind
	Item       *store.Item
	Dispatch   *store.Dispatch
	Permission *store.PendingPermission
	SpaceSlug  string
}

// WorkerLiveMeta holds ephemeral real-time step/token updates pushed via IPC events.
type WorkerLiveMeta struct {
	Step   string
	Tokens int64
}

// Model is the Bubble Tea state machine for the rex-bots L2 dashboard.
type Model struct {
	cfg     Config
	emitter *rexbridge.StatusEmitter

	// Viewport geometry
	width  int
	height int

	// IPC lifecycle
	connState   ConnectionState
	client      Client
	subID       string
	lastSeq     uint64
	backoff     time.Duration
	lastConnErr string

	// Domain snapshot state
	spaces       []store.Space
	items        []store.Item
	dispatches   []store.Dispatch
	permissions  []store.PendingPermission
	todayMetrics *store.DailyMetricsSummary
	activeSlots  int
	maxSlots     int
	workerMeta   map[string]WorkerLiveMeta

	// Interactive UI state
	focus         FocusPane
	spaceCursor   int // 0 = "* all", 1..N = spaces[i-1]
	selectedSpace string
	rowCursor     int
	showHelp      bool
	helpScroll    int
	statusBanner  string
	bannerIsErr   bool
	quitting      bool

	// Phase 2 L3 chat mount point
	chatPane ChatPaneSlot
}

// NewModel builds an L2 Bubble Tea dashboard model.
func NewModel(cfg Config) Model {
	if strings.TrimSpace(cfg.HostLabel) == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			cfg.HostLabel = h
		} else {
			cfg.HostLabel = "Mac mini"
		}
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = defaultRPCTimeout
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}

	return Model{
		cfg:        cfg,
		emitter:    rexbridge.NewStatusEmitter(cfg.StatusWriter),
		width:      110,
		height:     30,
		connState:  ConnConnecting,
		backoff:    cfg.InitialBackoff,
		maxSlots:   defaultMaxSlots,
		workerMeta: make(map[string]WorkerLiveMeta),
		focus:      FocusBoard,
		chatPane:   cfg.ChatPane,
	}
}

// Run launches the interactive Bubble Tea program on the terminal.
func Run(ctx context.Context, cfg Config) error {
	m := NewModel(cfg)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx))
	finalModel, err := p.Run()
	if fm, ok := finalModel.(Model); ok {
		fm.cleanup()
	}
	return err
}

func (m *Model) cleanup() {
	if m.client != nil {
		_ = m.client.Close()
		m.client = nil
	}
	if m.emitter != nil {
		_ = m.emitter.Clear()
	}
}

// Init kicks off the initial Unix socket connection and snapshot load.
func (m Model) Init() tea.Cmd {
	if m.cfg.Dial == nil {
		return nil
	}
	return connectCmd(m.cfg.Dial, m.cfg.RPCTimeout)
}

// Update handles Bubble Tea messages, IPC events, user hotkeys, and reconnects.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.isNarrow() && m.focus == FocusSpaces {
			m.focus = FocusBoard
		}
		return m, nil

	case connectedMsg:
		if m.client != nil {
			_ = m.client.Close()
		}
		m.client = msg.client
		m.subID = msg.subID
		m.connState = ConnConnected
		m.backoff = m.cfg.InitialBackoff
		m.lastConnErr = ""
		m.applySnapshot(msg.snapshot)
		if msg.headSeq > m.lastSeq {
			m.lastSeq = msg.headSeq
		}
		m.syncOSC7501()
		return m, waitEventCmd(m.client)

	case connectErrMsg:
		m.connState = ConnReconnecting
		m.lastConnErr = msg.err.Error()
		m.statusBanner = fmt.Sprintf("Daemon offline (%v); retrying in %s", msg.err, m.backoff.Round(100*time.Millisecond))
		m.bannerIsErr = true
		delay := m.backoff
		m.backoff *= 2
		if m.backoff > m.cfg.MaxBackoff {
			m.backoff = m.cfg.MaxBackoff
		}
		return m, reconnectAfterCmd(delay)

	case reconnectTickMsg:
		if m.cfg.Dial == nil || m.connState == ConnConnected {
			return m, nil
		}
		m.connState = ConnConnecting
		return m, connectCmd(m.cfg.Dial, m.cfg.RPCTimeout)

	case ipcDisconnectedMsg:
		if m.client != nil {
			_ = m.client.Close()
			m.client = nil
		}
		m.subID = ""
		m.connState = ConnReconnecting
		if msg.err != nil {
			m.lastConnErr = msg.err.Error()
		} else {
			m.lastConnErr = "connection closed"
		}
		m.statusBanner = fmt.Sprintf("Disconnected from daemon (%s); reconnecting…", m.lastConnErr)
		m.bannerIsErr = true
		delay := m.backoff
		m.backoff *= 2
		if m.backoff > m.cfg.MaxBackoff {
			m.backoff = m.cfg.MaxBackoff
		}
		if m.cfg.Dial == nil {
			m.connState = ConnDisconnected
			return m, nil
		}
		return m, reconnectAfterCmd(delay)

	case ipcEventMsg:
		var cmds []tea.Cmd
		if msg.event.Seq > m.lastSeq {
			m.lastSeq = msg.event.Seq
		}
		if chatCmd := m.applyEvent(msg.event); chatCmd != nil {
			cmds = append(cmds, chatCmd)
		}
		m.syncOSC7501()
		if m.client != nil {
			cmds = append(cmds, waitEventCmd(m.client))
		}
		return m, tea.Batch(cmds...)

	case snapshotRefreshedMsg:
		if msg.err != nil {
			if !msg.silent {
				m.statusBanner = "Refresh failed: " + msg.err.Error()
				m.bannerIsErr = true
			}
			return m, nil
		}
		m.applySnapshot(msg.snapshot)
		if !msg.silent {
			m.statusBanner = "Snapshot refreshed"
			m.bannerIsErr = false
		}
		m.syncOSC7501()
		return m, nil

	case actionResultMsg:
		if msg.err != nil {
			m.statusBanner = msg.err.Error()
			m.bannerIsErr = true
			return m, nil
		}
		m.statusBanner = msg.summary
		m.bannerIsErr = false
		if m.client != nil {
			return m, refreshSnapshotCmd(m.client, m.cfg.RPCTimeout)
		}
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	if m.chatPane != nil && m.focus == FocusChat {
		var cmd tea.Cmd
		m.chatPane, cmd = m.chatPane.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	action, hasAction := lookupKeyAction(key)

	// When the `?` help panel is open, intercept all board business shortcuts
	// (approve/deny/leaf/step-in/hand-back/etc.) so nothing triggers accidentally.
	if m.showHelp {
		if key == "esc" || (hasAction && action == ActionToggleHelp) {
			m.showHelp = false
			m.helpScroll = 0
			return m, nil
		}
		if hasAction {
			switch action {
			case ActionQuit:
				m.quitting = true
				m.cleanup()
				return m, tea.Quit
			case ActionMoveDown:
				m.scrollHelp(1)
			case ActionMoveUp:
				m.scrollHelp(-1)
			case ActionJumpTop:
				m.helpScroll = 0
			case ActionJumpBottom:
				m.scrollHelp(1000)
			}
		}
		return m, nil
	}

	if hasAction && action == ActionQuit {
		m.quitting = true
		m.cleanup()
		return m, tea.Quit
	}

	// Delegate keys to mounted L3 ChatPane when focused (except Tab/Esc to leave).
	if m.focus == FocusChat && m.chatPane != nil {
		if key == "esc" || (hasAction && action == ActionFocusNext) {
			m.focus = FocusBoard
			return m, nil
		}
		var cmd tea.Cmd
		m.chatPane, cmd = m.chatPane.Update(msg)
		return m, cmd
	}

	if !hasAction {
		return m, nil
	}

	return m.dispatchKeyAction(action)
}

func (m Model) dispatchKeyAction(action KeyAction) (tea.Model, tea.Cmd) {
	switch action {
	case ActionToggleHelp:
		m.showHelp = !m.showHelp
		m.helpScroll = 0
		return m, nil

	case ActionFocusNext:
		m.cycleFocus()
		return m, nil

	case ActionFocusPrev:
		m.cycleFocusReverse()
		return m, nil

	case ActionMoveDown:
		if m.focus == FocusSpaces && !m.isNarrow() {
			m.moveSpaceCursor(1)
		} else {
			m.moveRowCursor(1)
		}
		return m, nil

	case ActionMoveUp:
		if m.focus == FocusSpaces && !m.isNarrow() {
			m.moveSpaceCursor(-1)
		} else {
			m.moveRowCursor(-1)
		}
		return m, nil

	case ActionJumpTop:
		if m.focus == FocusSpaces && !m.isNarrow() {
			m.spaceCursor = 0
			m.syncSelectedSpace()
		} else {
			m.rowCursor = 0
		}
		return m, nil

	case ActionJumpBottom:
		if m.focus == FocusSpaces && !m.isNarrow() {
			m.spaceCursor = len(m.spaces)
			m.syncSelectedSpace()
		} else {
			rows := m.visibleRows()
			if len(rows) > 0 {
				m.rowCursor = len(rows) - 1
			}
		}
		return m, nil

	case ActionPrevSpace:
		m.moveSpaceCursor(-1)
		return m, nil

	case ActionNextSpace:
		m.moveSpaceCursor(1)
		return m, nil

	case ActionConfirmSpace:
		if m.focus == FocusSpaces && !m.isNarrow() {
			m.syncSelectedSpace()
			m.focus = FocusBoard
			return m, nil
		}
		return m, nil

	case ActionRefresh:
		if m.client == nil {
			if m.cfg.Dial != nil {
				m.connState = ConnConnecting
				return m, connectCmd(m.cfg.Dial, m.cfg.RPCTimeout)
			}
			return m, nil
		}
		return m, refreshSnapshotCmd(m.client, m.cfg.RPCTimeout)

	case ActionApprove:
		return m.triggerDecide("approve")

	case ActionDeny:
		return m.triggerDecide("deny")

	case ActionOpenLeaf:
		return m.triggerOpenLeaf()

	case ActionStepIn:
		return m.triggerStepIn()

	case ActionHandBack:
		return m.triggerHandBack()

	case ActionQuit:
		m.quitting = true
		m.cleanup()
		return m, tea.Quit
	}

	return m, nil
}

func (m *Model) scrollHelp(delta int) {
	maxOff := m.maxHelpScroll()
	next := m.helpScroll + delta
	if next < 0 {
		next = 0
	}
	if next > maxOff {
		next = maxOff
	}
	m.helpScroll = next
}

func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Action != tea.MouseActionPress {
		return m, nil
	}
	if m.showHelp {
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.scrollHelp(-1)
		case tea.MouseButtonWheelDown:
			m.scrollHelp(1)
		}
		return m, nil
	}
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.moveRowCursor(-1)
	case tea.MouseButtonWheelDown:
		m.moveRowCursor(1)
	case tea.MouseButtonLeft:
		if !m.isNarrow() && msg.X < m.sidebarWidth() {
			m.focus = FocusSpaces
			// Header takes 2 lines + panel header takes 2 lines.
			idx := msg.Y - 4
			if idx >= 0 && idx <= len(m.spaces) {
				m.spaceCursor = idx
				m.syncSelectedSpace()
			}
		} else {
			m.focus = FocusBoard
		}
	}
	return m, nil
}

func (m *Model) cycleFocus() {
	if m.isNarrow() {
		if m.chatPane != nil && m.focus == FocusBoard {
			m.focus = FocusChat
		} else {
			m.focus = FocusBoard
		}
		return
	}
	switch m.focus {
	case FocusBoard:
		if m.chatPane != nil {
			m.focus = FocusChat
		} else {
			m.focus = FocusSpaces
		}
	case FocusSpaces:
		m.focus = FocusBoard
	case FocusChat:
		m.focus = FocusSpaces
	}
}

func (m *Model) cycleFocusReverse() {
	if m.isNarrow() {
		m.cycleFocus()
		return
	}
	switch m.focus {
	case FocusBoard:
		m.focus = FocusSpaces
	case FocusSpaces:
		if m.chatPane != nil {
			m.focus = FocusChat
		} else {
			m.focus = FocusBoard
		}
	case FocusChat:
		m.focus = FocusBoard
	}
}

func (m *Model) moveSpaceCursor(delta int) {
	total := len(m.spaces) + 1 // index 0 is "* all"
	if total <= 0 {
		m.spaceCursor = 0
		m.selectedSpace = ""
		return
	}
	next := m.spaceCursor + delta
	if next < 0 {
		next = 0
	}
	if next >= total {
		next = total - 1
	}
	m.spaceCursor = next
	m.syncSelectedSpace()
}

func (m *Model) syncSelectedSpace() {
	if m.spaceCursor <= 0 || m.spaceCursor > len(m.spaces) {
		m.spaceCursor = 0
		m.selectedSpace = ""
	} else {
		m.selectedSpace = m.spaces[m.spaceCursor-1].ID
	}
	m.clampRowCursor()
}

func (m *Model) moveRowCursor(delta int) {
	rows := m.visibleRows()
	if len(rows) == 0 {
		m.rowCursor = 0
		return
	}
	next := m.rowCursor + delta
	if next < 0 {
		next = 0
	}
	if next >= len(rows) {
		next = len(rows) - 1
	}
	m.rowCursor = next
}

func (m *Model) clampRowCursor() {
	rows := m.visibleRows()
	if len(rows) == 0 {
		m.rowCursor = 0
		return
	}
	if m.rowCursor >= len(rows) {
		m.rowCursor = len(rows) - 1
	}
	if m.rowCursor < 0 {
		m.rowCursor = 0
	}
}

func (m Model) selectedRow() (BoardRow, bool) {
	rows := m.visibleRows()
	if len(rows) == 0 || m.rowCursor < 0 || m.rowCursor >= len(rows) {
		return BoardRow{}, false
	}
	return rows[m.rowCursor], true
}

func (m Model) triggerDecide(action string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok || row.Kind != RowNeedsYou || row.Item == nil {
		m.statusBanner = "Select a NEEDS YOU item to " + action
		m.bannerIsErr = true
		return m, nil
	}

	params := ipc.ItemDecideParams{
		ItemID:          row.Item.ID,
		Action:          action,
		ExpectedVersion: row.Item.Version,
	}
	if row.Permission != nil {
		params.PermissionID = row.Permission.ID
		params.OptionID = pickPermissionOptionID(row.Permission.OptionsJSON, action)
	}

	m.statusBanner = fmt.Sprintf("Submitting %s for %s…", action, row.Item.Title)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	label := row.Item.Title
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if _, err := client.ItemDecide(ctx, params); err != nil {
			return actionResultMsg{err: fmt.Errorf("%s failed: %w", action, err)}
		}
		return actionResultMsg{summary: fmt.Sprintf("Decided [%s]: %s", action, label)}
	}
}

func (m Model) triggerStepIn() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	dispID := m.selectedDispatchID()
	if dispID == "" {
		m.statusBanner = "Selected entry has no active dispatch for Step in"
		m.bannerIsErr = true
		return m, nil
	}
	m.statusBanner = fmt.Sprintf("Stepping into %s…", dispID)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.DispatchStepIn(ctx, dispID)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("step-in failed: %w", err)}
		}
		return actionResultMsg{summary: fmt.Sprintf("Step in ready: %s (%s)", res.DispatchID, res.ConversationID)}
	}
}

func (m Model) triggerHandBack() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	dispID := m.selectedDispatchID()
	if dispID == "" {
		m.statusBanner = "Selected entry has no dispatch to Hand back"
		m.bannerIsErr = true
		return m, nil
	}
	m.statusBanner = fmt.Sprintf("Handing back %s…", dispID)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if _, err := client.DispatchHandBack(ctx, ipc.DispatchHandBackParams{DispatchID: dispID}); err != nil {
			return actionResultMsg{err: fmt.Errorf("hand-back failed: %w", err)}
		}
		return actionResultMsg{summary: fmt.Sprintf("Handed back %s to daemon", dispID)}
	}
}

func (m Model) triggerOpenLeaf() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok {
		m.statusBanner = "Select an item or worker to open in Leaf"
		m.bannerIsErr = true
		return m, nil
	}

	params := ipc.DispatchOpenLeafParams{Mode: "review"}
	if row.Item != nil {
		params.ItemID = row.Item.ID
		if row.Item.NeedsYouKind == store.NeedsYouPlanReview {
			params.Mode = "plan"
			params.Path = row.Item.DetailPath
		}
	}
	if row.Dispatch != nil {
		params.DispatchID = row.Dispatch.ID
		params.BaseRef = row.Dispatch.BaseRef
		if params.Path == "" {
			params.Path = row.Dispatch.WorktreePath
		}
	} else if row.Item != nil && row.Item.ActiveDispatchID != "" {
		params.DispatchID = row.Item.ActiveDispatchID
		if d := m.findDispatch(row.Item.ActiveDispatchID); d != nil {
			params.BaseRef = d.BaseRef
			if params.Path == "" {
				params.Path = d.WorktreePath
			}
		}
	}

	m.statusBanner = fmt.Sprintf("Opening leaf %s…", params.Mode)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.DispatchOpenLeaf(ctx, params)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("leaf %s failed: %w", params.Mode, err)}
		}
		verdict := res.Verdict
		if verdict == "" {
			verdict = "opened"
		}
		return actionResultMsg{summary: fmt.Sprintf("Leaf %s: %s", res.Mode, verdict)}
	}
}

func (m Model) selectedDispatchID() string {
	row, ok := m.selectedRow()
	if !ok {
		return ""
	}
	if row.Dispatch != nil && row.Dispatch.ID != "" {
		return row.Dispatch.ID
	}
	if row.Permission != nil && row.Permission.DispatchID != "" {
		return row.Permission.DispatchID
	}
	if row.Item != nil && row.Item.ActiveDispatchID != "" {
		return row.Item.ActiveDispatchID
	}
	return ""
}

// --- Snapshot & Event Application ---

func (m *Model) applySnapshot(snap *ipc.SnapshotResult) {
	if snap == nil {
		return
	}
	m.spaces = append([]store.Space(nil), snap.Spaces...)
	m.items = append([]store.Item(nil), snap.Items...)
	m.dispatches = append([]store.Dispatch(nil), snap.Dispatches...)
	m.permissions = append([]store.PendingPermission(nil), snap.PendingPermissions...)
	m.todayMetrics = snap.TodayMetrics
	m.activeSlots = snap.ActiveSlots
	if snap.MaxSlots > 0 {
		m.maxSlots = snap.MaxSlots
	} else if m.maxSlots <= 0 {
		m.maxSlots = defaultMaxSlots
	}
	if snap.HeadEventSeq > m.lastSeq {
		m.lastSeq = snap.HeadEventSeq
	}

	// Keep selectedSpace valid if that space still exists.
	if m.selectedSpace != "" {
		foundIdx := 0
		for i, sp := range m.spaces {
			if sp.ID == m.selectedSpace {
				foundIdx = i + 1
				break
			}
		}
		m.spaceCursor = foundIdx
		if foundIdx == 0 {
			m.selectedSpace = ""
		}
	}
	m.recomputeActiveSlots()
	m.clampRowCursor()
}

func (m *Model) applyEvent(ev ipc.Event) tea.Cmd {
	switch ev.Type {
	case ipc.EventItemUpdated:
		if item, ok := decodeItemEvent(ev.Data); ok {
			m.upsertItem(*item)
		}
	case ipc.EventDispatchUpdated:
		disp, dispID, step, tokens := decodeDispatchEvent(ev.Data)
		if disp != nil {
			m.upsertDispatch(*disp)
			dispID = disp.ID
		}
		if dispID != "" && (step != "" || tokens > 0) {
			meta := m.workerMeta[dispID]
			if step != "" {
				meta.Step = step
			}
			if tokens > 0 {
				meta.Tokens = tokens
			}
			m.workerMeta[dispID] = meta
		}
	case ipc.EventPermissionRequested, ipc.EventPermissionResolved:
		if perm, ok := decodePermissionEvent(ev.Data); ok {
			m.upsertPermission(*perm)
		}
	case ipc.EventSpaceUpdated:
		if sp, ok := decodeSpaceEvent(ev.Data); ok {
			m.upsertSpace(*sp)
		}
	case ipc.EventMetricsUpdated:
		if met, ok := decodeMetricsEvent(ev.Data); ok {
			m.todayMetrics = met
		} else if m.client != nil {
			// Orchestrator publishes lightweight metrics notifications (e.g. {"dispatch_id": ...});
			// pull a fresh snapshot silently so the header summary stays accurate.
			m.recomputeActiveSlots()
			m.clampRowCursor()
			return refreshSnapshotSilentCmd(m.client, m.cfg.RPCTimeout)
		}
	case ipc.EventChiefStream:
		if m.chatPane != nil {
			return m.chatPane.HandleChiefStream(ev)
		}
	}
	m.recomputeActiveSlots()
	m.clampRowCursor()
	return nil
}

func (m *Model) upsertSpace(sp store.Space) {
	for i := range m.spaces {
		if m.spaces[i].ID == sp.ID {
			m.spaces[i] = sp
			return
		}
	}
	m.spaces = append(m.spaces, sp)
}

func (m *Model) upsertItem(it store.Item) {
	for i := range m.items {
		if m.items[i].ID == it.ID {
			m.items[i] = it
			return
		}
	}
	m.items = append([]store.Item{it}, m.items...)
}

func (m *Model) upsertDispatch(d store.Dispatch) {
	for i := range m.dispatches {
		if m.dispatches[i].ID == d.ID {
			m.dispatches[i] = d
			return
		}
	}
	m.dispatches = append([]store.Dispatch{d}, m.dispatches...)
}

func (m *Model) upsertPermission(p store.PendingPermission) {
	for i := range m.permissions {
		if m.permissions[i].ID == p.ID {
			m.permissions[i] = p
			return
		}
	}
	m.permissions = append(m.permissions, p)
}

func (m *Model) recomputeActiveSlots() {
	active := 0
	for _, d := range m.dispatches {
		if isSlotOccupyingDispatchState(d.State) {
			active++
		}
	}
	m.activeSlots = active
}

// --- Derived Data & OSC 7501 Sync ---

func (m Model) spaceSlug(spaceID string) string {
	for _, sp := range m.spaces {
		if sp.ID == spaceID {
			return sp.Slug
		}
	}
	if len(spaceID) > 10 {
		return spaceID[:10]
	}
	return spaceID
}

func (m Model) findDispatch(id string) *store.Dispatch {
	for i := range m.dispatches {
		if m.dispatches[i].ID == id {
			return &m.dispatches[i]
		}
	}
	return nil
}

func (m Model) pendingPermForItem(itemID string) *store.PendingPermission {
	for i := range m.permissions {
		if m.permissions[i].ItemID == itemID && m.permissions[i].Status == store.PermissionStatusPending {
			return &m.permissions[i]
		}
	}
	return nil
}

func (m Model) isSnoozed(it store.Item) bool {
	if it.SnoozedUntil == nil || it.SnoozedUntil.IsZero() {
		return false
	}
	return it.SnoozedUntil.After(m.cfg.Now())
}

func (m Model) allNeedsYouRows() []BoardRow {
	var rows []BoardRow
	for i := range m.items {
		it := m.items[i]
		if it.Status != store.ItemStatusNeedsYou || m.isSnoozed(it) {
			continue
		}
		itCopy := it
		row := BoardRow{
			Kind:       RowNeedsYou,
			Item:       &itCopy,
			Permission: m.pendingPermForItem(it.ID),
			SpaceSlug:  m.spaceSlug(it.SpaceID),
		}
		if it.ActiveDispatchID != "" {
			if d := m.findDispatch(it.ActiveDispatchID); d != nil {
				dCopy := *d
				row.Dispatch = &dCopy
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].Item.UpdatedAt.After(rows[j].Item.UpdatedAt)
	})
	return rows
}

func (m Model) allActiveWorkerRows() []BoardRow {
	itemsByID := make(map[string]store.Item, len(m.items))
	for _, it := range m.items {
		itemsByID[it.ID] = it
	}
	var rows []BoardRow
	for i := range m.dispatches {
		d := m.dispatches[i]
		if !isActiveDispatchState(d.State) {
			continue
		}
		dCopy := d
		row := BoardRow{
			Kind:      RowWorker,
			Dispatch:  &dCopy,
			SpaceSlug: m.spaceSlug(d.SpaceID),
		}
		if it, ok := itemsByID[d.ItemID]; ok {
			itCopy := it
			row.Item = &itCopy
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].Dispatch.UpdatedAt.After(rows[j].Dispatch.UpdatedAt)
	})
	return rows
}

func (m Model) filteredRows() (needsYou []BoardRow, workers []BoardRow) {
	for _, r := range m.allNeedsYouRows() {
		if m.selectedSpace == "" || (r.Item != nil && r.Item.SpaceID == m.selectedSpace) {
			needsYou = append(needsYou, r)
		}
	}
	for _, r := range m.allActiveWorkerRows() {
		if m.selectedSpace == "" || (r.Dispatch != nil && r.Dispatch.SpaceID == m.selectedSpace) {
			workers = append(workers, r)
		}
	}
	return needsYou, workers
}

func (m Model) visibleRows() []BoardRow {
	ny, wk := m.filteredRows()
	out := make([]BoardRow, 0, len(ny)+len(wk))
	out = append(out, ny...)
	out = append(out, wk...)
	return out
}

func (m Model) spaceOpenCount(spaceID string) int {
	n := 0
	for _, it := range m.items {
		if it.Status.IsTerminal() {
			continue
		}
		if spaceID == "" || it.SpaceID == spaceID {
			n++
		}
	}
	return n
}

func (m Model) spaceHasNeedsYou(spaceID string) bool {
	for _, it := range m.items {
		if it.Status == store.ItemStatusNeedsYou && it.SpaceID == spaceID && !m.isSnoozed(it) {
			return true
		}
	}
	return false
}

// BoardStatusSummary derives the aggregate OSC 7501 status across ALL spaces
// (unfiltered so Rex sidebar indicators never miss a blocked item in another space).
func (m Model) BoardStatusSummary() rexbridge.BoardStatusSummary {
	ny := m.allNeedsYouRows()
	summary := rexbridge.BoardStatusSummary{
		RunningWorkers: m.activeSlots,
		NeedsYouCount:  len(ny),
	}
	if len(ny) > 0 && ny[0].Item != nil {
		summary.FirstNeedsYouTitle = ny[0].Item.Title
		switch ny[0].Item.NeedsYouKind {
		case store.NeedsYouPermission:
			summary.FirstNeedsYouKind = rexbridge.OSCKindPermission
		default:
			summary.FirstNeedsYouKind = rexbridge.OSCKindQuestion
		}
	}
	return summary
}

func (m Model) syncOSC7501() {
	if m.emitter != nil {
		_ = m.emitter.EmitBoardStatus(m.BoardStatusSummary())
	}
}

func (m Model) isNarrow() bool {
	return m.width > 0 && m.width < narrowWidthThreshold
}

func (m Model) sidebarWidth() int {
	w := m.width / 4
	if w < 22 {
		w = 22
	}
	if w > 30 {
		w = 30
	}
	return w
}

// --- Bubble Tea Commands ---

func connectCmd(dial DialFunc, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		client, err := dial(ctx)
		if err != nil {
			return connectErrMsg{err: err}
		}
		sub, err := client.SubscribeEvents(ctx)
		if err != nil {
			_ = client.Close()
			return connectErrMsg{err: fmt.Errorf("subscribe events: %w", err)}
		}
		snap, err := client.SnapshotGet(ctx, ipc.SnapshotParams{})
		if err != nil {
			_ = client.Close()
			return connectErrMsg{err: fmt.Errorf("snapshot.get: %w", err)}
		}
		return connectedMsg{
			client:   client,
			snapshot: snap,
			subID:    sub.SubscriptionID,
			headSeq:  sub.HeadSeq,
		}
	}
}

func waitEventCmd(client Client) tea.Cmd {
	return func() tea.Msg {
		select {
		case ev, ok := <-client.Events():
			if !ok {
				return ipcDisconnectedMsg{err: errors.New("event stream closed")}
			}
			return ipcEventMsg{event: ev}
		case <-client.Done():
			return ipcDisconnectedMsg{err: errors.New("ipc socket closed")}
		}
	}
}

func refreshSnapshotCmd(client Client, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		snap, err := client.SnapshotGet(ctx, ipc.SnapshotParams{})
		return snapshotRefreshedMsg{snapshot: snap, err: err}
	}
}

func refreshSnapshotSilentCmd(client Client, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		snap, err := client.SnapshotGet(ctx, ipc.SnapshotParams{})
		return snapshotRefreshedMsg{snapshot: snap, silent: true, err: err}
	}
}

func reconnectAfterCmd(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg {
		return reconnectTickMsg{}
	})
}

// isSlotOccupyingDispatchState matches store.CountActiveDispatches: only
// actively executing / blocked / handed-off dispatches occupy concurrency slots.
func isSlotOccupyingDispatchState(st store.DispatchState) bool {
	switch st {
	case store.DispatchStateRunning,
		store.DispatchStateBlockedPerm, store.DispatchStateHandedToHuman:
		return true
	default:
		return false
	}
}

// isActiveDispatchState determines which dispatches appear in the ACTIVE WORKERS
// section (including queued dispatches awaiting a free concurrency slot).
func isActiveDispatchState(st store.DispatchState) bool {
	return st == store.DispatchStateQueued || isSlotOccupyingDispatchState(st)
}

func pickPermissionOptionID(optionsJSON, action string) string {
	var opts []store.PermissionOption
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil || len(opts) == 0 {
		if action == "approve" {
			return "allow"
		}
		return "deny"
	}
	wantAllow := action == "approve"
	for _, opt := range opts {
		k := strings.ToLower(opt.Kind)
		id := strings.ToLower(opt.OptionID)
		if wantAllow {
			if strings.HasPrefix(k, "allow") || strings.Contains(id, "allow") {
				return opt.OptionID
			}
		} else {
			if strings.HasPrefix(k, "reject") || strings.Contains(id, "deny") || strings.Contains(id, "reject") {
				return opt.OptionID
			}
		}
	}
	if wantAllow {
		return opts[0].OptionID
	}
	return opts[len(opts)-1].OptionID
}
