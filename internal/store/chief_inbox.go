package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultChiefInboxKind is the default event kind when callers omit Kind.
	DefaultChiefInboxKind = "chief_digest"

	// DefaultChiefInboxScope is the default watermark scope.
	DefaultChiefInboxScope = GlobalScope

	// DefaultChiefInboxMaxAttempts is the retry cap before transitioning to dead_letter.
	DefaultChiefInboxMaxAttempts = 3
)

// ChiefInboxStatus tracks delivery lifecycle of a Chief async notification.
type ChiefInboxStatus string

const (
	ChiefInboxPending    ChiefInboxStatus = "pending"
	ChiefInboxClaimed    ChiefInboxStatus = "claimed"
	ChiefInboxDone       ChiefInboxStatus = "done"
	ChiefInboxDelivered  ChiefInboxStatus = "delivered" // legacy alias for done
	ChiefInboxAcked      ChiefInboxStatus = "acked"
	ChiefInboxExpired    ChiefInboxStatus = "expired"
	ChiefInboxDeadLetter ChiefInboxStatus = "dead_letter"
)

func (st ChiefInboxStatus) Valid() bool {
	switch st {
	case ChiefInboxPending, ChiefInboxClaimed, ChiefInboxDone,
		ChiefInboxDelivered, ChiefInboxAcked, ChiefInboxExpired, ChiefInboxDeadLetter:
		return true
	default:
		return false
	}
}

// ChiefInboxEntry corresponds to the `chief_inbox` persistent event stream table.
type ChiefInboxEntry struct {
	Seq            int64
	ID             string
	Scope          string
	DedupeKey      string
	IdempotencyKey string
	Kind           string
	SpaceID        string
	ItemID         string
	DispatchID     string
	WatchID        string
	Summary        string
	PayloadJSON    string
	Status         ChiefInboxStatus
	LeaseOwner     string
	LeaseUntil     *time.Time
	Attempts       int
	MaxAttempts    int
	LastError      string
	CreatedAt      time.Time
	DeliveredAt    *time.Time
}

// InboxWatermark records the highest expired sequence number for a scope.
type InboxWatermark struct {
	Scope            string
	StopWatermarkSeq int64
	UpdatedAt        time.Time
}

// ReclaimLeasesReport summarizes expired-lease recovery results.
type ReclaimLeasesReport struct {
	ReclaimedToPending int
	DeadLettered       int
}

// EnqueueChiefInboxParams configures insertion into `chief_inbox`.
type EnqueueChiefInboxParams struct {
	ID             string
	Scope          string // defaults to "global"
	DedupeKey      string
	IdempotencyKey string // global unique idempotency key; duplicate returns existing record without error
	Kind           string // defaults to "chief_digest"
	SpaceID        string
	ItemID         string
	DispatchID     string
	WatchID        string
	Summary        string
	PayloadJSON    string
	MaxAttempts    int // defaults to 3
}

const chiefInboxSelectCols = `
	rowid, id, scope, dedupe_key, idempotency_key, kind, space_id, item_id, dispatch_id, watch_id,
	summary, payload_json, status, lease_owner, lease_until, attempts, max_attempts, last_error,
	created_at, delivered_at`

