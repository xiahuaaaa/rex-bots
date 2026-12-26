package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

// --- DashboardService (§3.4) ---

func (o *Orchestrator) SnapshotGet(ctx context.Context, p ipc.SnapshotParams) (*ipc.SnapshotResult, error) {
	spaces, err := o.store.ListSpaces(ctx, store.ListSpacesFilter{})
	if err != nil {
		return nil, err
	}
	items, err := o.store.ListItems(ctx, store.ListItemsFilter{SpaceID: p.SpaceID})
	if err != nil {
		return nil, err
	}
	dispatches, err := o.store.ListDispatches(ctx, store.ListDispatchesFilter{SpaceID: p.SpaceID})
	if err != nil {
		return nil, err
	}
	pendingPerms, err := o.store.ListPendingPermissions(ctx, store.ListPendingPermissionsFilter{
		Status: store.PermissionStatusPending,
	})
	if err != nil {
		return nil, err
	}
	if p.SpaceID != "" {
		itemSet := make(map[string]struct{}, len(items))
		for _, it := range items {
			itemSet[it.ID] = struct{}{}
		}
		filtered := make([]store.PendingPermission, 0, len(pendingPerms))
		for _, pp := range pendingPerms {
			if _, ok := itemSet[pp.ItemID]; ok {
				filtered = append(filtered, pp)
			}
		}
		pendingPerms = filtered
	}
	today, err := o.store.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	activeSlots, err := o.store.CountActiveDispatches(ctx)
	if err != nil {
		return nil, err
	}
	weightUsed, _ := o.store.ActiveDispatchWeight(ctx)
	watches, _ := o.store.ListWatches(ctx, store.ListWatchesFilter{SpaceID: p.SpaceID})
	pendingInbox, _ := o.store.CountPendingChiefInbox(ctx)
	deadLetters, _ := o.store.CountDeadLetterChiefInbox(ctx)
	outboxSeq, _ := o.store.LatestOutboxSeq(ctx)
	quotaSt := o.checkQuotaStatus(ctx)
	quotaResetsAt := ""
	if !quotaSt.ResetsAt.IsZero() {
		quotaResetsAt = quotaSt.ResetsAt.UTC().Format(time.RFC3339)
	}

	return &ipc.SnapshotResult{
		Spaces:             spaces,
		Items:              items,
		Dispatches:         dispatches,
		PendingPermissions: pendingPerms,
		Watches:            watches,
		PendingChiefInbox:  pendingInbox,
		DeadLetterCount:    deadLetters,
		OutboxSeq:          outboxSeq,
		TodayMetrics:       today,
		ActiveSlots:        activeSlots,
		MaxSlots:           o.maxSlots,
		SlotWeightUsed:     weightUsed,
		SlotWeightCap:      o.maxWeight,
		QuotaLow:           quotaSt.Low,
		QuotaRemainingPct:  quotaSt.RemainingPct,
		QuotaResetsAt:      quotaResetsAt,
		QuotaMessage:       quotaSt.Message,
		HeadEventSeq:       o.hub.HeadSeq(),
		GeneratedAt:        time.Now().UTC(),
	}, nil
}

