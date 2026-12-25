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
	"rex-bots/internal/guard"
	"rex-bots/internal/ipc"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
)

const (
	defaultRPCTimeout     = 10 * time.Second
	defaultInitialBackoff = 500 * time.Millisecond
	defaultMaxBackoff     = 10 * time.Second
	elapsedTickInterval   = time.Second
	narrowWidthThreshold  = 86
	defaultMaxSlots       = 4
	maxDetailEvents       = 200
)

// ViewMode identifies which top-level screen the TUI is currently displaying.
type ViewMode int

const (
	ViewBoard ViewMode = iota
	ViewDetail
	ViewHelp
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

// BoardRowKind distinguishes actionable Needs You cards, Ready/Recent
// deliveries, Active Workers, External Watches, and collapsible Planned rows.
type BoardRowKind int

const (
	RowNeedsYou BoardRowKind = iota
	RowReady
	RowWorker
	RowWatch
	RowPlannedHeader
	RowPlanned
)

// BoardRow is a single selectable entry in the main board pane.
type BoardRow struct {
	Kind         BoardRowKind
	Item         *store.Item
	Dispatch     *store.Dispatch
	Permission   *store.PendingPermission
	Watch        *store.ExternalWatch
	SpaceSlug    string
	PlannedCount int
}

// boardSections is the single source of truth shared by both the right-hand
// board rendering and the left-hand SPACES counts so sidebar badges never drift
// from what the board actually displays.
type boardSections struct {
	NeedsYou    []BoardRow
	ReadyRecent []BoardRow
	Workers     []BoardRow
	Watches     []BoardRow
	Planned     []BoardRow
}

const maxRecentCompletedRows = 5

// WorkerLiveMeta holds ephemeral real-time step/token updates pushed via IPC events.
type WorkerLiveMeta struct {
	Step        string
	StepCount   int
	Tokens      int64
	LastUpdated time.Time
}

// Model is the Bubble Tea state machine for the rex-bots L2 dashboard.
type Model struct {
	cfg     Config
	emitter *rexbridge.StatusEmitter
	theme   Theme
	icons   IconSet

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
	spaces            []store.Space
	items             []store.Item
	dispatches        []store.Dispatch
	permissions       []store.PendingPermission
	watches           []store.ExternalWatch
	pendingChiefInbox int
	deadLetterCount   int
	outboxSeq         int64
	todayMetrics      *store.DailyMetricsSummary
	activeSlots       int
	maxSlots          int
	slotWeightUsed    int
	slotWeightCap     int
	quotaLow          bool
	quotaRemainingPct int
	quotaResetsAt     string
	quotaMessage      string
	workerMeta        map[string]WorkerLiveMeta
	tickActive        bool

	// Interactive UI state
	viewMode        ViewMode
	prevViewMode    ViewMode
	focus           FocusPane
	spaceCursor     int // 0 = "* all", 1..N = spaces[i-1]
	selectedSpace   string
	rowCursor       int
	plannedExpanded bool
	showHelp        bool
	helpScroll      int
	statusBanner    string
	bannerIsErr     bool
	quitting        bool

	// In-board read-only dispatch progress detail view (Scheme A)
	detailDispatchID string
	detailLoading    bool
	detailErr        string
	detailData       *ipc.DispatchProgressResult
	detailEvents     []ipc.DispatchProgressEvent
	detailScroll     int
	detailFollow     bool

	// Mouse interaction, drag-to-select, and Rex native mouse passthrough
	mousePassthrough bool
	drag             dragState
	lastClickRow     int
	lastClickAt      time.Time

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
		cfg:          cfg,
		emitter:      rexbridge.NewStatusEmitter(cfg.StatusWriter),
		theme:        defaultTheme,
		icons:        IconsForMode(cfg.IconMode),
		width:        110,
		height:       30,
		connState:    ConnConnecting,
		backoff:      cfg.InitialBackoff,
		maxSlots:     defaultMaxSlots,
		workerMeta:   make(map[string]WorkerLiveMeta),
		focus:        FocusBoard,
		lastClickRow: -1,
		chatPane:     cfg.ChatPane,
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
		if m.viewMode == ViewDetail && m.detailFollow {
			m.detailScroll = m.maxDetailScroll()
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
		cmds := []tea.Cmd{waitEventCmd(m.client)}
		if tickCmd := m.ensureElapsedTick(); tickCmd != nil {
			cmds = append(cmds, tickCmd)
		}
		if m.viewMode == ViewDetail && m.detailDispatchID != "" {
			m.detailLoading = true
			cmds = append(cmds, loadDispatchProgressCmd(m.client, m.detailDispatchID, m.cfg.RPCTimeout))
		}
		if len(cmds) == 1 {
			return m, cmds[0]
		}
		return m, tea.Batch(cmds...)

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
		if tickCmd := m.ensureElapsedTick(); tickCmd != nil {
			cmds = append(cmds, tickCmd)
		}
		if m.client != nil {
			cmds = append(cmds, waitEventCmd(m.client))
		}
		return m, tea.Batch(cmds...)

	case elapsedTickMsg:
		if !m.hasElapsedActiveDispatch() {
			m.tickActive = false
			return m, nil
		}
		return m, elapsedTickCmd()

	case dispatchProgressLoadedMsg:
		if msg.dispatchID != m.detailDispatchID {
			return m, nil
		}
		m.detailLoading = false
		if msg.err != nil {
			m.detailErr = msg.err.Error()
			return m, nil
		}
		m.detailErr = ""
		m.applyDetailProgressResult(msg.result)
		return m, nil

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
		return m, m.ensureElapsedTick()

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
	if m.showHelp || m.viewMode == ViewHelp {
		if key == "esc" || (hasAction && action == ActionToggleHelp) {
			m.closeHelp()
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

	if m.viewMode == ViewDetail {
		return m.handleDetailKey(key, action, hasAction)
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

func (m Model) handleDetailKey(key string, action KeyAction, hasAction bool) (tea.Model, tea.Cmd) {
	if key == "esc" || key == "backspace" || (hasAction && action == ActionConfirmSpace) {
		m.closeDetail()
		return m, nil
	}
	if !hasAction {
		return m, nil
	}
	switch action {
	case ActionToggleHelp:
		m.openHelp()
		return m, nil
	case ActionMoveDown:
		m.scrollDetail(1)
		return m, nil
	case ActionMoveUp:
		m.scrollDetail(-1)
		return m, nil
	case ActionJumpTop:
		m.detailScroll = 0
		m.detailFollow = false
		return m, nil
	case ActionJumpBottom:
		m.detailFollow = true
		m.detailScroll = m.maxDetailScroll()
		return m, nil
	case ActionRefresh:
		if m.client == nil || m.detailDispatchID == "" {
			return m, nil
		}
		m.detailLoading = true
		m.detailErr = ""
		return m, loadDispatchProgressCmd(m.client, m.detailDispatchID, m.cfg.RPCTimeout)
	case ActionStepIn:
		return m.triggerStepIn()
	case ActionHandBack:
		return m.triggerHandBack()
	case ActionOpenLeaf:
		return m.triggerOpenLeaf()
	case ActionOpenChief:
		return m.triggerOpenChief()
	case ActionToggleMouse:
		return m.toggleMousePassthrough()
	case ActionQuit:
		m.quitting = true
		m.cleanup()
		return m, tea.Quit
	}
	return m, nil
}

func (m *Model) openHelp() {
	if m.viewMode != ViewHelp {
		m.prevViewMode = m.viewMode
	}
	m.viewMode = ViewHelp
	m.showHelp = true
	m.helpScroll = 0
}

func (m *Model) closeHelp() {
	m.showHelp = false
	m.helpScroll = 0
	if m.prevViewMode == ViewDetail && m.detailDispatchID != "" {
		m.viewMode = ViewDetail
	} else {
		m.viewMode = ViewBoard
	}
}

func (m *Model) closeDetail() {
	m.viewMode = ViewBoard
	m.detailDispatchID = ""
	m.detailLoading = false
	m.detailErr = ""
	m.detailData = nil
	m.detailEvents = nil
	m.detailScroll = 0
	m.detailFollow = false
}

func (m *Model) scrollDetail(delta int) {
	maxOff := m.maxDetailScroll()
	next := m.detailScroll + delta
	if next < 0 {
		next = 0
	}
	if next >= maxOff {
		next = maxOff
		m.detailFollow = true
	} else {
		m.detailFollow = false
	}
	m.detailScroll = next
}

func (m Model) dispatchKeyAction(action KeyAction) (tea.Model, tea.Cmd) {
	switch action {
	case ActionToggleHelp:
		if m.showHelp || m.viewMode == ViewHelp {
			m.closeHelp()
		} else {
			m.openHelp()
		}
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
		if row, ok := m.selectedRow(); ok && row.Kind == RowPlannedHeader {
			m.plannedExpanded = !m.plannedExpanded
			m.clampRowCursor()
			return m, nil
		}
		return m.openSelectedDetail()

	case ActionTogglePlanned:
		m.plannedExpanded = !m.plannedExpanded
		m.clampRowCursor()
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
		return m.triggerDecide("approve", false)

	case ActionApproveSimilar:
		return m.triggerDecide("approve", true)

	case ActionDeny:
		return m.triggerDecide("deny", false)

	case ActionOpenLeaf:
		return m.triggerOpenLeaf()

	case ActionMerge:
		return m.triggerMerge()

	case ActionCreatePR:
		return m.triggerCreatePR()

	case ActionRework:
		return m.triggerRework()

	case ActionStepIn:
		return m.triggerStepIn()

	case ActionHandBack:
		return m.triggerHandBack()

	case ActionOpenChief:
		return m.triggerOpenChief()

	case ActionToggleMouse:
		return m.toggleMousePassthrough()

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

func (m Model) toggleMousePassthrough() (tea.Model, tea.Cmd) {
	m.mousePassthrough = !m.mousePassthrough
	m.drag = dragState{}
	m.resetClickTracking()
	if m.mousePassthrough {
		m.statusBanner = "Mouse: Rex native select mode (press M to restore board clicks)"
		m.bannerIsErr = false
		return m, tea.DisableMouse
	}
	m.statusBanner = "Mouse: interactive board mode"
	m.bannerIsErr = false
	return m, tea.EnableMouseCellMotion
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

func (m Model) triggerDecide(action string, rememberSimilar bool) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok || (row.Kind != RowNeedsYou && !(row.Kind == RowReady && row.Item != nil && row.Item.Status == store.ItemStatusNeedsYou)) || row.Item == nil {
		m.statusBanner = "Select a NEEDS YOU item to " + action
		m.bannerIsErr = true
		return m, nil
	}

	if rememberSimilar {
		if row.Permission == nil {
			m.statusBanner = "Allow similar applies only to permission prompts"
			m.bannerIsErr = true
			return m, nil
		}
		if !canRememberPermissionRule(row.Permission, row.Dispatch) {
			m.statusBanner = "High-risk action cannot be remembered as a space rule (use [a] Allow once)"
			m.bannerIsErr = true
			return m, nil
		}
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
	if rememberSimilar {
		params.RememberRule = true
		params.RuleScope = string(store.RuleScopeSpace)
	}

	if rememberSimilar {
		m.statusBanner = fmt.Sprintf("Allowing & remembering space rule for %s…", row.Item.Title)
	} else {
		m.statusBanner = fmt.Sprintf("Submitting %s for %s…", action, row.Item.Title)
	}
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	label := row.Item.Title
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.ItemDecide(ctx, params)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("%s failed: %w", action, err)}
		}
		if rememberSimilar {
			if res != nil && res.Rule != nil && res.Rule.Pattern != "" {
				return actionResultMsg{summary: fmt.Sprintf("Allowed & remembered (%s): %s", res.Rule.Scope, res.Rule.Pattern)}
			}
			return actionResultMsg{summary: fmt.Sprintf("Allowed & remembered for space: %s", label)}
		}
		return actionResultMsg{summary: fmt.Sprintf("Decided [%s]: %s", action, label)}
	}
}

func (m Model) triggerMerge() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok || row.Item == nil || !isDeliverableRow(row) {
		m.statusBanner = "Select a READY item to merge locally"
		m.bannerIsErr = true
		return m, nil
	}
	if row.Item.DeliveryState == store.DeliveryStateMerged {
		m.statusBanner = fmt.Sprintf("%s is already merged", row.Item.Title)
		m.bannerIsErr = false
		return m, nil
	}
	if isDirectWorkspaceRow(row) {
		m.statusBanner = "Direct workspace already on main working tree — no worktree merge needed"
		m.bannerIsErr = false
		return m, nil
	}
	dispID := m.deliveryDispatchID(row)
	params := ipc.ItemMergeParams{
		ItemID:     row.Item.ID,
		DispatchID: dispID,
		Strategy:   "ff_only",
	}
	m.statusBanner = fmt.Sprintf("Fast-forward merging %s…", row.Item.Title)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	label := row.Item.Title
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.ItemMerge(ctx, params)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("merge failed: %w", err)}
		}
		commit := ""
		if res != nil && res.MergeCommit != "" {
			c := res.MergeCommit
			if len(c) > 7 {
				c = c[:7]
			}
			commit = " (" + c + ")"
		}
		target := ""
		if res != nil && res.TargetBranch != "" {
			target = " → " + res.TargetBranch
		}
		return actionResultMsg{summary: fmt.Sprintf("Merged %s%s%s", label, target, commit)}
	}
}

func (m Model) triggerCreatePR() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok || row.Item == nil || !isDeliverableRow(row) {
		m.statusBanner = "Select a READY item to create a PR"
		m.bannerIsErr = true
		return m, nil
	}
	if row.Item.PRURL != "" {
		m.statusBanner = fmt.Sprintf("PR already open: %s", row.Item.PRURL)
		m.bannerIsErr = false
		return m, nil
	}
	if !canCreatePRForRow(row) {
		m.statusBanner = "Direct workspace has no feature branch — push a branch or use worktree mode to create a PR"
		m.bannerIsErr = false
		return m, nil
	}
	dispID := m.deliveryDispatchID(row)
	params := ipc.ItemCreatePRParams{
		ItemID:     row.Item.ID,
		DispatchID: dispID,
		Title:      row.Item.Title,
	}
	m.statusBanner = fmt.Sprintf("Creating PR for %s…", row.Item.Title)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	label := row.Item.Title
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.ItemCreatePR(ctx, params)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("create PR failed: %w", err)}
		}
		if res != nil && res.PRURL != "" {
			return actionResultMsg{summary: fmt.Sprintf("PR created: %s", res.PRURL)}
		}
		return actionResultMsg{summary: fmt.Sprintf("PR created for %s", label)}
	}
}

