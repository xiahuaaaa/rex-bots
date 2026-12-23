package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	chiefassets "rex-bots/assets/chief"
	"rex-bots/internal/config"
	"rex-bots/internal/harness"
	"rex-bots/internal/harness/agyacp"
	"rex-bots/internal/ipc"
	"rex-bots/internal/orchestrator"
	"rex-bots/internal/rexbridge"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

const defaultClientActiveWindow = 10 * time.Minute

type daemonOptions struct {
	NoObserver    bool
	DryRunRex     bool
	MaxSlots      int
	WorkerModel   string
	ReviewModel   string
	Harness       harness.HarnessAdapter
	ReadyCh       chan<- string // Optional signal carrying bound socket path (for tests).
}

func (a *app) cmdDaemon(args []string) error {
	fs := newFlagSet("daemon", a.stderr)
	noObserver := fs.Bool("no-observer", false, "Do not launch background rex do --all Lua observer")
	dryRunRex := fs.Bool("dry-run-rex", false, "Use dry-run mode for RexBridge (never invokes external rex/leaf CLI)")
	maxSlots := fs.Int("max-slots", orchestrator.DefaultMaxSlots, "Maximum concurrent active code worktree slots")
	workerModel := fs.String("worker-model", orchestrator.DefaultWorkerModel, "Default worker base model ID")
	reviewModel := fs.String("review-model", orchestrator.DefaultReviewerModel, "Default independent reviewer base model ID")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return a.runDaemon(ctx, daemonOptions{
		NoObserver:  *noObserver,
		DryRunRex:   *dryRunRex,
		MaxSlots:    *maxSlots,
		WorkerModel: strings.TrimSpace(*workerModel),
		ReviewModel: strings.TrimSpace(*reviewModel),
	})
}

func (a *app) runDaemon(ctx context.Context, opts daemonOptions) error {
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	if err := config.EnsureDir(paths.Home, config.DirPerm); err != nil {
		return err
	}
	if err := config.EnsureFileAtomic(paths.SoulMD, []byte(chiefassets.DefaultSoulMD()), config.FilePerm); err != nil {
		return err
	}
	if err := paths.Init(); err != nil {
		return err
	}

	sockPath, err := a.resolveSocketPath()
	if err != nil {
		return err
	}

	initCtx, initCancel := context.WithTimeout(ctx, 15*time.Second)
	st, err := store.Open(initCtx, paths.StateDB)
	initCancel()
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	wtMgr := worktree.NewManager(paths.Worktrees)
	adapter := opts.Harness
	if adapter == nil {
		adapter = agyacp.NewAdapter(agyacp.AdapterConfig{})
	}

	var observer *rexbridge.Observer
	var obsWG sync.WaitGroup
	obsCtx, obsCancel := context.WithCancel(ctx)
	defer func() {
		obsCancel()
		obsWG.Wait()
	}()

	if !opts.NoObserver && !opts.DryRunRex {
		observer = rexbridge.NewObserver(rexbridge.ObserverConfig{
			OnError: func(obsErr error) {
				fmt.Fprintf(a.stderr, "rex-bots daemon: rex observer: %v\n", obsErr)
			},
		})
		obsWG.Add(1)
		go func() {
			defer obsWG.Done()
			_ = observer.Run(obsCtx)
		}()
	}

	bridge := rexbridge.NewBridge(rexbridge.BridgeConfig{
		DryRun:   opts.DryRunRex,
		Observer: observer,
	})
	rexCtrl := &rexBridgeController{
		bridge:       bridge,
		observer:     observer,
		activeWindow: defaultClientActiveWindow,
		now:          a.currentTime,
	}

	hub := ipc.NewEventHub(128)
	orch, err := orchestrator.New(orchestrator.Config{
		Paths:              paths,
		Store:              st,
		Worktrees:          wtMgr,
		Harness:            adapter,
		Hub:                hub,
		Rex:                rexCtrl,
		GuardBinaryPath:    resolveDelegateBinary(a.executablePath()),
		MaxSlots:           opts.MaxSlots,
		DefaultWorkerModel: opts.WorkerModel,
		DefaultReviewModel: opts.ReviewModel,
	})
	if err != nil {
		return fmt.Errorf("init orchestrator: %w", err)
	}
	if err := orch.EnsureChiefHome(ctx); err != nil {
		return fmt.Errorf("prepare chief-home: %w", err)
	}

	srv, err := ipc.NewServer(sockPath, orch.IPCService(), hub)
	if err != nil {
		return fmt.Errorf("create ipc server: %w", err)
	}
	// Pass context.Background() to srv.Start so in-flight RPCs are drained cleanly
	// by srv.Shutdown(shutCtx) during SIGINT/SIGTERM instead of being aborted early.
	if err := srv.Start(context.Background()); err != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = orch.Shutdown(shutCtx)
		cancel()
		if errors.Is(err, ipc.ErrSocketInUse) {
			return fmt.Errorf("daemon already running on %s", sockPath)
		}
		return fmt.Errorf("start ipc server: %w", err)
	}

	pidStr := strconv.Itoa(os.Getpid()) + "\n"
	if err := config.WriteFileAtomic(paths.DaemonPID, []byte(pidStr), config.FilePerm); err != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(shutCtx)
		_ = orch.Shutdown(shutCtx)
		cancel()
		return fmt.Errorf("write daemon.pid: %w", err)
	}
	defer func() {
		_ = os.Remove(paths.DaemonPID)
	}()

	fmt.Fprintf(a.stdout, "rex-bots daemon listening on %s (pid=%d)\n", sockPath, os.Getpid())
	if opts.ReadyCh != nil {
		opts.ReadyCh <- sockPath
	}

	<-ctx.Done()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srvErr := srv.Shutdown(shutCtx)
	orchErr := orch.Shutdown(shutCtx)
	obsCancel()
	obsWG.Wait()

	if srvErr != nil && !errors.Is(srvErr, context.Canceled) {
		return srvErr
	}
	if orchErr != nil && !errors.Is(orchErr, context.Canceled) {
		return orchErr
	}
	return nil
}