func (o *Orchestrator) ItemDecide(ctx context.Context, p ipc.ItemDecideParams) (*ipc.ItemDecideResult, error) {
	action := strings.ToLower(strings.TrimSpace(p.Action))
	if strings.TrimSpace(p.ItemID) == "" && strings.TrimSpace(p.PermissionID) == "" {
		return nil, fmt.Errorf("%w: item_id or permission_id is required", store.ErrInvalidInput)
	}

	// Locate a pending permission if permission_id was given or if the item has a pending permission.
	var perm *store.PendingPermission
	if strings.TrimSpace(p.PermissionID) != "" {
		pp, err := o.store.GetPendingPermission(ctx, p.PermissionID)
		if err != nil {
			return nil, err
		}
		perm = pp
		if p.ItemID == "" {
			p.ItemID = pp.ItemID
		}
	} else if action == "approve" || action == "deny" || action == "select" {
		list, err := o.store.ListPendingPermissions(ctx, store.ListPendingPermissionsFilter{
			Status: store.PermissionStatusPending,
			ItemID: p.ItemID,
		})
		if err != nil {
			return nil, err
		}
		if len(list) > 0 {
			perm = &list[0]
		}
	}

	if perm != nil && (action == "approve" || action == "deny" || action == "select" || p.OptionID != "") {
		chosenID := strings.TrimSpace(p.OptionID)
		if chosenID == "" {
			chosenID = pickPermissionOptionID(perm.OptionsJSON, action)
		}
		resolved, err := o.store.ResolvePendingPermission(ctx, perm.ID, chosenID, store.ActorUser)
		if err != nil {
			return nil, err
		}

		// Transition item back to working (marking seen_acted=1) and dispatch back to running.
		curItem, err := o.store.GetItem(ctx, resolved.ItemID)
		if err != nil {
			return nil, err
		}
		expectedVer := curItem.Version
		if p.ExpectedVersion > 0 {
			expectedVer = p.ExpectedVersion
		}
		var updatedItem *store.Item
		if curItem.Status == store.ItemStatusNeedsYou {
			updatedItem, err = o.store.TransitionItemStatus(ctx, store.TransitionItemParams{
				ItemID:          curItem.ID,
				ExpectedVersion: expectedVer,
				ToStatus:        store.ItemStatusWorking,
				Actor:           store.ActorUser,
				Note:            fmt.Sprintf("permission %s resolved with option %s", resolved.ID, chosenID),
			})
			if err != nil {
				return nil, err
			}
		} else {
			updatedItem, err = o.store.MarkItemSeenActed(ctx, curItem.ID, expectedVer, store.ActorUser, chosenID)
			if err != nil {
				return nil, err
			}
		}

		if disp, dErr := o.store.GetDispatch(ctx, resolved.DispatchID); dErr == nil && disp.State == store.DispatchStateBlockedPerm {
			if updatedDisp, uErr := o.store.UpdateDispatchState(ctx, disp.ID, store.DispatchStateRunning); uErr == nil {
				o.progress.RecordState(disp.ID, "resumed", "in_progress", fmt.Sprintf("permission %s resolved: %s", resolved.ID, chosenID))
				o.publishEvent(ipc.EventDispatchUpdated, updatedDisp)
			}
		}

		// P2 `[A] Allow similar`: if approved with RememberRule=true and a RuleMatcher is
		// configured, build a deterministic signature and persist it unless hard-blacklisted.
		var createdRule *store.PermissionRule
		if p.RememberRule && (action == "approve" || strings.HasPrefix(strings.ToLower(chosenID), "allow")) && o.ruleMatcher != nil {
			if disp, dErr := o.store.GetDispatch(ctx, resolved.DispatchID); dErr == nil {
				var spPolicy store.SpacePermissionPolicy
				if sp, sErr := o.store.GetSpace(ctx, disp.SpaceID); sErr == nil {
					spPolicy = sp.PermissionPolicy
				}
				homeDir, _ := os.UserHomeDir()
				cand := o.ruleMatcher.BuildCandidate(PermissionMatchInput{
					SpaceID:        disp.SpaceID,
					DispatchID:     disp.ID,
					SpacePolicy:    spPolicy,
					HomeDir:        homeDir,
					RexBotsHome:    o.paths.Home,
					WorktreeRoot:   effectiveWorkspaceRoot(disp),
					ConversationID: disp.ConversationID,
					ToolName:       resolved.ToolName,
					ToolTitle:      resolved.ToolTitle,
					ToolArgsJSON:   resolved.ToolArgsJSON,
				})
				if cand.Allowed && strings.TrimSpace(cand.Signature) != "" {
					scope := store.RuleScope(strings.TrimSpace(p.RuleScope))
					if scope == "" {
						scope = store.RuleScopeSpace
					}
					rParams := store.AddPermissionRuleParams{
						Scope:     scope,
						ToolClass: cand.ToolClass,
						MatchKind: cand.MatchKind,
						Pattern:   cand.Pattern,
						Signature: cand.Signature,
						Decision:  "allow",
						Reason:    cand.Reason,
						CreatedBy: "user",
					}
					if scope == store.RuleScopeSpace {
						rParams.SpaceID = disp.SpaceID
					} else if scope == store.RuleScopeDispatch {
						rParams.SpaceID = disp.SpaceID
						rParams.DispatchID = disp.ID
					}
					if added, rErr := o.store.AddPermissionRule(ctx, rParams); rErr == nil {
						createdRule = added
					}
				}
			}
		}

		// Wake blocked ACP PermissionHandler immediately with chosen optionId.
		o.wakePermissionWaiter(resolved.ID, chosenID)

		// Cross-client dismissal: cancel any unsent outbox entries tied to this permission.
		o.dismissOutboxForPermission(ctx, resolved.ID, "user:"+action)

		o.publishEvent(ipc.EventPermissionResolved, resolved)
		o.publishEvent(ipc.EventItemUpdated, updatedItem)
		o.refreshRexStatus(ctx)

		return &ipc.ItemDecideResult{
			Item:       updatedItem,
			Permission: resolved,
			Rule:       createdRule,
		}, nil
	}

	// Non-permission item decision (approve / deny / select / reply / snooze / dismiss).
	curItem, err := o.store.GetItem(ctx, p.ItemID)
	if err != nil {
		return nil, err
	}
	expectedVer := curItem.Version
	if p.ExpectedVersion > 0 {
		expectedVer = p.ExpectedVersion
	}

	var updated *store.Item
	switch action {
	case "snooze":
		until := time.Now().UTC().Add(30 * time.Minute)
		if p.SnoozeUntil != nil && !p.SnoozeUntil.IsZero() {
			until = p.SnoozeUntil.UTC()
		}
		updated, err = o.store.SnoozeItem(ctx, curItem.ID, expectedVer, until, store.ActorUser)
	case "dismiss", "cancel":
		o.stopItemDispatches(ctx, curItem.ID, strings.TrimSpace(p.ReplyText))
		updated, err = o.store.CancelItem(ctx, curItem.ID, expectedVer, store.ActorUser, strings.TrimSpace(p.ReplyText))
		if err == nil {
			o.CleanupItemWorktrees(ctx, updated.ID, true)
			o.dismissOutboxForItem(ctx, updated.ID, "user:"+action)
		}
	case "approve":
		if curItem.NeedsYouKind == store.NeedsYouCodeReview || curItem.NeedsYouKind == store.NeedsYouPlanReview {
			// Respect review_locked hard block if somehow still locked.
			updated, err = o.store.CloseItem(ctx, curItem.ID, expectedVer, store.ActorUser, "approved by user")
			if err == nil {
				o.CleanupItemWorktrees(ctx, updated.ID, false)
				o.dismissOutboxForItem(ctx, updated.ID, "user:approve")
			}
		} else {
			updated, err = o.store.MarkItemSeenActed(ctx, curItem.ID, expectedVer, store.ActorUser, "approve")
			if err == nil {
				o.dismissOutboxForItem(ctx, updated.ID, "user:approve")
			}
		}
	case "deny", "select", "reply":
		decision := action
		if p.OptionID != "" {
			decision = p.OptionID
		}
		if strings.TrimSpace(p.ReplyText) != "" {
			decision = decision + ": " + strings.TrimSpace(p.ReplyText)
		}
		updated, err = o.store.MarkItemSeenActed(ctx, curItem.ID, expectedVer, store.ActorUser, decision)
		if err == nil {
			o.dismissOutboxForItem(ctx, updated.ID, "user:"+action)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported item.decide action %q", store.ErrInvalidInput, p.Action)
	}
	if err != nil {
		return nil, err
	}

	o.publishEvent(ipc.EventItemUpdated, updated)
	o.refreshRexStatus(ctx)
	return &ipc.ItemDecideResult{Item: updated}, nil
}

// --- SpaceService (chief-ctl 1) ---

func (o *Orchestrator) SpaceCreate(ctx context.Context, p ipc.SpaceCreateParams) (*store.Space, error) {
	sp, err := o.store.CreateSpace(ctx, store.CreateSpaceParams{
		Slug:      p.Slug,
		Name:      p.Name,
		Objective: p.Objective,
		RepoPaths: p.RepoPaths,
	})
	if err != nil {
		return nil, err
	}

	// Materialize fixed 7-section spaces/<slug>-<id8>/context.md on disk with restrictive permissions.
	absCtxPath := filepath.Join(o.paths.Home, filepath.FromSlash(sp.ContextPath))
	initial := renderInitialSpaceContextMD(sp)
	if err := config.EnsureFileAtomic(absCtxPath, []byte(initial), config.FilePerm); err != nil {
		return nil, err
	}

	o.publishEvent(ipc.EventSpaceUpdated, sp)
	return sp, nil
}

func renderInitialSpaceContextMD(sp *store.Space) string {
	obj := strings.TrimSpace(sp.Objective)
	if obj == "" {
		obj = "_(TBD)_"
	}
	var repos strings.Builder
	if len(sp.RepoPaths) == 0 {
		repos.WriteString("- _(No repository bound yet.)_\n")
	} else {
		for _, rp := range sp.RepoPaths {
			rp = strings.TrimSpace(rp)
			if rp != "" {
				repos.WriteString("- " + rp + "\n")
			}
		}
		if repos.Len() == 0 {
			repos.WriteString("- _(No repository bound yet.)_\n")
		}
	}
	return fmt.Sprintf(`# Space: %s (%s)

## 1. Objective
%s

## 2. Scope & Repos
%s
## 3. Decided (Locked)
- _(Record only confirmed decisions here; never mix with tentative discussions.)_

## 4. Discussed (Not Locked)
- _(Record open options, trade-offs, and unconfirmed ideas here.)_

## 5. Current Progress
- Space initialized.

## 6. Open Questions
- _(None yet.)_

## 7. Verification & Risks
- _(Track tests, zero-token machine checks, review verdicts, and rollback risks.)_
`, sp.Name, sp.Slug, obj, repos.String())
}

func (o *Orchestrator) SpaceList(ctx context.Context, p ipc.SpaceListParams) (*ipc.SpaceListResult, error) {
	spaces, err := o.store.ListSpaces(ctx, store.ListSpacesFilter{Status: p.Status})
	if err != nil {
		return nil, err
	}
	return &ipc.SpaceListResult{Spaces: spaces}, nil
}

func (o *Orchestrator) SpaceContextWrite(ctx context.Context, p ipc.SpaceContextWriteParams) (*ipc.SpaceContextWriteResult, error) {
	if strings.TrimSpace(p.SpaceID) == "" || p.ExpectedRevision < 1 {
		return nil, fmt.Errorf("%w: valid space_id and expected_revision >= 1 required", store.ErrInvalidInput)
	}

	curSpace, err := o.store.GetSpace(ctx, p.SpaceID)
	if err != nil {
		return nil, err
	}
	absCtxPath := filepath.Join(o.paths.Home, filepath.FromSlash(curSpace.ContextPath))

	buildConflict := func(latest *store.Space) error {
		raw, _ := os.ReadFile(absCtxPath)
		doc := ParseMarkdownSections(string(raw))
		return &ipc.ContextConflictError{
			SpaceID:          latest.ID,
			ExpectedRevision: p.ExpectedRevision,
			Conflict: ipc.SpaceContextConflict{
				CurrentRevision: latest.ContextRevision,
				CurrentSections: doc.ToSectionPatches(),
				NextStep:        fmt.Sprintf("Retry space.context_write with expected_revision=%d using surgical section patches merged against current_sections.", latest.ContextRevision),
			},
		}
	}

	if curSpace.ContextRevision != p.ExpectedRevision {
		return nil, buildConflict(curSpace)
	}

	// Build candidate content: surgical section patch merge or full-document write.
	var nextContent string
	if len(p.Sections) > 0 {
		existingBytes, rErr := os.ReadFile(absCtxPath)
		if rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			return nil, fmt.Errorf("orchestrator: read context.md for section merge: %w", rErr)
		}
		existing := string(existingBytes)
		if strings.TrimSpace(existing) == "" {
			existing = renderInitialSpaceContextMD(curSpace)
		}
		nextContent = MergeMarkdownSections(existing, p.Sections)
	} else {
		nextContent = p.Content
	}

	// Enforce 12 KiB soft limit (auto-tidy/archive) and 32 KiB hard limit,
	// asserting byte-for-byte invariance of locked sections.
	tidiedContent, archiveChunk, didTidy, tidyErr := TidySpaceContext(nextContent, ContextSoftLimitBytes, ContextHardLimitBytes, time.Now().UTC())
	if tidyErr != nil {
		return nil, tidyErr
	}
	nextContent = tidiedContent

	// Re-check latest.revision atomically via optimistic lock BEFORE committing
	// the write (and archive) to disk so concurrent writers never get clobbered.
	updated, err := o.store.BumpSpaceContextRevision(ctx, p.SpaceID, p.ExpectedRevision)
	if err != nil {
		if errors.Is(err, store.ErrVersionConflict) {
			if latest, gErr := o.store.GetSpace(ctx, p.SpaceID); gErr == nil {
				return nil, buildConflict(latest)
			}
		}
		return nil, err
	}

	archivePath := ""
	if didTidy && strings.TrimSpace(archiveChunk) != "" {
		archivePath = filepath.Join(filepath.Dir(absCtxPath), "context-archive.md")
		existingArchive, _ := os.ReadFile(archivePath)
		var combined []byte
		if len(existingArchive) == 0 {
			combined = append(combined, []byte(fmt.Sprintf("# Context Archive: %s (%s)\n", updated.Name, updated.Slug))...)
		} else {
			combined = append(combined, existingArchive...)
		}
		combined = append(combined, []byte(archiveChunk)...)
		if err := config.WriteFileAtomic(archivePath, combined, config.FilePerm); err != nil {
			return nil, fmt.Errorf("orchestrator: write context-archive.md: %w", err)
		}
	}

	if err := config.WriteFileAtomic(absCtxPath, []byte(nextContent), config.FilePerm); err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventSpaceUpdated, updated)
	return &ipc.SpaceContextWriteResult{
		Space:       updated,
		Tidied:      didTidy,
		ArchivePath: archivePath,
	}, nil
}

