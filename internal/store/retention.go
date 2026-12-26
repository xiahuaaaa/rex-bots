package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	// DefaultRetentionTimeBudget caps wall-clock time spent in a single retention sweep.
	DefaultRetentionTimeBudget = 10 * time.Second

	// DefaultRetentionMaxRows caps total rows deleted in a single retention sweep.
	DefaultRetentionMaxRows = 2000

	// DefaultRetentionYieldDuration is the minimum yield sleep when foreground
	// SQLite writes are active.
	DefaultRetentionYieldDuration = 100 * time.Millisecond

	// DefaultRetentionBatchSize is the per-transaction batch size for incremental deletes.
	DefaultRetentionBatchSize = 200

	// DefaultOutboxRetention / DefaultChiefInboxRetention / DefaultMetricsRetention
	// define how long completed rows are kept before pruning.
	DefaultOutboxRetention     = 14 * 24 * time.Hour
	DefaultChiefInboxRetention = 14 * 24 * time.Hour
	DefaultMetricsRetention    = 30 * 24 * time.Hour
)

// RetentionConfig configures a bounded, yielding background storage retention sweep.
type RetentionConfig struct {
	TimeBudget          time.Duration
	MaxRowsPerSweep     int
	YieldDuration       time.Duration
	BatchSize           int
	OutboxRetention     time.Duration
	ChiefInboxRetention time.Duration
	MetricsRetention    time.Duration
	VacuumPages         int
}

func (c RetentionConfig) withDefaults() RetentionConfig {
	if c.TimeBudget <= 0 {
		c.TimeBudget = DefaultRetentionTimeBudget
	}
	if c.MaxRowsPerSweep <= 0 {
		c.MaxRowsPerSweep = DefaultRetentionMaxRows
	}
	if c.YieldDuration < DefaultRetentionYieldDuration {
		c.YieldDuration = DefaultRetentionYieldDuration
	}
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultRetentionBatchSize
	}
	if c.BatchSize > c.MaxRowsPerSweep {
		c.BatchSize = c.MaxRowsPerSweep
	}
	if c.OutboxRetention <= 0 {
		c.OutboxRetention = DefaultOutboxRetention
	}
	if c.ChiefInboxRetention <= 0 {
		c.ChiefInboxRetention = DefaultChiefInboxRetention
	}
	if c.MetricsRetention <= 0 {
		c.MetricsRetention = DefaultMetricsRetention
	}
	if c.VacuumPages <= 0 {
		c.VacuumPages = 64
	}
	return c
}

// RetentionReport summarizes work performed during a single retention sweep.
type RetentionReport struct {
	PrunedOutbox     int
	PrunedChiefInbox int
	PrunedMetrics    int
	TotalPruned      int
	YieldCount       int
	Vacuumed         bool
	BudgetExhausted  bool
	SkippedOverlap   bool
}

// ProtectedIDs holds active Item and Dispatch IDs that must never be pruned.
type ProtectedIDs struct {
	Items      map[string]struct{}
	Dispatches map[string]struct{}
}

// ListProtectedIDs returns all non-terminal Item IDs and non-terminal Dispatch IDs.
func (s *Store) ListProtectedIDs(ctx context.Context) (ProtectedIDs, error) {
	res := ProtectedIDs{
		Items:      make(map[string]struct{}),
		Dispatches: make(map[string]struct{}),
	}

	itemRows, err := s.db.QueryContext(ctx, `
		SELECT id FROM items WHERE status NOT IN ('done', 'canceled')`)
	if err != nil {
		return res, fmt.Errorf("store: list protected items: %w", err)
	}
	for itemRows.Next() {
		var id string
		if sErr := itemRows.Scan(&id); sErr != nil {
			_ = itemRows.Close()
			return res, sErr
		}
		res.Items[id] = struct{}{}
	}
	if rErr := itemRows.Err(); rErr != nil {
		_ = itemRows.Close()
		return res, rErr
	}
	_ = itemRows.Close()

	dispRows, err := s.db.QueryContext(ctx, `
		SELECT id FROM dispatches WHERE state NOT IN ('done', 'failed', 'canceled', 'stopped')`)
	if err != nil {
		return res, fmt.Errorf("store: list protected dispatches: %w", err)
	}
	for dispRows.Next() {
		var id string
		if sErr := dispRows.Scan(&id); sErr != nil {
			_ = dispRows.Close()
			return res, sErr
		}
		res.Dispatches[id] = struct{}{}
	}
	if rErr := dispRows.Err(); rErr != nil {
		_ = dispRows.Close()
		return res, rErr
	}
	_ = dispRows.Close()

	return res, nil
}