// rexBridgeController bridges internal/rexbridge into orchestrator.RexController.
type rexBridgeController struct {
	bridge       *rexbridge.Bridge
	observer     *rexbridge.Observer
	emitter      *rexbridge.StatusEmitter
	activeWindow time.Duration
	now          func() time.Time
}

func (c *rexBridgeController) StepInAgy(ctx context.Context, conversationID, worktreePath string) (orchestrator.StepInOutcome, error) {
	res, err := c.bridge.StepInAgy(ctx, conversationID, worktreePath)
	if err != nil {
		return orchestrator.StepInOutcome{}, err
	}
	return orchestrator.StepInOutcome{
		SessionID: res.SessionID,
		WindowID:  res.WindowID,
		BlockID:   res.BlockID,
	}, nil
}

func (c *rexBridgeController) OpenLeafReview(ctx context.Context, worktreePath, baseRef string) (orchestrator.LeafOutcome, error) {
	v, err := c.bridge.OpenLeafReview(ctx, worktreePath, baseRef)
	if err != nil {
		return orchestrator.LeafOutcome{}, err
	}
	return leafVerdictToOutcome(v), nil
}

func (c *rexBridgeController) OpenLeafPlan(ctx context.Context, planPath string) (orchestrator.LeafOutcome, error) {
	v, err := c.bridge.OpenLeafPlan(ctx, planPath)
	if err != nil {
		return orchestrator.LeafOutcome{}, err
	}
	return leafVerdictToOutcome(v), nil
}

func (c *rexBridgeController) UpdateStatus(_ context.Context, snap orchestrator.StatusSnapshot) error {
	if c.emitter == nil {
		return nil
	}
	kind := rexbridge.OSCKindQuestion
	if snap.FirstNeedsKind == store.NeedsYouPermission {
		kind = rexbridge.OSCKindPermission
	}
	return c.emitter.EmitBoardStatus(rexbridge.BoardStatusSummary{
		RunningWorkers:     snap.ActiveWorkers,
		NeedsYouCount:      snap.NeedsYouCount,
		FirstNeedsYouKind:  kind,
		FirstNeedsYouTitle: snap.FirstNeedsText,
	})
}

func (c *rexBridgeController) AnyClientActive(_ context.Context) bool {
	if c.observer == nil {
		return false
	}
	now := time.Now().UTC()
	if c.now != nil {
		now = c.now().UTC()
	}
	return c.observer.Tracker().IsAnyClientActive(now, c.activeWindow)
}

func leafVerdictToOutcome(v rexbridge.LeafVerdict) orchestrator.LeafOutcome {
	comments := strings.Join(v.Comments, "\n")
	if comments == "" {
		comments = v.Summary
	}
	return orchestrator.LeafOutcome{
		Verdict:  string(v.Outcome),
		Comments: comments,
	}
}