// --- StateService (chief-ctl 2) ---

func (o *Orchestrator) StateAdd(ctx context.Context, p ipc.StateAddParams) (*store.WorkingState, error) {
	return o.store.AddWorkingState(ctx, store.AddWorkingStateParams{
		Scope:        p.Scope,
		Kind:         p.Kind,
		Content:      p.Content,
		SupersedesID: p.SupersedesID,
		Author:       p.Author,
		ExpiresAt:    p.ExpiresAt,
	})
}

func (o *Orchestrator) StateSupersede(ctx context.Context, p ipc.StateSupersedeParams) (*store.WorkingState, error) {
	return o.store.SupersedeWorkingState(ctx, p.OldID, store.AddWorkingStateParams{
		Scope:     p.Replacement.Scope,
		Kind:      p.Replacement.Kind,
		Content:   p.Replacement.Content,
		Author:    p.Replacement.Author,
		ExpiresAt: p.Replacement.ExpiresAt,
	})
}

func (o *Orchestrator) StateDone(ctx context.Context, p ipc.StateDoneParams) (*ipc.OKResult, error) {
	if err := o.store.MarkWorkingStateDone(ctx, p.ID); err != nil {
		return nil, err
	}
	return &ipc.OKResult{OK: true}, nil
}

func (o *Orchestrator) StateList(ctx context.Context, p ipc.StateListParams) (*ipc.StateListResult, error) {
	entries, err := o.store.ListWorkingState(ctx, store.ListWorkingStateFilter{
		Scopes:         p.Scopes,
		Statuses:       p.Statuses,
		IncludeExpired: p.IncludeExpired,
	})
	if err != nil {
		return nil, err
	}
	return &ipc.StateListResult{Entries: entries}, nil
}

