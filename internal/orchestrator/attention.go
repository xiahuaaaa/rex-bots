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

// AttentionEvent describes a boundary notification candidate routed through
// AttentionRouter (L2 Needs You coalescing and active-client silencing).
type AttentionEvent struct {
	ItemID        string
	DispatchID    string
	Kind          store.NeedsYouKind
	Summary       string
	BoundaryChars int
	Immediate     bool // true for interactive permission requests that must not delay
	OccurredAt    time.Time
}

// AttentionDigest is emitted once per coalescing window (60s by default) or
// immediately for interactive permission prompts.
type AttentionDigest struct {
	Events         []AttentionEvent
	Status         StatusSnapshot
	ClientActive   bool
	ShouldPushIM   bool
	TotalChars     int
	DispatchedAt   time.Time
}

// AttentionSink receives coalesced AttentionDigest callbacks (e.g., for Phase 1
// IM notifications or test assertions).
type AttentionSink func(ctx context.Context, digest AttentionDigest)

// AttentionRouter implements DESIGN.md §2.3 & §3.5:
//   - Always projects current aggregate state to RexController.UpdateStatus;
//   - Coalesces non-urgent L2 turn-boundary notifications over a configurable
//     window (default 60s) to minimize human context switches;
//   - Checks RexController.AnyClientActive so IM push stays silent whenever any
//     local or Rex Remote desktop client is active.
type AttentionRouter struct {
	window time.Duration
	rex    RexController
	sink   AttentionSink

	mu      sync.Mutex
	pending []AttentionEvent
	last    StatusSnapshot
	timer   *time.Timer
	closed  bool
}

// NewAttentionRouter creates an AttentionRouter. If window <= 0 it defaults to 60s.
func NewAttentionRouter(window time.Duration, rex RexController, sink AttentionSink) *AttentionRouter {
	if window <= 0 {
		window = 60 * time.Second
	}
	return &AttentionRouter{
		window: window,
		rex:    rex,
		sink:   sink,
	}
}

// NotifyStatus updates Rex status projection immediately without queuing an L2 alert.
func (r *AttentionRouter) NotifyStatus(ctx context.Context, snap StatusSnapshot) {
	if r == nil {
		return
	}
	if r.rex != nil {
		snap.AnyClientLive = r.rex.AnyClientActive(ctx)
		_ = r.rex.UpdateStatus(ctx, snap)
	}
	r.mu.Lock()
	r.last = snap
	r.mu.Unlock()
}

// Route records an L2 attention event, immediately updates Rex status, and
// either flushes immediately (for interactive permission prompts) or schedules
// a coalesced flush at the end of the turn-boundary window.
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

	if r.rex != nil {
		snap.AnyClientLive = r.rex.AnyClientActive(ctx)
		_ = r.rex.UpdateStatus(ctx, snap)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.last = snap
	r.pending = append(r.pending, ev)

	if ev.Immediate {
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		digest := r.takeDigestLocked(snap)
		r.mu.Unlock()
		r.emit(ctx, digest)
		return
	}

	if r.timer == nil {
		r.timer = time.AfterFunc(r.window, func() {
			r.Flush(context.Background())
		})
	}
	r.mu.Unlock()
}

// Flush drains any coalesced pending events and emits them as one AttentionDigest.
func (r *AttentionRouter) Flush(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	if len(r.pending) == 0 {
		r.mu.Unlock()
		return
	}
	snap := r.last
	digest := r.takeDigestLocked(snap)
	r.mu.Unlock()

	if r.rex != nil {
		digest.ClientActive = r.rex.AnyClientActive(ctx)
		digest.ShouldPushIM = !digest.ClientActive
	}
	r.emit(ctx, digest)
}

// Close cancels pending flush timers and prevents further emissions.
func (r *AttentionRouter) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.pending = nil
	r.mu.Unlock()
}

func (r *AttentionRouter) takeDigestLocked(snap StatusSnapshot) AttentionDigest {
	events := r.pending
	r.pending = nil
	totalChars := 0
	for _, e := range events {
		totalChars += e.BoundaryChars
	}
	return AttentionDigest{
		Events:       events,
		Status:       snap,
		ClientActive: snap.AnyClientLive,
		ShouldPushIM: !snap.AnyClientLive,
		TotalChars:   totalChars,
		DispatchedAt: time.Now().UTC(),
	}
}

func (r *AttentionRouter) emit(ctx context.Context, digest AttentionDigest) {
	if r.sink != nil && len(digest.Events) > 0 {
		r.sink(ctx, digest)
	}
}
