package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"rex-bots/internal/store"
)

const (
	// JSONRPCVersion is the fixed JSON-RPC protocol version.
	JSONRPCVersion = "2.0"

	// MaxMessageBytes bounds a single NDJSON line to prevent unbounded allocations
	// while still accommodating large snapshots and diffs.
	MaxMessageBytes = 4 * 1024 * 1024
)

// Standard JSON-RPC 2.0 and rex-bots domain error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603

	CodeNotFound          = -32001
	CodeConflict          = -32002
	CodeReviewLocked      = -32003
	CodeInvalidTransition = -32004
	CodeAlreadyResolved   = -32005
	CodeNotImplemented    = -32006
	CodeInvalidInput      = -32007
)

// RPC method names covering DESIGN.md §3.4 (L2/L3) and §3.2 (chief-ctl 8 groups).
const (
	// Dashboard / TUI / RexBridge / Inbox (§3.4)
	MethodSnapshotGet       = "snapshot.get"
	MethodEventsSubscribe   = "events.subscribe"
	MethodEventsUnsubscribe = "events.unsubscribe"
	MethodItemDecide        = "item.decide"
	MethodDispatchStepIn    = "dispatch.step_in"
	MethodDispatchHandBack  = "dispatch.hand_back"
	MethodDispatchOpenLeaf  = "dispatch.open_leaf"

	// Phase 2 L3 reserved (§3.4)
	MethodChiefPrompt = "chief.prompt"
	MethodChiefStream = "chief.stream"

	// chief-ctl 1: space
	MethodSpaceCreate       = "space.create"
	MethodSpaceList         = "space.list"
	MethodSpaceContextWrite = "space.context_write"

	// chief-ctl 2: working_state
	MethodStateAdd       = "state.add"
	MethodStateSupersede = "state.supersede"
	MethodStateDone      = "state.done"
	MethodStateList      = "state.list"

	// chief-ctl 3: item
	MethodItemCreate      = "item.create"
	MethodItemSetNeedsYou = "item.set_needs_you"
	MethodItemClose       = "item.close"
	MethodItemList        = "item.list"

	// chief-ctl 4-8: dispatch lifecycle
	MethodDispatchStart        = "dispatch.start"
	MethodDispatchReview       = "dispatch.review"
	MethodDispatchClaimVerdict = "dispatch.claim_verdict"
	MethodDispatchRework       = "dispatch.rework"
	MethodDispatchStatus       = "dispatch.status"
	MethodDispatchWait         = "dispatch.wait"
)

// Server-push real-time event types delivered over NDJSON notifications.
const (
	EventItemUpdated         = "item.updated"
	EventDispatchUpdated     = "dispatch.updated"
	EventPermissionRequested = "permission.requested"
	EventPermissionResolved  = "permission.resolved"
	EventMetricsUpdated      = "metrics.updated"
	EventSpaceUpdated        = "space.updated"
	EventChiefStream         = "chief.stream"
)

var (
	// ErrNotImplemented indicates an optional or Phase 2 (L3) service handler is not mounted.
	ErrNotImplemented = errors.New("ipc: method not implemented")

	// ErrSocketInUse indicates another live daemon is already listening on the socket path.
	ErrSocketInUse = errors.New("ipc: unix socket is already in use by another process")

	// ErrClientClosed indicates the IPC client connection has been closed.
	ErrClientClosed = errors.New("ipc: client closed")
)

// Request represents a JSON-RPC 2.0 request frame with raw ID preservation.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response represents a JSON-RPC 2.0 response frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Notification represents a server-to-client JSON-RPC 2.0 notification (no ID).
type Notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  Event  `json:"params"`
}

// RPCError is a structured JSON-RPC 2.0 error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("rpc error (%d): %s", e.Code, e.Message)
}

// IsCode checks whether err wraps an *RPCError with the specified JSON-RPC error code.
func IsCode(err error, code int) bool {
	var re *RPCError
	return errors.As(err, &re) && re.Code == code
}

