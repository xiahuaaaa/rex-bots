package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	chiefassets "rex-bots/assets/chief"
	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

const (
	// DefaultMaxSlots is the hard concurrent worker cap on Mac mini (DESIGN.md §3.3).
	DefaultMaxSlots = 4

	// DefaultMaxTriageAttempts is how many autonomous L1 triage failures occur
	// before escalating to L2 needs_you(triage_timeout).
	DefaultMaxTriageAttempts = 2

	// DefaultWorkerModel / DefaultReviewerModel match DESIGN.md asymmetric routing.
	DefaultWorkerModel   = "gemini-4-carbon"
	DefaultReviewerModel = "gemini-4-neon"

	// DefaultWorkingStateTokens is the Bunny token budget for working_state injection.
	DefaultWorkingStateTokens = store.DefaultWorkingStateBudgetTokens

	// DefaultCoalesceWindow is the 60s turn-boundary coalescing window.
	DefaultCoalesceWindow = 60 * time.Second

	// DefaultTriageTimeout escalates stalled triage after 10 minutes.
	DefaultTriageTimeout = 10 * time.Minute
)

// Config configures the Orchestrator.
type Config struct {
	Paths               *config.Paths
	Store               *store.Store
	Worktrees           *worktree.Manager
	Harness             harness.HarnessAdapter
	Hub                 *ipc.EventHub
	Rex                 RexController
	AttentionSink       AttentionSink
	GuardBinaryPath     string // Optional path to rex-bots binary for PreToolUse hook scripts.
	SharedIgnoredDirs   []string
	MaxSlots            int
	MaxTriageAttempts   int
	TriageTimeout       time.Duration
	CoalesceWindow      time.Duration
	DefaultWorkerModel  string
	DefaultReviewModel  string
	WorkingStateBudget  int
}

type activeDispatch struct {
	dispatchID string
	itemID     string
	spaceID    string
	role       store.DispatchRole

	mu      sync.Mutex
	handle  harness.SessionHandle
	cancel  context.CancelFunc
	lastMsg string
}

type permWaiter struct {
	permID     string
	dispatchID string
	itemID     string
	ch         chan string
}

// Orchestrator implements the core rex-bots Phase 0 state machine and fulfills
// all modular IPC service contracts defined in internal/ipc.
type Orchestrator struct {
	paths             *config.Paths
	store             *store.Store
	worktrees         *worktree.Manager
	harness           harness.HarnessAdapter
	hub               *ipc.EventHub
	rex               RexController
	attention         *AttentionRouter
	guardBinaryPath   string
	sharedIgnoredDirs []string

	maxSlots           int
	maxTriageAttempts  int
	triageTimeout      time.Duration
	defaultWorkerModel string
	defaultReviewModel string
	workingStateBudget int

	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu           sync.Mutex
	closed       bool
	active       map[string]*activeDispatch // dispatchID -> active handle
	permWait     map[string]*permWaiter     // permissionID -> waiter
	triageAt     map[string]time.Time       // dispatchID -> first triage timestamp
	steppingIn   map[string]struct{}        // dispatchIDs currently executing Step-in handoff
	reworkPrompt map[string]string          // queued rework feedback keyed by dispatchID
	waitSubsMu   sync.Mutex
	waitSubs     map[chan struct{}]struct{} // wakes DispatchWait callers on dispatch state changes
}