// EnqueueChiefInbox inserts a pending message for Chief.
// It is idempotent on non-empty IdempotencyKey across all statuses, and on
// non-empty DedupeKey among pending entries (duplicate returns existing row).
func (s *Store) EnqueueChiefInbox(ctx context.Context, p EnqueueChiefInboxParams) (*ChiefInboxEntry, error) {
	kind := strings.TrimSpace(p.Kind)
	if kind == "" {
		kind = DefaultChiefInboxKind
	}
	summary := strings.TrimSpace(p.Summary)
	if summary == "" {
		return nil, fmt.Errorf("%w: chief_inbox summary is required", ErrInvalidInput)
	}
	payload := strings.TrimSpace(p.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	if !json.Valid([]byte(payload)) {
		return nil, fmt.Errorf("%w: chief_inbox payload_json must be valid JSON", ErrInvalidInput)
	}
	scope := strings.TrimSpace(p.Scope)
	if scope == "" {
		scope = DefaultChiefInboxScope
	}
	maxAttempts := p.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultChiefInboxMaxAttempts
	}

	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "cinb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	dedupe := strings.TrimSpace(p.DedupeKey)
	idemKey := strings.TrimSpace(p.IdempotencyKey)

	now := nowUTC()
	nowStr := formatTime(now)
	var out *ChiefInboxEntry

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if idemKey != "" {
			existing, scanErr := scanChiefInbox(tx.QueryRowContext(ctx,
				`SELECT `+chiefInboxSelectCols+` FROM chief_inbox WHERE idempotency_key = ?`, idemKey))
			if scanErr == nil {
				out = existing
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}
		if dedupe != "" {
			existing, scanErr := scanChiefInbox(tx.QueryRowContext(ctx,
				`SELECT `+chiefInboxSelectCols+` FROM chief_inbox WHERE dedupe_key = ? AND status = ?`,
				dedupe, string(ChiefInboxPending)))
			if scanErr == nil {
				out = existing
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		res, execErr := tx.ExecContext(ctx, `
			INSERT INTO chief_inbox (
				id, scope, dedupe_key, idempotency_key, kind, space_id, item_id, dispatch_id, watch_id,
				summary, payload_json, status, lease_owner, lease_until, attempts, max_attempts, last_error,
				created_at, delivered_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', NULL, 0, ?, '', ?, NULL)`,
			id, scope, dedupe, idemKey, kind, nullStr(p.SpaceID), nullStr(p.ItemID), nullStr(p.DispatchID), nullStr(p.WatchID),
			TruncateRunes(summary, MaxItemSummaryRunes), payload, string(ChiefInboxPending), maxAttempts, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				if idemKey != "" {
					if existing, sErr := scanChiefInbox(tx.QueryRowContext(ctx,
						`SELECT `+chiefInboxSelectCols+` FROM chief_inbox WHERE idempotency_key = ?`, idemKey)); sErr == nil {
						out = existing
						return nil
					}
				}
				return fmt.Errorf("%w: chief_inbox %s already exists", ErrConflict, id)
			}
			return fmt.Errorf("store: insert chief_inbox: %w", execErr)
		}
		seq, _ := res.LastInsertId()
		out = &ChiefInboxEntry{
			Seq:            seq,
			ID:             id,
			Scope:          scope,
			DedupeKey:      dedupe,
			IdempotencyKey: idemKey,
			Kind:           kind,
			SpaceID:        strings.TrimSpace(p.SpaceID),
			ItemID:         strings.TrimSpace(p.ItemID),
			DispatchID:     strings.TrimSpace(p.DispatchID),
			WatchID:        strings.TrimSpace(p.WatchID),
			Summary:        TruncateRunes(summary, MaxItemSummaryRunes),
			PayloadJSON:    payload,
			Status:         ChiefInboxPending,
			MaxAttempts:    maxAttempts,
			CreatedAt:      now,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReclaimExpiredInboxLeases atomically recovers claimed chief_inbox entries whose
// lease_until <= now: rows with attempts >= max_attempts transition to dead_letter,
// while remaining rows return to pending for redelivery.
func (s *Store) ReclaimExpiredInboxLeases(ctx context.Context, now time.Time) (ReclaimLeasesReport, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	var rep ReclaimLeasesReport
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		rep, rErr = reclaimExpiredInboxLeasesTx(ctx, tx, now)
		return rErr
	})
	return rep, err
}

func reclaimExpiredInboxLeasesTx(ctx context.Context, tx *sql.Tx, now time.Time) (ReclaimLeasesReport, error) {
	var rep ReclaimLeasesReport
	nowStr := formatTime(now)

	// 1. Entries that have exhausted max_attempts become dead_letter.
	dlRes, err := tx.ExecContext(ctx, `
		UPDATE chief_inbox
		SET status = ?,
		    lease_owner = '',
		    lease_until = NULL,
		    last_error = CASE WHEN last_error = '' THEN 'lease expired after max attempts' ELSE last_error END
		WHERE status = ?
		  AND lease_until IS NOT NULL AND lease_until != '' AND lease_until <= ?
		  AND attempts >= max_attempts`,
		string(ChiefInboxDeadLetter), string(ChiefInboxClaimed), nowStr,
	)
	if err != nil {
		return rep, fmt.Errorf("store: dead-letter expired inbox leases: %w", err)
	}
	if n, _ := dlRes.RowsAffected(); n > 0 {
		rep.DeadLettered = int(n)
	}

	// 2. Remaining expired claimed rows return to pending for retry.
	pendRes, err := tx.ExecContext(ctx, `
		UPDATE chief_inbox
		SET status = ?,
		    lease_owner = '',
		    lease_until = NULL,
		    last_error = CASE WHEN last_error = '' THEN 'lease expired; reclaimed to pending' ELSE last_error END
		WHERE status = ?
		  AND lease_until IS NOT NULL AND lease_until != '' AND lease_until <= ?`,
		string(ChiefInboxPending), string(ChiefInboxClaimed), nowStr,
	)
	if err != nil {
		return rep, fmt.Errorf("store: reclaim expired inbox leases: %w", err)
	}
	if n, _ := pendRes.RowsAffected(); n > 0 {
		rep.ReclaimedToPending = int(n)
	}
	return rep, nil
}

func expireBelowWatermarksTx(ctx context.Context, tx *sql.Tx) (int, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE chief_inbox
		SET status = ?, lease_owner = '', lease_until = NULL
		WHERE status = ?
		  AND EXISTS (
		      SELECT 1 FROM inbox_watermarks w
		      WHERE w.scope = chief_inbox.scope
		        AND chief_inbox.rowid <= w.stop_watermark_seq
		  )`,
		string(ChiefInboxExpired), string(ChiefInboxPending),
	)
	if err != nil {
		return 0, fmt.Errorf("store: expire chief_inbox below watermark: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// AdvanceInboxWatermark advances stop_watermark_seq for scope (default "global").
// If upToSeq <= 0, it advances to the current highest chief_inbox seq for scope
// (or global max rowid if scope has no rows yet). All pending entries in scope
// with seq <= stop_watermark_seq are immediately marked expired.
func (s *Store) AdvanceInboxWatermark(ctx context.Context, scope string, upToSeq int64) (*InboxWatermark, int, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = DefaultChiefInboxScope
	}
	now := nowUTC()
	nowStr := formatTime(now)
	var (
		wm      *InboxWatermark
		expired int
	)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		targetSeq := upToSeq
		if targetSeq <= 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM chief_inbox WHERE scope = ?`, scope).Scan(&targetSeq); err != nil {
				return fmt.Errorf("store: max seq for scope %s: %w", scope, err)
			}
		}
		var curSeq int64
		scanErr := tx.QueryRowContext(ctx, `SELECT stop_watermark_seq FROM inbox_watermarks WHERE scope = ?`, scope).Scan(&curSeq)
		if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("store: get inbox watermark %s: %w", scope, scanErr)
		}
		if targetSeq < curSeq {
			targetSeq = curSeq
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO inbox_watermarks (scope, stop_watermark_seq, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(scope) DO UPDATE SET
				stop_watermark_seq = excluded.stop_watermark_seq,
				updated_at = excluded.updated_at`,
			scope, targetSeq, nowStr,
		); err != nil {
			return fmt.Errorf("store: upsert inbox watermark: %w", err)
		}

		expRes, err := tx.ExecContext(ctx, `
			UPDATE chief_inbox
			SET status = ?, lease_owner = '', lease_until = NULL
			WHERE scope = ? AND status IN (?, ?) AND rowid <= ?`,
			string(ChiefInboxExpired), scope, string(ChiefInboxPending), string(ChiefInboxClaimed), targetSeq,
		)
		if err != nil {
			return fmt.Errorf("store: expire rows below watermark: %w", err)
		}
		if n, _ := expRes.RowsAffected(); n > 0 {
			expired = int(n)
		}
		wm = &InboxWatermark{
			Scope:            scope,
			StopWatermarkSeq: targetSeq,
			UpdatedAt:        now,
		}
		return nil
	})
	return wm, expired, err
}

// GetInboxWatermark returns the stored stop watermark for scope (zero if unset).
func (s *Store) GetInboxWatermark(ctx context.Context, scope string) (*InboxWatermark, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = DefaultChiefInboxScope
	}
	var (
		wm      InboxWatermark
		updated string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT scope, stop_watermark_seq, updated_at
		FROM inbox_watermarks WHERE scope = ?`, scope).Scan(&wm.Scope, &wm.StopWatermarkSeq, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return &InboxWatermark{Scope: scope}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get inbox watermark: %w", err)
	}
	wm.UpdatedAt, err = parseTime(updated)
	return &wm, err
}

