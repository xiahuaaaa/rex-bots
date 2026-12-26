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
	// Dashboard / TUI / RexBridge / Inbox (§3.4 + P0 delivery)
	MethodSnapshotGet       = "snapshot.get"
	MethodEventsSubscribe   = "events.subscribe"
	MethodEventsUnsubscribe = "events.unsubscribe"
	MethodItemDecide        = "item.decide"
	MethodItemMerge         = "item.merge"
	MethodItemCreatePR      = "item.create_pr"
	MethodDispatchStepIn    = "dispatch.step_in"
	MethodDispatchHandBack  = "dispatch.hand_back"
	MethodDispatchOpenLeaf  = "dispatch.open_leaf"
	MethodDispatchProgress  = "dispatch.progress"

	// P0 Chief async inbox (lease-based + watermark + dead-letter)
	MethodChiefInboxList        = "chief_inbox.list"
	MethodChiefInboxAck         = "chief_inbox.ack"
	MethodChiefInboxWatermark   = "chief_inbox.watermark"
	MethodChiefInboxDeadLetters = "chief_inbox.dead_letters"
	MethodChiefInboxRequeue     = "chief_inbox.requeue"

	// Transactional outbox cursor sync
	MethodOutboxSince = "outbox.since"

	// Episodic transcript archive search
	MethodHistorySearch = "history.search"

	// P1 External watches
	MethodWatchAdd    = "watch.add"
	MethodWatchList   = "watch.list"
	MethodWatchRemove = "watch.remove"
	MethodWatchPoll   = "watch.poll"

	// P2 Space/dispatch permission policies
	MethodPolicyRuleList   = "policy.rule_list"
	MethodPolicyRuleRevoke = "policy.rule_revoke"
	MethodSpaceSetPolicy   = "space.set_policy"

	// P2/P3 Local precheck cron jobs
	MethodCronAdd    = "cron.add"
	MethodCronList   = "cron.list"
	MethodCronToggle = "cron.toggle"
	MethodCronRunNow = "cron.run_now"

	// P3 Channel status / self-test
	MethodChannelStatus = "channel.status"
	MethodChannelTest   = "channel.test"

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
	EventWatchUpdated        = "watch.updated"
	EventChiefInboxUpdated   = "chief_inbox.updated"
	EventOutboxUpdated       = "outbox.updated"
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
	var cce *ContextConflictError
	if errors.As(err, &cce) {
		data, _ := json.Marshal(cce.Conflict)
		return &RPCError{
			Code:    CodeConflict,
			Message: cce.Error(),
			Data:    data,
		}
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
	Watches            []store.ExternalWatch      `json:"watches,omitempty"`
	PendingChiefInbox  int                        `json:"pending_chief_inbox,omitempty"`
	DeadLetterCount    int                        `json:"dead_letter_count,omitempty"`
	OutboxSeq          int64                      `json:"outbox_seq,omitempty"`
	TodayMetrics       *store.DailyMetricsSummary `json:"today_metrics,omitempty"`
	ActiveSlots        int                        `json:"active_slots"`
	MaxSlots           int                        `json:"max_slots"`
	SlotWeightUsed     int                        `json:"slot_weight_used,omitempty"`
	SlotWeightCap      int                        `json:"slot_weight_cap,omitempty"`
	QuotaLow           bool                       `json:"quota_low,omitempty"`
	QuotaRemainingPct  int                        `json:"quota_remaining_pct,omitempty"`
	QuotaResetsAt      string                     `json:"quota_resets_at,omitempty"`
	QuotaMessage       string                     `json:"quota_message,omitempty"`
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
	RememberRule    bool       `json:"remember_rule,omitempty"`
	RuleScope       string     `json:"rule_scope,omitempty"` // space | dispatch | global
}

type ItemDecideResult struct {
	Item       *store.Item              `json:"item,omitempty"`
	Permission *store.PendingPermission `json:"permission,omitempty"`
	Rule       *store.PermissionRule    `json:"rule,omitempty"`
}