// --- ItemService (chief-ctl 3) ---

func (o *Orchestrator) ItemCreate(ctx context.Context, p ipc.ItemCreateParams) (*store.Item, error) {
	it, err := o.store.CreateItem(ctx, store.CreateItemParams{
		SpaceID:    p.SpaceID,
		Title:      p.Title,
		Summary:    p.Summary,
		DetailPath: p.DetailPath,
		Options:    p.Options,
		Actor:      store.ActorChief,
	})
	if err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventItemUpdated, it)
	return it, nil
}

func (o *Orchestrator) ItemSetNeedsYou(ctx context.Context, p ipc.ItemSetNeedsYouParams) (*store.Item, error) {
	updated, err := o.store.SetItemNeedsYou(ctx, store.SetNeedsYouParams{
		ItemID:          p.ItemID,
		ExpectedVersion: p.ExpectedVersion,
		Kind:            p.Kind,
		Summary:         p.Summary,
		Question:        p.Question,
		Options:         p.Options,
		DetailPath:      p.DetailPath,
		Actor:           store.ActorChief,
	})
	if err != nil {
		return nil, err
	}

	boundaryChars := int64(utf8.RuneCountInString(updated.Summary) + utf8.RuneCountInString(updated.Question))
	if _, mErr := o.store.RecordTurnMetric(ctx, store.RecordTurnMetricParams{
		ItemID:           updated.ID,
		Role:             store.MetricRoleChief,
		Model:            o.defaultReviewModel,
		HumanInterrupted: true,
		BoundaryChars:    boundaryChars,
	}); mErr == nil {
		o.publishEvent(ipc.EventMetricsUpdated, map[string]any{"item_id": updated.ID})
	}

	o.publishEvent(ipc.EventItemUpdated, updated)
	o.attention.Route(ctx, AttentionEvent{
		ItemID:        updated.ID,
		Kind:          updated.NeedsYouKind,
		Summary:       updated.Summary,
		BoundaryChars: int(boundaryChars),
		Immediate:     updated.NeedsYouKind == store.NeedsYouPermission,
	}, o.computeStatusSnapshot(ctx))
	return updated, nil
}