// ClaimPendingInbox atomically:
//  1. Reclaims expired leases (transitioning attempts >= max_attempts to dead_letter);
//  2. Marks any pending rows with seq <= stop_watermark_seq as expired;
//  3. Claims up to limit oldest pending entries for owner with leaseTTL, incrementing attempts.
func (s *Store) ClaimPendingInbox(ctx context.Context, owner string, leaseTTL time.Duration, limit int) ([]ChiefInboxEntry, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, fmt.Errorf("%w: lease owner is required", ErrInvalidInput)
	}
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	if limit <= 0 {
		limit = 20
	}

	now := nowUTC()
	leaseUntil := now.Add(leaseTTL)
	leaseUntilStr := formatTime(leaseUntil)
	var claimed []ChiefInboxEntry

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := reclaimExpiredInboxLeasesTx(ctx, tx, now); err != nil {
			return err
		}
		if _, err := expireBelowWatermarksTx(ctx, tx); err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT `+chiefInboxSelectCols+`
			FROM chief_inbox
			WHERE status = ?
			ORDER BY rowid ASC
			LIMIT ?`, string(ChiefInboxPending), limit)
		if err != nil {
			return fmt.Errorf("store: select pending chief_inbox to claim: %w", err)
		}
		var candidates []ChiefInboxEntry
		for rows.Next() {
			e, sErr := scanChiefInbox(rows)
			if sErr != nil {
				_ = rows.Close()
				return sErr
			}
			candidates = append(candidates, *e)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		for _, c := range candidates {
			res, uErr := tx.ExecContext(ctx, `
				UPDATE chief_inbox
				SET status = ?, lease_owner = ?, lease_until = ?, attempts = attempts + 1
				WHERE id = ? AND status = ?`,
				string(ChiefInboxClaimed), owner, leaseUntilStr, c.ID, string(ChiefInboxPending),
			)
			if uErr != nil {
				return fmt.Errorf("store: claim chief_inbox %s: %w", c.ID, uErr)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				c.Status = ChiefInboxClaimed
				c.LeaseOwner = owner
				lu := leaseUntil
				c.LeaseUntil = &lu
				c.Attempts++
				claimed = append(claimed, c)
			}
		}
		return nil
	})
	return claimed, err
}

// CompleteClaimedInbox transitions claimed (or pending) entries held by owner to done.
func (s *Store) CompleteClaimedInbox(ctx context.Context, owner string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	owner = strings.TrimSpace(owner)
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if owner != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE chief_inbox
					SET status = ?, lease_owner = '', lease_until = NULL, last_error = '', delivered_at = ?
					WHERE id = ? AND status = ? AND lease_owner = ?`,
					string(ChiefInboxDone), nowStr, id, string(ChiefInboxClaimed), owner,
				); err != nil {
					return fmt.Errorf("store: complete claimed chief_inbox %s: %w", id, err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE chief_inbox
					SET status = ?, lease_owner = '', lease_until = NULL, last_error = '', delivered_at = ?
					WHERE id = ? AND status IN (?, ?)`,
					string(ChiefInboxDone), nowStr, id, string(ChiefInboxClaimed), string(ChiefInboxPending),
				); err != nil {
					return fmt.Errorf("store: complete chief_inbox %s: %w", id, err)
				}
			}
		}
		return nil
	})
}

// FailClaimedInbox releases a failed delivery lease.
// If deadLetterOnExhaust is true and attempts >= max_attempts, the entry moves to
// dead_letter; otherwise it returns to pending. When countAttempt is false (e.g.
// Chief was simply busy/typing rather than an error), attempts is decremented back
// so benign backpressure does not exhaust max_attempts.
func (s *Store) FailClaimedInbox(ctx context.Context, owner string, ids []string, lastErr string, countAttempt bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	owner = strings.TrimSpace(owner)
	lastErr = strings.TrimSpace(lastErr)
	deadLettered := 0

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			var (
				attempts    int
				maxAttempts int
			)
			qErr := tx.QueryRowContext(ctx, `
				SELECT attempts, max_attempts FROM chief_inbox
				WHERE id = ? AND status = ? AND (? = '' OR lease_owner = ?)`,
				id, string(ChiefInboxClaimed), owner, owner,
			).Scan(&attempts, &maxAttempts)
			if errors.Is(qErr, sql.ErrNoRows) {
				continue
			}
			if qErr != nil {
				return fmt.Errorf("store: read claimed chief_inbox %s: %w", id, qErr)
			}
			if maxAttempts <= 0 {
				maxAttempts = DefaultChiefInboxMaxAttempts
			}
			nextStatus := ChiefInboxPending
			nextAttempts := attempts
			if !countAttempt {
				if nextAttempts > 0 {
					nextAttempts--
				}
			} else if attempts >= maxAttempts {
				nextStatus = ChiefInboxDeadLetter
				deadLettered++
			}
			if _, uErr := tx.ExecContext(ctx, `
				UPDATE chief_inbox
				SET status = ?, lease_owner = '', lease_until = NULL, attempts = ?, last_error = ?
				WHERE id = ?`,
				string(nextStatus), nextAttempts, lastErr, id,
			); uErr != nil {
				return fmt.Errorf("store: fail claimed chief_inbox %s: %w", id, uErr)
			}
		}
		return nil
	})
	return deadLettered, err
}

// RequeueDeadLetterInbox resets a dead_letter (or expired) chief_inbox entry back
// to pending with attempts=0 and clears last_error so it can be redelivered.
func (s *Store) RequeueDeadLetterInbox(ctx context.Context, id string) (*ChiefInboxEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: chief_inbox id is required", ErrInvalidInput)
	}
	var updated *ChiefInboxEntry
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, scanErr := scanChiefInbox(tx.QueryRowContext(ctx,
			`SELECT `+chiefInboxSelectCols+` FROM chief_inbox WHERE id = ?`, id))
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: chief_inbox %s", ErrNotFound, id)
		}
		if scanErr != nil {
			return scanErr
		}
		if cur.Status != ChiefInboxDeadLetter && cur.Status != ChiefInboxExpired {
			return fmt.Errorf("%w: chief_inbox %s is %q, not dead_letter or expired", ErrInvalidTransition, id, cur.Status)
		}
		// Ensure watermark for this entry's scope won't immediately re-expire it if seq <= watermark:
		// insert a fresh replayed row only if below watermark, OR simply update status when above watermark.
		var wmSeq int64
		_ = tx.QueryRowContext(ctx, `SELECT stop_watermark_seq FROM inbox_watermarks WHERE scope = ?`, cur.Scope).Scan(&wmSeq)
		if cur.Seq <= wmSeq {
			// Re-append with a new rowid above stop_watermark_seq while marking old row acked.
			newID := "cinb_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
			now := nowUTC()
			nowStr := formatTime(now)
			if _, err := tx.ExecContext(ctx, `UPDATE chief_inbox SET status = ? WHERE id = ?`, string(ChiefInboxAcked), id); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `
				INSERT INTO chief_inbox (
					id, scope, dedupe_key, idempotency_key, kind, space_id, item_id, dispatch_id, watch_id,
					summary, payload_json, status, lease_owner, lease_until, attempts, max_attempts, last_error,
					created_at, delivered_at
				) VALUES (?, ?, '', '', ?, ?, ?, ?, ?, ?, ?, ?, '', NULL, 0, ?, '', ?, NULL)`,
				newID, cur.Scope, cur.Kind, nullStr(cur.SpaceID), nullStr(cur.ItemID), nullStr(cur.DispatchID), nullStr(cur.WatchID),
				cur.Summary, cur.PayloadJSON, string(ChiefInboxPending), cur.MaxAttempts, nowStr,
			)
			if err != nil {
				return fmt.Errorf("store: requeue above watermark: %w", err)
			}
			newSeq, _ := res.LastInsertId()
			cp := *cur
			cp.Seq = newSeq
			cp.ID = newID
			cp.Status = ChiefInboxPending
			cp.Attempts = 0
			cp.LastError = ""
			cp.LeaseOwner = ""
			cp.LeaseUntil = nil
			cp.CreatedAt = now
			cp.DeliveredAt = nil
			updated = &cp
			return nil
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE chief_inbox
			SET status = ?, lease_owner = '', lease_until = NULL, attempts = 0, last_error = ''
			WHERE id = ?`, string(ChiefInboxPending), id); err != nil {
			return fmt.Errorf("store: requeue dead_letter %s: %w", id, err)
		}
		var sErr error
		updated, sErr = scanChiefInbox(tx.QueryRowContext(ctx,
			`SELECT `+chiefInboxSelectCols+` FROM chief_inbox WHERE id = ?`, id))
		return sErr
	})
	return updated, err
}

