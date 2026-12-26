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

	// DefaultWorkerModel / DefaultReviewerModel / DefaultThoughtLevel define
	// the default dispatch routing when --model / --thought are omitted.
	DefaultWorkerModel       = "gemini-4-neon"
	DefaultReviewerModel     = "gemini-4-neon"
	DefaultThoughtLevel      = store.ThoughtLevelMedium
	DefaultAutoReviewModel   = "gemini-helium"
	DefaultAutoReviewThought = store.ThoughtLevelLow
	DefaultMaxAutoReworks    = 2
	MaxReviewRetries         = 2
	DefaultCronDriftThreshold = 5 * time.Minute
	DefaultIdlePushWindow    = 10 * time.Minute

	// DefaultWorkingStateTokens is the Bunny token budget for working_state injection.
	DefaultWorkingStateTokens = store.DefaultWorkingStateBudgetTokens

	// DefaultCoalesceWindow is the 60s turn-boundary coalescing window.
	DefaultCoalesceWindow = 60 * time.Second

	// DefaultTriageTimeout escalates stalled triage after 10 minutes.
	DefaultTriageTimeout = 10 * time.Minute

	// DefaultChiefInboxBatchWindow coalesces bursty chief_inbox events into a single wakeup.
	DefaultChiefInboxBatchWindow = 2 * time.Second

	// DefaultChiefInboxMaxWakeupsPerMin caps Chief PTY wakeups per sliding minute.
	DefaultChiefInboxMaxWakeupsPerMin = 4

	// DefaultChiefInboxLeaseTTL is the default lease window when claiming chief_inbox rows.
	DefaultChiefInboxLeaseTTL = 30 * time.Second
)

