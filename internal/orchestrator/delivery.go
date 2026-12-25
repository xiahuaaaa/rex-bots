package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
	"rex-bots/internal/worktree"
)

// --- Decoupled external interfaces (injected by cmd/rex-bots) ---

// ChiefDeliverer attempts atomic five-gate delivery of a wakeup summary to Chief's PTY.
// Return delivered=false (nil error) when Chief is busy/modal/typing so the message stays pending.
type ChiefDeliverer interface {
	DeliverToChiefIfIdle(ctx context.Context, text string) (delivered bool, reason string, err error)
}

// PermissionMatchInput captures the worker permission call being evaluated against rules.
type PermissionMatchInput struct {
	SpaceID        string
	DispatchID     string
	SpacePolicy    store.SpacePermissionPolicy
	HomeDir        string
	RexBotsHome    string
	WorktreeRoot   string
	ConversationID string
	ToolName       string
	ToolTitle      string
	ToolArgsJSON   string
}

// PermissionRuleCandidate describes a deterministic rule signature built for `[A] Allow similar`.
type PermissionRuleCandidate struct {
	Allowed   bool   // false if tool/command/path is in the hard never-allow-similar blacklist
	ToolClass string // read | write | command
	MatchKind string // path_prefix | exact_path | cmd_segment
	Pattern   string
	Signature string
	Reason    string
}

// PermissionRuleMatcher decouples orchestrator from concrete guard rule matching/signature logic.
type PermissionRuleMatcher interface {
	MatchRules(in PermissionMatchInput, rules []store.PermissionRule) (allowed bool, reason string)
	BuildCandidate(in PermissionMatchInput) PermissionRuleCandidate
}

// OutboundChannel abstracts P3 notification delivery (e.g. iMessage Self-chat).
type OutboundChannel interface {
	Name() string
	Enabled() bool
	Send(ctx context.Context, recipient, body string) (externalMsgID string, err error)
	HealthCheck(ctx context.Context) (healthy bool, detail string)
}

// OutboundChannelWithMeta is an optional extension of OutboundChannel that
// receives the full ChannelOutboxEntry (including OutboxID & Status) so channel
// adapters can enforce atomic PreSendGuard dismissal checks right before transport.
// When dismissed is true (nil error), FlushChannelOutbox skips the entry cleanly
// without recording retry attempts or marking it sent.
type OutboundChannelWithMeta interface {
	SendOutbox(ctx context.Context, entry store.ChannelOutboxEntry) (externalMsgID string, dismissed bool, err error)
}

// --- P0 Safe Delivery: ItemMerge (default ff_only) & ItemCreatePR ---