func (m Model) triggerRework() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	row, ok := m.selectedRow()
	if !ok {
		m.statusBanner = "Select a READY item or dispatch to request rework"
		m.bannerIsErr = true
		return m, nil
	}
	dispID := m.deliveryDispatchID(row)
	if dispID == "" {
		dispID = m.selectedDispatchID()
	}
	if dispID == "" {
		m.statusBanner = "Selected entry has no worker dispatch to rework"
		m.bannerIsErr = true
		return m, nil
	}
	label := dispID
	if row.Item != nil && row.Item.Title != "" {
		label = row.Item.Title
	}
	params := ipc.DispatchReworkParams{
		DispatchID: dispID,
		Feedback:   "Requested rework from rex-bots board",
	}
	m.statusBanner = fmt.Sprintf("Requesting rework for %s…", label)
	m.bannerIsErr = false
	client := m.client
	timeout := m.cfg.RPCTimeout
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.DispatchRework(ctx, params)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("rework failed: %w", err)}
		}
		if res != nil && res.ID != "" {
			return actionResultMsg{summary: fmt.Sprintf("Rework queued: %s (%s)", label, res.ID)}
		}
		return actionResultMsg{summary: fmt.Sprintf("Rework queued for %s", label)}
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

func (m Model) triggerOpenChief() (tea.Model, tea.Cmd) {
	if m.cfg.OpenChief == nil {
		m.statusBanner = "Run 'rex-bots up' or 'rex-bots chief' to open Chief"
		m.bannerIsErr = false
		return m, nil
	}
	m.statusBanner = "Opening Chief pane…"
	m.bannerIsErr = false
	openChief := m.cfg.OpenChief
	timeout := m.cfg.RPCTimeout
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		msg, err := openChief(ctx)
		if err != nil {
			return actionResultMsg{err: fmt.Errorf("open chief failed: %w", err)}
		}
		summary := strings.TrimSpace(msg)
		if summary == "" {
			summary = "Chief pane ready"
		}
		return actionResultMsg{summary: summary}
	}
}