// RunRetentionSweep executes a single-lane, time- and row-bounded retention sweep
// that yields (>= 100ms) when foreground SQLite writes are occurring, protects all
// active Item/Dispatch IDs, prunes old completed outbox/inbox/metrics rows, and
// runs PRAGMA incremental_vacuum.
func (s *Store) RunRetentionSweep(ctx context.Context, cfg RetentionConfig, now time.Time) (RetentionReport, error) {
	var rep RetentionReport
	if !s.retentionMu.TryLock() {
		rep.SkippedOverlap = true
		return rep, nil
	}
	defer s.retentionMu.Unlock()

	cfg = cfg.withDefaults()
	if now.IsZero() {
		now = nowUTC()
	} else {
		now = now.UTC()
	}
	deadline := time.Now().Add(cfg.TimeBudget)

	protected, err := s.ListProtectedIDs(ctx)
	if err != nil {
		return rep, err
	}

	maybeYield := func() error {
		if s.RecentForegroundWrite(cfg.YieldDuration) {
			rep.YieldCount++
			t := time.NewTimer(cfg.YieldDuration)
			defer t.Stop()
			select {
			case <-t.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}

	remaining := func() int {
		if time.Now().After(deadline) {
			rep.BudgetExhausted = true
			return 0
		}
		rem := cfg.MaxRowsPerSweep - rep.TotalPruned
		if rem <= 0 {
			rep.BudgetExhausted = true
			return 0
		}
		if rem > cfg.BatchSize {
			return cfg.BatchSize
		}
		return rem
	}

	// 1. Prune old completed channel_outbox rows (excluding protected item/dispatch IDs).
	outboxCutoff := formatTime(now.Add(-cfg.OutboxRetention))
	var outboxCurTS, outboxCurID string
	for {
		batch := remaining()
		if batch == 0 {
			break
		}
		if err := maybeYield(); err != nil {
			return rep, err
		}
		deleted, nextTS, nextID, exhausted, err := s.pruneOutboxBatch(ctx, outboxCutoff, outboxCurTS, outboxCurID, batch, protected)
		if err != nil {
			return rep, err
		}
		rep.PrunedOutbox += deleted
		rep.TotalPruned += deleted
		outboxCurTS, outboxCurID = nextTS, nextID
		if exhausted {
			break
		}
	}

	// 2. Prune old completed chief_inbox rows (excluding protected item/dispatch IDs).
	inboxCutoff := formatTime(now.Add(-cfg.ChiefInboxRetention))
	var inboxCurTS, inboxCurID string
	for {
		batch := remaining()
		if batch == 0 {
			break
		}
		if err := maybeYield(); err != nil {
			return rep, err
		}
		deleted, nextTS, nextID, exhausted, err := s.pruneChiefInboxBatch(ctx, inboxCutoff, inboxCurTS, inboxCurID, batch, protected)
		if err != nil {
			return rep, err
		}
		rep.PrunedChiefInbox += deleted
		rep.TotalPruned += deleted
		inboxCurTS, inboxCurID = nextTS, nextID
		if exhausted {
			break
		}
	}

	// 3. Prune old turn_metrics rows (excluding protected item/dispatch IDs).
	metricsCutoff := formatTime(now.Add(-cfg.MetricsRetention))
	var metricsLastID int64
	for {
		batch := remaining()
		if batch == 0 {
			break
		}
		if err := maybeYield(); err != nil {
			return rep, err
		}
		deleted, nextID, exhausted, err := s.pruneMetricsBatch(ctx, metricsCutoff, metricsLastID, batch, protected)
		if err != nil {
			return rep, err
		}
		rep.PrunedMetrics += deleted
		rep.TotalPruned += deleted
		metricsLastID = nextID
		if exhausted {
			break
		}
	}

	// 4. Incremental vacuum when time budget remains and auto_vacuum == INCREMENTAL (2).
	if time.Now().Before(deadline) {
		if err := maybeYield(); err != nil {
			return rep, err
		}
		var autoVacuumMode int
		if err := s.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuumMode); err == nil && autoVacuumMode == 2 {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", cfg.VacuumPages)); err == nil {
				rep.Vacuumed = true
			}
		}
	}

	return rep, nil
}