// ItemMerge implements ipc.DeliveryService.ItemMerge.
// It performs strict pre-flight checks on the main repository (must be clean,
// no uncommitted changes, target branch valid, worktree branch fast-forwardable
// under default ff_only strategy). On any dirty state or conflict, it fails
// closed and preserves the worktree untouched.
func (o *Orchestrator) ItemMerge(ctx context.Context, p ipc.ItemMergeParams) (*ipc.ItemMergeResult, error) {
	itemID := strings.TrimSpace(p.ItemID)
	if itemID == "" {
		return nil, fmt.Errorf("%w: item_id is required", store.ErrInvalidInput)
	}
	strategy := strings.ToLower(strings.TrimSpace(p.Strategy))
	if strategy == "" {
		strategy = "ff_only"
	}
	if strategy != "ff_only" {
		return nil, fmt.Errorf("%w: unsupported merge strategy %q (only ff_only is supported)", store.ErrInvalidInput, strategy)
	}

	it, err := o.store.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if it.ReviewLocked {
		return nil, fmt.Errorf("%w: item %s cannot be merged while review_locked", store.ErrReviewLocked, it.ID)
	}

	disp, err := o.findDeliverableDispatch(ctx, it.ID, p.DispatchID)
	if err != nil {
		return nil, err
	}
	if disp.WorkspaceMode == store.WorkspaceModeDirect || (disp.WorktreePath == "" && disp.BranchName == "") {
		return nil, fmt.Errorf("%w: direct workspace already on working tree, no worktree merge needed", store.ErrInvalidTransition)
	}
	if disp.RepoPath == "" || disp.BranchName == "" {
		return nil, fmt.Errorf("%w: dispatch %s has no repo_path or branch_name to merge", store.ErrInvalidTransition, disp.ID)
	}
	if disp.State != store.DispatchStateDone {
		return nil, fmt.Errorf("%w: dispatch %s must be done before merge (got %q)", store.ErrInvalidTransition, disp.ID, disp.State)
	}

	// 1. Pre-flight check: main repository working tree MUST be clean (fail-closed!).
	mainStatus, err := gitRunOutput(ctx, disp.RepoPath, "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("orchestrator: check main repo status: %w", err)
	}
	if strings.TrimSpace(mainStatus) != "" {
		return nil, fmt.Errorf("%w: main repository %s has uncommitted changes; commit or stash before merging (worktree preserved)", store.ErrConflict, disp.RepoPath)
	}

	// 2. If worktree still exists and has uncommitted changes, refuse to silently drop them.
	if disp.WorktreePath != "" {
		if info, sErr := os.Stat(disp.WorktreePath); sErr == nil && info.IsDir() {
			wtStatus, wtErr := worktree.StatusPorcelain(ctx, disp.WorktreePath)
			if wtErr == nil && strings.TrimSpace(wtStatus) != "" {
				return nil, fmt.Errorf("%w: worktree %s has uncommitted changes; commit them in worktree before merge", store.ErrConflict, disp.WorktreePath)
			}
		}
	}

	// 3. Determine current checked-out branch in main repository.
	targetBranch, err := gitRunOutput(ctx, disp.RepoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("orchestrator: resolve main repo branch: %w", err)
	}
	targetBranch = strings.TrimSpace(targetBranch)
	if targetBranch == "" || targetBranch == "HEAD" {
		return nil, fmt.Errorf("%w: main repository %s is in detached HEAD state; refusing merge", store.ErrConflict, disp.RepoPath)
	}

	// 4. Verify fast-forward ancestor relationship before mutating main repo.
	if err := gitRunCheck(ctx, disp.RepoPath, "merge-base", "--is-ancestor", "HEAD", disp.BranchName); err != nil {
		return nil, fmt.Errorf("%w: branch %s cannot be fast-forward merged into %s (diverged/conflict); worktree preserved", store.ErrConflict, disp.BranchName, targetBranch)
	}

	// 5. Execute fast-forward merge in main repository.
	if _, err := gitRunOutput(ctx, disp.RepoPath, "merge", "--ff-only", disp.BranchName); err != nil {
		return nil, fmt.Errorf("%w: git merge --ff-only %s failed (worktree preserved): %v", store.ErrConflict, disp.BranchName, err)
	}
	mergeCommit, err := gitRunOutput(ctx, disp.RepoPath, "rev-parse", "HEAD")
	if err != nil {
		mergeCommit = ""
	}
	mergeCommit = strings.TrimSpace(mergeCommit)

	// 6. Clean up worktree and rexbots/* branch cleanly (enforcing managed-worktree safety check).
	cleaned := false
	if o.isSafeManagedWorktreePath(disp.WorktreePath, disp.RepoPath) {
		if rmErr := o.worktrees.Remove(ctx, worktree.RemoveSpec{
			RepoPath:     disp.RepoPath,
			WorktreePath: filepath.Clean(disp.WorktreePath),
			Branch:       disp.BranchName,
			DeleteBranch: strings.HasPrefix(disp.BranchName, worktree.BranchPrefix),
		}); rmErr == nil {
			cleaned = true
		}
	}

	// 7. Update item delivery_state=merged, merge_commit, and close item to done.
	doneStatus := store.ItemStatusDone
	deliv := store.DeliveryStateMerged
	acted := true
	updatedItem, err := o.store.UpdateItem(ctx, store.UpdateItemParams{
		ID:              it.ID,
		ExpectedVersion: it.Version,
		Status:          &doneStatus,
		DeliveryState:   &deliv,
		MergeCommit:     &mergeCommit,
		SeenActed:       &acted,
		ClearSnooze:     true,
		Actor:           store.ActorUser,
		EventNote:       fmt.Sprintf("merged %s into %s (%s)", disp.BranchName, targetBranch, shortCommit(mergeCommit)),
	})
	if err != nil {
		return nil, err
	}

	o.dismissOutboxForItem(ctx, updatedItem.ID, "user:merge")
	o.publishEvent(ipc.EventItemUpdated, updatedItem)
	o.refreshRexStatus(ctx)

	return &ipc.ItemMergeResult{
		Item:         updatedItem,
		DispatchID:   disp.ID,
		TargetBranch: targetBranch,
		SourceBranch: disp.BranchName,
		MergeCommit:  mergeCommit,
		CleanedUp:    cleaned,
	}, nil
}