func (o *Orchestrator) ItemClose(ctx context.Context, p ipc.ItemCloseParams) (*store.Item, error) {
	// Hard refusal when review_locked=1 is enforced both in Go and SQL inside Store.CloseItem.
	closed, err := o.store.CloseItem(ctx, p.ItemID, p.ExpectedVersion, store.ActorChief, p.Note)
	if err != nil {
		return nil, err
	}
	// Clean up finished worktree checkouts for the closed item while keeping
	// branches available for git history / review unless canceled.
	o.CleanupItemWorktrees(ctx, closed.ID, false)
	o.dismissOutboxForItem(ctx, closed.ID, "chief:close")
	o.publishEvent(ipc.EventItemUpdated, closed)
	o.refreshRexStatus(ctx)
	return closed, nil
}

func (o *Orchestrator) ItemList(ctx context.Context, p ipc.ItemListParams) (*ipc.ItemListResult, error) {
	items, err := o.store.ListItems(ctx, store.ListItemsFilter{
		SpaceID:        p.SpaceID,
		Statuses:       p.Statuses,
		OnlyUnacted:    p.OnlyUnacted,
		ExcludeSnoozed: p.ExcludeSnoozed,
		Now:            time.Now().UTC(),
	})
	if err != nil {
		return nil, err
	}
	return &ipc.ItemListResult{Items: items}, nil
}

func pickPermissionOptionID(optionsJSON, action string) string {
	var opts []store.PermissionOption
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err == nil && len(opts) > 0 {
		switch action {
		case "approve":
			for _, o := range opts {
				if strings.HasPrefix(strings.ToLower(o.Kind), "allow") || strings.EqualFold(o.OptionID, "allow") {
					return o.OptionID
				}
			}
			return opts[0].OptionID
		case "deny":
			for _, o := range opts {
				if strings.HasPrefix(strings.ToLower(o.Kind), "reject") || strings.Contains(strings.ToLower(o.OptionID), "deny") {
					return o.OptionID
				}
			}
			return opts[len(opts)-1].OptionID
		}
	}
	if action == "approve" {
		return "allow"
	}
	if action == "deny" {
		return "deny"
	}
	return action
}

// Helper for checking errors cleanly without leaking internal wrap details.
func isCanceledErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