// CountDeadLetterChiefInbox returns the number of dead_letter entries in chief_inbox.
func (s *Store) CountDeadLetterChiefInbox(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chief_inbox WHERE status = ?`, string(ChiefInboxDeadLetter)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: count dead_letter chief_inbox: %w", err)
	}
	return count, nil
}

// ListChiefInbox returns chief_inbox entries filtered by optional status (oldest first).
func (s *Store) ListChiefInbox(ctx context.Context, status ChiefInboxStatus, limit int) ([]ChiefInboxEntry, error) {
	query := `SELECT ` + chiefInboxSelectCols + ` FROM chief_inbox`
	var args []any
	if status != "" {
		if !status.Valid() {
			return nil, fmt.Errorf("%w: invalid chief_inbox status %q", ErrInvalidInput, status)
		}
		query += ` WHERE status = ?`
		args = append(args, string(status))
	}
	query += ` ORDER BY rowid ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list chief_inbox: %w", err)
	}
	defer rows.Close()

	var out []ChiefInboxEntry
	for rows.Next() {
		e, err := scanChiefInbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// CountPendingChiefInbox returns the number of undelivered chief_inbox messages.
func (s *Store) CountPendingChiefInbox(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chief_inbox WHERE status = ?`, string(ChiefInboxPending)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: count pending chief_inbox: %w", err)
	}
	return count, nil
}

// MarkChiefInboxDelivered atomically marks one or more pending/claimed entries as delivered (done).
func (s *Store) MarkChiefInboxDelivered(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE chief_inbox
				SET status = ?, lease_owner = '', lease_until = NULL, attempts = attempts + 1, delivered_at = ?
				WHERE id = ? AND status IN (?, ?)`,
				string(ChiefInboxDelivered), nowStr, id, string(ChiefInboxPending), string(ChiefInboxClaimed),
			); err != nil {
				return fmt.Errorf("store: mark chief_inbox %s delivered: %w", id, err)
			}
		}
		return nil
	})
}

