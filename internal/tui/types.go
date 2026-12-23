package tui

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

// Client is the narrow IPC interface consumed by the Bubble Tea model so
// Update/View logic stays cleanly decoupled from transport details and can be
// driven by mocks or real Unix socket clients.
type Client interface {
	SnapshotGet(ctx context.Context, p ipc.SnapshotParams) (*ipc.SnapshotResult, error)
	SubscribeEvents(ctx context.Context, topics ...string) (*ipc.SubscribeResult, error)
	Events() <-chan ipc.Event
	Done() <-chan struct{}
	Close() error
	ItemDecide(ctx context.Context, p ipc.ItemDecideParams) (*ipc.ItemDecideResult, error)
	DispatchStepIn(ctx context.Context, dispatchID string) (*ipc.DispatchStepInResult, error)
	DispatchHandBack(ctx context.Context, p ipc.DispatchHandBackParams) (*ipc.DispatchHandBackResult, error)
	DispatchOpenLeaf(ctx context.Context, p ipc.DispatchOpenLeafParams) (*ipc.DispatchOpenLeafResult, error)
}

// DialFunc establishes a new IPC Client connection.
type DialFunc func(ctx context.Context) (Client, error)

// DefaultDialer returns a DialFunc that connects to the daemon Unix socket.
func DefaultDialer(sockPath string) DialFunc {
	return func(ctx context.Context) (Client, error) {
		return ipc.Dial(ctx, sockPath)
	}
}

// ChatPaneSlot is the Phase 2 L3 extension point (DESIGN.md §4).
// In Phase 0 (L2), ChatPaneSlot is nil so the dashboard renders Spaces + Main
// Board while Chief stays in the adjacent native `agy` Rex pane.
// In Phase 2 (L3), mounting a ChatPaneSlot subscribes to `chief.stream` frames
// on the same Unix socket with zero rewrite of the dashboard core.
type ChatPaneSlot interface {
	Update(msg tea.Msg) (ChatPaneSlot, tea.Cmd)
	View(width, height int, focused bool) string
	HandleChiefStream(ev ipc.Event) tea.Cmd
}

// Config configures the L2 Bubble Tea dashboard model.
type Config struct {
	HostLabel      string
	Dial           DialFunc
	StatusWriter   io.Writer // Optional terminal writer for OSC 7501 sidebar status sync.
	RPCTimeout     time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	Now            func() time.Time
	ChatPane       ChatPaneSlot // Phase 2 L3 mount point (nil in L2).
}

// --- Bubble Tea Messages (strictly isolated from View rendering) ---

type connectedMsg struct {
	client   Client
	snapshot *ipc.SnapshotResult
	subID    string
	headSeq  uint64
}

type connectErrMsg struct {
	err error
}

type reconnectTickMsg struct{}

type ipcEventMsg struct {
	event ipc.Event
}

type ipcDisconnectedMsg struct {
	err error
}

type snapshotRefreshedMsg struct {
	snapshot *ipc.SnapshotResult
	silent   bool
	err      error
}

type actionResultMsg struct {
	summary string
	err     error
}

