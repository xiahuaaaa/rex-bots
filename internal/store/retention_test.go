package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestRunRetentionSweep_ProtectsActiveAndPrunesOldCompleted(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	repo := t.TempDir()
	sp, err := st.CreateSpace(ctx, CreateSpaceParams{
		Slug:      "ret-space",
		Name:      "Retention Space",
		RepoPaths: []string{repo},
	})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	activeItem, err := st.CreateItem(ctx, CreateItemParams{
		SpaceID: sp.ID,
		Title:   "Active work",
	})
	if err != nil {
		t.Fatalf("CreateItem active: %v", err)
	}
	doneItem, err := st.CreateItem(ctx, CreateItemParams{
		SpaceID: sp.ID,
		Title:   "Completed work",
		Status:  ItemStatusDone,
	})
	if err != nil {
		t.Fatalf("CreateItem done: %v", err)
	}

	activeDisp, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       activeItem.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Harness:      "claude",
		Model:        "claude-sonnet",
		ThoughtLevel: ThoughtLevelLow,
		Mode:         DispatchModeAcceptEdits,
		Goal:         "work",
		DoneWhen:     "done",
		RepoPath:     repo,
	})
	if err != nil {
		t.Fatalf("CreateDispatch active: %v", err)
	}
	doneDisp, err := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID:       doneItem.ID,
		SpaceID:      sp.ID,
		Role:         DispatchRoleWorker,
		Harness:      "claude",
		Model:        "claude-sonnet",
		ThoughtLevel: ThoughtLevelLow,
		Mode:         DispatchModeAcceptEdits,
		Goal:         "old work",
		DoneWhen:     "done",
		RepoPath:     repo,
	})
	if err != nil {
		t.Fatalf("CreateDispatch done: %v", err)
	}
	if _, err := st.UpdateDispatchState(ctx, doneDisp.ID, DispatchStateRunning); err != nil {
		t.Fatalf("running: %v", err)
	}
	if _, err := st.CompleteDispatch(ctx, CompleteDispatchParams{
		DispatchID:   doneDisp.ID,
		State:        DispatchStateDone,
		FinalSummary: "done",
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}

	oldTS := formatTime(time.Now().UTC().Add(-45 * 24 * time.Hour))
	freshTS := formatTime(time.Now().UTC().Add(-1 * time.Hour))

	// Seed channel_outbox:
	// 1. Old sent row referencing done item -> SHOULD be pruned.
	// 2. Old sent row referencing active item -> MUST be protected.
	// 3. Fresh sent row referencing done item -> MUST be kept.
	// 4. Old pending row -> MUST be kept.
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO channel_outbox (id, channel, dedupe_key, recipient, item_id, body, status, created_at)
		VALUES
		  ('ob-prune', 'imessage', 'dk-1', 'u', ?, 'old', 'sent', ?),
		  ('ob-protect', 'imessage', 'dk-2', 'u', ?, 'active', 'sent', ?),
		  ('ob-fresh', 'imessage', 'dk-3', 'u', ?, 'fresh', 'sent', ?),
		  ('ob-pending', 'imessage', 'dk-4', 'u', ?, 'pending', 'pending', ?)
	`, doneItem.ID, oldTS,
		activeItem.ID, oldTS,
		doneItem.ID, freshTS,
		doneItem.ID, oldTS)
	if err != nil {
		t.Fatalf("seed channel_outbox: %v", err)
	}

	// Seed chief_inbox:
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO chief_inbox (id, kind, item_id, dispatch_id, summary, status, created_at)
		VALUES
		  ('ci-prune', 'worker', ?, ?, 'old', 'delivered', ?),
		  ('ci-protect', 'worker', ?, ?, 'active', 'delivered', ?),
		  ('ci-pending', 'worker', ?, ?, 'pending', 'pending', ?)
	`, doneItem.ID, doneDisp.ID, oldTS,
		activeItem.ID, activeDisp.ID, oldTS,
		doneItem.ID, doneDisp.ID, oldTS)
	if err != nil {
		t.Fatalf("seed chief_inbox: %v", err)
	}

	// Seed turn_metrics:
	_, err = st.db.ExecContext(ctx, `
		INSERT INTO turn_metrics (dispatch_id, item_id, role, model, created_at)
		VALUES
		  (?, ?, 'worker', 'claude-sonnet', ?),
		  (?, ?, 'worker', 'claude-sonnet', ?)
	`, doneDisp.ID, doneItem.ID, oldTS,
		activeDisp.ID, activeItem.ID, oldTS)
	if err != nil {
		t.Fatalf("seed turn_metrics: %v", err)
	}

	// Trigger a foreground write right before sweep so yield triggers (>= 100ms).
	if _, err := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Foreground write"}); err != nil {
		t.Fatalf("foreground write: %v", err)
	}

	start := time.Now()
	rep, err := st.RunRetentionSweep(ctx, RetentionConfig{
		TimeBudget:          5 * time.Second,
		MaxRowsPerSweep:     2000,
		YieldDuration:       100 * time.Millisecond,
		BatchSize:           50,
		OutboxRetention:     14 * 24 * time.Hour,
		ChiefInboxRetention: 14 * 24 * time.Hour,
		MetricsRetention:    30 * 24 * time.Hour,
	}, time.Now().UTC())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunRetentionSweep: %v", err)
	}
	if rep.PrunedOutbox != 1 || rep.PrunedChiefInbox != 1 || rep.PrunedMetrics != 1 || rep.TotalPruned != 3 {
		t.Fatalf("unexpected retention report: %+v", rep)
	}
	if !rep.Vacuumed {
		t.Fatalf("expected incremental_vacuum to run, rep=%+v", rep)
	}
	if rep.YieldCount < 1 || elapsed < 90*time.Millisecond {
		t.Fatalf("expected foreground-write yield >= 100ms, yieldCount=%d elapsed=%v", rep.YieldCount, elapsed)
	}

	// Verify protected & fresh rows still exist.
	var count int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_outbox WHERE id IN ('ob-protect','ob-fresh','ob-pending')`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("channel_outbox remaining=%d err=%v (want 3)", count, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chief_inbox WHERE id IN ('ci-protect','ci-pending')`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("chief_inbox remaining=%d err=%v (want 2)", count, err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turn_metrics WHERE dispatch_id = ?`, activeDisp.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("turn_metrics protected remaining=%d err=%v (want 1)", count, err)
	}
}

func TestRunRetentionSweep_RowCapAndOverlap(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "cap.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	oldTS := formatTime(time.Now().UTC().Add(-45 * 24 * time.Hour))
	for i := 0; i < 15; i++ {
		_, err := st.db.ExecContext(ctx, `
			INSERT INTO channel_outbox (id, channel, dedupe_key, recipient, body, status, created_at)
			VALUES (?, 'imessage', ?, 'u', 'old', 'sent', ?)`,
			fmt.Sprintf("ob-%02d", i), fmt.Sprintf("dk-cap-%02d", i), oldTS)
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	rep, err := st.RunRetentionSweep(ctx, RetentionConfig{
		TimeBudget:      5 * time.Second,
		MaxRowsPerSweep: 5,
		BatchSize:       3,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("RunRetentionSweep: %v", err)
	}
	if rep.TotalPruned != 5 || !rep.BudgetExhausted {
		t.Fatalf("expected cap at 5 rows with BudgetExhausted=true, got %+v", rep)
	}

	// Single-lane overlap check: lock retentionMu and confirm immediate skip.
	st.retentionMu.Lock()
	rep2, err := st.RunRetentionSweep(ctx, RetentionConfig{}, time.Now().UTC())
	st.retentionMu.Unlock()
	if err != nil || !rep2.SkippedOverlap {
		t.Fatalf("expected SkippedOverlap=true, got rep=%+v err=%v", rep2, err)
	}
}