func (s *Store) pruneOutboxBatch(ctx context.Context, cutoff, cursorTS, cursorID string, limit int, protected ProtectedIDs) (deleted int, nextTS, nextID string, exhausted bool, err error) {
	pageLimit := limit * 2
	var rows *sql.Rows
	if cursorID == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, created_at, COALESCE(item_id, ''), COALESCE(dispatch_id, '')
			FROM channel_outbox
			WHERE status IN ('sent', 'failed', 'expired', 'dismissed') AND created_at < ?
			ORDER BY created_at ASC, id ASC
			LIMIT ?`, cutoff, pageLimit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, created_at, COALESCE(item_id, ''), COALESCE(dispatch_id, '')
			FROM channel_outbox
			WHERE status IN ('sent', 'failed', 'expired', 'dismissed') AND created_at < ?
			  AND (created_at > ? OR (created_at = ? AND id > ?))
			ORDER BY created_at ASC, id ASC
			LIMIT ?`, cutoff, cursorTS, cursorTS, cursorID, pageLimit)
	}
	if err != nil {
		return 0, cursorTS, cursorID, true, fmt.Errorf("store: select stale channel_outbox: %w", err)
	}
	nextTS, nextID = cursorTS, cursorID
	var toDelete []string
	scanned := 0
	hitLimit := false
	for rows.Next() {
		var id, createdAt, itemID, dispID string
		if sErr := rows.Scan(&id, &createdAt, &itemID, &dispID); sErr != nil {
			_ = rows.Close()
			return 0, nextTS, nextID, true, sErr
		}
		scanned++
		nextTS, nextID = createdAt, id
		if isProtectedRef(itemID, dispID, protected) {
			continue
		}
		toDelete = append(toDelete, id)
		if len(toDelete) >= limit {
			hitLimit = true
			break
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return 0, nextTS, nextID, true, rErr
	}
	_ = rows.Close()
	exhausted = !hitLimit && scanned < pageLimit
	if len(toDelete) == 0 {
		return 0, nextTS, nextID, exhausted, nil
	}

	err = s.withBackgroundWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range toDelete {
			res, execErr := tx.ExecContext(ctx, `DELETE FROM channel_outbox WHERE id = ?`, id)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				deleted += int(n)
			}
		}
		return nil
	})
	return deleted, nextTS, nextID, exhausted, err
}