type ItemMergeParams struct {
	ItemID     string `json:"item_id"`
	DispatchID string `json:"dispatch_id,omitempty"`
	Strategy   string `json:"strategy,omitempty"` // default: ff_only
}

type ItemMergeResult struct {
	Item          *store.Item `json:"item"`
	DispatchID    string      `json:"dispatch_id"`
	TargetBranch  string      `json:"target_branch"`
	SourceBranch  string      `json:"source_branch"`
	MergeCommit   string      `json:"merge_commit"`
	CleanedUp     bool        `json:"cleaned_up"`
}

type ItemCreatePRParams struct {
	ItemID     string `json:"item_id"`
	DispatchID string `json:"dispatch_id,omitempty"`
	Title      string `json:"title,omitempty"`
	Body       string `json:"body,omitempty"`
	Base       string `json:"base,omitempty"`
	Draft      bool   `json:"draft,omitempty"`
}

type ItemCreatePRResult struct {
	Item       *store.Item `json:"item"`
	DispatchID string      `json:"dispatch_id"`
	Branch     string      `json:"branch"`
	PRURL      string      `json:"pr_url"`
}

type DispatchStepInParams struct {
	DispatchID string `json:"dispatch_id"`
}

type DispatchStepInResult struct {
	DispatchID     string              `json:"dispatch_id"`
	Harness        string              `json:"harness,omitempty"`
	ConversationID string              `json:"conversation_id"`
	WorktreePath   string              `json:"worktree_path"`
	Command        []string            `json:"command,omitempty"`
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

// DispatchProgressEvent represents one bounded, read-only progress timeline
// entry emitted by a running or recently completed dispatch.
type DispatchProgressEvent struct {
	Seq        int64     `json:"seq"`
	Timestamp  time.Time `json:"timestamp"`
	DispatchID string    `json:"dispatch_id"`
	Kind       string    `json:"kind"`             // "tool_call" | "tool_call_update" | "agent_message" | "state"
	Title      string    `json:"title"`
	Status     string    `json:"status,omitempty"` // "in_progress" | "completed" | "failed"
	Detail     string    `json:"detail,omitempty"`
}

type DispatchProgressParams struct {
	DispatchID string `json:"dispatch_id"`
	Limit      int    `json:"limit,omitempty"`
}

type DispatchProgressResult struct {
	Dispatch  *store.Dispatch         `json:"dispatch"`
	StepCount int                     `json:"step_count"`
	DiffStat  string                  `json:"diff_stat,omitempty"`
	Events    []DispatchProgressEvent `json:"events"`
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

// SectionPatch represents a surgical Markdown section update for context.md.
type SectionPatch struct {
	Heading string `json:"heading"`
	Content string `json:"content"`
}

// SpaceContextConflict is returned as structured conflict data (HTTP 409 /
// JSON-RPC CodeConflict) when SpaceContextWrite encounters a revision mismatch,
// enabling Chief to resolve in 1 turn without a second read.
type SpaceContextConflict struct {
	CurrentRevision int64          `json:"current_revision"`
	CurrentSections []SectionPatch `json:"current_sections"`
	NextStep        string         `json:"next_step"`
}

// ContextConflictError wraps store.ErrVersionConflict while carrying the rich
// SpaceContextConflict payload for both Go callers and JSON-RPC error Data.
type ContextConflictError struct {
	SpaceID          string
	ExpectedRevision int64
	Conflict         SpaceContextConflict
}

func (e *ContextConflictError) Error() string {
	return fmt.Sprintf("store: optimistic lock version conflict: space %s expected context_revision %d, actual %d",
		e.SpaceID, e.ExpectedRevision, e.Conflict.CurrentRevision)
}

func (e *ContextConflictError) Unwrap() error {
	return store.ErrVersionConflict
}

type SpaceContextWriteParams struct {
	SpaceID          string         `json:"space_id"`
	ExpectedRevision int64          `json:"expected_revision"`
	Content          string         `json:"content,omitempty"`
	Sections         []SectionPatch `json:"sections,omitempty"`
}

type SpaceContextWriteResult struct {
	Space       *store.Space `json:"space"`
	Tidied      bool         `json:"tidied,omitempty"`
	ArchivePath string       `json:"archive_path,omitempty"`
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
	DoneChecks []store.DoneCheck  `json:"done_checks,omitempty"`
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
	ItemID          string             `json:"item_id"`
	RepoPath        string             `json:"repo_path,omitempty"`
	Role            store.DispatchRole `json:"role"`
	Harness         string             `json:"harness,omitempty"`
	Model           string             `json:"model,omitempty"`
	ThoughtLevel    store.ThoughtLevel `json:"thought_level,omitempty"`
	Mode            store.DispatchMode `json:"mode,omitempty"`
	WorkspaceMode   string             `json:"workspace_mode,omitempty"` // auto | direct | worktree
	VerbatimRequest string             `json:"verbatim_request,omitempty"`
	NoReview        bool               `json:"no_review,omitempty"`
	Goal            string             `json:"goal"`
	DoneWhen        string             `json:"done_when"`
	DoneChecks      []store.DoneCheck  `json:"done_checks,omitempty"`
}

type DispatchReviewParams struct {
	OfDispatchID string             `json:"of_dispatch_id"`
	Harness      string             `json:"harness,omitempty"`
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

// --- P0 Chief Inbox, P1 Watches, P2 Policy/Cron, P3 Channel DTOs ---

type ChiefInboxListParams struct {
	Status store.ChiefInboxStatus `json:"status,omitempty"`
	Limit  int                    `json:"limit,omitempty"`
}

type ChiefInboxListResult struct {
	Entries []store.ChiefInboxEntry `json:"entries"`
}

type ChiefInboxAckParams struct {
	ID string `json:"id"`
}

type ChiefInboxWatermarkParams struct {
	Scope   string `json:"scope,omitempty"` // default "global"
	UpToSeq int64  `json:"up_to_seq,omitempty"`
}

type ChiefInboxWatermarkResult struct {
	Scope            string    `json:"scope"`
	StopWatermarkSeq int64     `json:"stop_watermark_seq"`
	ExpiredCount     int       `json:"expired_count"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type ChiefInboxDeadLettersParams struct {
	Limit int `json:"limit,omitempty"`
}

type ChiefInboxRequeueParams struct {
	ID string `json:"id"`
}

type OutboxSinceParams struct {
	SinceSeq int64            `json:"since_seq,omitempty"`
	Tier     store.OutboxTier `json:"tier,omitempty"`
	Limit    int              `json:"limit,omitempty"`
}

type OutboxSinceResult struct {
	Entries []store.ChannelOutboxEntry `json:"entries"`
	HeadSeq int64                      `json:"head_seq"`
}

type HistorySearchParams struct {
	Query   string `json:"query"`
	SpaceID string `json:"space_id,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type HistorySearchResult struct {
	Query string                      `json:"query"`
	Hits  []store.TranscriptSearchHit `json:"hits"`
}

type WatchAddParams struct {
	SpaceID         string          `json:"space_id"`
	ItemID          string          `json:"item_id,omitempty"`
	Kind            store.WatchKind `json:"kind"`
	ExternalRef     string          `json:"external_ref"`
	Title           string          `json:"title,omitempty"`
	ConfigJSON      string          `json:"config_json,omitempty"`
	PollIntervalSec int             `json:"poll_interval_sec,omitempty"`
}

type WatchListParams struct {
	SpaceID string            `json:"space_id,omitempty"`
	Kind    store.WatchKind   `json:"kind,omitempty"`
	Status  store.WatchStatus `json:"status,omitempty"`
}

type WatchListResult struct {
	Watches []store.ExternalWatch `json:"watches"`
}

type WatchRemoveParams struct {
	ID string `json:"id"`
}

type WatchPollParams struct {
	ID string `json:"id,omitempty"` // empty polls all active watches immediately
}

type WatchPollResult struct {
	Polled  int                   `json:"polled"`
	Changed int                   `json:"changed"`
	Watches []store.ExternalWatch `json:"watches"`
}

type PolicyRuleListParams struct {
	Scope          store.RuleScope `json:"scope,omitempty"`
	SpaceID        string          `json:"space_id,omitempty"`
	DispatchID     string          `json:"dispatch_id,omitempty"`
	IncludeRevoked bool            `json:"include_revoked,omitempty"`
}

type PolicyRuleListResult struct {
	Rules []store.PermissionRule `json:"rules"`
}

type PolicyRuleRevokeParams struct {
	ID string `json:"id"`
}

type SpaceSetPolicyParams struct {
	SpaceID           string                      `json:"space_id"`
	PermissionPolicy  store.SpacePermissionPolicy `json:"permission_policy,omitempty"`
	AutoReviewDefault *bool                       `json:"auto_review_default,omitempty"`
}

type CronAddParams struct {
	SpaceID          string `json:"space_id"`
	Name             string `json:"name"`
	ScheduleExpr     string `json:"schedule_expr"` // e.g. "@every 10m" or standard 5-field cron
	PrecheckCmd      string `json:"precheck_cmd,omitempty"`
	DispatchSpecJSON string `json:"dispatch_spec_json"`
	ActiveHours      string `json:"active_hours,omitempty"` // e.g. "09:00-22:00" or "22:00-06:00"
	Timezone         string `json:"timezone,omitempty"`     // IANA timezone, e.g. "America/Los_Angeles"
	Enabled          *bool  `json:"enabled,omitempty"`
}

type CronListParams struct {
	SpaceID string `json:"space_id,omitempty"`
}

type CronListResult struct {
	Jobs []store.CronJob `json:"jobs"`
}

type CronToggleParams struct {
	IDOrName string `json:"id_or_name"`
	Enabled  bool   `json:"enabled"`
}

type CronRunNowParams struct {
	IDOrName string `json:"id_or_name"`
}

type CronRunNowResult struct {
	Job         *store.CronJob `json:"job"`
	Triggered   bool           `json:"triggered"`
	PrecheckOut string         `json:"precheck_out,omitempty"`
	DispatchID  string         `json:"dispatch_id,omitempty"`
	Reason      string         `json:"reason,omitempty"`
}

type ChannelStatusParams struct {
	Channel string `json:"channel,omitempty"`
}

type ChannelStatusEntry struct {
	Channel      string    `json:"channel"`
	Enabled      bool      `json:"enabled"`
	Healthy      bool      `json:"healthy"`
	Cursor       string    `json:"cursor,omitempty"`
	PendingOut   int       `json:"pending_outbox"`
	Detail       string    `json:"detail,omitempty"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
}

type ChannelStatusResult struct {
	Channels []ChannelStatusEntry `json:"channels"`
}

type ChannelTestParams struct {
	Channel string `json:"channel"`
	Message string `json:"message,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

type ChannelTestResult struct {
	OK     bool   `json:"ok"`
	DryRun bool   `json:"dry_run"`
	Detail string `json:"detail"`
}

// --- Decoupled Service Interfaces ---

// DeliveryService handles P0 code delivery actions (merge / PR creation).
// Kept optional so legacy DashboardService mocks continue compiling untouched.
type DeliveryService interface {
	ItemMerge(ctx context.Context, p ItemMergeParams) (*ItemMergeResult, error)
	ItemCreatePR(ctx context.Context, p ItemCreatePRParams) (*ItemCreatePRResult, error)
}

// ChiefInboxService exposes read/ack/watermark/dead-letter operations on the
// Chief persistent event stream.
type ChiefInboxService interface {
	ChiefInboxList(ctx context.Context, p ChiefInboxListParams) (*ChiefInboxListResult, error)
	ChiefInboxAck(ctx context.Context, p ChiefInboxAckParams) (*OKResult, error)
	ChiefInboxWatermark(ctx context.Context, p ChiefInboxWatermarkParams) (*ChiefInboxWatermarkResult, error)
	ChiefInboxDeadLetters(ctx context.Context, p ChiefInboxDeadLettersParams) (*ChiefInboxListResult, error)
	ChiefInboxRequeue(ctx context.Context, p ChiefInboxRequeueParams) (*store.ChiefInboxEntry, error)
}

// OutboxService exposes cursor-based incremental sync over channel_outbox.
type OutboxService interface {
	OutboxSince(ctx context.Context, p OutboxSinceParams) (*OutboxSinceResult, error)
}

// HistoryService exposes episodic BM25 search over whitelisted transcripts.
type HistoryService interface {
	HistorySearch(ctx context.Context, p HistorySearchParams) (*HistorySearchResult, error)
}

// WatchService handles P1 external read-only watch management.
type WatchService interface {
	WatchAdd(ctx context.Context, p WatchAddParams) (*store.ExternalWatch, error)
	WatchList(ctx context.Context, p WatchListParams) (*WatchListResult, error)
	WatchRemove(ctx context.Context, p WatchRemoveParams) (*OKResult, error)
	WatchPoll(ctx context.Context, p WatchPollParams) (*WatchPollResult, error)
}

// PolicyService handles P2 space permission policies and allow-similar rules.
type PolicyService interface {
	PolicyRuleList(ctx context.Context, p PolicyRuleListParams) (*PolicyRuleListResult, error)
	PolicyRuleRevoke(ctx context.Context, p PolicyRuleRevokeParams) (*OKResult, error)
	SpaceSetPolicy(ctx context.Context, p SpaceSetPolicyParams) (*store.Space, error)
}

// CronService handles P2/P3 precheck-gated local scheduled dispatches.
type CronService interface {
	CronAdd(ctx context.Context, p CronAddParams) (*store.CronJob, error)
	CronList(ctx context.Context, p CronListParams) (*CronListResult, error)
	CronToggle(ctx context.Context, p CronToggleParams) (*store.CronJob, error)
	CronRunNow(ctx context.Context, p CronRunNowParams) (*CronRunNowResult, error)
}

// ChannelService exposes P3 outbound/inbound channel status & dry-run diagnostics.
type ChannelService interface {
	ChannelStatus(ctx context.Context, p ChannelStatusParams) (*ChannelStatusResult, error)
	ChannelTest(ctx context.Context, p ChannelTestParams) (*ChannelTestResult, error)
}

// DashboardService handles TUI / Inbox / RexBridge interactive operations (§3.4).
type DashboardService interface {
	SnapshotGet(ctx context.Context, p SnapshotParams) (*SnapshotResult, error)
	ItemDecide(ctx context.Context, p ItemDecideParams) (*ItemDecideResult, error)
	DispatchStepIn(ctx context.Context, p DispatchStepInParams) (*DispatchStepInResult, error)
	DispatchHandBack(ctx context.Context, p DispatchHandBackParams) (*DispatchHandBackResult, error)
	DispatchOpenLeaf(ctx context.Context, p DispatchOpenLeafParams) (*DispatchOpenLeafResult, error)
	DispatchProgress(ctx context.Context, p DispatchProgressParams) (*DispatchProgressResult, error)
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
	Delivery   DeliveryService
	ChiefInbox ChiefInboxService
	Outbox     OutboxService
	History    HistoryService
	Spaces     SpaceService
	State      StateService
	Items      ItemService
	Dispatches DispatchService
	Watches    WatchService
	Policy     PolicyService
	Cron       CronService
	Channels   ChannelService
	Chief      ChiefService
}