// MapError converts Go/store errors into structured JSON-RPC 2.0 errors.
func MapError(err error) *RPCError {
	if err == nil {
		return nil
	}
	var re *RPCError
	if errors.As(err, &re) {
		return re
	}
	switch {
	case errors.Is(err, ErrNotImplemented):
		return &RPCError{Code: CodeNotImplemented, Message: err.Error()}
	case errors.Is(err, store.ErrNotFound):
		return &RPCError{Code: CodeNotFound, Message: err.Error()}
	case errors.Is(err, store.ErrReviewLocked):
		return &RPCError{Code: CodeReviewLocked, Message: err.Error()}
	case errors.Is(err, store.ErrVersionConflict), errors.Is(err, store.ErrConflict):
		return &RPCError{Code: CodeConflict, Message: err.Error()}
	case errors.Is(err, store.ErrInvalidTransition):
		return &RPCError{Code: CodeInvalidTransition, Message: err.Error()}
	case errors.Is(err, store.ErrAlreadyResolved):
		return &RPCError{Code: CodeAlreadyResolved, Message: err.Error()}
	case errors.Is(err, store.ErrInvalidInput):
		return &RPCError{Code: CodeInvalidInput, Message: err.Error()}
	default:
		return &RPCError{Code: CodeInternalError, Message: err.Error()}
	}
}