// ItemCreatePR implements ipc.DeliveryService.ItemCreatePR.
// Pushes the worker branch to origin and opens a GitHub PR via `gh pr create`.
func (o *Orchestrator) ItemCreatePR(ctx context.Context, p ipc.ItemCreatePRParams) (*ipc.ItemCreatePRResult, error) {
	itemID := strings.TrimSpace(p.ItemID)
	if itemID == "" {
		return nil, fmt.Errorf("%w: item_id is required", store.ErrInvalidInput)
	}
	it, err := o.store.GetItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if it.ReviewLocked {
		return nil, fmt.Errorf("%w: item %s cannot open PR while review_locked", store.ErrReviewLocked, it.ID)
	}

	disp, err := o.findDeliverableDispatch(ctx, it.ID, p.DispatchID)
	if err != nil {
		return nil, err
	}
	if disp.RepoPath == "" || disp.BranchName == "" {
		return nil, fmt.Errorf("%w: dispatch %s has no repo_path or branch_name", store.ErrInvalidTransition, disp.ID)
	}

	workDir := disp.WorktreePath
	if workDir == "" {
		workDir = disp.RepoPath
	}

	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = it.Title
	}
	body := strings.TrimSpace(p.Body)
	if body == "" {
		body = fmt.Sprintf("Automated PR for item %s (`%s`).\n\n%s", it.ID, disp.ID, disp.FinalSummary)
	}

	var prURL string
	if o.prCreator != nil {
		prURL, err = o.prCreator(ctx, workDir, disp.BranchName, title, body, strings.TrimSpace(p.Base), p.Draft)
		if err != nil {
			return nil, err
		}
	} else {
		if _, err := gitRunOutput(ctx, workDir, "push", "-u", "origin", disp.BranchName); err != nil {
			return nil, fmt.Errorf("orchestrator: git push %s: %w", disp.BranchName, err)
		}
		ghArgs := []string{"pr", "create", "--head", disp.BranchName, "--title", title, "--body", body}
		if strings.TrimSpace(p.Base) != "" {
			ghArgs = append(ghArgs, "--base", strings.TrimSpace(p.Base))
		}
		if p.Draft {
			ghArgs = append(ghArgs, "--draft")
		}
		cmd := exec.CommandContext(ctx, "gh", ghArgs...)
		cmd.Dir = workDir
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("orchestrator: gh pr create failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
		prURL = strings.TrimSpace(stdout.String())
		// Pick last non-empty line in case gh prints hints before URL.
		for _, line := range strings.Split(prURL, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
				prURL = line
			}
		}
	}

	deliv := store.DeliveryStatePROpened
	acted := true
	updatedItem, err := o.store.UpdateItem(ctx, store.UpdateItemParams{
		ID:              it.ID,
		ExpectedVersion: it.Version,
		DeliveryState:   &deliv,
		PRURL:           &prURL,
		SeenActed:       &acted,
		Actor:           store.ActorUser,
		EventNote:       "opened PR " + prURL,
	})
	if err != nil {
		return nil, err
	}

	o.dismissOutboxForItem(ctx, updatedItem.ID, "user:merge")
	o.publishEvent(ipc.EventItemUpdated, updatedItem)
	o.refreshRexStatus(ctx)

	return &ipc.ItemCreatePRResult{
		Item:       updatedItem,
		DispatchID: disp.ID,
		Branch:     disp.BranchName,
		PRURL:      prURL,
	}, nil
}