// New creates a new Orchestrator wired to the provided dependencies.
func New(cfg Config) (*Orchestrator, error) {
	if cfg.Paths == nil {
		return nil, fmt.Errorf("%w: paths is required", store.ErrInvalidInput)
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: store is required", store.ErrInvalidInput)
	}
	if cfg.Worktrees == nil {
		cfg.Worktrees = worktree.NewManager(cfg.Paths.Worktrees)
	}
	if cfg.Hub == nil {
		cfg.Hub = ipc.NewEventHub(128)
	}
	if cfg.MaxSlots <= 0 {
		cfg.MaxSlots = DefaultMaxSlots
	}
	if cfg.MaxTriageAttempts <= 0 {
		cfg.MaxTriageAttempts = DefaultMaxTriageAttempts
	}
	if cfg.TriageTimeout <= 0 {
		cfg.TriageTimeout = DefaultTriageTimeout
	}
	if cfg.CoalesceWindow <= 0 {
		cfg.CoalesceWindow = DefaultCoalesceWindow
	}
	if strings.TrimSpace(cfg.DefaultWorkerModel) == "" {
		cfg.DefaultWorkerModel = DefaultWorkerModel
	}
	if strings.TrimSpace(cfg.DefaultReviewModel) == "" {
		cfg.DefaultReviewModel = DefaultReviewerModel
	}
	if cfg.WorkingStateBudget <= 0 {
		cfg.WorkingStateBudget = DefaultWorkingStateTokens
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	return &Orchestrator{
		paths:              cfg.Paths,
		store:              cfg.Store,
		worktrees:          cfg.Worktrees,
		harness:            cfg.Harness,
		hub:                cfg.Hub,
		rex:                cfg.Rex,
		attention:          NewAttentionRouter(cfg.CoalesceWindow, cfg.Rex, cfg.AttentionSink),
		guardBinaryPath:    strings.TrimSpace(cfg.GuardBinaryPath),
		sharedIgnoredDirs:  append([]string(nil), cfg.SharedIgnoredDirs...),
		maxSlots:           cfg.MaxSlots,
		maxTriageAttempts:  cfg.MaxTriageAttempts,
		triageTimeout:      cfg.TriageTimeout,
		defaultWorkerModel: cfg.DefaultWorkerModel,
		defaultReviewModel: cfg.DefaultReviewModel,
		workingStateBudget: cfg.WorkingStateBudget,
		baseCtx:            baseCtx,
		cancel:             cancel,
		active:             make(map[string]*activeDispatch),
		permWait:           make(map[string]*permWaiter),
		triageAt:           make(map[string]time.Time),
		steppingIn:         make(map[string]struct{}),
		reworkPrompt:       make(map[string]string),
		waitSubs:           make(map[chan struct{}]struct{}),
	}, nil
}

// IPCService exposes the Orchestrator as a bundled ipc.Service.
// Chief is intentionally left nil in Phase 0 (L2) so chief.prompt / chief.stream
// return CodeNotImplemented until Phase 2 (L3) mounts an ACP Chief handler.
func (o *Orchestrator) IPCService() ipc.Service {
	return ipc.Service{
		Dashboard:  o,
		Spaces:     o,
		State:      o,
		Items:      o,
		Dispatches: o,
		Chief:      nil,
	}
}

// Hub returns the EventHub used for real-time event broadcasts.
func (o *Orchestrator) Hub() *ipc.EventHub {
	return o.hub
}

// Attention returns the AttentionRouter for diagnostics or manual flushing.
func (o *Orchestrator) Attention() *AttentionRouter {
	return o.attention
}

// EnsureChiefHome initializes chief-home/ with an isolated git repo (preventing
// agy from walking up into unrelated parent configs), GEMINI.md, SOUL.md, and
// chief-home/.agents/hooks.json + rexbots-chief-guard.sh.
func (o *Orchestrator) EnsureChiefHome(ctx context.Context) error {
	if err := o.paths.Init(); err != nil {
		return err
	}

	// Ensure isolated git repo inside chief-home/ without touching any parent directory.
	gitDir := filepath.Join(o.paths.ChiefHome, ".git")
	if _, err := os.Stat(gitDir); errors.Is(err, os.ErrNotExist) {
		cmd := exec.CommandContext(ctx, "git", "init", "--quiet", o.paths.ChiefHome)
		if out, initErr := cmd.CombinedOutput(); initErr != nil {
			return fmt.Errorf("orchestrator: init isolated chief-home git repo: %w (%s)", initErr, strings.TrimSpace(string(out)))
		}
	}

	// Seed SOUL.md if empty/default wasn't already customized.
	if err := config.EnsureFileAtomic(o.paths.SoulMD, []byte(chiefassets.DefaultSoulMD()), config.FilePerm); err != nil {
		return err
	}

	// Render chief-home/GEMINI.md.
	geminiMD := chiefassets.RenderGeminiMD(chiefassets.TemplateData{
		RexBotsHome: o.paths.Home,
		ChiefHome:   o.paths.ChiefHome,
		SpacesDir:   o.paths.SpacesDir,
		SoulPath:    o.paths.SoulMD,
		MemoryPath:  o.paths.MemoryMD,
		BinaryName:  "rex-bots",
	})
	if err := config.WriteFileAtomic(o.paths.ChiefGeminiMD(), []byte(geminiMD), config.FilePerm); err != nil {
		return err
	}

	// Render chief-home/.agents/hooks.json & rexbots-chief-guard.sh.
	hooksJSON, err := guard.RenderChiefHooksJSON("./rexbots-chief-guard.sh")
	if err != nil {
		return fmt.Errorf("orchestrator: render chief hooks.json: %w", err)
	}
	script := guard.RenderChiefGuardScript(guard.ChiefHookScriptConfig{
		BinaryPath:  o.guardBinaryPath,
		ChiefHome:   o.paths.ChiefHome,
		SpacesDir:   o.paths.SpacesDir,
		RexBotsHome: o.paths.Home,
	})
	scriptPath := filepath.Join(o.paths.ChiefAgentsDir(), "rexbots-chief-guard.sh")
	if err := config.WriteFileAtomic(scriptPath, []byte(script), 0o700); err != nil {
		return err
	}
	if err := config.WriteFileAtomic(o.paths.ChiefHooksJSON(), hooksJSON, config.FilePerm); err != nil {
		return err
	}
	return nil
}

// Shutdown cancels running dispatches, releases pending permission waiters,
// closes active ACP sessions, and waits for worker goroutines to exit.
func (o *Orchestrator) Shutdown(ctx context.Context) error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	handles := make([]*activeDispatch, 0, len(o.active))
	for _, ad := range o.active {
		handles = append(handles, ad)
	}
	waiters := make([]*permWaiter, 0, len(o.permWait))
	for id, w := range o.permWait {
		waiters = append(waiters, w)
		delete(o.permWait, id)
	}
	o.mu.Unlock()

	o.attention.Close()
	o.cancel()

	for _, w := range waiters {
		close(w.ch)
	}
	for _, ad := range handles {
		ad.mu.Lock()
		c := ad.cancel
		h := ad.handle
		ad.mu.Unlock()
		if c != nil {
			c()
		}
		if h != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = h.Close(closeCtx)
			closeCancel()
		}
	}

	done := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (o *Orchestrator) publishEvent(eventType string, payload any) {
	if o.hub != nil {
		_, _ = o.hub.Publish(eventType, payload)
	}
}