// dispatchToolCallPayload mirrors harness.ToolCallInfo emitted by the
// orchestrator inside `dispatch.updated` events (`tool_call` / `tool_call_update`).
type dispatchToolCallPayload struct {
	Name   string `json:"name,omitempty"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
}

// dispatchProgressPayload captures optional live metadata emitted inside
// `dispatch.updated` events (current tool step, tool_call, token usage, etc.).
type dispatchProgressPayload struct {
	Dispatch    *store.Dispatch          `json:"dispatch,omitempty"`
	DispatchID  string                   `json:"dispatch_id,omitempty"`
	ID          string                   `json:"id,omitempty"`
	CurrentStep string                   `json:"current_step,omitempty"`
	Step        string                   `json:"step,omitempty"`
	UpdateType  string                   `json:"update_type,omitempty"`
	ToolCall    *dispatchToolCallPayload `json:"tool_call,omitempty"`
	Tokens      int64                    `json:"tokens,omitempty"`
	TotalTokens int64                    `json:"total_tokens,omitempty"`
}

// itemEventPayload decodes either a bare store.Item or {"item": store.Item}.
type itemEventPayload struct {
	Item *store.Item `json:"item,omitempty"`
}

// permissionEventPayload decodes either a bare store.PendingPermission or {"permission": ...}.
type permissionEventPayload struct {
	Permission *store.PendingPermission `json:"permission,omitempty"`
}

// spaceEventPayload decodes either a bare store.Space or {"space": ...}.
type spaceEventPayload struct {
	Space *store.Space `json:"space,omitempty"`
}

// metricsEventPayload decodes either a bare store.DailyMetricsSummary or {"today_metrics": ...}.
type metricsEventPayload struct {
	TodayMetrics *store.DailyMetricsSummary `json:"today_metrics,omitempty"`
	Metrics      *store.DailyMetricsSummary `json:"metrics,omitempty"`
}

func decodeItemEvent(raw json.RawMessage) (*store.Item, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapped itemEventPayload
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Item != nil && wrapped.Item.ID != "" {
		return wrapped.Item, true
	}
	var bare store.Item
	if err := json.Unmarshal(raw, &bare); err == nil && bare.ID != "" {
		return &bare, true
	}
	return nil, false
}

func decodePermissionEvent(raw json.RawMessage) (*store.PendingPermission, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapped permissionEventPayload
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Permission != nil && wrapped.Permission.ID != "" {
		return wrapped.Permission, true
	}
	var bare store.PendingPermission
	if err := json.Unmarshal(raw, &bare); err == nil && bare.ID != "" {
		return &bare, true
	}
	return nil, false
}

func decodeSpaceEvent(raw json.RawMessage) (*store.Space, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapped spaceEventPayload
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Space != nil && wrapped.Space.ID != "" {
		return wrapped.Space, true
	}
	var bare store.Space
	if err := json.Unmarshal(raw, &bare); err == nil && bare.ID != "" {
		return &bare, true
	}
	return nil, false
}

func decodeMetricsEvent(raw json.RawMessage) (*store.DailyMetricsSummary, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var wrapped metricsEventPayload
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		if wrapped.TodayMetrics != nil && wrapped.TodayMetrics.Date != "" {
			return wrapped.TodayMetrics, true
		}
		if wrapped.Metrics != nil && wrapped.Metrics.Date != "" {
			return wrapped.Metrics, true
		}
	}
	var bare store.DailyMetricsSummary
	if err := json.Unmarshal(raw, &bare); err == nil && (bare.Date != "" || bare.TurnCount > 0 || bare.TotalTokens > 0 || bare.HumanInterruptions > 0) {
		return &bare, true
	}
	return nil, false
}

func decodeDispatchEvent(raw json.RawMessage) (disp *store.Dispatch, dispatchID string, step string, tokens int64) {
	if len(raw) == 0 {
		return nil, "", "", 0
	}
	var p dispatchProgressPayload
	if err := json.Unmarshal(raw, &p); err == nil {
		step = strings.TrimSpace(p.CurrentStep)
		if step == "" {
			step = strings.TrimSpace(p.Step)
		}
		if step == "" && p.ToolCall != nil {
			title := strings.TrimSpace(p.ToolCall.Title)
			name := strings.TrimSpace(p.ToolCall.Name)
			switch {
			case title != "":
				step = title
			case name != "":
				step = name
			}
		}
		tokens = p.Tokens
		if tokens == 0 {
			tokens = p.TotalTokens
		}
		if p.Dispatch != nil && p.Dispatch.ID != "" {
			return p.Dispatch, p.Dispatch.ID, step, tokens
		}
		if p.DispatchID != "" {
			dispatchID = p.DispatchID
		} else if p.ID != "" {
			dispatchID = p.ID
		}
	}
	var bare store.Dispatch
	if err := json.Unmarshal(raw, &bare); err == nil && bare.ID != "" && bare.ItemID != "" {
		return &bare, bare.ID, step, tokens
	}
	return nil, dispatchID, step, tokens
}
