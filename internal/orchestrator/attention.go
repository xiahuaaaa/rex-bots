package orchestrator

import (
	"context"
	"strings"
	"sync"
	"time"

	"rex-bots/internal/store"
)

// StatusSnapshot summarizes aggregate runtime state for Rex OSC 7501 status projection.
type StatusSnapshot struct {
	ActiveWorkers  int
	NeedsYouCount  int
	FirstNeedsKind store.NeedsYouKind
	FirstNeedsText string
	AnyClientLive  bool
}

// StepInOutcome captures the Rex block launched when a human steps into a dispatch.
type StepInOutcome struct {
	SessionID string
	WindowID  string
	BlockID   string
}

// LeafOutcome captures the verdict returned by `leaf review --wait` or `leaf plan --wait`.
type LeafOutcome struct {
	Verdict  string
	Comments string
}

// RexController decouples the orchestrator from concrete RexBridge / OSC 7501
// implementations so unit tests and headless deployments can swap or omit Rex.
type RexController interface {
	StepInAgy(ctx context.Context, conversationID, worktreePath string) (StepInOutcome, error)
	OpenLeafReview(ctx context.Context, worktreePath, baseRef string) (LeafOutcome, error)
	OpenLeafPlan(ctx context.Context, planPath string) (LeafOutcome, error)
	UpdateStatus(ctx context.Context, snap StatusSnapshot) error
	AnyClientActive(ctx context.Context) bool
}

// RexStepInCommandController is an optional extension interface that RexController
// implementations can satisfy to launch arbitrary harness-specific interactive
// takeover commands (from adapter.InteractiveCommand) instead of hardcoding agy.
type RexStepInCommandController interface {
	StepInCommand(ctx context.Context, harnessName, conversationID, worktreePath string, command []string) (StepInOutcome, error)
}

// AttentionEvent describes a boundary notification candidate routed through
// AttentionRouter (L0 silent persistence, L1 desktop stream, L2 away-from-desk push).
type AttentionEvent struct {
	ItemID        string
	DispatchID    string
	PermissionID  string
	Kind          store.NeedsYouKind
	Tier          store.OutboxTier // optional; defaults to L2 when away-from-desk or L1 when active
	Summary       string
	BoundaryChars int
	Immediate     bool // true for interactive permission requests
	OccurredAt    time.Time
}

// AttentionDigest is emitted when transactional attention events are recorded.
type AttentionDigest struct {
	Events       []AttentionEvent
	Status       StatusSnapshot
	ClientActive bool
	ShouldPushIM bool
	TotalChars   int
	DispatchedAt time.Time
}

// AttentionSink receives attention digests synchronously after transactional
// persistence (e.g., for test assertions or custom hooks).
type AttentionSink func(ctx context.Context, digest AttentionDigest)

// RexIdleChecker is an optional extension interface that RexController
// implementations can satisfy to support configurable idle thresholds (e.g. 10m).
type RexIdleChecker interface {
	AnyClientActiveWithin(ctx context.Context, window time.Duration) bool
}

// AttentionRouter implements stateless, SQLite-backed attention projection:
//   - Zero in-memory event buffers and zero time.AfterFunc timers (crash-safe);
//   - Always projects current aggregate state to RexController.UpdateStatus;
//   - Checks RexController active status (default 10m idle threshold) so L2 IM
//     push stays silent whenever any local or Rex Remote desktop client is active;
//   - Persists every routed event transactionally into SQLite `channel_outbox`
//     (when a Store is attached) and invokes sink synchronously.
type AttentionRouter struct {
	window        time.Duration
	idleThreshold time.Duration
	rex           RexController
	sink          AttentionSink

	mu     sync.Mutex
	last   StatusSnapshot
	closed bool
}

// NewAttentionRouter creates an AttentionRouter with default 10-minute idle threshold.
func NewAttentionRouter(window time.Duration, rex RexController, sink AttentionSink) *AttentionRouter {
	return NewAttentionRouterWithIdle(window, DefaultIdlePushWindow, rex, sink)
}

// NewAttentionRouterWithIdle creates an AttentionRouter with explicit idleThreshold.
func NewAttentionRouterWithIdle(window, idleThreshold time.Duration, rex RexController, sink AttentionSink) *AttentionRouter {
	if window <= 0 {
		window = 60 * time.Second
	}
	if idleThreshold <= 0 {
		idleThreshold = DefaultIdlePushWindow
	}
	return &AttentionRouter{
		window:        window,
		idleThreshold: idleThreshold,
		rex:           rex,
		sink:          sink,
	}
}

func (r *AttentionRouter) isClientActive(ctx context.Context) bool {
	if r == nil || r.rex == nil {
		return false
	}
	if checker, ok := r.rex.(RexIdleChecker); ok {
		return checker.AnyClientActiveWithin(ctx, r.idleThreshold)
	}
	return r.rex.AnyClientActive(ctx)
}

// NotifyStatus updates Rex status projection immediately without recording an alert.
func (r *AttentionRouter) NotifyStatus(ctx context.Context, snap StatusSnapshot) {
	if r == nil {
		return
	}
	if r.rex != nil {
		snap.AnyClientLive = r.isClientActive(ctx)
		_ = r.rex.UpdateStatus(ctx, snap)
	}
	r.mu.Lock()
	r.last = snap
	r.mu.Unlock()
}

// Route evaluates desktop activity, projects status to Rex immediately, and
// synchronously hands the event to the transactional outbox sink without any
// in-memory queue or timer so a daemon crash never loses pending alerts.
func (r *AttentionRouter) Route(ctx context.Context, ev AttentionEvent, snap StatusSnapshot) {
	if r == nil {
		return
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	}
	if ev.BoundaryChars <= 0 {
		ev.BoundaryChars = len([]rune(strings.TrimSpace(ev.Summary)))
	}

	clientActive := r.isClientActive(ctx)
	if r.rex != nil {
		snap.AnyClientLive = clientActive
		_ = r.rex.UpdateStatus(ctx, snap)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.last = snap
	r.mu.Unlock()

	shouldPush := !clientActive
	if ev.Tier == store.OutboxTierL0 || ev.Tier == store.OutboxTierL1 {
		shouldPush = false
	}

	digest := AttentionDigest{
		Events:       []AttentionEvent{ev},
		Status:       snap,
		ClientActive: clientActive,
		ShouldPushIM: shouldPush,
		TotalChars:   ev.BoundaryChars,
		DispatchedAt: ev.OccurredAt,
	}
	if r.sink != nil {
		r.sink(ctx, digest)
	}
}

// Flush is retained as a no-op compatibility hook now that AttentionRouter is
// backed by SQLite transactional outbox instead of in-memory timers.
func (r *AttentionRouter) Flush(_ context.Context) {}

// Close prevents further emissions on shutdown.
func (r *AttentionRouter) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}
