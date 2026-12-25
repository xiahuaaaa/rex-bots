package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"rex-bots/internal/config"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "rb-home")
	t.Setenv(config.EnvHome, home)
	paths, err := config.Resolve()
	if err != nil {
		t.Fatalf("config.Resolve: %v", err)
	}
	if err := paths.Init(); err != nil {
		t.Fatalf("paths.Init: %v", err)
	}

	ctx := context.Background()
	st, err := Open(ctx, paths.StateDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st, paths.StateDB
}

func TestOpenPragmasSchemaAndPermissions(t *testing.T) {
	st, dbPath := openTestStore(t)
	ctx := context.Background()

	// Verify all 7 tables exist.
	expectedTables := []string{
		"spaces",
		"working_state",
		"items",
		"item_events",
		"dispatches",
		"pending_permissions",
		"turn_metrics",
	}
	for _, tbl := range expectedTables {
		var name string
		err := st.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil || name != tbl {
			t.Fatalf("table %s missing: name=%q err=%v", tbl, name, err)
		}
	}

	// Verify PRAGMAs.
	var jm string
	if err := st.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&jm); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(jm, "wal") {
		t.Fatalf("journal_mode = %q, want wal", jm)
	}
	var fk int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}
	var bt int
	if err := st.DB().QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&bt); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if bt < DefaultBusyTimeoutMS {
		t.Fatalf("busy_timeout = %d, want >= %d", bt, DefaultBusyTimeoutMS)
	}

	// Verify file permissions.
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat dbPath: %v", err)
	}
	if info.Mode().Perm() != config.FilePerm {
		t.Fatalf("db file perm = %o, want %o", info.Mode().Perm(), config.FilePerm)
	}

	// Verify foreign key enforcement blocks orphan item.
	_, err = st.CreateItem(ctx, CreateItemParams{
		SpaceID: "nonexistent-space",
		Title:   "orphan",
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for orphan item FK violation, got %v", err)
	}
}

