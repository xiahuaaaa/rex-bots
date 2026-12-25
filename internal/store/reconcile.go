package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// ReconcileReport summarizes state self-healed on daemon startup.
type ReconcileReport struct {
	FailedOrphanDispatches int
	ExpiredPermissions     int
	RecoveredWorkingItems  int
	RecoveredItemIDs       []string
}

// ReconcileStaleWorkingItems performs idempotent startup self-healing in a
// single transaction:
//  1. Marks orphaned in-flight dispatches (`running` / `blocked_perm`) as
//     `failed` (since no live ACP child survives a daemon restart) and expires
//     any associated `pending_permissions` so concurrency slots are not leaked.
//  2. Scans `items` stuck in `status='working'` that have at least one dispatch
//     and zero active dispatches (`queued`/`running`/`blocked_perm`/`handed_to_human`):
//     - If the latest dispatch finished `done`, transitions the item to
//       `needs_you(kind='code_review')` with `delivery_state='ready'` (when a
//       worktree/branch exists) or `needs_you(kind='question')` (zero-diff /
//       readonly) so the user can review, merge, or close it.
//     - Otherwise transitions to `needs_you(kind='triage_timeout')`.
func (s *Store) ReconcileStaleWorkingItems(ctx context.Context) (ReconcileReport, error) {
	var rep ReconcileReport
	nowStr := formatTime(nowUTC())

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		// Step 1a: Expire pending permissions belonging to orphaned running/blocked dispatches.
		permRes, err := tx.ExecContext(ctx, `
			UPDATE pending_permissions
			SET status = ?, resolved_at = ?
			WHERE status = ?
			  AND dispatch_id IN (SELECT id FROM dispatches WHERE state IN ('running', 'blocked_perm'))`,
			string(PermissionStatusExpired), nowStr, string(PermissionStatusPending),
		)
		if err != nil {
			return fmt.Errorf("store: reconcile expire orphan permissions: %w", err)
		}
		if n, _ := permRes.RowsAffected(); n > 0 {
			rep.ExpiredPermissions = int(n)
		}

		// Step 1b: Mark orphaned running/blocked_perm dispatches as failed so they free slots.
		dispRes, err := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET state = ?,
			    final_summary = CASE WHEN final_summary = '' THEN 'Orphaned dispatch recovered after daemon restart' ELSE final_summary END,
			    updated_at = ?
			WHERE state IN ('running', 'blocked_perm')`,
			string(DispatchStateFailed), nowStr,
		)
		if err != nil {
			return fmt.Errorf("store: reconcile fail orphan dispatches: %w", err)
		}
		if n, _ := dispRes.RowsAffected(); n > 0 {
			rep.FailedOrphanDispatches = int(n)
		}

		// Step 2: Find zombie items (status='working', >=1 dispatch, 0 active dispatches).
		rows, err := tx.QueryContext(ctx, `
			SELECT i.id, i.version, i.summary,
			       COALESCE((SELECT d.state FROM dispatches d WHERE d.item_id = i.id ORDER BY d.updated_at DESC, d.created_at DESC LIMIT 1), '') AS last_state,
			       COALESCE((SELECT d.role FROM dispatches d WHERE d.item_id = i.id ORDER BY d.updated_at DESC, d.created_at DESC LIMIT 1), '') AS last_role,
			       COALESCE((SELECT d.worktree_path FROM dispatches d WHERE d.item_id = i.id ORDER BY d.updated_at DESC, d.created_at DESC LIMIT 1), '') AS last_wt,
			       COALESCE((SELECT d.final_summary FROM dispatches d WHERE d.item_id = i.id ORDER BY d.updated_at DESC, d.created_at DESC LIMIT 1), '') AS last_summary
			FROM items i
			WHERE i.status = ?
			  AND EXISTS (SELECT 1 FROM dispatches d WHERE d.item_id = i.id)
			  AND NOT EXISTS (
			      SELECT 1 FROM dispatches d
			      WHERE d.item_id = i.id
			        AND d.state IN ('queued', 'running', 'blocked_perm', 'handed_to_human')
			  )`, string(ItemStatusWorking))
		if err != nil {
			return fmt.Errorf("store: query zombie working items: %w", err)
		}

		type zombieItem struct {
			id          string
			version     int64
			summary     string
			lastState   string
			lastRole    string
			lastWT      string
			lastSummary string
		}
		var zombies []zombieItem
		for rows.Next() {
			var z zombieItem
			if err := rows.Scan(&z.id, &z.version, &z.summary, &z.lastState, &z.lastRole, &z.lastWT, &z.lastSummary); err != nil {
				_ = rows.Close()
				return fmt.Errorf("store: scan zombie item: %w", err)
			}
			zombies = append(zombies, z)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, z := range zombies {
			var (
				kind          NeedsYouKind
				deliveryState DeliveryState
				question      string
				summary       = z.summary
			)
			if DispatchState(z.lastState) == DispatchStateDone {
				if z.lastWT != "" && DispatchRole(z.lastRole) == DispatchRoleWorker {
					kind = NeedsYouCodeReview
					deliveryState = DeliveryStateReady
					question = "Completed worker recovered on startup; review diff, merge, or close?"
				} else {
					kind = NeedsYouQuestion
					question = "Completed dispatch recovered on startup; close item?"
				}
				if summary == "" && z.lastSummary != "" {
					summary = TruncateRunes(z.lastSummary, MaxItemSummaryRunes)
				}
			} else {
				kind = NeedsYouTriageTimeout
				question = "Interrupted or failed dispatch recovered on startup; retry or cancel?"
				if summary == "" {
					summary = "Worker dispatch did not complete cleanly before daemon restart."
				}
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE items
				SET status = ?, needs_you_kind = ?, summary = ?, question = ?,
				    delivery_state = CASE WHEN ? != '' THEN ? ELSE delivery_state END,
				    seen_acted = 0, version = version + 1, updated_at = ?
				WHERE id = ? AND version = ?`,
				string(ItemStatusNeedsYou), string(kind), TruncateRunes(summary, MaxItemSummaryRunes),
				question, string(deliveryState), string(deliveryState), nowStr, z.id, z.version,
			); err != nil {
				return fmt.Errorf("store: recover zombie item %s: %w", z.id, err)
			}

			payload, _ := json.Marshal(map[string]any{
				"from":           string(ItemStatusWorking),
				"to":             string(ItemStatusNeedsYou),
				"needs_you_kind": string(kind),
				"reason":         "startup_reconcile",
				"last_state":     z.lastState,
			})
			if err := insertItemEventTx(ctx, tx, z.id, ItemEventStatusChanged, ActorSystem, string(payload), nowStr); err != nil {
				return err
			}
			rep.RecoveredWorkingItems++
			rep.RecoveredItemIDs = append(rep.RecoveredItemIDs, z.id)
		}

		return nil
	})
	return rep, err
}
