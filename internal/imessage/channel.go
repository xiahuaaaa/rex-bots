package imessage

import (
	"context"
	"time"
)

// OutboundMessage represents a notification sent from rex-bots to the user
// through an attention channel (e.g. macOS iMessage Self-chat).
type OutboundMessage struct {
	OutboxID     string
	DedupeKey    string
	Recipient    string
	Body         string
	ItemID       string
	PermissionID string
	Status       string // optional caller-supplied status ("pending" | "dismissed" | ...)
}

// DismissalEvent describes a cross-client dismissal triggered when the user
// acts on an item or permission via an inbound iMessage action/feedback.
type DismissalEvent struct {
	Channel      string        `json:"channel"`
	MessageGUID  string        `json:"message_guid"`
	TargetGUID   string        `json:"target_guid,omitempty"`
	ItemID       string        `json:"item_id,omitempty"`
	PermissionID string        `json:"permission_id,omitempty"`
	Action       InboundAction `json:"action,omitempty"`
	DismissedBy  string        `json:"dismissed_by"`
	OccurredAt   time.Time     `json:"occurred_at"`
}

// OutboxSendGuard verifies right before transport transmission whether an
// outbound notification has already been dismissed (or superseded) by another
// client. Returning (true, reason, nil) suppresses transmission cleanly.
type OutboxSendGuard func(ctx context.Context, msg OutboundMessage) (dismissed bool, reason string, err error)

// InboundDismissHandler is invoked after an inbound iMessage action resolves an
// item/permission so the upper layer can atomically dismiss pending outbox rows
// across all clients.
type InboundDismissHandler func(ctx context.Context, ev DismissalEvent) error

// InboundKind categorizes a parsed inbound user message or reaction.
type InboundKind string

const (
	InboundKindAction   InboundKind = "action"
	InboundKindFeedback InboundKind = "feedback"
	InboundKindCommand  InboundKind = "command"
)

// InboundAction is a normalized short action derived from Tapbacks or short replies.
type InboundAction string

const (
	ActionNone    InboundAction = ""
	ActionApprove InboundAction = "approve"
	ActionDeny    InboundAction = "deny"
	ActionMerge   InboundAction = "merge"
	ActionRework  InboundAction = "rework"
)

// InboundEvent represents a deduplicated, echo-filtered user instruction or reaction.
type InboundEvent struct {
	MessageGUID string        `json:"message_guid"`
	RowID       int64         `json:"row_id"`
	Timestamp   time.Time     `json:"timestamp"`
	Kind        InboundKind   `json:"kind"`
	Action      InboundAction `json:"action,omitempty"`
	TargetGUID  string        `json:"target_guid,omitempty"`
	Text        string        `json:"text,omitempty"`
	RawText     string        `json:"raw_text,omitempty"`
}

// DoctorCheck records a single read-only health diagnostic check.
type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// DoctorReport aggregates read-only diagnostics for a channel without sending any messages.
type DoctorReport struct {
	Channel string        `json:"channel"`
	Ready   bool          `json:"ready"`
	Checks  []DoctorCheck `json:"checks"`
}

// Channel is the generic attention channel interface so future transports
// (e.g. Telegram, Slack) can plug in alongside macOS iMessage.
type Channel interface {
	Name() string
	Send(ctx context.Context, msg OutboundMessage) error
	Poll(ctx context.Context, sinceRowID int64) ([]InboundEvent, int64, error)
	Doctor(ctx context.Context) DoctorReport
}