func (o *Orchestrator) findDeliverableDispatch(ctx context.Context, itemID, explicitDispatchID string) (*store.Dispatch, error) {
	if strings.TrimSpace(explicitDispatchID) != "" {
		d, err := o.store.GetDispatch(ctx, strings.TrimSpace(explicitDispatchID))
		if err != nil {
			return nil, err
		}
		if d.ItemID != itemID {
			return nil, fmt.Errorf("%w: dispatch %s does not belong to item %s", store.ErrInvalidInput, d.ID, itemID)
		}
		return d, nil
	}
	list, err := o.store.ListDispatches(ctx, store.ListDispatchesFilter{
		ItemID: itemID,
		Role:   store.DispatchRoleWorker,
	})
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].State == store.DispatchStateDone && list[i].BranchName != "" {
			return &list[i], nil
		}
	}
	for i := range list {
		if list[i].State == store.DispatchStateDone && list[i].WorkspaceMode == store.WorkspaceModeDirect {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("%w: no completed worker dispatch with branch found for item %s", store.ErrNotFound, itemID)
}

// measureWorktreeDiff computes total code changes (committed on branch since baseRef +
// uncommitted working tree changes) in wtPath. Returns (diffStat, changedFiles).
func measureWorktreeDiff(ctx context.Context, wtPath, baseRef string) (string, int) {
	wtPath = strings.TrimSpace(wtPath)
	if wtPath == "" {
		return "", 0
	}
	info, err := os.Stat(wtPath)
	if err != nil || !info.IsDir() {
		return "", 0
	}
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// Check diff against baseRef (captures both committed changes on worker branch and unstaged edits).
	nameOut, err := gitRunOutput(cmdCtx, wtPath, "diff", "--name-only", ref)
	files := make(map[string]struct{})
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(nameOut), "\n") {
			if f := strings.TrimSpace(line); f != "" {
				files[f] = struct{}{}
			}
		}
	}
	// Also count untracked non-ignored files inside worktree.
	untrackedOut, uErr := gitRunOutput(cmdCtx, wtPath, "ls-files", "--others", "--exclude-standard")
	if uErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(untrackedOut), "\n") {
			if f := strings.TrimSpace(line); f != "" {
				files[f] = struct{}{}
			}
		}
	}
	if len(files) == 0 {
		return "", 0
	}

	shortStat, _ := gitRunOutput(cmdCtx, wtPath, "diff", "--shortstat", ref)
	shortStat = strings.TrimSpace(shortStat)
	if shortStat == "" {
		shortStat = fmt.Sprintf("%d file(s) changed", len(files))
	}
	return shortStat, len(files)
}