func (o *Orchestrator) notifyDispatchWaiters() {
	o.waitSubsMu.Lock()
	for ch := range o.waitSubs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	o.waitSubsMu.Unlock()
}

func (o *Orchestrator) registerWaitSignal() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	o.waitSubsMu.Lock()
	o.waitSubs[ch] = struct{}{}
	o.waitSubsMu.Unlock()
	return ch, func() {
		o.waitSubsMu.Lock()
		delete(o.waitSubs, ch)
		o.waitSubsMu.Unlock()
	}
}

func (o *Orchestrator) computeStatusSnapshot(ctx context.Context) StatusSnapshot {
	active, _ := o.store.CountActiveDispatches(ctx)
	needsItems, _ := o.store.ListItems(ctx, store.ListItemsFilter{
		Statuses:       []store.ItemStatus{store.ItemStatusNeedsYou},
		OnlyUnacted:    true,
		ExcludeSnoozed: true,
		Now:            time.Now().UTC(),
	})
	snap := StatusSnapshot{
		ActiveWorkers: active,
		NeedsYouCount: len(needsItems),
	}
	if len(needsItems) > 0 {
		snap.FirstNeedsKind = needsItems[0].NeedsYouKind
		snap.FirstNeedsText = needsItems[0].Title
	}
	return snap
}

func (o *Orchestrator) refreshRexStatus(ctx context.Context) {
	if o.attention == nil {
		return
	}
	o.attention.NotifyStatus(ctx, o.computeStatusSnapshot(ctx))
}