func TestSpacesCRUDAndOptimisticLock(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{
		Slug:      "auth-refactor",
		Name:      "Auth Refactor",
		Objective: "Move auth middleware to token validation",
		RepoPaths: []string{"/tmp/repo-a", "/tmp/repo-b"},
	})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	if sp.ContextRevision != 1 {
		t.Fatalf("initial ContextRevision = %d, want 1", sp.ContextRevision)
	}
	if !strings.HasPrefix(sp.ContextPath, "spaces/auth-refactor-") || !strings.HasSuffix(sp.ContextPath, "/context.md") {
		t.Fatalf("unexpected ContextPath = %q", sp.ContextPath)
	}

	// Duplicate slug rejected.
	if _, err := st.CreateSpace(ctx, CreateSpaceParams{
		Slug: "auth-refactor",
		Name: "Duplicate",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate slug err = %v, want ErrConflict", err)
	}

	// Lookup by ID and slug.
	got, err := st.GetSpaceBySlug(ctx, "auth-refactor")
	if err != nil {
		t.Fatalf("GetSpaceBySlug: %v", err)
	}
	if got.ID != sp.ID || len(got.RepoPaths) != 2 {
		t.Fatalf("unexpected space from GetSpaceBySlug: %+v", got)
	}

	// Optimistic lock bump.
	bumped, err := st.BumpSpaceContextRevision(ctx, sp.ID, 1)
	if err != nil {
		t.Fatalf("BumpSpaceContextRevision(1): %v", err)
	}
	if bumped.ContextRevision != 2 {
		t.Fatalf("ContextRevision = %d, want 2", bumped.ContextRevision)
	}

	// Stale revision fails with ErrVersionConflict.
	if _, err := st.BumpSpaceContextRevision(ctx, sp.ID, 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale BumpSpaceContextRevision err = %v, want ErrVersionConflict", err)
	}

	// Concurrent race on revision=2: exactly 1 winner.
	var wins atomic.Int32
	var conflicts atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, bErr := st.BumpSpaceContextRevision(ctx, sp.ID, 2)
			switch {
			case bErr == nil:
				wins.Add(1)
			case errors.Is(bErr, ErrVersionConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected bump error: %v", bErr)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != 11 {
		t.Fatalf("concurrent context_revision wins=%d conflicts=%d, want 1 and 11", wins.Load(), conflicts.Load())
	}

	// Update and archive.
	updated, err := st.UpdateSpace(ctx, UpdateSpaceParams{
		ID:        sp.ID,
		Name:      "Auth Refactor v2",
		Objective: "Updated objective",
		RepoPaths: []string{"/tmp/repo-a"},
		Status:    SpaceStatusActive,
	})
	if err != nil || updated.Name != "Auth Refactor v2" || len(updated.RepoPaths) != 1 {
		t.Fatalf("UpdateSpace failed: %+v err=%v", updated, err)
	}

	if err := st.ArchiveSpace(ctx, sp.ID); err != nil {
		t.Fatalf("ArchiveSpace: %v", err)
	}
	activeSpaces, err := st.ListSpaces(ctx, ListSpacesFilter{Status: SpaceStatusActive})
	if err != nil || len(activeSpaces) != 0 {
		t.Fatalf("expected 0 active spaces, got %d (err=%v)", len(activeSpaces), err)
	}
	archivedSpaces, err := st.ListSpaces(ctx, ListSpacesFilter{Status: SpaceStatusArchived})
	if err != nil || len(archivedSpaces) != 1 {
		t.Fatalf("expected 1 archived space, got %d (err=%v)", len(archivedSpaces), err)
	}
}

func TestWorkingStateNeverDeletedSupersedeAndTokenBudget(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "ws-space", Name: "WS Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	spaceScope := SpaceScope(sp.ID)

	w1, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindConstraint,
		Content: "Never modify ~/.config/rex directly.",
		Author:  WorkingStateAuthorUser,
	})
	if err != nil {
		t.Fatalf("AddWorkingState w1: %v", err)
	}

	// Supersede w1 atomically.
	w2, err := st.SupersedeWorkingState(ctx, w1.ID, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindCorrection,
		Content: "Never modify ~/.config/rex or ~/.gemini directly.",
		Author:  WorkingStateAuthorChief,
	})
	if err != nil {
		t.Fatalf("SupersedeWorkingState: %v", err)
	}
	if w2.SupersedesID != w1.ID || w2.Status != WorkingStateStatusActive {
		t.Fatalf("unexpected w2: %+v", w2)
	}

	// Verify w1 still physically exists in DB with status=superseded.
	oldRow, err := st.GetWorkingState(ctx, w1.ID)
	if err != nil {
		t.Fatalf("GetWorkingState(w1): %v", err)
	}
	if oldRow.Status != WorkingStateStatusSuperseded {
		t.Fatalf("w1 status = %q, want superseded", oldRow.Status)
	}

	// Re-superseding an already superseded entry must fail.
	if _, err := st.SupersedeWorkingState(ctx, w1.ID, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindCorrection,
		Content: "double supersede",
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("double supersede err = %v, want ErrInvalidTransition", err)
	}

	// Mark done logically (row remains in DB).
	wDone, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   spaceScope,
		Kind:    WorkingStateKindOpenQuestion,
		Content: "Should we use WAL mode?",
	})
	if err != nil {
		t.Fatalf("AddWorkingState wDone: %v", err)
	}
	if err := st.MarkWorkingStateDone(ctx, wDone.ID); err != nil {
		t.Fatalf("MarkWorkingStateDone: %v", err)
	}
	gotDone, err := st.GetWorkingState(ctx, wDone.ID)
	if err != nil || gotDone.Status != WorkingStateStatusDone {
		t.Fatalf("gotDone = %+v err=%v", gotDone, err)
	}

	// Expired entry should be excluded from active budget query.
	past := time.Now().UTC().Add(-time.Hour)
	_, err = st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:     spaceScope,
		Kind:      WorkingStateKindContextGap,
		Content:   "Expired constraint should not appear in budget query.",
		ExpiresAt: &past,
	})
	if err != nil {
		t.Fatalf("AddWorkingState expired: %v", err)
	}

	// Add several active entries in spaceScope to trigger token budget truncation.
	for i := 0; i < 6; i++ {
		time.Sleep(2 * time.Millisecond)
		_, err := st.AddWorkingState(ctx, AddWorkingStateParams{
			Scope:   spaceScope,
			Kind:    WorkingStateKindConstraint,
			Content: fmt.Sprintf("Constraint #%d: 严格遵守单向数据流约束与测试隔离要求 %s", i, strings.Repeat("alpha ", 12)),
		})
		if err != nil {
			t.Fatalf("AddWorkingState #%d: %v", i, err)
		}
	}

	// Verify zero physical deletions: all 10 inserted rows still exist.
	var totalRows int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM working_state`).Scan(&totalRows); err != nil {
		t.Fatalf("count working_state: %v", err)
	}
	if totalRows != 10 {
		t.Fatalf("working_state row count = %d, want 10 (no physical deletes)", totalRows)
	}

	// Budget query with 100 token limit across global + spaceScope.
	res, err := st.QueryActiveWorkingStateBudget(ctx, []string{GlobalScope, spaceScope}, 100, time.Now().UTC())
	if err != nil {
		t.Fatalf("QueryActiveWorkingStateBudget: %v", err)
	}
	if !res.Truncated || res.OmittedCount == 0 {
		t.Fatalf("expected budget truncation, got %+v", res)
	}
	if res.TotalTokens > 100 {
		t.Fatalf("TotalTokens = %d exceeds budget 100", res.TotalTokens)
	}
	if len(res.Entries) == 0 {
		t.Fatalf("expected at least 1 entry within budget")
	}
	for _, e := range res.Entries {
		if e.Status != WorkingStateStatusActive {
			t.Fatalf("non-active entry returned: %+v", e)
		}
	}

	// Concurrent supersede race on a single active entry: exactly 1 winner.
	target, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindConstraint,
		Content: "race target",
	})
	if err != nil {
		t.Fatalf("AddWorkingState target: %v", err)
	}
	var supWins, supFails atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			_, sErr := st.SupersedeWorkingState(ctx, target.ID, AddWorkingStateParams{
				Scope:   GlobalScope,
				Kind:    WorkingStateKindCorrection,
				Content: fmt.Sprintf("winner %d", idx),
			})
			if sErr == nil {
				supWins.Add(1)
			} else if errors.Is(sErr, ErrInvalidTransition) {
				supFails.Add(1)
			} else {
				t.Errorf("unexpected supersede err: %v", sErr)
			}
		}()
	}
	wg.Wait()
	if supWins.Load() != 1 || supFails.Load() != 9 {
		t.Fatalf("concurrent supersede wins=%d fails=%d, want 1 and 9", supWins.Load(), supFails.Load())
	}
}

func TestItemsLifecycleSummaryTruncationReviewLockSeenActedAndOptimisticLock(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "item-space", Name: "Item Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	// Summary exceeding 300 Unicode runes (mixed Chinese + ASCII) must be truncated to <= 300 runes.
	longSummary := strings.Repeat("中文摘要ABC", 60) // 420 runes
	it, err := st.CreateItem(ctx, CreateItemParams{
		SpaceID: sp.ID,
		Title:   "Implement SQLite store",
		Summary: longSummary,
		Actor:   ActorChief,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if it.Status != ItemStatusPlanned || it.Version != 1 {
		t.Fatalf("unexpected initial item: %+v", it)
	}
	if rc := utf8.RuneCountInString(it.Summary); rc != MaxItemSummaryRunes {
		t.Fatalf("summary rune count = %d, want %d", rc, MaxItemSummaryRunes)
	}
	if !strings.HasSuffix(it.Summary, "…") {
		t.Fatalf("truncated summary should end with ellipsis, got tail %q", it.Summary[len(it.Summary)-6:])
	}

	// State transitions: planned -> working -> triage -> working -> reviewing -> needs_you.
	it, err = st.TransitionItemStatus(ctx, TransitionItemParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		ToStatus:        ItemStatusWorking,
		Actor:           ActorChief,
	})
	if err != nil {
		t.Fatalf("planned->working: %v", err)
	}
	it, err = st.TransitionItemStatus(ctx, TransitionItemParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		ToStatus:        ItemStatusTriage,
		Actor:           ActorSystem,
	})
	if err != nil {
		t.Fatalf("working->triage: %v", err)
	}
	it, err = st.TransitionItemStatus(ctx, TransitionItemParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		ToStatus:        ItemStatusWorking,
		Actor:           ActorChief,
	})
	if err != nil {
		t.Fatalf("triage->working: %v", err)
	}

	// Set needs_you and check ADR-0011 (Seen = Acted): reading must NOT flip seen_acted.
	it, err = st.SetItemNeedsYou(ctx, SetNeedsYouParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		Kind:            NeedsYouCodeReview,
		Summary:         strings.Repeat("待审阅内容", 80), // 400 runes -> 300 runes
		Question:        "Ready to merge?",
		Options: []ItemOption{
			{ID: "approve", Label: "Approve", Kind: "allow"},
			{ID: "rework", Label: "Request changes", Kind: "reject"},
		},
		DetailPath: "/tmp/review.diff",
		Actor:      ActorChief,
	})
	if err != nil {
		t.Fatalf("SetItemNeedsYou: %v", err)
	}
	if it.Status != ItemStatusNeedsYou || it.NeedsYouKind != NeedsYouCodeReview || it.SeenActed {
		t.Fatalf("unexpected needs_you item: %+v", it)
	}
	if utf8.RuneCountInString(it.Summary) != MaxItemSummaryRunes {
		t.Fatalf("needs_you summary rune count = %d, want 300", utf8.RuneCountInString(it.Summary))
	}
	for i := 0; i < 3; i++ {
		readIt, err := st.GetItem(ctx, it.ID)
		if err != nil || readIt.SeenActed {
			t.Fatalf("reading item must not mark seen_acted=true: %+v err=%v", readIt, err)
		}
	}

	// Explicit action marks seen_acted=true.
	it, err = st.MarkItemSeenActed(ctx, it.ID, it.Version, ActorUser, "reviewed in TUI")
	if err != nil {
		t.Fatalf("MarkItemSeenActed: %v", err)
	}
	if !it.SeenActed {
		t.Fatalf("expected SeenActed=true after MarkItemSeenActed")
	}

	// Hard review_locked refusal: lock item and verify both CloseItem and TransitionItemStatus refuse done.
	it, err = st.SetItemReviewLock(ctx, it.ID, true, it.Version)
	if err != nil || !it.ReviewLocked {
		t.Fatalf("SetItemReviewLock(true): %+v err=%v", it, err)
	}
	if _, err := st.CloseItem(ctx, it.ID, it.Version, ActorChief, "attempt premature close"); !errors.Is(err, ErrReviewLocked) {
		t.Fatalf("CloseItem while review_locked err = %v, want ErrReviewLocked", err)
	}
	if _, err := st.TransitionItemStatus(ctx, TransitionItemParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		ToStatus:        ItemStatusDone,
		Actor:           ActorChief,
	}); !errors.Is(err, ErrReviewLocked) {
		t.Fatalf("TransitionItemStatus(done) while review_locked err = %v, want ErrReviewLocked", err)
	}

	// Verify item version & status were untouched by rejected closes.
	stillLocked, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if stillLocked.Version != it.Version || stillLocked.Status != ItemStatusNeedsYou || !stillLocked.ReviewLocked {
		t.Fatalf("rejected close mutated item: %+v", stillLocked)
	}

	// Optimistic lock conflict on stale version.
	if _, err := st.SetItemReviewLock(ctx, it.ID, false, it.Version-1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale SetItemReviewLock err = %v, want ErrVersionConflict", err)
	}

	// Unlock and close succeeds.
	it, err = st.SetItemReviewLock(ctx, it.ID, false, it.Version)
	if err != nil || it.ReviewLocked {
		t.Fatalf("SetItemReviewLock(false): %+v err=%v", it, err)
	}
	it, err = st.CloseItem(ctx, it.ID, it.Version, ActorChief, "verdict claimed")
	if err != nil {
		t.Fatalf("CloseItem after unlock: %v", err)
	}
	if it.Status != ItemStatusDone {
		t.Fatalf("status = %q, want done", it.Status)
	}

	// Terminal state cannot transition further.
	if _, err := st.TransitionItemStatus(ctx, TransitionItemParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		ToStatus:        ItemStatusWorking,
		Actor:           ActorChief,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("transition out of done err = %v, want ErrInvalidTransition", err)
	}

	// Explicit audit event append & chronological listing.
	if _, err := st.AppendItemEvent(ctx, AppendItemEventParams{
		ItemID:      it.ID,
		EventType:   ItemEventNote,
		Actor:       ActorUser,
		PayloadJSON: `{"remark":"looks good"}`,
	}); err != nil {
		t.Fatalf("AppendItemEvent: %v", err)
	}
	events, err := st.ListItemEvents(ctx, it.ID, 0)
	if err != nil {
		t.Fatalf("ListItemEvents: %v", err)
	}
	if len(events) < 6 {
		t.Fatalf("expected >= 6 audit events, got %d", len(events))
	}
	if events[0].EventType != ItemEventCreated || events[len(events)-1].EventType != ItemEventNote {
		t.Fatalf("unexpected first/last event types: %s / %s", events[0].EventType, events[len(events)-1].EventType)
	}

	// Concurrent optimistic lock contention on a fresh item: exactly 1 winner per version.
	it2, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Concurrent item"})
	if err != nil {
		t.Fatalf("CreateItem it2: %v", err)
	}
	var itemWins, itemConflicts atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			sum := fmt.Sprintf("update-%d", idx)
			_, uErr := st.UpdateItem(ctx, UpdateItemParams{
				ID:              it2.ID,
				ExpectedVersion: 1,
				Summary:         &sum,
				Actor:           ActorChief,
			})
			switch {
			case uErr == nil:
				itemWins.Add(1)
			case errors.Is(uErr, ErrVersionConflict):
				itemConflicts.Add(1)
			default:
				t.Errorf("unexpected UpdateItem err: %v", uErr)
			}
		}()
	}
	wg.Wait()
	if itemWins.Load() != 1 || itemConflicts.Load() != 11 {
		t.Fatalf("concurrent UpdateItem wins=%d conflicts=%d, want 1 and 11", itemWins.Load(), itemConflicts.Load())
	}
}

func TestDispatchesConcurrencySlotsReviewLockFlowAndSummaryTruncation(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "disp-space", Name: "Dispatch Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	it, err := st.CreateItem(ctx, CreateItemParams{
		SpaceID: sp.ID,
		Title:   "Parallel workers item",
		Status:  ItemStatusWorking,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Create 10 queued dispatches and race 10 goroutines to acquire 4 slots.
	const maxSlots = 4
	queuedIDs := make([]string, 10)
	for i := 0; i < 10; i++ {
		wtPath := ""
		if i < 6 {
			wtPath = fmt.Sprintf("/tmp/wt/repo/d%d", i)
		}
		d, err := st.CreateDispatch(ctx, CreateDispatchParams{
			ItemID:       it.ID,
			SpaceID:      sp.ID,
			Role:         DispatchRoleWorker,
			Model:        "gemini-4-carbon",
			ThoughtLevel: ThoughtLevelHigh,
			Mode:         DispatchModeAuto,
			WorktreePath: wtPath,
			Goal:         fmt.Sprintf("Task %d", i),
			DoneWhen:     "go test passes",
		})
		if err != nil {
			t.Fatalf("CreateDispatch #%d: %v", i, err)
		}
		queuedIDs[i] = d.ID
	}

	var acquired atomic.Int32
	var wg sync.WaitGroup
	for _, id := range queuedIDs {
		wg.Add(1)
		dispID := id
		go func() {
			defer wg.Done()
			ok, aErr := st.AcquireDispatchSlot(ctx, dispID, maxSlots)
			if aErr != nil {
				t.Errorf("AcquireDispatchSlot(%s): %v", dispID, aErr)
				return
			}
			if ok {
				acquired.Add(1)
			}
		}()
	}
	wg.Wait()
	if acquired.Load() != maxSlots {
		t.Fatalf("acquired slots = %d, want %d", acquired.Load(), maxSlots)
	}
	activeCount, err := st.CountActiveDispatches(ctx)
	if err != nil || activeCount != maxSlots {
		t.Fatalf("CountActiveDispatches = %d (err=%v), want %d", activeCount, err, maxSlots)
	}

	// Verify blocked_perm releases its execution slot (Bunny §4.1) while handed_to_human
	// continues to hold an active slot, allowing a queued dispatch to acquire the freed slot.
	runningList, err := st.ListDispatches(ctx, ListDispatchesFilter{States: []DispatchState{DispatchStateRunning}})
	if err != nil || len(runningList) != maxSlots {
		t.Fatalf("runningList len = %d (err=%v), want %d", len(runningList), err, maxSlots)
	}
	if _, err := st.UpdateDispatchState(ctx, runningList[0].ID, DispatchStateBlockedPerm); err != nil {
		t.Fatalf("UpdateDispatchState blocked_perm: %v", err)
	}
	if _, err := st.UpdateDispatchState(ctx, runningList[1].ID, DispatchStateHandedToHuman); err != nil {
		t.Fatalf("UpdateDispatchState handed_to_human: %v", err)
	}
	activeCount, err = st.CountActiveDispatches(ctx)
	if err != nil || activeCount != maxSlots-1 {
		t.Fatalf("CountActiveDispatches with 1 blocked_perm + 1 handed_to_human = %d, want %d", activeCount, maxSlots-1)
	}

	// Because blocked_perm freed a slot, a queued dispatch can immediately acquire it.
	queuedList, err := st.ListDispatches(ctx, ListDispatchesFilter{States: []DispatchState{DispatchStateQueued}})
	if err != nil || len(queuedList) == 0 {
		t.Fatalf("expected remaining queued dispatches, got %d (err=%v)", len(queuedList), err)
	}
	ok, err := st.AcquireDispatchSlot(ctx, queuedList[0].ID, maxSlots)
	if err != nil || !ok {
		t.Fatalf("expected AcquireDispatchSlot to succeed after blocked_perm freed slot: ok=%v err=%v", ok, err)
	}
	activeCount, err = st.CountActiveDispatches(ctx)
	if err != nil || activeCount != maxSlots {
		t.Fatalf("CountActiveDispatches after refilling slot = %d, want %d", activeCount, maxSlots)
	}
	// With all maxSlots occupied (3 running + 1 handed_to_human), next queued dispatch cannot acquire.
	ok2, err := st.AcquireDispatchSlot(ctx, queuedList[1].ID, maxSlots)
	if err != nil || ok2 {
		t.Fatalf("expected AcquireDispatchSlot to fail when slots full (handed_to_human holds slot): ok=%v err=%v", ok2, err)
	}

	// Complete one running dispatch with a huge (>4k token) final summary and verify head+tail truncation.
	hugeSummary := "HEADER_MARKER " + strings.Repeat("payload-token-word ", 5000) + "FOOTER_MARKER"
	completed, err := st.CompleteDispatch(ctx, CompleteDispatchParams{
		DispatchID:      runningList[2].ID,
		State:           DispatchStateDone,
		FinalSummary:    hugeSummary,
		FinalReportPath: "/tmp/full-report.md",
	})
	if err != nil {
		t.Fatalf("CompleteDispatch: %v", err)
	}
	if !strings.Contains(completed.FinalSummary, "HEADER_MARKER") ||
		!strings.Contains(completed.FinalSummary, "FOOTER_MARKER") ||
		!strings.Contains(completed.FinalSummary, "truncated") {
		t.Fatalf("expected head+tail truncated summary, got len=%d", len(completed.FinalSummary))
	}
	if EstimateTokens(completed.FinalSummary) >= MaxDispatchSummaryTokens {
		t.Fatalf("truncated summary still too large: %d tokens", EstimateTokens(completed.FinalSummary))
	}

	// Now 1 slot is free again, so another queued dispatch can acquire it.
	ok3, err := st.AcquireDispatchSlot(ctx, queuedList[1].ID, maxSlots)
	if err != nil || !ok3 {
		t.Fatalf("expected AcquireDispatchSlot to succeed after completing running dispatch: ok=%v err=%v", ok3, err)
	}

	// Test triage attempts and session metadata updates.
	attempts, err := st.IncrementDispatchTriageAttempts(ctx, runningList[3].ID)
	if err != nil || attempts != 1 {
		t.Fatalf("IncrementDispatchTriageAttempts = %d (err=%v), want 1", attempts, err)
	}
	convID := "conv-uuid-1234"
	rexBlock := "blk_99"
	sessUpdated, err := st.UpdateDispatchSession(ctx, UpdateDispatchSessionParams{
		DispatchID:     runningList[3].ID,
		ConversationID: &convID,
		RexBlockID:     &rexBlock,
	})
	if err != nil || sessUpdated.ConversationID != convID || sessUpdated.RexBlockID != rexBlock {
		t.Fatalf("UpdateDispatchSession failed: %+v err=%v", sessUpdated, err)
	}

	// End-to-end independent review lock -> hard refuse close -> claim verdict -> unlock -> close.
	workerDisp := runningList[2]
	revDisp, lockedItem, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   workerDisp.ID,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelHigh,
		Mode:         DispatchModePlan,
		Actor:        ActorChief,
	})
	if err != nil {
		t.Fatalf("CreateReviewDispatch: %v", err)
	}
	if revDisp.Role != DispatchRoleReviewer || revDisp.ReviewOfID != workerDisp.ID {
		t.Fatalf("unexpected review dispatch: %+v", revDisp)
	}
	if !lockedItem.ReviewLocked || lockedItem.Status != ItemStatusReviewing {
		t.Fatalf("expected locked reviewing item, got %+v", lockedItem)
	}

	// Attempt to close while review_locked must be hard-rejected.
	if _, err := st.CloseItem(ctx, lockedItem.ID, lockedItem.Version, ActorChief, "skip review"); !errors.Is(err, ErrReviewLocked) {
		t.Fatalf("CloseItem while review_locked err = %v, want ErrReviewLocked", err)
	}

	// Non-pass verdict cannot transition item directly to done.
	if _, _, err := st.ClaimReviewVerdict(ctx, ClaimReviewVerdictParams{
		ReviewDispatchID: revDisp.ID,
		Verdict:          DispatchVerdictRework,
		NextItemStatus:   ItemStatusDone,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("ClaimReviewVerdict(rework -> done) err = %v, want ErrInvalidTransition", err)
	}

	// Claim verdict atomically unlocks item and writes verdict_recorded event.
	claimedDisp, unlockedItem, err := st.ClaimReviewVerdict(ctx, ClaimReviewVerdictParams{
		ReviewDispatchID: revDisp.ID,
		Verdict:          DispatchVerdictPass,
		FinalSummary:     "Independent review passed all checks.",
		FinalReportPath:  "/tmp/review-report.md",
		NextItemStatus:   ItemStatusNeedsYou,
		NextNeedsYouKind: NeedsYouCodeReview,
		Actor:            ActorReviewer,
	})
	if err != nil {
		t.Fatalf("ClaimReviewVerdict: %v", err)
	}
	if claimedDisp.Verdict != DispatchVerdictPass || claimedDisp.State != DispatchStateDone {
		t.Fatalf("unexpected claimed review dispatch: %+v", claimedDisp)
	}
	if unlockedItem.ReviewLocked || unlockedItem.Status != ItemStatusNeedsYou || unlockedItem.NeedsYouKind != NeedsYouCodeReview || unlockedItem.SeenActed {
		t.Fatalf("expected unlocked unacted needs_you(code_review) item, got %+v", unlockedItem)
	}

	// Second claim on same review dispatch fails with ErrAlreadyResolved.
	if _, _, err := st.ClaimReviewVerdict(ctx, ClaimReviewVerdictParams{
		ReviewDispatchID: revDisp.ID,
		Verdict:          DispatchVerdictRework,
	}); !errors.Is(err, ErrAlreadyResolved) {
		t.Fatalf("duplicate ClaimReviewVerdict err = %v, want ErrAlreadyResolved", err)
	}

	// Now CloseItem succeeds.
	closedItem, err := st.CloseItem(ctx, unlockedItem.ID, unlockedItem.Version, ActorChief, "approved by user")
	if err != nil || closedItem.Status != ItemStatusDone {
		t.Fatalf("CloseItem after claim failed: %+v err=%v", closedItem, err)
	}

	// Worktree active count sanity check.
	wtCount, err := st.CountActiveWorktreeDispatches(ctx)
	if err != nil || wtCount < 0 || wtCount > maxSlots {
		t.Fatalf("unexpected CountActiveWorktreeDispatches: %d (err=%v)", wtCount, err)
	}
}

func TestPendingPermissionsRawRPCIDAndAtomicResolve(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "perm-space", Name: "Perm Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	it, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Perm Item", Status: ItemStatusWorking})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	disp, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-carbon",
		ThoughtLevel: ThoughtLevelMedium,
		Mode:         DispatchModeAuto,
		Goal:         "Run checks",
		DoneWhen:     "Done",
	})
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}

	// Unquoted invalid raw JSON rpc_request_id must be rejected.
	if _, err := st.CreatePendingPermission(ctx, CreatePendingPermissionParams{
		DispatchID:   disp.ID,
		ItemID:       it.ID,
		RPCRequestID: `jetski-acp-front:2`, // missing JSON quotes!
		ToolName:     "run_command",
		ToolTitle:    "git push",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid rpc_request_id err = %v, want ErrInvalidInput", err)
	}

	// Valid raw JSON string id (matching SPIKE_ACP_REPORT.md) persists verbatim.
	rawStringID := `"jetski-acp-front:2"`
	optionsJSON := `[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]`
	perm, err := st.CreatePendingPermission(ctx, CreatePendingPermissionParams{
		DispatchID:     disp.ID,
		ItemID:         it.ID,
		RPCRequestID:   rawStringID,
		ToolName:       "run_command",
		ToolTitle:      "git push origin main",
		ToolArgsJSON:   `{"CommandLine":"git push origin main"}`,
		OptionsJSON:    optionsJSON,
		AutoReviewJSON: `{"reason":"irreversible remote git write"}`,
	})
	if err != nil {
		t.Fatalf("CreatePendingPermission: %v", err)
	}

	fetched, err := st.GetPendingPermission(ctx, perm.ID)
	if err != nil {
		t.Fatalf("GetPendingPermission: %v", err)
	}
	if fetched.RPCRequestID != rawStringID {
		t.Fatalf("RPCRequestID = %q, want verbatim %q", fetched.RPCRequestID, rawStringID)
	}
	// Verify raw JSON string unmarshals back as a JSON string cleanly.
	var decodedRPCID string
	if err := json.Unmarshal([]byte(fetched.RPCRequestID), &decodedRPCID); err != nil || decodedRPCID != "jetski-acp-front:2" {
		t.Fatalf("json.Unmarshal(RPCRequestID) = %q, err=%v", decodedRPCID, err)
	}

	// Invalid optionId rejected without modifying pending status.
	if _, err := st.ResolvePendingPermission(ctx, perm.ID, "nonexistent_option", ActorUser); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid optionId err = %v, want ErrInvalidInput", err)
	}

	// 20 goroutines race to resolve the same permission: exactly 1 succeeds, 19 get ErrAlreadyResolved.
	var resolveWins, alreadyResolved atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		opt := "allow"
		if i%2 == 1 {
			opt = "deny"
		}
		go func(choice string) {
			defer wg.Done()
			_, rErr := st.ResolvePendingPermission(ctx, perm.ID, choice, ActorUser)
			switch {
			case rErr == nil:
				resolveWins.Add(1)
			case errors.Is(rErr, ErrAlreadyResolved):
				alreadyResolved.Add(1)
			default:
				t.Errorf("unexpected ResolvePendingPermission err: %v", rErr)
			}
		}(opt)
	}
	wg.Wait()
	if resolveWins.Load() != 1 || alreadyResolved.Load() != 19 {
		t.Fatalf("concurrent resolve wins=%d already=%d, want 1 and 19", resolveWins.Load(), alreadyResolved.Load())
	}

	// Expire after resolve must fail with ErrAlreadyResolved.
	if err := st.ExpirePendingPermission(ctx, perm.ID); !errors.Is(err, ErrAlreadyResolved) {
		t.Fatalf("ExpirePendingPermission after resolve err = %v, want ErrAlreadyResolved", err)
	}

	// Verify numeric raw JSON rpc_request_id + expiration path.
	perm2, err := st.CreatePendingPermission(ctx, CreatePendingPermissionParams{
		DispatchID:   disp.ID,
		ItemID:       it.ID,
		RPCRequestID: `42`,
		ToolName:     "run_command",
		ToolTitle:    "rm -rf /tmp/x",
	})
	if err != nil {
		t.Fatalf("CreatePendingPermission numeric id: %v", err)
	}
	if err := st.ExpirePendingPermission(ctx, perm2.ID); err != nil {
		t.Fatalf("ExpirePendingPermission: %v", err)
	}
	got2, err := st.GetPendingPermission(ctx, perm2.ID)
	if err != nil || got2.Status != PermissionStatusExpired || got2.ResolvedAt == nil {
		t.Fatalf("expected expired perm2, got %+v err=%v", got2, err)
	}

	// Verify audit trail recorded exactly 1 user_decided event from the 20-way race.
	events, err := st.ListItemEvents(ctx, it.ID, 0)
	if err != nil {
		t.Fatalf("ListItemEvents: %v", err)
	}
	decidedCount := 0
	for _, ev := range events {
		if ev.EventType == ItemEventUserDecided {
			decidedCount++
		}
	}
	if decidedCount != 1 {
		t.Fatalf("user_decided event count = %d, want 1", decidedCount)
	}
}

func TestTurnMetricsDailyAggregation(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "metrics-space", Name: "Metrics Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	it, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Metrics Item"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	disp, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-carbon",
		ThoughtLevel: ThoughtLevelHigh,
		Mode:         DispatchModeAuto,
		Goal:         "Build feature",
		DoneWhen:     "Tests green",
	})
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}

	loc := time.FixedZone("CST", 8*3600)
	day1 := time.Date(2026, 12, 23, 9, 30, 0, 0, loc)
	day1Late := time.Date(2026, 12, 23, 23, 55, 0, 0, loc)
	day2 := time.Date(2026, 12, 24, 0, 10, 0, 0, loc)

	records := []RecordTurnMetricParams{
		{
			ItemID:           it.ID,
			Role:             MetricRoleChief,
			Model:            "gemini-4-neon",
			InputTokens:      1000,
			CachedTokens:     500,
			OutputTokens:     200,
			ThoughtTokens:    50,
			HumanInterrupted: true,
			BoundaryChars:    180,
			CreatedAt:        day1,
		},
		{
			DispatchID:       disp.ID,
			ItemID:           it.ID,
			Role:             MetricRoleWorker,
			Model:            "gemini-4-carbon",
			InputTokens:      20000,
			CachedTokens:     15000,
			OutputTokens:     600,
			ThoughtTokens:    300,
			HumanInterrupted: true,
			BoundaryChars:    240,
			CreatedAt:        day1Late,
		},
		{
			DispatchID:       disp.ID,
			ItemID:           it.ID,
			Role:             MetricRoleReviewer,
			Model:            "gemini-4-neon",
			InputTokens:      4000,
			CachedTokens:     2000,
			OutputTokens:     150,
			ThoughtTokens:    100,
			HumanInterrupted: false,
			BoundaryChars:    0,
			CreatedAt:        day2,
		},
	}
	for _, r := range records {
		if _, err := st.RecordTurnMetric(ctx, r); err != nil {
			t.Fatalf("RecordTurnMetric: %v", err)
		}
	}

	sum1, err := st.GetDailyMetrics(ctx, day1)
	if err != nil {
		t.Fatalf("GetDailyMetrics(day1): %v", err)
	}
	if sum1.Date != "2026-12-23" {
		t.Fatalf("Date = %q, want 2026-12-23", sum1.Date)
	}
	if sum1.TurnCount != 2 || sum1.HumanInterruptions != 2 || sum1.BoundaryChars != 420 {
		t.Fatalf("unexpected day1 attention metrics: %+v", sum1)
	}
	if sum1.InputTokens != 21000 || sum1.CachedTokens != 15500 || sum1.OutputTokens != 800 || sum1.ThoughtTokens != 350 {
		t.Fatalf("unexpected day1 token metrics: %+v", sum1)
	}
	if sum1.TotalTokens != 21000+800+350 {
		t.Fatalf("day1 TotalTokens = %d, want %d", sum1.TotalTokens, 21000+800+350)
	}
	if sum1.ByRole[MetricRoleChief].InputTokens != 1000 || sum1.ByRole[MetricRoleWorker].InputTokens != 20000 {
		t.Fatalf("unexpected day1 ByRole breakdown: %+v", sum1.ByRole)
	}

	// List 3 days including an empty day (2026-12-25).
	day3 := time.Date(2026, 12, 25, 12, 0, 0, 0, loc)
	series, err := st.ListDailyMetrics(ctx, day1, day3)
	if err != nil {
		t.Fatalf("ListDailyMetrics: %v", err)
	}
	if len(series) != 3 {
		t.Fatalf("series len = %d, want 3", len(series))
	}
	if series[1].Date != "2026-12-24" || series[1].TurnCount != 1 || series[1].HumanInterruptions != 0 {
		t.Fatalf("unexpected day2 series entry: %+v", series[1])
	}
	if series[2].Date != "2026-12-25" || series[2].TurnCount != 0 || series[2].TotalTokens != 0 {
		t.Fatalf("unexpected empty day3 series entry: %+v", series[2])
	}
}

func TestMultiHandleConcurrentReadWriteWAL(t *testing.T) {
	st1, dbPath := openTestStore(t)
	ctx := context.Background()

	// Open a second independent Store handle against the same SQLite DB to test
	// cross-handle WAL + busy_timeout concurrency.
	st2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = st2.Close() }()

	sp, err := st1.CreateSpace(ctx, CreateSpaceParams{Slug: "wal-space", Name: "WAL Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// Writers across both Store handles + concurrent readers.
	for g := 0; g < 8; g++ {
		wg.Add(1)
		gid := g
		handle := st1
		if g%2 == 1 {
			handle = st2
		}
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if _, err := handle.AddWorkingState(ctx, AddWorkingStateParams{
					Scope:   SpaceScope(sp.ID),
					Kind:    WorkingStateKindConstraint,
					Content: fmt.Sprintf("g%d-i%d constraint", gid, i),
				}); err != nil {
					errCh <- fmt.Errorf("writer g%d-i%d: %w", gid, i, err)
					return
				}
				if _, err := handle.RecordTurnMetric(ctx, RecordTurnMetricParams{
					Role:        MetricRoleWorker,
					Model:       "gemini-4-carbon",
					InputTokens: 100,
				}); err != nil {
					errCh <- fmt.Errorf("metric g%d-i%d: %w", gid, i, err)
					return
				}
			}
		}()
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		handle := st1
		if r%2 == 1 {
			handle = st2
		}
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := handle.QueryActiveWorkingStateBudget(ctx, []string{GlobalScope, SpaceScope(sp.ID)}, 500, time.Now().UTC()); err != nil {
					errCh <- fmt.Errorf("reader budget: %w", err)
					return
				}
				if _, err := handle.GetDailyMetrics(ctx, time.Now().UTC()); err != nil {
					errCh <- fmt.Errorf("reader metrics: %w", err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent WAL error: %v", err)
	}

	entries, err := st1.ListWorkingState(ctx, ListWorkingStateFilter{Scopes: []string{SpaceScope(sp.ID)}})
	if err != nil {
		t.Fatalf("ListWorkingState: %v", err)
	}
	if len(entries) != 80 {
		t.Fatalf("working_state count = %d, want 80", len(entries))
	}
	metrics, err := st1.GetDailyMetrics(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("GetDailyMetrics: %v", err)
	}
	if metrics.TurnCount != 80 || metrics.InputTokens != 8000 {
		t.Fatalf("unexpected concurrent metrics: %+v", metrics)
	}
}

func TestOpenPathWithSpacesAndSingleOversizedWorkingStateBudget(t *testing.T) {
	spacedDir := filepath.Join(t.TempDir(), "my rex bots dir")
	dbPath := filepath.Join(spacedDir, "state.sqlite")
	ctx := context.Background()

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(path with spaces): %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify foreign_keys is enabled on multiple pooled connections.
	conns := make([]interface{ Close() error }, 0, 3)
	for i := 0; i < 3; i++ {
		c, err := st.DB().Conn(ctx)
		if err != nil {
			t.Fatalf("Conn #%d: %v", i, err)
		}
		conns = append(conns, c)
		var fk int
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("PRAGMA foreign_keys on conn #%d: %v", i, err)
		}
		if fk != 1 {
			t.Fatalf("conn #%d foreign_keys = %d, want 1", i, fk)
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}

	// Single oversized active working_state entry must still return 1 truncated entry within budget.
	if _, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindConstraint,
		Content: strings.Repeat("重要约束规则 ", 80),
	}); err != nil {
		t.Fatalf("AddWorkingState oversized: %v", err)
	}
	res, err := st.QueryActiveWorkingStateBudget(ctx, []string{GlobalScope}, 30, time.Now().UTC())
	if err != nil {
		t.Fatalf("QueryActiveWorkingStateBudget: %v", err)
	}
	if !res.Truncated || len(res.Entries) != 1 || res.TotalTokens > 30 {
		t.Fatalf("unexpected oversized budget result: %+v", res)
	}

	// Verify truncateToTokenBudget strictly honors maxTokens=1 (regression check).
	if got := truncateToTokenBudget("abcdefg", 1); got != "…" || EstimateTokens(got) > 1 {
		t.Fatalf("truncateToTokenBudget(max=1) = %q (tokens=%d), want single ellipsis <=1 token", got, EstimateTokens(got))
	}
	if got := truncateToTokenBudget("超长中文测试文本", 1); got != "…" || EstimateTokens(got) > 1 {
		t.Fatalf("truncateToTokenBudget(zh, max=1) = %q (tokens=%d), want <=1 token", got, EstimateTokens(got))
	}
}

func TestStoreReviewAndOwnershipInvariants(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp1, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "inv-space-1", Name: "Space 1"})
	if err != nil {
		t.Fatalf("CreateSpace sp1: %v", err)
	}
	sp2, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "inv-space-2", Name: "Space 2"})
	if err != nil {
		t.Fatalf("CreateSpace sp2: %v", err)
	}

	it1, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp1.ID, Title: "Item 1", Status: ItemStatusWorking})
	if err != nil {
		t.Fatalf("CreateItem it1: %v", err)
	}
	it2, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp2.ID, Title: "Item 2", Status: ItemStatusWorking})
	if err != nil {
		t.Fatalf("CreateItem it2: %v", err)
	}

	// 1. Cross-space dispatch creation must fail even though both FKs exist.
	if _, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it1.ID,
		SpaceID:      sp2.ID, // mismatched space!
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-carbon",
		ThoughtLevel: ThoughtLevelMedium,
		Mode:         DispatchModeAuto,
		Goal:         "g",
		DoneWhen:     "d",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cross-space CreateDispatch err = %v, want ErrInvalidInput", err)
	}

	w1, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it1.ID,
		SpaceID:      sp1.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-carbon",
		ThoughtLevel: ThoughtLevelMedium,
		Mode:         DispatchModeAuto,
		Goal:         "implement feature",
		DoneWhen:     "tests pass",
	})
	if err != nil {
		t.Fatalf("CreateDispatch w1: %v", err)
	}

	// 2. Cross-item pending permission must fail even though both dispatch & item exist.
	if _, err := st.CreatePendingPermission(ctx, CreatePendingPermissionParams{
		DispatchID:   w1.ID,
		ItemID:       it2.ID, // mismatched item!
		RPCRequestID: `"req:99"`,
		ToolName:     "run_command",
		ToolTitle:    "git push",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cross-item CreatePendingPermission err = %v, want ErrInvalidInput", err)
	}

	// 3. CreateReviewDispatch from needs_you must clear needs_you_kind and mark seen_acted=true,
	//    and reject invalid transitions (e.g. from planned).
	plannedItem, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp1.ID, Title: "Planned item"})
	if err != nil {
		t.Fatalf("CreateItem plannedItem: %v", err)
	}
	plannedDisp, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       plannedItem.ID,
		SpaceID:      sp1.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-carbon",
		ThoughtLevel: ThoughtLevelLow,
		Mode:         DispatchModeAuto,
		Goal:         "g",
		DoneWhen:     "d",
	})
	if err != nil {
		t.Fatalf("CreateDispatch plannedDisp: %v", err)
	}
	if _, _, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   plannedDisp.ID,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelHigh,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("CreateReviewDispatch from planned err = %v, want ErrInvalidTransition", err)
	}

	it1, err = st.SetItemNeedsYou(ctx, SetNeedsYouParams{
		ItemID:          it1.ID,
		ExpectedVersion: it1.Version,
		Kind:            NeedsYouQuestion,
		Summary:         "need input",
		Question:        "proceed?",
	})
	if err != nil {
		t.Fatalf("SetItemNeedsYou: %v", err)
	}
	rev1, lockedIt1, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   w1.ID,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelHigh,
	})
	if err != nil {
		t.Fatalf("CreateReviewDispatch from needs_you: %v", err)
	}
	if lockedIt1.Status != ItemStatusReviewing || lockedIt1.NeedsYouKind != "" || !lockedIt1.ReviewLocked || !lockedIt1.SeenActed {
		t.Fatalf("expected clean reviewing item with empty needs_you_kind, got %+v", lockedIt1)
	}

	// Concurrent second active reviewer on the same item must be rejected.
	if _, _, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   w1.ID,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelHigh,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second active reviewer err = %v, want ErrConflict", err)
	}

	// 4. Failed or canceled reviewer dispatch cannot be claimed via ClaimReviewVerdict.
	if _, err := st.CompleteDispatch(ctx, CompleteDispatchParams{
		DispatchID: rev1.ID,
		State:      DispatchStateFailed,
	}); err != nil {
		t.Fatalf("CompleteDispatch(failed): %v", err)
	}
	if _, _, err := st.ClaimReviewVerdict(ctx, ClaimReviewVerdictParams{
		ReviewDispatchID: rev1.ID,
		Verdict:          DispatchVerdictPass,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("ClaimReviewVerdict on failed reviewer err = %v, want ErrInvalidTransition", err)
	}
	stillLocked, err := st.GetItem(ctx, it1.ID)
	if err != nil || !stillLocked.ReviewLocked {
		t.Fatalf("item should remain review_locked after rejected claim on failed reviewer: %+v err=%v", stillLocked, err)
	}

	// A new reviewer dispatch can now be created since rev1 failed; claiming it unlocks cleanly.
	rev2, _, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   w1.ID,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelHigh,
	})
	if err != nil {
		t.Fatalf("CreateReviewDispatch retry rev2: %v", err)
	}
	_, unlocked, err := st.ClaimReviewVerdict(ctx, ClaimReviewVerdictParams{
		ReviewDispatchID: rev2.ID,
		Verdict:          DispatchVerdictPass,
		NextItemStatus:   ItemStatusNeedsYou,
		NextNeedsYouKind: NeedsYouCodeReview,
	})
	if err != nil || unlocked.ReviewLocked {
		t.Fatalf("ClaimReviewVerdict rev2 failed: unlocked=%+v err=%v", unlocked, err)
	}
}

func TestWorkingStateDualBucket7030Quota(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	// Case 1: Flood Bucket A (constraints/corrections) with newer entries AFTER seeding
	// older open_question / context_gap entries. Without 70/30 dual-bucket floor, the
	// newer constraints would completely evict Bucket B.
	q1, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindOpenQuestion,
		Content: "Open question 1: should API retries use jittered exponential backoff?",
	})
	if err != nil {
		t.Fatalf("AddWorkingState q1: %v", err)
	}
	g1, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   GlobalScope,
		Kind:    WorkingStateKindContextGap,
		Content: "Context gap 1: missing production rate-limit ceiling for webhook endpoint.",
	})
	if err != nil {
		t.Fatalf("AddWorkingState g1: %v", err)
	}

	// Ensure constraints have strictly later timestamps so pure recency ordering would push q1/g1 out.
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 12; i++ {
		kind := WorkingStateKindConstraint
		if i%2 == 1 {
			kind = WorkingStateKindCorrection
		}
		if _, err := st.AddWorkingState(ctx, AddWorkingStateParams{
			Scope:   GlobalScope,
			Kind:    kind,
			Content: fmt.Sprintf("Constraint %02d: %s", i, strings.Repeat("ruleword ", 28)),
		}); err != nil {
			t.Fatalf("AddWorkingState constraint %d: %v", i, err)
		}
	}

	res, err := st.QueryActiveWorkingStateBudget(ctx, []string{GlobalScope}, 200, time.Now().UTC())
	if err != nil {
		t.Fatalf("QueryActiveWorkingStateBudget: %v", err)
	}
	if res.TotalTokens > 200 {
		t.Fatalf("TotalTokens=%d exceeds budget 200", res.TotalTokens)
	}
	if !res.Truncated || res.OmittedCount == 0 {
		t.Fatalf("expected truncated dual-bucket result, got %+v", res)
	}
	var gotA, gotB int
	var hasQ1, hasG1 bool
	for _, e := range res.Entries {
		switch e.Kind {
		case WorkingStateKindOpenQuestion, WorkingStateKindContextGap:
			gotB++
			if e.ID == q1.ID {
				hasQ1 = true
			}
			if e.ID == g1.ID {
				hasG1 = true
			}
		default:
			gotA++
		}
	}
	if gotA == 0 || gotB == 0 || !hasQ1 || !hasG1 {
		t.Fatalf("70/30 floor failed: gotA=%d gotB=%d hasQ1=%v hasG1=%v entries=%d", gotA, gotB, hasQ1, hasG1, len(res.Entries))
	}

	// Case 2: Unused Bucket A budget lends freely to Bucket B (space scope with ONLY open_questions).
	spOnlyB := SpaceScope("sp_only_b")
	for i := 0; i < 6; i++ {
		if _, err := st.AddWorkingState(ctx, AddWorkingStateParams{
			Scope:   spOnlyB,
			Kind:    WorkingStateKindOpenQuestion,
			Content: fmt.Sprintf("Question %d: %s", i, strings.Repeat("detail ", 12)),
		}); err != nil {
			t.Fatalf("AddWorkingState spOnlyB %d: %v", i, err)
		}
	}
	resB, err := st.QueryActiveWorkingStateBudget(ctx, []string{spOnlyB}, 180, time.Now().UTC())
	if err != nil {
		t.Fatalf("QueryActiveWorkingStateBudget(only B): %v", err)
	}
	// 30% of 180 = 54 tokens (only 1-2 entries), but borrowing Bucket A's unused 70% allows >3 entries.
	if len(resB.Entries) < 4 || resB.TotalTokens <= 60 || resB.TotalTokens > 180 {
		t.Fatalf("expected Bucket B to borrow unused Bucket A budget: len=%d tokens=%d", len(resB.Entries), resB.TotalTokens)
	}

	// Case 3: Single oversized open_question (> 30% floor) still gets guaranteed truncated slot when Bucket A is full.
	spOversized := SpaceScope("sp_oversized_b")
	if _, err := st.AddWorkingState(ctx, AddWorkingStateParams{
		Scope:   spOversized,
		Kind:    WorkingStateKindOpenQuestion,
		Content: "CRITICAL_OPEN_Q: " + strings.Repeat("questionword ", 80), // > 60 tokens
	}); err != nil {
		t.Fatalf("AddWorkingState oversized Q: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 6; i++ {
		if _, err := st.AddWorkingState(ctx, AddWorkingStateParams{
			Scope:   spOversized,
			Kind:    WorkingStateKindConstraint,
			Content: fmt.Sprintf("C%d: %s", i, strings.Repeat("rule ", 30)),
		}); err != nil {
			t.Fatalf("AddWorkingState spOversized constraint %d: %v", i, err)
		}
	}
	resOver, err := st.QueryActiveWorkingStateBudget(ctx, []string{spOversized}, 160, time.Now().UTC())
	if err != nil {
		t.Fatalf("QueryActiveWorkingStateBudget(oversized): %v", err)
	}
	foundOversizedQ := false
	for _, e := range resOver.Entries {
		if e.Kind == WorkingStateKindOpenQuestion && strings.Contains(e.Content, "CRITICAL_OPEN_Q") {
			foundOversizedQ = true
		}
	}
	if !foundOversizedQ || resOver.TotalTokens > 160 {
		t.Fatalf("oversized open_question was evicted or exceeded budget: found=%v total=%d", foundOversizedQ, resOver.TotalTokens)
	}
}

func TestDispatchWorkspaceModeVerbatimAndMachineCheck(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "bunny-ws", Name: "Bunny Workspace"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	it, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Adaptive WS", Status: ItemStatusWorking})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Invalid workspace_mode rejected.
	if _, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:        it.ID,
		SpaceID:       sp.ID,
		Role:          DispatchRoleWorker,
		Model:         "gemini-4-neon",
		ThoughtLevel:  ThoughtLevelMedium,
		Mode:          DispatchModeAuto,
		RepoPath:      "/repo/a",
		WorkspaceMode: "invalid-mode",
		Goal:          "g",
		DoneWhen:      "d",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid workspace_mode err = %v, want ErrInvalidInput", err)
	}

	// Worker 1 in repo A (auto) -> resolves to direct when running alone.
	w1, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:          it.ID,
		SpaceID:         sp.ID,
		Role:            DispatchRoleWorker,
		Model:           "gemini-4-neon",
		ThoughtLevel:    ThoughtLevelMedium,
		Mode:            DispatchModeAuto,
		RepoPath:        "/repo/a/",
		State:           DispatchStateRunning,
		WorkspaceMode:   WorkspaceModeAuto,
		VerbatimRequest: "Please fix login timeout without changing token format.",
		Goal:            "Fix login timeout",
		DoneWhen:        "Tests pass",
	})
	if err != nil {
		t.Fatalf("CreateDispatch w1: %v", err)
	}
	mode1, err := st.ResolveWorkerWorkspaceMode(ctx, w1.ID, w1.WorkspaceMode, w1.RepoPath)
	if err != nil || mode1 != WorkspaceModeDirect {
		t.Fatalf("w1 ResolveWorkerWorkspaceMode = %q (err=%v), want direct", mode1, err)
	}

	// Worker 2 in same repo A (normalized path without trailing slash) -> auto resolves to worktree!
	w2, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelMedium,
		Mode:         DispatchModeAuto,
		RepoPath:     "/repo/a",
		State:        DispatchStateRunning,
		Goal:         "Second concurrent task",
		DoneWhen:     "Tests pass",
	})
	if err != nil {
		t.Fatalf("CreateDispatch w2: %v", err)
	}
	mode2, err := st.ResolveWorkerWorkspaceMode(ctx, w2.ID, WorkspaceModeAuto, w2.RepoPath)
	if err != nil || mode2 != WorkspaceModeWorktree {
		t.Fatalf("w2 ResolveWorkerWorkspaceMode = %q (err=%v), want worktree", mode2, err)
	}

	// Worker 3 in different repo B -> auto resolves to direct!
	w3, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       it.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Model:        "gemini-4-neon",
		ThoughtLevel: ThoughtLevelMedium,
		Mode:         DispatchModeAuto,
		RepoPath:     "/repo/b",
		State:        DispatchStateRunning,
		Goal:         "Other repo task",
		DoneWhen:     "Tests pass",
	})
	if err != nil {
		t.Fatalf("CreateDispatch w3: %v", err)
	}
	mode3, err := st.ResolveWorkerWorkspaceMode(ctx, w3.ID, WorkspaceModeAuto, w3.RepoPath)
	if err != nil || mode3 != WorkspaceModeDirect {
		t.Fatalf("w3 ResolveWorkerWorkspaceMode = %q (err=%v), want direct", mode3, err)
	}

	// MachineCheckJSON persisted via CompleteDispatch and inherited by CreateReviewDispatch along with VerbatimRequest.
	mcJSON := `{"passed":true,"checked_files":2,"summary":"PASS (2 files)"}`
	w1Done, err := st.CompleteDispatch(ctx, CompleteDispatchParams{
		DispatchID:       w1.ID,
		State:            DispatchStateDone,
		FinalSummary:     "done",
		MachineCheckJSON: mcJSON,
	})
	if err != nil {
		t.Fatalf("CompleteDispatch w1: %v", err)
	}
	if w1Done.MachineCheckJSON != mcJSON || w1Done.WorkspaceMode != WorkspaceModeDirect || w1Done.VerbatimRequest != "Please fix login timeout without changing token format." {
		t.Fatalf("unexpected w1Done fields: %+v", w1Done)
	}

	rev, _, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID:   w1.ID,
		Model:        "gemini-helium",
		ThoughtLevel: ThoughtLevelLow,
	})
	if err != nil {
		t.Fatalf("CreateReviewDispatch: %v", err)
	}
	if rev.VerbatimRequest != w1Done.VerbatimRequest || rev.MachineCheckJSON != mcJSON || rev.WorkspaceMode != WorkspaceModeDirect {
		t.Fatalf("reviewer did not inherit verbatim/machine_check/workspace_mode: %+v", rev)
	}
}