func gitRunOutput(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

func gitRunCheck(ctx context.Context, dir string, args ...string) error {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	return cmd.Run()
}

func shortCommit(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// --- P0 Chief Async Inbox Service & Delivery Loop ---

func (o *Orchestrator) ChiefInboxList(ctx context.Context, p ipc.ChiefInboxListParams) (*ipc.ChiefInboxListResult, error) {
	entries, err := o.store.ListChiefInbox(ctx, p.Status, p.Limit)
	if err != nil {
		return nil, err
	}
	return &ipc.ChiefInboxListResult{Entries: entries}, nil
}

func (o *Orchestrator) ChiefInboxAck(ctx context.Context, p ipc.ChiefInboxAckParams) (*ipc.OKResult, error) {
	if err := o.store.AckChiefInbox(ctx, p.ID); err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventChiefInboxUpdated, map[string]any{"acked_id": p.ID})
	return &ipc.OKResult{OK: true}, nil
}

func (o *Orchestrator) ChiefInboxWatermark(ctx context.Context, p ipc.ChiefInboxWatermarkParams) (*ipc.ChiefInboxWatermarkResult, error) {
	wm, expired, err := o.store.AdvanceInboxWatermark(ctx, p.Scope, p.UpToSeq)
	if err != nil {
		return nil, err
	}
	res := &ipc.ChiefInboxWatermarkResult{
		Scope:            wm.Scope,
		StopWatermarkSeq: wm.StopWatermarkSeq,
		ExpiredCount:     expired,
		UpdatedAt:        wm.UpdatedAt,
	}
	o.publishEvent(ipc.EventChiefInboxUpdated, res)
	return res, nil
}

func (o *Orchestrator) ChiefInboxDeadLetters(ctx context.Context, p ipc.ChiefInboxDeadLettersParams) (*ipc.ChiefInboxListResult, error) {
	entries, err := o.store.ListChiefInbox(ctx, store.ChiefInboxDeadLetter, p.Limit)
	if err != nil {
		return nil, err
	}
	return &ipc.ChiefInboxListResult{Entries: entries}, nil
}

func (o *Orchestrator) ChiefInboxRequeue(ctx context.Context, p ipc.ChiefInboxRequeueParams) (*store.ChiefInboxEntry, error) {
	entry, err := o.store.RequeueDeadLetterInbox(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventChiefInboxUpdated, entry)
	return entry, nil
}

// --- Transactional Outbox Sync Service ---

func (o *Orchestrator) OutboxSince(ctx context.Context, p ipc.OutboxSinceParams) (*ipc.OutboxSinceResult, error) {
	entries, headSeq, err := o.store.ListOutboxSince(ctx, p.SinceSeq, p.Tier, p.Limit)
	if err != nil {
		return nil, err
	}
	return &ipc.OutboxSinceResult{
		Entries: entries,
		HeadSeq: headSeq,
	}, nil
}

func (o *Orchestrator) dismissOutboxForPermission(ctx context.Context, permID, by string) {
	if n, headSeq, err := o.store.DismissPendingOutboxByPermission(ctx, permID, by); err == nil && n > 0 {
		o.publishEvent(ipc.EventOutboxUpdated, map[string]any{
			"action":        "dismissed",
			"permission_id": permID,
			"dismissed_by":  by,
			"count":         n,
			"outbox_seq":    headSeq,
		})
	}
}

func (o *Orchestrator) dismissOutboxForItem(ctx context.Context, itemID, by string) {
	if n, headSeq, err := o.store.DismissPendingOutboxByItem(ctx, itemID, by); err == nil && n > 0 {
		o.publishEvent(ipc.EventOutboxUpdated, map[string]any{
			"action":       "dismissed",
			"item_id":      itemID,
			"dismissed_by": by,
			"count":        n,
			"outbox_seq":   headSeq,
		})
	}
}

const chiefInboxPyramidMaxRunes = 450

func (o *Orchestrator) enqueueChiefInbox(ctx context.Context, p store.EnqueueChiefInboxParams) {
	entry, err := o.store.EnqueueChiefInbox(ctx, p)
	if err != nil {
		return
	}
	o.publishEvent(ipc.EventChiefInboxUpdated, entry)

	now := time.Now().UTC()
	o.mu.Lock()
	o.chiefInboxLastEnqueued = now
	win := o.chiefInboxBatchWindow
	if win > 0 && !o.closed {
		o.scheduleChiefFlushTimerLocked(win)
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()

	// No batching window configured: trigger wakeup check asynchronously.
	select {
	case o.chiefWakeCh <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) scheduleChiefFlushTimerLocked(delay time.Duration) {
	if o.closed {
		return
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if o.chiefFlushTimer != nil {
		o.chiefFlushTimer.Stop()
	}
	o.chiefFlushTimer = time.AfterFunc(delay, func() {
		select {
		case o.chiefWakeCh <- struct{}{}:
		default:
		}
	})
}

// FlushChiefInbox attempts one pass of lease-based coalesced five-gate delivery
// of pending chief_inbox entries via ChiefDeliverer, serialized on the "chief"
// session mailbox and enforcing:
//  1. 2-second batching window (configurable) so bursty updates coalesce into 1 wakeup;
//  2. Per-minute sliding wakeup rate limit (default 4/min);
//  3. Lease claim (reclaiming expired leases & expiring entries <= stop_watermark_seq);
//  4. Pyramid summary formatting strictly <= 450 runes;
//  5. Dead-letter transition once delivery errors reach max_attempts.
func (o *Orchestrator) FlushChiefInbox(ctx context.Context) (int, error) {
	if o.chiefDeliverer == nil {
		return 0, nil
	}
	var deliveredCount int
	run := func(runCtx context.Context) error {
		n, err := o.flushChiefInboxSerial(runCtx)
		deliveredCount = n
		return err
	}
	if o.scheduler != nil {
		err := o.scheduler.Do(ctx, "chief:inbox", run)
		return deliveredCount, err
	}
	err := run(ctx)
	return deliveredCount, err
}

func (o *Orchestrator) flushChiefInboxSerial(ctx context.Context) (int, error) {
	if o.chiefDeliverer == nil {
		return 0, nil
	}
	// Reclaim expired leases first so startup/periodic ticks see accurate pending rows.
	_, _ = o.store.ReclaimExpiredInboxLeases(ctx, time.Now().UTC())

	pending, err := o.store.ListChiefInbox(ctx, store.ChiefInboxPending, 50)
	if err != nil || len(pending) == 0 {
		return 0, err
	}

	now := time.Now().UTC()
	o.mu.Lock()
	lastEnq := o.chiefInboxLastEnqueued
	if lastEnq.IsZero() {
		for _, e := range pending {
			if e.CreatedAt.After(lastEnq) {
				lastEnq = e.CreatedAt
			}
		}
	}
	if o.chiefInboxBatchWindow > 0 && !lastEnq.IsZero() {
		if elapsed := now.Sub(lastEnq); elapsed < o.chiefInboxBatchWindow {
			o.scheduleChiefFlushTimerLocked(o.chiefInboxBatchWindow - elapsed)
			o.mu.Unlock()
			return 0, nil
		}
	}

	// Prune wakeups older than 1 minute and enforce per-minute wakeup cap.
	cutoff := now.Add(-time.Minute)
	kept := o.chiefWakeTimes[:0]
	for _, ts := range o.chiefWakeTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	o.chiefWakeTimes = kept
	if o.chiefInboxMaxWakeupsPerMin > 0 && len(o.chiefWakeTimes) >= o.chiefInboxMaxWakeupsPerMin {
		o.mu.Unlock()
		return 0, nil
	}
	o.mu.Unlock()

	claimed, err := o.store.ClaimPendingInbox(ctx, o.chiefInboxOwner, o.chiefInboxLeaseTTL, 50)
	if err != nil || len(claimed) == 0 {
		return 0, err
	}

	ids := make([]string, 0, len(claimed))
	for _, e := range claimed {
		ids = append(ids, e.ID)
	}
	payload := formatChiefInboxPyramid(claimed, chiefInboxPyramidMaxRunes)

	delivered, reason, err := o.chiefDeliverer.DeliverToChiefIfIdle(ctx, payload)
	if err != nil {
		dl, _ := o.store.FailClaimedInbox(ctx, o.chiefInboxOwner, ids, err.Error(), true)
		if dl > 0 {
			o.publishEvent(ipc.EventChiefInboxUpdated, map[string]any{"dead_lettered": dl})
		}
		return 0, err
	}
	if !delivered {
		// Benign Chief busy/modal backpressure: release lease back to pending without
		// exhausting max_attempts so busy Chief does not prematurely dead-letter alerts.
		_, _ = o.store.FailClaimedInbox(ctx, o.chiefInboxOwner, ids, reason, false)
		return 0, nil
	}

	o.mu.Lock()
	o.chiefWakeTimes = append(o.chiefWakeTimes, time.Now().UTC())
	o.mu.Unlock()

	if err := o.store.CompleteClaimedInbox(ctx, o.chiefInboxOwner, ids); err != nil {
		return 0, err
	}
	o.publishEvent(ipc.EventChiefInboxUpdated, map[string]any{"delivered": len(ids)})
	return len(ids), nil
}

func chiefInboxPriority(kind string) int {
	switch kind {
	case "permission_blocked", "review_blocked":
		return 0
	case "quota_paused", "review_needs_claim", "startup_reconcile":
		return 1
	case "review_passed", "review_rework", "machine_check_rework":
		return 2
	default:
		return 3
	}
}

// formatChiefInboxPyramid builds a top-down pyramid digest strictly bounded to
// maxRunes (450 runes): a concise counts headline followed by highest-priority
// bullets and an overflow tail when needed.
func formatChiefInboxPyramid(entries []store.ChiefInboxEntry, maxRunes int) string {
	if len(entries) == 0 || maxRunes <= 0 {
		return ""
	}
	ordered := append([]store.ChiefInboxEntry(nil), entries...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return chiefInboxPriority(ordered[i].Kind) < chiefInboxPriority(ordered[j].Kind)
	})

	var permCnt, revCnt, doneCnt, otherCnt int
	for _, e := range ordered {
		switch e.Kind {
		case "permission_blocked":
			permCnt++
		case "review_passed", "review_rework", "review_blocked", "review_needs_claim", "machine_check_rework":
			revCnt++
		case "dispatch_done":
			doneCnt++
		default:
			otherCnt++
		}
	}
	var tags []string
	if permCnt > 0 {
		tags = append(tags, fmt.Sprintf("%d perm", permCnt))
	}
	if revCnt > 0 {
		tags = append(tags, fmt.Sprintf("%d review", revCnt))
	}
	if doneCnt > 0 {
		tags = append(tags, fmt.Sprintf("%d done", doneCnt))
	}
	if otherCnt > 0 {
		tags = append(tags, fmt.Sprintf("%d other", otherCnt))
	}

	header := fmt.Sprintf("[rex-bots inbox: %d update(s)", len(ordered))
	if len(tags) > 0 {
		header += " · " + strings.Join(tags, ", ")
	}
	header += "]"
	if utf8.RuneCountInString(header) >= maxRunes {
		return store.TruncateRunes(header, maxRunes)
	}

	var b strings.Builder
	b.WriteString(header)
	usedRunes := utf8.RuneCountInString(header)

	for i, e := range ordered {
		remainingAfter := len(ordered) - (i + 1)
		reserve := 0
		if remainingAfter > 0 {
			reserve = utf8.RuneCountInString(fmt.Sprintf("\n... +%d more (chief-ctl inbox)", remainingAfter))
		}
		line := fmt.Sprintf("\n- [%s] %s", e.Kind, strings.TrimSpace(e.Summary))
		if e.ItemID != "" {
			line += fmt.Sprintf(" (%s)", e.ItemID)
		}
		lineRunes := utf8.RuneCountInString(line)
		if usedRunes+lineRunes+reserve <= maxRunes {
			b.WriteString(line)
			usedRunes += lineRunes
			continue
		}
		// Fit a truncated single line if meaningful space remains and no bullets added yet.
		avail := maxRunes - usedRunes - reserve
		if i == 0 && avail > 12 {
			shortLine := store.TruncateRunes(line, avail)
			b.WriteString(shortLine)
			usedRunes += utf8.RuneCountInString(shortLine)
			if remainingAfter > 0 {
				b.WriteString(fmt.Sprintf("\n... +%d more (chief-ctl inbox)", remainingAfter))
			}
			break
		}
		omitted := len(ordered) - i
		tail := fmt.Sprintf("\n... +%d more (chief-ctl inbox)", omitted)
		if usedRunes+utf8.RuneCountInString(tail) <= maxRunes {
			b.WriteString(tail)
		}
		break
	}
	return store.TruncateRunes(b.String(), maxRunes)
}

// --- P2 Permission Policy Service ---

func (o *Orchestrator) PolicyRuleList(ctx context.Context, p ipc.PolicyRuleListParams) (*ipc.PolicyRuleListResult, error) {
	rules, err := o.store.ListPermissionRules(ctx, store.ListPermissionRulesFilter{
		Scope:          p.Scope,
		SpaceID:        p.SpaceID,
		DispatchID:     p.DispatchID,
		IncludeRevoked: p.IncludeRevoked,
	})
	if err != nil {
		return nil, err
	}
	return &ipc.PolicyRuleListResult{Rules: rules}, nil
}

func (o *Orchestrator) PolicyRuleRevoke(ctx context.Context, p ipc.PolicyRuleRevokeParams) (*ipc.OKResult, error) {
	if err := o.store.RevokePermissionRule(ctx, p.ID); err != nil {
		return nil, err
	}
	return &ipc.OKResult{OK: true}, nil
}

func (o *Orchestrator) SpaceSetPolicy(ctx context.Context, p ipc.SpaceSetPolicyParams) (*store.Space, error) {
	sp, err := o.store.SetSpacePolicy(ctx, p.SpaceID, p.PermissionPolicy, p.AutoReviewDefault)
	if err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventSpaceUpdated, sp)
	return sp, nil
}

// --- P3 Channel Service & Outbox Delivery ---

func (o *Orchestrator) ChannelStatus(ctx context.Context, p ipc.ChannelStatusParams) (*ipc.ChannelStatusResult, error) {
	var out []ipc.ChannelStatusEntry
	filter := strings.TrimSpace(p.Channel)

	if o.channel != nil && (filter == "" || filter == o.channel.Name()) {
		healthy, detail := o.channel.HealthCheck(ctx)
		entry := ipc.ChannelStatusEntry{
			Channel: o.channel.Name(),
			Enabled: o.channel.Enabled(),
			Healthy: healthy,
			Detail:  detail,
		}
		if cs, err := o.store.GetChannelState(ctx, o.channel.Name()); err == nil {
			entry.Cursor = cs.Cursor
			entry.UpdatedAt = cs.UpdatedAt
		}
		if pending, err := o.store.CountPendingOutbox(ctx, o.channel.Name()); err == nil {
			entry.PendingOut = pending
		}
		out = append(out, entry)
	}
	return &ipc.ChannelStatusResult{Channels: out}, nil
}

func (o *Orchestrator) ChannelTest(ctx context.Context, p ipc.ChannelTestParams) (*ipc.ChannelTestResult, error) {
	if o.channel == nil {
		return &ipc.ChannelTestResult{OK: false, DryRun: p.DryRun, Detail: "no outbound channel configured"}, nil
	}
	if strings.TrimSpace(p.Channel) != "" && strings.TrimSpace(p.Channel) != o.channel.Name() {
		return nil, fmt.Errorf("%w: channel %q not configured", store.ErrNotFound, p.Channel)
	}
	healthy, detail := o.channel.HealthCheck(ctx)
	if p.DryRun {
		return &ipc.ChannelTestResult{OK: healthy, DryRun: true, Detail: detail}, nil
	}
	if !o.channel.Enabled() {
		return &ipc.ChannelTestResult{OK: false, DryRun: false, Detail: "channel disabled"}, nil
	}
	msg := strings.TrimSpace(p.Message)
	if msg == "" {
		msg = "[rex-bots] channel connectivity check"
	}
	extID, err := o.channel.Send(ctx, o.channelRecipient, msg)
	if err != nil {
		return &ipc.ChannelTestResult{OK: false, DryRun: false, Detail: err.Error()}, nil
	}
	return &ipc.ChannelTestResult{OK: true, DryRun: false, Detail: "sent: " + extID}, nil
}

// FlushChannelOutbox delivers due pending L2 outbox entries via the configured
// OutboundChannel in strictly ascending seq order, skipping any dismissed entries.
func (o *Orchestrator) FlushChannelOutbox(ctx context.Context) (int, error) {
	if o.channel == nil || !o.channel.Enabled() {
		return 0, nil
	}
	due, err := o.store.ListDueOutbox(ctx, o.channel.Name(), time.Now().UTC(), 10)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	sent := 0
	for _, entry := range due {
		// Re-verify right before external send so a concurrent cross-client dismissal wins.
		if st, sErr := o.store.GetOutboxStatus(ctx, entry.ID); sErr == nil && st != store.OutboxStatusPending {
			continue
		}
		recip := entry.Recipient
		if recip == "" {
			recip = o.channelRecipient
		}
		var (
			extID     string
			dismissed bool
			sErr      error
		)
		if mc, ok := o.channel.(OutboundChannelWithMeta); ok {
			sendEntry := entry
			sendEntry.Recipient = recip
			extID, dismissed, sErr = mc.SendOutbox(ctx, sendEntry)
		} else {
			extID, sErr = o.channel.Send(ctx, recip, entry.Body)
		}
		if dismissed && sErr == nil {
			continue
		}
		if sErr != nil {
			// Exponential backoff up to 5 attempts; afterwards mark failed.
			if entry.Attempts+1 >= 5 {
				_ = o.store.RecordOutboxRetry(ctx, entry.ID, sErr.Error(), nil)
			} else {
				backoff := time.Duration(1<<entry.Attempts) * 30 * time.Second
				next := time.Now().UTC().Add(backoff)
				_ = o.store.RecordOutboxRetry(ctx, entry.ID, sErr.Error(), &next)
			}
			continue
		}
		_ = o.store.MarkOutboxSent(ctx, entry.ID, extID)
		o.publishEvent(ipc.EventOutboxUpdated, map[string]any{
			"action":     "sent",
			"outbox_id":  entry.ID,
			"outbox_seq": entry.Seq,
		})
		sent++
	}
	return sent, nil
}

func (o *Orchestrator) enqueueOutboxFromDigest(ctx context.Context, d AttentionDigest) {
	if len(d.Events) == 0 {
		return
	}
	for _, ev := range d.Events {
		tier := ev.Tier
		if tier == "" {
			if d.ShouldPushIM {
				tier = store.OutboxTierL2
			} else {
				tier = store.OutboxTierL1
			}
		}

		channelName := "desktop"
		recipient := ""
		status := store.OutboxStatusSent
		if tier == store.OutboxTierL2 {
			if o.channel != nil && o.channel.Enabled() {
				channelName = o.channel.Name()
				recipient = o.channelRecipient
				status = store.OutboxStatusPending
			} else {
				channelName = "local_l2"
				status = store.OutboxStatusPending
			}
		} else if tier == store.OutboxTierL0 {
			channelName = "audit"
			status = store.OutboxStatusSent
		}

		body := fmt.Sprintf("[rex-bots] [%s] %s", ev.Kind, store.TruncateRunes(ev.Summary, 140))
		dedupeKey := fmt.Sprintf("outbox:%s:%s:%s:%s:%d",
			tier, ev.ItemID, ev.PermissionID, ev.Kind, ev.OccurredAt.UnixNano())
		entry, created, err := o.store.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
			Channel:      channelName,
			Tier:         tier,
			Kind:         string(ev.Kind),
			DedupeKey:    dedupeKey,
			Recipient:    recipient,
			ItemID:       ev.ItemID,
			DispatchID:   ev.DispatchID,
			PermissionID: ev.PermissionID,
			Body:         body,
			Status:       status,
		})
		if err != nil || !created || entry == nil {
			continue
		}
		o.publishEvent(ipc.EventOutboxUpdated, map[string]any{
			"action":     "enqueued",
			"tier":       entry.Tier,
			"outbox_id":  entry.ID,
			"item_id":    entry.ItemID,
			"outbox_seq": entry.Seq,
		})
		if tier == store.OutboxTierL2 && ev.Immediate && o.channel != nil && o.channel.Enabled() {
			_, _ = o.FlushChannelOutbox(ctx)
		}
	}
}

// Helper to resolve spaces/<slug>/reports or other paths safely.
var _ = filepath.Join