// Config configures the Orchestrator.
type Config struct {
	Paths                      *config.Paths
	Store                      *store.Store
	Worktrees                  *worktree.Manager
	Harness                    harness.HarnessAdapter
	HarnessRegistry            *harness.Registry
	Hub                        *ipc.EventHub
	Rex                        RexController
	AttentionSink              AttentionSink
	ChiefDeliverer             ChiefDeliverer
	RuleMatcher                PermissionRuleMatcher
	QuotaProvider              QuotaProvider
	QuotaLowThresholdPct       int           // default 20
	QuotaCooldown              time.Duration // default 5m
	DefaultWorkspaceMode       string        // default "auto" (auto | direct | worktree)
	ChiefInboxBatchWindow      time.Duration // default 2s (tests may pass a shorter window)
	ChiefInboxMaxWakeupsPerMin int           // default 4
	ChiefInboxLeaseTTL         time.Duration // default 30s
	ChiefInboxOwner            string        // lease owner id (default "daemon-<pid>")
	TranscriptRoots            []string      // optional extra whitelisted transcript roots (for tests)
	Channel                    OutboundChannel
	ChannelRecipient           string
	IdleThreshold              time.Duration
	StitchLoopBaseURL          string
	WatchAdapters              []WatchAdapter
	GuardBinaryPath            string // Optional path to rex-bots binary for PreToolUse hook scripts.
	SharedIgnoredDirs          []string
	MaxSlots                   int
	MaxWeight                  int // default MaxSlots * 2 (readonly=1, reviewer=1, worker=2)
	MaxTriageAttempts          int
	MaxAutoReworks             int
	MaxReviewRetries           int
	CronDriftThreshold         time.Duration
	RetentionConfig            store.RetentionConfig
	TriageTimeout              time.Duration
	CoalesceWindow             time.Duration
	DefaultWorkerModel         string
	DefaultReviewModel         string
	DefaultThoughtLevel        store.ThoughtLevel
	AutoReviewModel            string
	AutoReviewThought          store.ThoughtLevel
	AutoReviewEnabled          *bool // nil defaults to true
	WorkingStateBudget         int
	BackgroundLoops            bool // when true, starts background chief-inbox / watch / cron / outbox ticker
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
	harnessRegistry   *harness.Registry
	hub               *ipc.EventHub
	rex               RexController
	attention         *AttentionRouter
	chiefDeliverer    ChiefDeliverer
	ruleMatcher       PermissionRuleMatcher
	quotaProvider     QuotaProvider
	channel           OutboundChannel
	channelRecipient  string
	watchAdapters     map[store.WatchKind]WatchAdapter
	prCreator         func(ctx context.Context, workDir, branch, title, body, base string, draft bool) (string, error)
	guardBinaryPath   string
	sharedIgnoredDirs []string

	maxSlots                   int
	maxWeight                  int
	maxTriageAttempts          int
	maxAutoReworks             int
	maxReviewRetries           int
	cronDriftThreshold         time.Duration
	retentionConfig            store.RetentionConfig
	triageTimeout              time.Duration
	quotaLowThresholdPct       int
	quotaCooldown              time.Duration
	defaultWorkspaceMode       string
	chiefInboxBatchWindow      time.Duration
	chiefInboxMaxWakeupsPerMin int
	chiefInboxLeaseTTL         time.Duration
	chiefInboxOwner            string
	transcriptRoots            []string
	defaultWorkerModel         string
	defaultReviewModel         string
	defaultThoughtLevel        store.ThoughtLevel
	autoReviewModel            string
	autoReviewThought          store.ThoughtLevel
	autoReviewEnabled          bool
	workingStateBudget         int

	baseCtx     context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	chiefWakeCh chan struct{}
	scheduler   *SessionScheduler

	mu                     sync.Mutex
	closed                 bool
	active                 map[string]*activeDispatch // dispatchID -> active handle
	permWait               map[string]*permWaiter     // permissionID -> waiter
	triageAt               map[string]time.Time       // dispatchID -> first triage timestamp
	autoReworks            map[string]int             // worker dispatchID -> automated review-triggered rework count
	steppingIn             map[string]struct{}        // dispatchIDs currently executing Step-in handoff
	reworkPrompt           map[string]string          // queued rework feedback keyed by dispatchID
	pausedAutoReviews      map[string]struct{}        // worker dispatchIDs whose auto-review was paused due to low quota
	lastQuotaResetsAt      time.Time
	lastForcedResetAt      time.Time
	chiefInboxLastEnqueued time.Time
	chiefWakeTimes         []time.Time
	chiefFlushTimer        *time.Timer
	progress               *progressTracker // isolated progressMu-guarded ring buffer
	waitSubsMu             sync.Mutex
	waitSubs               map[chan struct{}]struct{} // wakes DispatchWait callers on dispatch state changes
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
	maxWeight := cfg.MaxWeight
	if maxWeight <= 0 {
		maxWeight = cfg.MaxSlots * 2
	}
	if cfg.MaxTriageAttempts <= 0 {
		cfg.MaxTriageAttempts = DefaultMaxTriageAttempts
	}
	if cfg.MaxAutoReworks <= 0 {
		cfg.MaxAutoReworks = DefaultMaxAutoReworks
	}
	if cfg.MaxReviewRetries <= 0 {
		cfg.MaxReviewRetries = MaxReviewRetries
	}
	if cfg.CronDriftThreshold <= 0 {
		cfg.CronDriftThreshold = DefaultCronDriftThreshold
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
	if cfg.DefaultThoughtLevel == "" {
		cfg.DefaultThoughtLevel = DefaultThoughtLevel
	}
	if !cfg.DefaultThoughtLevel.Valid() {
		return nil, fmt.Errorf("%w: invalid default thought_level %q", store.ErrInvalidInput, cfg.DefaultThoughtLevel)
	}
	if strings.TrimSpace(cfg.AutoReviewModel) == "" {
		cfg.AutoReviewModel = DefaultAutoReviewModel
	}
	if cfg.AutoReviewThought == "" {
		cfg.AutoReviewThought = DefaultAutoReviewThought
	}
	if !cfg.AutoReviewThought.Valid() {
		return nil, fmt.Errorf("%w: invalid auto_review thought_level %q", store.ErrInvalidInput, cfg.AutoReviewThought)
	}
	autoRevEnabled := true
	if cfg.AutoReviewEnabled != nil {
		autoRevEnabled = *cfg.AutoReviewEnabled
	}
	if cfg.WorkingStateBudget <= 0 {
		cfg.WorkingStateBudget = DefaultWorkingStateTokens
	}
	if cfg.QuotaLowThresholdPct <= 0 {
		cfg.QuotaLowThresholdPct = DefaultQuotaLowThresholdPct
	}
	if cfg.QuotaCooldown <= 0 {
		cfg.QuotaCooldown = DefaultQuotaCooldown
	}
	defaultWSMode := strings.ToLower(strings.TrimSpace(cfg.DefaultWorkspaceMode))
	if defaultWSMode == "" {
		defaultWSMode = store.WorkspaceModeAuto
	}
	if !store.ValidWorkspaceMode(defaultWSMode) {
		return nil, fmt.Errorf("%w: invalid default_workspace_mode %q", store.ErrInvalidInput, cfg.DefaultWorkspaceMode)
	}
	batchWin := cfg.ChiefInboxBatchWindow
	if batchWin == 0 {
		batchWin = DefaultChiefInboxBatchWindow
	}
	if batchWin < 0 {
		batchWin = 0
	}
	maxWakeups := cfg.ChiefInboxMaxWakeupsPerMin
	if maxWakeups <= 0 {
		maxWakeups = DefaultChiefInboxMaxWakeupsPerMin
	}
	leaseTTL := cfg.ChiefInboxLeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = DefaultChiefInboxLeaseTTL
	}
	inboxOwner := strings.TrimSpace(cfg.ChiefInboxOwner)
	if inboxOwner == "" {
		inboxOwner = fmt.Sprintf("daemon-%d", os.Getpid())
	}

	adapters := map[store.WatchKind]WatchAdapter{
		store.WatchKindStitchLoop: &StitchLoopAdapter{BaseURL: cfg.StitchLoopBaseURL},
		store.WatchKindGitHubPR:   &GitHubPRAdapter{},
	}
	for _, a := range cfg.WatchAdapters {
		if a != nil {
			adapters[a.Kind()] = a
		}
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	o := &Orchestrator{
		paths:               cfg.Paths,
		store:               cfg.Store,
		worktrees:           cfg.Worktrees,
		harness:             cfg.Harness,
		harnessRegistry:     cfg.HarnessRegistry,
		hub:                 cfg.Hub,
		rex:                 cfg.Rex,
		chiefDeliverer:             cfg.ChiefDeliverer,
		ruleMatcher:                cfg.RuleMatcher,
		quotaProvider:              cfg.QuotaProvider,
		channel:                    cfg.Channel,
		channelRecipient:           strings.TrimSpace(cfg.ChannelRecipient),
		watchAdapters:              adapters,
		guardBinaryPath:            strings.TrimSpace(cfg.GuardBinaryPath),
		sharedIgnoredDirs:          append([]string(nil), cfg.SharedIgnoredDirs...),
		maxSlots:                   cfg.MaxSlots,
		maxWeight:                  maxWeight,
		maxTriageAttempts:          cfg.MaxTriageAttempts,
		maxAutoReworks:             cfg.MaxAutoReworks,
		maxReviewRetries:           cfg.MaxReviewRetries,
		cronDriftThreshold:         cfg.CronDriftThreshold,
		retentionConfig:            cfg.RetentionConfig,
		triageTimeout:              cfg.TriageTimeout,
		quotaLowThresholdPct:       cfg.QuotaLowThresholdPct,
		quotaCooldown:              cfg.QuotaCooldown,
		defaultWorkspaceMode:       defaultWSMode,
		chiefInboxBatchWindow:      batchWin,
		chiefInboxMaxWakeupsPerMin: maxWakeups,
		chiefInboxLeaseTTL:         leaseTTL,
		chiefInboxOwner:            inboxOwner,
		transcriptRoots:            append([]string(nil), cfg.TranscriptRoots...),
		defaultWorkerModel:         cfg.DefaultWorkerModel,
		defaultReviewModel:         cfg.DefaultReviewModel,
		defaultThoughtLevel:        cfg.DefaultThoughtLevel,
		autoReviewModel:            cfg.AutoReviewModel,
		autoReviewThought:          cfg.AutoReviewThought,
		autoReviewEnabled:          autoRevEnabled,
		workingStateBudget:         cfg.WorkingStateBudget,
		baseCtx:                    baseCtx,
		cancel:                     cancel,
		chiefWakeCh:                make(chan struct{}, 1),
		scheduler:                  NewSessionScheduler(baseCtx),
		active:                     make(map[string]*activeDispatch),
		permWait:                   make(map[string]*permWaiter),
		triageAt:                   make(map[string]time.Time),
		autoReworks:                make(map[string]int),
		steppingIn:                 make(map[string]struct{}),
		reworkPrompt:               make(map[string]string),
		pausedAutoReviews:          make(map[string]struct{}),
		progress:            newProgressTracker(progressMaxRetainedDispatches, progressMaxEventsPerDispatch),
		waitSubs:            make(map[chan struct{}]struct{}),
	}

	userSink := cfg.AttentionSink
	combinedSink := func(sctx context.Context, d AttentionDigest) {
		o.enqueueOutboxFromDigest(sctx, d)
		if userSink != nil {
			userSink(sctx, d)
		}
	}
	o.attention = NewAttentionRouterWithIdle(cfg.CoalesceWindow, cfg.IdleThreshold, cfg.Rex, combinedSink)

	// Reclaim any expired chief_inbox leases left behind by a prior crashed daemon.
	_, _ = cfg.Store.ReclaimExpiredInboxLeases(context.Background(), time.Now().UTC())

	if cfg.BackgroundLoops {
		o.StartBackgroundLoops()
	}
	return o, nil
}

// StartBackgroundLoops starts periodic Chief inbox delivery, external watch
// polling, precheck cron execution, and channel outbox flushing.
func (o *Orchestrator) StartBackgroundLoops() {
	o.wg.Add(1)
	go o.backgroundLoop()
}

func (o *Orchestrator) backgroundLoop() {
	defer o.wg.Done()
	chiefTick := time.NewTicker(5 * time.Second)
	pollTick := time.NewTicker(15 * time.Second)
	retentionTick := time.NewTicker(DefaultRetentionInterval)
	defer chiefTick.Stop()
	defer pollTick.Stop()
	defer retentionTick.Stop()

	for {
		select {
		case <-o.baseCtx.Done():
			return
		case <-o.chiefWakeCh:
			_, _ = o.FlushChiefInbox(o.baseCtx)
		case <-chiefTick.C:
			_, _ = o.FlushChiefInbox(o.baseCtx)
			_, _ = o.FlushChannelOutbox(o.baseCtx)
		case <-pollTick.C:
			_ = o.CheckQuotaWatchdog(o.baseCtx)
			_ = o.PollDueWatches(o.baseCtx)
			_ = o.RunDueCronJobs(o.baseCtx)
			_, _ = o.IndexWhitelistedTranscripts(o.baseCtx)
		case <-retentionTick.C:
			_, _ = o.RunStorageRetention(o.baseCtx)
		}
	}
}

// ReconcileOnStartup invokes store startup self-healing for orphaned dispatches,
// zombie working items, and expired chief_inbox leases, returning the reconciliation summary.
func (o *Orchestrator) ReconcileOnStartup(ctx context.Context) (store.ReconcileReport, error) {
	_, _ = o.store.ReclaimExpiredInboxLeases(ctx, time.Now().UTC())
	rep, err := o.store.ReconcileStaleWorkingItems(ctx)
	if err != nil {
		return rep, err
	}
	if rep.RecoveredWorkingItems > 0 {
		o.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
			DedupeKey: fmt.Sprintf("reconcile:%d", time.Now().UTC().Unix()/60),
			Kind:      "startup_reconcile",
			Summary:   fmt.Sprintf("Recovered %d stale working item(s) on daemon startup", rep.RecoveredWorkingItems),
		})
		o.refreshRexStatus(ctx)
	}
	return rep, nil
}

// IPCService exposes the Orchestrator as a bundled ipc.Service.
// Chief is intentionally left nil in Phase 0 (L2) so chief.prompt / chief.stream
// return CodeNotImplemented until Phase 2 (L3) mounts an ACP Chief handler.
func (o *Orchestrator) IPCService() ipc.Service {
	return ipc.Service{
		Dashboard:  o,
		Delivery:   o,
		ChiefInbox: o,
		Outbox:     o,
		History:    o,
		Spaces:     o,
		State:      o,
		Items:      o,
		Dispatches: o,
		Watches:    o,
		Policy:     o,
		Cron:       o,
		Channels:   o,
		Chief:      nil,
	}
}

// Scheduler returns the per-session serial mailbox scheduler (for tests and L3 integration).
func (o *Orchestrator) Scheduler() *SessionScheduler {
	return o.scheduler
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
	if o.chiefFlushTimer != nil {
		o.chiefFlushTimer.Stop()
		o.chiefFlushTimer = nil
	}
	o.mu.Unlock()

	o.attention.Close()
	o.cancel()
	if o.scheduler != nil {
		o.scheduler.Close()
	}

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