// IncrementChiefInboxAttempts increments delivery attempts for deferred pending entries.
func (s *Store) IncrementChiefInboxAttempts(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE chief_inbox SET attempts = attempts + 1
				WHERE id = ? AND status = ?`,
				id, string(ChiefInboxPending),
			); err != nil {
				return fmt.Errorf("store: increment chief_inbox attempts %s: %w", id, err)
			}
		}
		return nil
	})
}

// AckChiefInbox marks a chief_inbox entry as acknowledged.
func (s *Store) AckChiefInbox(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: chief_inbox id is required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE chief_inbox
			SET status = ?, lease_owner = '', lease_until = NULL, delivered_at = COALESCE(delivered_at, ?)
			WHERE id = ?`, string(ChiefInboxAcked), nowStr, id)
		if err != nil {
			return fmt.Errorf("store: ack chief_inbox: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: chief_inbox %s", ErrNotFound, id)
		}
		return nil
	})
}

func scanChiefInbox(r rowScanner) (*ChiefInboxEntry, error) {
	var (
		e          ChiefInboxEntry
		sp, it     sql.NullString
		disp, wt   sql.NullString
		status     string
		leaseUntil sql.NullString
		created    string
		delivered  sql.NullString
	)
	if err := r.Scan(
		&e.Seq, &e.ID, &e.Scope, &e.DedupeKey, &e.IdempotencyKey, &e.Kind, &sp, &it, &disp, &wt,
		&e.Summary, &e.PayloadJSON, &status, &e.LeaseOwner, &leaseUntil, &e.Attempts, &e.MaxAttempts, &e.LastError,
		&created, &delivered,
	); err != nil {
		return nil, err
	}
	e.SpaceID = sp.String
	e.ItemID = it.String
	e.DispatchID = disp.String
	e.WatchID = wt.String
	e.Status = ChiefInboxStatus(status)
	var err error
	if e.LeaseUntil, err = parseNullTime(leaseUntil); err != nil {
		return nil, err
	}
	if e.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if e.DeliveredAt, err = parseNullTime(delivered); err != nil {
		return nil, err
	}
	return &e, nil
}

func nullStr(s string) sql.NullString {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}