// Event is a versioned server-pushed notification payload.
type Event struct {
	Seq       uint64          `json:"seq"`
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// OKResult is a generic acknowledgement payload.
type OKResult struct {
	OK bool `json:"ok"`
}

// --- Dashboard / TUI / RexBridge DTOs (§3.4) ---

type SnapshotParams struct {
	SpaceID string `json:"space_id,omitempty"`
}

type SnapshotResult struct {
	Spaces             []store.Space              `json:"spaces"`
	Items              []store.Item               `json:"items"`
	Dispatches         []store.Dispatch           `json:"dispatches"`
	PendingPermissions []store.PendingPermission  `json:"pending_permissions"`
	TodayMetrics       *store.DailyMetricsSummary `json:"today_metrics,omitempty"`
	ActiveSlots        int                        `json:"active_slots"`
	MaxSlots           int                        `json:"max_slots"`
	HeadEventSeq       uint64                     `json:"head_event_seq"`
	GeneratedAt        time.Time                  `json:"generated_at"`
}

type SubscribeParams struct {
	Topics []string `json:"topics,omitempty"`
}

type SubscribeResult struct {
	SubscriptionID string `json:"subscription_id"`
	HeadSeq        uint64 `json:"head_seq"`
}

type UnsubscribeParams struct {
	SubscriptionID string `json:"subscription_id"`
}

type ItemDecideParams struct {
	ItemID          string     `json:"item_id"`
	PermissionID    string     `json:"permission_id,omitempty"`
	Action          string     `json:"action"` // approve | deny | select | reply | snooze | dismiss
	OptionID        string     `json:"option_id,omitempty"`
	ReplyText       string     `json:"reply_text,omitempty"`
	SnoozeUntil     *time.Time `json:"snooze_until,omitempty"`
	ExpectedVersion int64      `json:"expected_version,omitempty"`
}

type ItemDecideResult struct {
	Item       *store.Item              `json:"item,omitempty"`
	Permission *store.PendingPermission `json:"permission,omitempty"`
}

type DispatchStepInParams struct {
	DispatchID string `json:"dispatch_id"`
}

type DispatchStepInResult struct {
	DispatchID     string              `json:"dispatch_id"`
	ConversationID string              `json:"conversation_id"`
	WorktreePath   string              `json:"worktree_path"`
	RexBlockID     string              `json:"rex_block_id,omitempty"`
	State          store.DispatchState `json:"state"`
}

type DispatchHandBackParams struct {
	DispatchID string `json:"dispatch_id"`
	Summary    string `json:"summary,omitempty"`
}

type DispatchHandBackResult struct {
	Dispatch    *store.Dispatch `json:"dispatch"`
	DiffSummary string          `json:"diff_summary,omitempty"`
}

type DispatchOpenLeafParams struct {
	DispatchID string `json:"dispatch_id,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
	Mode       string `json:"mode"` // review | plan
	Path       string `json:"path,omitempty"`
	BaseRef    string `json:"base_ref,omitempty"`
}

type DispatchOpenLeafResult struct {
	Mode       string `json:"mode"`
	Verdict    string `json:"verdict,omitempty"`
	Comments   string `json:"comments,omitempty"`
	TargetPath string `json:"target_path,omitempty"`
}

// --- chief-ctl DTOs (§3.2) ---

type SpaceCreateParams struct {
	Slug      string   `json:"slug"`
	Name      string   `json:"name"`
	Objective string   `json:"objective,omitempty"`
	RepoPaths []string `json:"repo_paths,omitempty"`
}

type SpaceListParams struct {
	Status store.SpaceStatus `json:"status,omitempty"`
}

type SpaceListResult struct {
	Spaces []store.Space `json:"spaces"`
}

type SpaceContextWriteParams struct {
	SpaceID          string `json:"space_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	Content          string `json:"content"`
}

type SpaceContextWriteResult struct {
	Space *store.Space `json:"space"`
}

type StateAddParams struct {
	Scope        string                   `json:"scope,omitempty"`
	Kind         store.WorkingStateKind   `json:"kind"`
	Content      string                   `json:"content"`
	SupersedesID string                   `json:"supersedes_id,omitempty"`
	Author       store.WorkingStateAuthor `json:"author,omitempty"`
	ExpiresAt    *time.Time               `json:"expires_at,omitempty"`
}

type StateSupersedeParams struct {
	OldID       string         `json:"old_id"`
	Replacement StateAddParams `json:"replacement"`
}

type StateDoneParams struct {
	ID string `json:"id"`
}

type StateListParams struct {
	Scopes         []string                   `json:"scopes,omitempty"`
	Statuses       []store.WorkingStateStatus `json:"statuses,omitempty"`
	IncludeExpired bool                       `json:"include_expired,omitempty"`
}

type StateListResult struct {
	Entries []store.WorkingState `json:"entries"`
}

type ItemCreateParams struct {
	SpaceID    string             `json:"space_id"`
	Title      string             `json:"title"`
	Summary    string             `json:"summary,omitempty"`
	DetailPath string             `json:"detail_path,omitempty"`
	Options    []store.ItemOption `json:"options,omitempty"`
}

type ItemSetNeedsYouParams struct {
	ItemID          string             `json:"item_id"`
	ExpectedVersion int64              `json:"expected_version"`
	Kind            store.NeedsYouKind `json:"kind"`
	Summary         string             `json:"summary"`
	Question        string             `json:"question"`
	Options         []store.ItemOption `json:"options,omitempty"`
	DetailPath      string             `json:"detail_path,omitempty"`
}

type ItemCloseParams struct {
	ItemID          string `json:"item_id"`
	ExpectedVersion int64  `json:"expected_version"`
	Note            string `json:"note,omitempty"`
}

type ItemListParams struct {
	SpaceID        string             `json:"space_id,omitempty"`
	Statuses       []store.ItemStatus `json:"statuses,omitempty"`
	OnlyUnacted    bool               `json:"only_unacted,omitempty"`
	ExcludeSnoozed bool               `json:"exclude_snoozed,omitempty"`
}

type ItemListResult struct {
	Items []store.Item `json:"items"`
}

type DispatchStartParams struct {
	ItemID       string             `json:"item_id"`
	RepoPath     string             `json:"repo_path,omitempty"`
	Role         store.DispatchRole `json:"role"`
	Model        string             `json:"model,omitempty"`
	ThoughtLevel store.ThoughtLevel `json:"thought_level,omitempty"`
	Mode         store.DispatchMode `json:"mode,omitempty"`
	Goal         string             `json:"goal"`
	DoneWhen     string             `json:"done_when"`
}

type DispatchReviewParams struct {
	OfDispatchID string             `json:"of_dispatch_id"`
	Model        string             `json:"model,omitempty"`
	ThoughtLevel store.ThoughtLevel `json:"thought_level,omitempty"`
	Goal         string             `json:"goal,omitempty"`
	DoneWhen     string             `json:"done_when,omitempty"`
}

type DispatchReviewResult struct {
	Dispatch *store.Dispatch `json:"dispatch"`
	Item     *store.Item     `json:"item"`
}

type DispatchClaimVerdictParams struct {
	ReviewDispatchID string                `json:"review_dispatch_id"`
	Verdict          store.DispatchVerdict `json:"verdict,omitempty"`
	FinalSummary     string                `json:"final_summary,omitempty"`
	FinalReportPath  string                `json:"final_report_path,omitempty"`
}

type DispatchClaimVerdictResult struct {
	Dispatch *store.Dispatch `json:"dispatch"`
	Item     *store.Item     `json:"item"`
}

type DispatchReworkParams struct {
	DispatchID string `json:"dispatch_id"`
	Feedback   string `json:"feedback"`
}

type DispatchStatusParams struct {
	DispatchID string `json:"dispatch_id,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
}

type DispatchStatusResult struct {
	Dispatches []store.Dispatch `json:"dispatches"`
}

type DispatchWaitParams struct {
	DispatchID string `json:"dispatch_id,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
	TimeoutMS  int64  `json:"timeout_ms,omitempty"`
}

// --- Phase 2 L3 Chief reserved DTOs (§3.4) ---

type ChiefPromptParams struct {
	Text      string `json:"text"`
	SessionID string `json:"session_id,omitempty"`
}

type ChiefPromptResult struct {
	SessionID  string `json:"session_id"`
	StopReason string `json:"stop_reason,omitempty"`
	OutputText string `json:"output_text,omitempty"`
}

type ChiefStreamParams struct {
	SessionID string `json:"session_id,omitempty"`
}

type ChiefStreamResult struct {
	SubscriptionID string `json:"subscription_id"`
	HeadSeq        uint64 `json:"head_seq"`
}

// --- Decoupled Service Interfaces ---

// DashboardService handles TUI / Inbox / RexBridge interactive operations (§3.4).
type DashboardService interface {
	SnapshotGet(ctx context.Context, p SnapshotParams) (*SnapshotResult, error)
	ItemDecide(ctx context.Context, p ItemDecideParams) (*ItemDecideResult, error)
	DispatchStepIn(ctx context.Context, p DispatchStepInParams) (*DispatchStepInResult, error)
	DispatchHandBack(ctx context.Context, p DispatchHandBackParams) (*DispatchHandBackResult, error)
	DispatchOpenLeaf(ctx context.Context, p DispatchOpenLeafParams) (*DispatchOpenLeafResult, error)
}

// SpaceService handles chief-ctl space commands.
type SpaceService interface {
	SpaceCreate(ctx context.Context, p SpaceCreateParams) (*store.Space, error)
	SpaceList(ctx context.Context, p SpaceListParams) (*SpaceListResult, error)
	SpaceContextWrite(ctx context.Context, p SpaceContextWriteParams) (*SpaceContextWriteResult, error)
}

// StateService handles chief-ctl working_state commands.
type StateService interface {
	StateAdd(ctx context.Context, p StateAddParams) (*store.WorkingState, error)
	StateSupersede(ctx context.Context, p StateSupersedeParams) (*store.WorkingState, error)
	StateDone(ctx context.Context, p StateDoneParams) (*OKResult, error)
	StateList(ctx context.Context, p StateListParams) (*StateListResult, error)
}

// ItemService handles chief-ctl item commands.
type ItemService interface {
	ItemCreate(ctx context.Context, p ItemCreateParams) (*store.Item, error)
	ItemSetNeedsYou(ctx context.Context, p ItemSetNeedsYouParams) (*store.Item, error)
	ItemClose(ctx context.Context, p ItemCloseParams) (*store.Item, error)
	ItemList(ctx context.Context, p ItemListParams) (*ItemListResult, error)
}

// DispatchService handles chief-ctl dispatch commands.
type DispatchService interface {
	DispatchStart(ctx context.Context, p DispatchStartParams) (*store.Dispatch, error)
	DispatchReview(ctx context.Context, p DispatchReviewParams) (*DispatchReviewResult, error)
	DispatchClaimVerdict(ctx context.Context, p DispatchClaimVerdictParams) (*DispatchClaimVerdictResult, error)
	DispatchRework(ctx context.Context, p DispatchReworkParams) (*store.Dispatch, error)
	DispatchStatus(ctx context.Context, p DispatchStatusParams) (*DispatchStatusResult, error)
	DispatchWait(ctx context.Context, p DispatchWaitParams) (*DispatchStatusResult, error)
}

// ChiefService is reserved for Phase 2 L3 integrated Chief chat streaming (§3.4).
// Leaving it nil in Phase 0 causes chief.prompt / chief.stream to return CodeNotImplemented.
type ChiefService interface {
	ChiefPrompt(ctx context.Context, p ChiefPromptParams) (*ChiefPromptResult, error)
	ChiefStream(ctx context.Context, p ChiefStreamParams) (*ChiefStreamResult, error)
}

// Service bundles modular domain service implementations for the IPC server.
// Any nil sub-service cleanly returns CodeNotImplemented for its methods.
type Service struct {
	Dashboard  DashboardService
	Spaces     SpaceService
	State      StateService
	Items      ItemService
	Dispatches DispatchService
	Chief      ChiefService
}