func (s *Store) pruneChiefInboxBatch(ctx context.Context, cutoff, cursorTS, cursorID string, limit int, protected ProtectedIDs) (deleted int, nextTS, nextID string, exhausted bool, err error) {
	pageLimit := limit * 2
	var rows *sql.Rows
	if cursorID == "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, created_at, COALESCE(item_id, ''), COALESCE(dispatch_id, '')
			FROM chief_inbox
			WHERE status IN ('delivered', 'acked', 'expired', 'dead_letter') AND created_at < ?
			ORDER BY created_at ASC, id ASC
			LIMIT ?`, cutoff, pageLimit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, created_at, COALESCE(item_id, ''), COALESCE(dispatch_id, '')
			FROM chief_inbox
			WHERE status IN ('delivered', 'acked', 'expired', 'dead_letter') AND created_at < ?
			  AND (created_at > ? OR (created_at = ? AND id > ?))
			ORDER BY created_at ASC, id ASC
			LIMIT ?`, cutoff, cursorTS, cursorTS, cursorID, pageLimit)
	}
	if err != nil {
		return 0, cursorTS, cursorID, true, fmt.Errorf("store: select stale chief_inbox: %w", err)
	}
	nextTS, nextID = cursorTS, cursorID
	var toDelete []string
	scanned := 0
	hitLimit := false
	for rows.Next() {
		var id, createdAt, itemID, dispID string
		if sErr := rows.Scan(&id, &createdAt, &itemID, &dispID); sErr != nil {
			_ = rows.Close()
			return 0, nextTS, nextID, true, sErr
		}
		scanned++
		nextTS, nextID = createdAt, id
		if isProtectedRef(itemID, dispID, protected) {
			continue
		}
		toDelete = append(toDelete, id)
		if len(toDelete) >= limit {
			hitLimit = true
			break
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return 0, nextTS, nextID, true, rErr
	}
	_ = rows.Close()
	exhausted = !hitLimit && scanned < pageLimit
	if len(toDelete) == 0 {
		return 0, nextTS, nextID, exhausted, nil
	}

	err = s.withBackgroundWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range toDelete {
			res, execErr := tx.ExecContext(ctx, `DELETE FROM chief_inbox WHERE id = ?`, id)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				deleted += int(n)
			}
		}
		return nil
	})
	return deleted, nextTS, nextID, exhausted, err
}

func (s *Store) pruneMetricsBatch(ctx context.Context, cutoff string, lastID int64, limit int, protected ProtectedIDs) (deleted int, nextID int64, exhausted bool, err error) {
	pageLimit := limit * 2
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, COALESCE(item_id, ''), COALESCE(dispatch_id, '')
		FROM turn_metrics
		WHERE created_at < ? AND id > ?
		ORDER BY id ASC
		LIMIT ?`, cutoff, lastID, pageLimit)
	if err != nil {
		return 0, lastID, true, fmt.Errorf("store: select stale turn_metrics: %w", err)
	}
	nextID = lastID
	var toDelete []int64
	scanned := 0
	hitLimit := false
	for rows.Next() {
		var (
			id     int64
			itemID string
			dispID string
		)
		if sErr := rows.Scan(&id, &itemID, &dispID); sErr != nil {
			_ = rows.Close()
			return 0, nextID, true, sErr
		}
		scanned++
		nextID = id
		if isProtectedRef(itemID, dispID, protected) {
			continue
		}
		toDelete = append(toDelete, id)
		if len(toDelete) >= limit {
			hitLimit = true
			break
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return 0, nextID, true, rErr
	}
	_ = rows.Close()
	exhausted = !hitLimit && scanned < pageLimit
	if len(toDelete) == 0 {
		return 0, nextID, exhausted, nil
	}

	err = s.withBackgroundWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range toDelete {
			res, execErr := tx.ExecContext(ctx, `DELETE FROM turn_metrics WHERE id = ?`, id)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				deleted += int(n)
			}
		}
		return nil
	})
	return deleted, nextID, exhausted, err
}

func isProtectedRef(itemID, dispatchID string, protected ProtectedIDs) bool {
	if itemID != "" {
		if _, ok := protected.Items[itemID]; ok {
			return true
		}
	}
	if dispatchID != "" {
		if _, ok := protected.Dispatches[dispatchID]; ok {
			return true
		}
	}
	return false
}