func (m Model) triggerOpenLeaf() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.statusBanner = "Not connected to daemon"
		m.bannerIsErr = true
		return m, nil
	}
	var row BoardRow
	if m.viewMode == ViewDetail && m.detailDispatchID != "" {
		if d := m.detailDispatch(); d != nil {
			dCopy := *d
			row.Dispatch = &dCopy
		}
		for i := range m.items {
			if row.Dispatch != nil && m.items[i].ID == row.Dispatch.ItemID {
				itCopy := m.items[i]
				row.Item = &itCopy
				break
			}
		}
	} else {
		var ok bool
		row, ok = m.selectedRow()
		if !ok {
			m.statusBanner = "Select an item or worker to open in Leaf"
			m.bannerIsErr = true
			return m, nil
		}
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
			params.Path = effectiveDispatchPath(row.Dispatch)
		}
	} else if row.Item != nil {
		if d := m.latestWorkerDispatchForItem(row.Item.ID); d != nil {
			params.DispatchID = d.ID
			params.BaseRef = d.BaseRef
			if params.Path == "" {
				params.Path = effectiveDispatchPath(d)
			}
		} else if row.Item.ActiveDispatchID != "" {
			params.DispatchID = row.Item.ActiveDispatchID
			if d := m.findDispatch(row.Item.ActiveDispatchID); d != nil {
				params.BaseRef = d.BaseRef
				if params.Path == "" {
					params.Path = effectiveDispatchPath(d)
				}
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
	if m.viewMode == ViewDetail && m.detailDispatchID != "" {
		return m.detailDispatchID
	}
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
	if row.Item != nil {
		if d := m.latestWorkerDispatchForItem(row.Item.ID); d != nil {
			return d.ID
		}
	}
	return ""
}

func (m Model) openSelectedDetail() (tea.Model, tea.Cmd) {
	dispID := m.selectedDispatchID()
	if dispID == "" {
		m.statusBanner = "Selected entry has no dispatch progress to inspect"
		m.bannerIsErr = false
		return m, nil
	}
	m.viewMode = ViewDetail
	m.detailDispatchID = dispID
	m.detailErr = ""
	m.detailEvents = nil
	m.detailScroll = 0
	m.detailFollow = true

	var initDisp *store.Dispatch
	if d := m.findDispatch(dispID); d != nil {
		dCopy := *d
		initDisp = &dCopy
	}
	m.detailData = &ipc.DispatchProgressResult{
		Dispatch:  initDisp,
		StepCount: m.workerMeta[dispID].StepCount,
	}

	if m.client == nil {
		m.detailLoading = false
		m.detailErr = "Not connected to daemon"
		return m, nil
	}
	m.detailLoading = true
	return m, loadDispatchProgressCmd(m.client, dispID, m.cfg.RPCTimeout)
}

func (m *Model) applyDetailProgressResult(res *ipc.DispatchProgressResult) {
	if res == nil {
		return
	}
	resCopy := *res
	if res.Dispatch != nil {
		dCopy := *res.Dispatch
		resCopy.Dispatch = &dCopy
		m.upsertDispatch(dCopy)
	}
	m.detailData = &resCopy

	// Merge any events that arrived over the live stream while loading.
	loaded := append([]ipc.DispatchProgressEvent(nil), res.Events...)
	for _, liveEv := range m.detailEvents {
		loaded = mergeProgressEventSlice(loaded, liveEv)
	}
	m.detailEvents = loaded

	if res.StepCount > 0 {
		meta := m.workerMeta[m.detailDispatchID]
		if res.StepCount > meta.StepCount {
			meta.StepCount = res.StepCount
			m.workerMeta[m.detailDispatchID] = meta
		}
	}
	if m.detailFollow {
		m.detailScroll = m.maxDetailScroll()
	} else if maxOff := m.maxDetailScroll(); m.detailScroll > maxOff {
		m.detailScroll = maxOff
	}
}

func (m *Model) mergeDetailProgressEvent(ev ipc.DispatchProgressEvent, stepCount int) {
	m.detailEvents = mergeProgressEventSlice(m.detailEvents, ev)
	if m.detailData == nil {
		m.detailData = &ipc.DispatchProgressResult{}
	}
	if stepCount > m.detailData.StepCount {
		m.detailData.StepCount = stepCount
	}
	if m.detailFollow {
		m.detailScroll = m.maxDetailScroll()
	}
}

func mergeProgressEventSlice(events []ipc.DispatchProgressEvent, ev ipc.DispatchProgressEvent) []ipc.DispatchProgressEvent {
	if n := len(events); n > 0 {
		last := &events[n-1]
		if ev.Seq > 0 && last.Seq == ev.Seq {
			*last = ev
			return events
		}
		if ev.Seq > 0 && last.Seq > ev.Seq {
			for i := range events {
				if events[i].Seq == ev.Seq {
					events[i] = ev
					return events
				}
			}
			// Out-of-order older event; keep chronological order by Seq.
			events = append(events, ev)
			sort.SliceStable(events, func(i, j int) bool {
				return events[i].Seq < events[j].Seq
			})
			if len(events) > maxDetailEvents {
				events = append([]ipc.DispatchProgressEvent(nil), events[len(events)-maxDetailEvents:]...)
			}
			return events
		}
		if ev.Seq == 0 && last.Kind == "agent_message" && ev.Kind == "agent_message" {
			*last = ev
			return events
		}
	}
	events = append(events, ev)
	if len(events) > maxDetailEvents {
		events = append([]ipc.DispatchProgressEvent(nil), events[len(events)-maxDetailEvents:]...)
	}
	return events
}

func (m Model) hasElapsedActiveDispatch() bool {
	for _, d := range m.dispatches {
		if isElapsedDispatchState(d.State) {
			return true
		}
	}
	return false
}

func (m *Model) ensureElapsedTick() tea.Cmd {
	if !m.hasElapsedActiveDispatch() {
		m.tickActive = false
		return nil
	}
	if m.tickActive {
		return nil
	}
	m.tickActive = true
	return elapsedTickCmd()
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
	m.watches = append([]store.ExternalWatch(nil), snap.Watches...)
	m.pendingChiefInbox = snap.PendingChiefInbox
	m.deadLetterCount = snap.DeadLetterCount
	if snap.OutboxSeq > m.outboxSeq {
		m.outboxSeq = snap.OutboxSeq
	}
	m.todayMetrics = snap.TodayMetrics
	m.activeSlots = snap.ActiveSlots
	m.slotWeightUsed = snap.SlotWeightUsed
	m.slotWeightCap = snap.SlotWeightCap
	m.quotaLow = snap.QuotaLow
	m.quotaRemainingPct = snap.QuotaRemainingPct
	m.quotaResetsAt = strings.TrimSpace(snap.QuotaResetsAt)
	m.quotaMessage = strings.TrimSpace(snap.QuotaMessage)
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
		dec := decodeDispatchEvent(ev.Data)
		dispID := dec.DispatchID
		if dec.Dispatch != nil {
			m.upsertDispatch(*dec.Dispatch)
			dispID = dec.Dispatch.ID
			if m.viewMode == ViewDetail && m.detailDispatchID == dispID {
				dCopy := *dec.Dispatch
				if m.detailData == nil {
					m.detailData = &ipc.DispatchProgressResult{Dispatch: &dCopy}
				} else {
					m.detailData.Dispatch = &dCopy
				}
			}
		}
		if dispID != "" {
			meta := m.workerMeta[dispID]
			changed := false
			if dec.Step != "" {
				meta.Step = sanitizeProgressText(dec.Step)
				changed = true
			}
			if dec.StepCount > meta.StepCount {
				meta.StepCount = dec.StepCount
				changed = true
			}
			if dec.Tokens > 0 {
				meta.Tokens = dec.Tokens
				changed = true
			}
			if changed || dec.ProgressEvent != nil {
				meta.LastUpdated = m.cfg.Now()
				m.workerMeta[dispID] = meta
			}
			if m.viewMode == ViewDetail && m.detailDispatchID == dispID && dec.ProgressEvent != nil {
				m.mergeDetailProgressEvent(*dec.ProgressEvent, dec.StepCount)
			}
		}
	case ipc.EventPermissionRequested, ipc.EventPermissionResolved:
		if perm, ok := decodePermissionEvent(ev.Data); ok {
			m.upsertPermission(*perm)
		}
	case ipc.EventSpaceUpdated:
		if sp, ok := decodeSpaceEvent(ev.Data); ok {
			m.upsertSpace(*sp)
		}
	case ipc.EventWatchUpdated:
		if w, ok := decodeWatchEvent(ev.Data); ok {
			m.upsertWatch(*w)
		} else if m.client != nil {
			m.recomputeActiveSlots()
			m.clampRowCursor()
			return refreshSnapshotSilentCmd(m.client, m.cfg.RPCTimeout)
		}
	case ipc.EventChiefInboxUpdated:
		if n, ok := decodeChiefInboxPending(ev.Data); ok {
			if n < 0 {
				n = 0
			}
			m.pendingChiefInbox = n
		} else if m.client != nil {
			m.recomputeActiveSlots()
			m.clampRowCursor()
			return refreshSnapshotSilentCmd(m.client, m.cfg.RPCTimeout)
		}
	case ipc.EventOutboxUpdated:
		if seq, ok := decodeOutboxSeq(ev.Data); ok && seq > m.outboxSeq {
			m.outboxSeq = seq
		}
		if m.client != nil {
			m.recomputeActiveSlots()
			m.clampRowCursor()
			return refreshSnapshotSilentCmd(m.client, m.cfg.RPCTimeout)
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

func (m *Model) upsertWatch(w store.ExternalWatch) {
	for i := range m.watches {
		if m.watches[i].ID == w.ID {
			m.watches[i] = w
			return
		}
	}
	m.watches = append([]store.ExternalWatch{w}, m.watches...)
}

func (m *Model) recomputeActiveSlots() {
	active := 0
	weight := 0
	for _, d := range m.dispatches {
		if isSlotOccupyingDispatchState(d.State) {
			active++
			weight += dispatchRoleWeight(d.Role)
		}
	}
	m.activeSlots = active
	if m.slotWeightCap > 0 {
		m.slotWeightUsed = weight
	}
}

func dispatchRoleWeight(role store.DispatchRole) int {
	switch role {
	case store.DispatchRoleReadonly, store.DispatchRoleReviewer:
		return 1
	default:
		return 2
	}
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

func (m Model) latestWorkerDispatchForItem(itemID string) *store.Dispatch {
	if itemID == "" {
		return nil
	}
	var best *store.Dispatch
	for i := range m.dispatches {
		d := m.dispatches[i]
		if d.ItemID != itemID {
			continue
		}
		if d.Role != store.DispatchRoleWorker && d.Role != "" {
			continue
		}
		if best == nil || d.UpdatedAt.After(best.UpdatedAt) {
			c := d
			best = &c
		}
	}
	if best != nil {
		return best
	}
	// Fallback to any dispatch for that item.
	for i := range m.dispatches {
		d := m.dispatches[i]
		if d.ItemID != itemID {
			continue
		}
		if best == nil || d.UpdatedAt.After(best.UpdatedAt) {
			c := d
			best = &c
		}
	}
	return best
}

func (m Model) deliveryDispatchID(row BoardRow) string {
	if row.Dispatch != nil && row.Dispatch.ID != "" {
		if row.Dispatch.Role == store.DispatchRoleReviewer && row.Dispatch.ReviewOfID != "" {
			return row.Dispatch.ReviewOfID
		}
		return row.Dispatch.ID
	}
	if row.Item != nil {
		if d := m.latestWorkerDispatchForItem(row.Item.ID); d != nil {
			return d.ID
		}
		return row.Item.ActiveDispatchID
	}
	return ""
}

func isReadyDeliveryItem(it store.Item) bool {
	return it.DeliveryState == store.DeliveryStateReady ||
		(it.Status == store.ItemStatusNeedsYou && it.NeedsYouKind == store.NeedsYouCodeReview)
}

func isDeliverableRow(row BoardRow) bool {
	if row.Item == nil {
		return false
	}
	if row.Kind == RowReady {
		return true
	}
	return row.Item.DeliveryState == store.DeliveryStateReady ||
		(row.Item.Status == store.ItemStatusNeedsYou && row.Item.NeedsYouKind == store.NeedsYouCodeReview)
}

// effectiveDispatchPath returns WorktreePath when running in an isolated
// worktree, or falls back to RepoPath for direct workspace dispatches.
func effectiveDispatchPath(d *store.Dispatch) string {
	if d == nil {
		return ""
	}
	if wt := strings.TrimSpace(d.WorktreePath); wt != "" {
		return wt
	}
	return strings.TrimSpace(d.RepoPath)
}

// dispatchWorkspaceBadge classifies a dispatch's workspace mode for compact UI
// labeling: "[direct]" or "[wt]" (or "" when unknown/no workspace info).
func dispatchWorkspaceBadge(d *store.Dispatch) string {
	if d == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(d.WorkspaceMode)) {
	case store.WorkspaceModeDirect:
		return "[direct]"
	case store.WorkspaceModeWorktree:
		return "[wt]"
	}
	wt := strings.TrimSpace(d.WorktreePath)
	repo := strings.TrimSpace(d.RepoPath)
	if wt != "" && wt != repo {
		return "[wt]"
	}
	if repo != "" && wt == "" {
		return "[direct]"
	}
	return ""
}

func isDirectWorkspaceDispatch(d *store.Dispatch) bool {
	return dispatchWorkspaceBadge(d) == "[direct]"
}

func isDirectWorkspaceRow(row BoardRow) bool {
	return isDirectWorkspaceDispatch(row.Dispatch)
}

func canCreatePRForRow(row BoardRow) bool {
	if !isDirectWorkspaceRow(row) {
		return true
	}
	return row.Dispatch != nil && strings.TrimSpace(row.Dispatch.BranchName) != ""
}

func isRecentCompletedItem(it store.Item) bool {
	return it.DeliveryState == store.DeliveryStateMerged ||
		it.DeliveryState == store.DeliveryStatePROpened ||
		it.Status == store.ItemStatusDone
}

// canRememberPermissionRule reports whether `[A] Allow similar (space)` is
// permitted for p. High-risk operations are blocked both by backend AutoReview
// flags and by guard.IsHardBlockedFromRule / BuildPermissionRuleSignature.
func canRememberPermissionRule(p *store.PendingPermission, disp *store.Dispatch) bool {
	if p == nil {
		return false
	}
	if raw := strings.TrimSpace(p.AutoReviewJSON); raw != "" && raw != "{}" {
		var ar map[string]any
		if err := json.Unmarshal([]byte(raw), &ar); err == nil {
			if hb, ok := ar["hard_blocked"].(bool); ok && hb {
				return false
			}
			if as, ok := ar["allow_similar"].(bool); ok && !as {
				return false
			}
			if cr, ok := ar["can_remember_rule"].(bool); ok && !cr {
				return false
			}
		}
	}
	in := guard.WorkerPermissionInput{
		ToolName:     p.ToolName,
		ToolTitle:    p.ToolTitle,
		ToolArgsJSON: p.ToolArgsJSON,
	}
	if disp != nil {
		in.WorktreeRoot = effectiveDispatchPath(disp)
		in.ConversationID = disp.ConversationID
	}
	if blocked, _ := guard.IsHardBlockedFromRule(in); blocked {
		return false
	}
	_, ok, _ := guard.BuildPermissionRuleSignature(in)
	return ok
}

func watchStatePriority(st string) int {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "needs_you":
		return 0
	case "running":
		return 1
	case "failed":
		return 2
	case "done":
		return 3
	default:
		return 4
	}
}

// sectionsForSpace computes all five dashboard sections for spaceID (or all
// spaces when spaceID == ""). Both renderMainBoardWithZones and spaceOpenCount
// consume this exact function so left-sidebar counts ALWAYS match right-board
// visible cards.
func (m Model) sectionsForSpace(spaceID string) boardSections {
	var sec boardSections

	// 1. NEEDS YOU (blocking decisions) & READY / RECENT (deliveries + recent completions)
	activeItemIDs := make(map[string]struct{}, len(m.dispatches))
	for _, d := range m.dispatches {
		if isActiveDispatchState(d.State) && d.ItemID != "" {
			activeItemIDs[d.ItemID] = struct{}{}
		}
	}

	var readyPending []BoardRow
	var recentDone []BoardRow

	for i := range m.items {
		it := m.items[i]
		if spaceID != "" && it.SpaceID != spaceID {
			continue
		}

		// Planned items go to the collapsible PLANNED section.
		if it.Status == store.ItemStatusPlanned {
			itCopy := it
			sec.Planned = append(sec.Planned, BoardRow{
				Kind:      RowPlanned,
				Item:      &itCopy,
				SpaceSlug: m.spaceSlug(it.SpaceID),
			})
			continue
		}

		// Ready deliveries (code_review or delivery_state=ready) go to READY / RECENT.
		if !m.isSnoozed(it) && ((it.Status == store.ItemStatusNeedsYou && isReadyDeliveryItem(it)) || (!it.Status.IsTerminal() && it.DeliveryState == store.DeliveryStateReady)) {
			itCopy := it
			row := BoardRow{
				Kind:      RowReady,
				Item:      &itCopy,
				SpaceSlug: m.spaceSlug(it.SpaceID),
			}
			if d := m.latestWorkerDispatchForItem(it.ID); d != nil {
				row.Dispatch = d
			} else if it.ActiveDispatchID != "" {
				if d := m.findDispatch(it.ActiveDispatchID); d != nil {
					dCopy := *d
					row.Dispatch = &dCopy
				}
			}
			readyPending = append(readyPending, row)
			continue
		}

		// Blocking NEEDS YOU decisions (permission / question / plan_review / triage_timeout).
		if it.Status == store.ItemStatusNeedsYou && !m.isSnoozed(it) {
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
			sec.NeedsYou = append(sec.NeedsYou, row)
			continue
		}

		// Recent completed / merged / PR-opened items (when no active dispatch is running on them).
		if isRecentCompletedItem(it) {
			if _, hasActive := activeItemIDs[it.ID]; hasActive {
				continue
			}
			itCopy := it
			row := BoardRow{
				Kind:      RowReady,
				Item:      &itCopy,
				SpaceSlug: m.spaceSlug(it.SpaceID),
			}
			if d := m.latestWorkerDispatchForItem(it.ID); d != nil {
				row.Dispatch = d
			}
			recentDone = append(recentDone, row)
		}
	}

	sort.SliceStable(sec.NeedsYou, func(i, j int) bool {
		return sec.NeedsYou[i].Item.UpdatedAt.After(sec.NeedsYou[j].Item.UpdatedAt)
	})
	sort.SliceStable(readyPending, func(i, j int) bool {
		return readyPending[i].Item.UpdatedAt.After(readyPending[j].Item.UpdatedAt)
	})
	sort.SliceStable(recentDone, func(i, j int) bool {
		return recentDone[i].Item.UpdatedAt.After(recentDone[j].Item.UpdatedAt)
	})
	if len(recentDone) > maxRecentCompletedRows {
		recentDone = recentDone[:maxRecentCompletedRows]
	}
	sec.ReadyRecent = append(readyPending, recentDone...)

	sort.SliceStable(sec.Planned, func(i, j int) bool {
		return sec.Planned[i].Item.UpdatedAt.After(sec.Planned[j].Item.UpdatedAt)
	})

	// 2. Active local workers
	for _, r := range m.allActiveWorkerRows() {
		if spaceID == "" || (r.Dispatch != nil && r.Dispatch.SpaceID == spaceID) {
			sec.Workers = append(sec.Workers, r)
		}
	}

	// 3. External watches (stitch_loop / github_pr)
	for i := range m.watches {
		w := m.watches[i]
		if w.Status == store.WatchStatusRemoved {
			continue
		}
		if spaceID != "" && w.SpaceID != spaceID {
			continue
		}
		wCopy := w
		sec.Watches = append(sec.Watches, BoardRow{
			Kind:      RowWatch,
			Watch:     &wCopy,
			SpaceSlug: m.spaceSlug(w.SpaceID),
		})
	}
	sort.SliceStable(sec.Watches, func(i, j int) bool {
		pi := watchStatePriority(sec.Watches[i].Watch.ExternalState)
		pj := watchStatePriority(sec.Watches[j].Watch.ExternalState)
		if pi != pj {
			return pi < pj
		}
		return sec.Watches[i].Watch.UpdatedAt.After(sec.Watches[j].Watch.UpdatedAt)
	})

	return sec
}

func (m Model) filteredRows() (needsYou []BoardRow, workers []BoardRow) {
	sec := m.sectionsForSpace(m.selectedSpace)
	return sec.NeedsYou, sec.Workers
}

func (m Model) visibleRows() []BoardRow {
	sec := m.sectionsForSpace(m.selectedSpace)
	capHint := len(sec.NeedsYou) + len(sec.ReadyRecent) + len(sec.Workers) + len(sec.Watches)
	if len(sec.Planned) > 0 {
		capHint++
		if m.plannedExpanded {
			capHint += len(sec.Planned)
		}
	}
	out := make([]BoardRow, 0, capHint)
	out = append(out, sec.NeedsYou...)
	out = append(out, sec.ReadyRecent...)
	out = append(out, sec.Workers...)
	out = append(out, sec.Watches...)
	if len(sec.Planned) > 0 {
		out = append(out, BoardRow{
			Kind:         RowPlannedHeader,
			PlannedCount: len(sec.Planned),
		})
		if m.plannedExpanded {
			out = append(out, sec.Planned...)
		}
	}
	return out
}

// spaceOpenCount returns the exact count of cards displayed on the right-hand
// board for spaceID (or across all spaces when spaceID == ""), ensuring left
// SPACES badges never drift from the main board.
func (m Model) spaceOpenCount(spaceID string) int {
	sec := m.sectionsForSpace(spaceID)
	return len(sec.NeedsYou) + len(sec.ReadyRecent) + len(sec.Workers) + len(sec.Watches) + len(sec.Planned)
}

func (m Model) spaceHasNeedsYou(spaceID string) bool {
	for _, it := range m.items {
		if it.Status == store.ItemStatusNeedsYou && it.SpaceID == spaceID && !m.isSnoozed(it) {
			return true
		}
	}
	for _, w := range m.watches {
		if w.SpaceID == spaceID && w.Status == store.WatchStatusActive && strings.EqualFold(w.ExternalState, "needs_you") {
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
	if len(ny) > 0 {
		chosen := ny[0]
		for _, row := range ny {
			if row.Item != nil && row.Item.NeedsYouKind == store.NeedsYouPermission {
				chosen = row
				break
			}
		}
		if chosen.Item != nil {
			summary.FirstNeedsYouTitle = chosen.Item.Title
			switch chosen.Item.NeedsYouKind {
			case store.NeedsYouPermission:
				summary.FirstNeedsYouKind = rexbridge.OSCKindPermission
			default:
				summary.FirstNeedsYouKind = rexbridge.OSCKindQuestion
			}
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

func loadDispatchProgressCmd(client Client, dispatchID string, timeout time.Duration) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, err := client.DispatchProgress(ctx, ipc.DispatchProgressParams{
			DispatchID: dispatchID,
			Limit:      maxDetailEvents,
		})
		return dispatchProgressLoadedMsg{
			dispatchID: dispatchID,
			result:     res,
			err:        err,
		}
	}
}

func elapsedTickCmd() tea.Cmd {
	return tea.Tick(elapsedTickInterval, func(time.Time) tea.Msg {
		return elapsedTickMsg{}
	})
}

func isElapsedDispatchState(st store.DispatchState) bool {
	switch st {
	case store.DispatchStateRunning, store.DispatchStateBlockedPerm, store.DispatchStateQueued:
		return true
	default:
		return false
	}
}

func reconnectAfterCmd(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg {
		return reconnectTickMsg{}
	})
}

// isSlotOccupyingDispatchState matches store.CountActiveDispatches: only
// actively running and human-takeover dispatches occupy concurrency slots
// (blocked_perm yields its slot so queued work is never starved).
func isSlotOccupyingDispatchState(st store.DispatchState) bool {
	switch st {
	case store.DispatchStateRunning, store.DispatchStateHandedToHuman:
		return true
	default:
		return false
	}
}

// isActiveDispatchState determines which dispatches appear in the ACTIVE WORKERS
// section (including queued and permission-blocked dispatches).
func isActiveDispatchState(st store.DispatchState) bool {
	return st == store.DispatchStateQueued || st == store.DispatchStateBlockedPerm || isSlotOccupyingDispatchState(st)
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
