package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// MetricRole classifies which agent role incurred a turn_metrics row.
type MetricRole string

const (
	MetricRoleChief    MetricRole = "chief"
	MetricRoleWorker   MetricRole = "worker"
	MetricRoleReviewer MetricRole = "reviewer"
)

func (r MetricRole) Valid() bool {
	return r == MetricRoleChief || r == MetricRoleWorker || r == MetricRoleReviewer
}

// TurnMetric corresponds to the `turn_metrics` table.
type TurnMetric struct {
	ID               int64
	DispatchID       string
	ItemID           string
	Role             MetricRole
	Model            string
	InputTokens      int64
	CachedTokens     int64
	OutputTokens     int64
	ThoughtTokens    int64
	HumanInterrupted bool
	BoundaryChars    int64
	CreatedAt        time.Time
}

// RecordTurnMetricParams configures insertion of a turn metric row.
type RecordTurnMetricParams struct {
	DispatchID       string
	ItemID           string
	Role             MetricRole
	Model            string
	InputTokens      int64
	CachedTokens     int64
	OutputTokens     int64
	ThoughtTokens    int64
	HumanInterrupted bool
	BoundaryChars    int64
	CreatedAt        time.Time // optional; defaults to time.Now().UTC()
}

// RoleMetricsSummary holds aggregated metrics for a single role within a day.
type RoleMetricsSummary struct {
	TurnCount          int64
	HumanInterruptions int64
	BoundaryChars      int64
	InputTokens        int64
	CachedTokens       int64
	OutputTokens       int64
	ThoughtTokens      int64
}

// DailyMetricsSummary aggregates interruptions, boundary text volume, and token
// usage over a calendar day.
type DailyMetricsSummary struct {
	Date               string // YYYY-MM-DD in the queried day's timezone
	TurnCount          int64
	HumanInterruptions int64
	BoundaryChars      int64
	InputTokens        int64
	CachedTokens       int64
	OutputTokens       int64
	ThoughtTokens      int64
	// TotalTokens equals InputTokens + OutputTokens + ThoughtTokens.
	// CachedTokens is reported separately as a read-cache breakdown.
	TotalTokens int64
	ByRole      map[MetricRole]RoleMetricsSummary
}

// RecordTurnMetric inserts a turn usage & attention tax record into `turn_metrics`.
func (s *Store) RecordTurnMetric(ctx context.Context, p RecordTurnMetricParams) (*TurnMetric, error) {
	if !p.Role.Valid() {
		return nil, fmt.Errorf("%w: invalid metric role %q", ErrInvalidInput, p.Role)
	}
	model := strings.TrimSpace(p.Model)
	if model == "" {
		return nil, fmt.Errorf("%w: metric model is required", ErrInvalidInput)
	}
	if p.InputTokens < 0 || p.CachedTokens < 0 || p.OutputTokens < 0 || p.ThoughtTokens < 0 || p.BoundaryChars < 0 {
		return nil, fmt.Errorf("%w: token and boundary_chars counts must be non-negative", ErrInvalidInput)
	}

	createdAt := p.CreatedAt
	if createdAt.IsZero() {
		createdAt = nowUTC()
	} else {
		createdAt = createdAt.UTC()
	}
	createdStr := formatTime(createdAt)

	var dispNull, itemNull sql.NullString
	if strings.TrimSpace(p.DispatchID) != "" {
		dispNull = sql.NullString{String: strings.TrimSpace(p.DispatchID), Valid: true}
	}
	if strings.TrimSpace(p.ItemID) != "" {
		itemNull = sql.NullString{String: strings.TrimSpace(p.ItemID), Valid: true}
	}

	var id int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			INSERT INTO turn_metrics (
				dispatch_id, item_id, role, model, input_tokens, cached_tokens,
				output_tokens, thought_tokens, human_interrupted, boundary_chars, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			dispNull, itemNull, string(p.Role), model, p.InputTokens, p.CachedTokens,
			p.OutputTokens, p.ThoughtTokens, boolToInt(p.HumanInterrupted), p.BoundaryChars, createdStr,
		)
		if execErr != nil {
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: referenced dispatch or item does not exist", ErrNotFound)
			}
			return fmt.Errorf("store: insert turn_metric: %w", execErr)
		}
		id, _ = res.LastInsertId()
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &TurnMetric{
		ID:               id,
		DispatchID:       strings.TrimSpace(p.DispatchID),
		ItemID:           strings.TrimSpace(p.ItemID),
		Role:             p.Role,
		Model:            model,
		InputTokens:      p.InputTokens,
		CachedTokens:     p.CachedTokens,
		OutputTokens:     p.OutputTokens,
		ThoughtTokens:    p.ThoughtTokens,
		HumanInterrupted: p.HumanInterrupted,
		BoundaryChars:    p.BoundaryChars,
		CreatedAt:        createdAt,
	}, nil
}

// GetDailyMetrics aggregates all turn_metrics recorded during the calendar day
// containing `day` (evaluated in day.Location(), defaulting to UTC when zero).
func (s *Store) GetDailyMetrics(ctx context.Context, day time.Time) (*DailyMetricsSummary, error) {
	if day.IsZero() {
		day = nowUTC()
	}
	loc := day.Location()
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)

	rows, err := s.db.QueryContext(ctx, `
		SELECT role,
		       COUNT(*) AS turns,
		       COALESCE(SUM(human_interrupted), 0) AS interruptions,
		       COALESCE(SUM(boundary_chars), 0) AS boundary_chars,
		       COALESCE(SUM(input_tokens), 0) AS input_tokens,
		       COALESCE(SUM(cached_tokens), 0) AS cached_tokens,
		       COALESCE(SUM(output_tokens), 0) AS output_tokens,
		       COALESCE(SUM(thought_tokens), 0) AS thought_tokens
		FROM turn_metrics
		WHERE created_at >= ? AND created_at < ?
		GROUP BY role`,
		formatTime(start), formatTime(end),
	)
	if err != nil {
		return nil, fmt.Errorf("store: query daily metrics: %w", err)
	}
	defer rows.Close()

	summary := &DailyMetricsSummary{
		Date:   start.Format("2006-01-02"),
		ByRole: make(map[MetricRole]RoleMetricsSummary),
	}
	for rows.Next() {
		var (
			roleStr string
			rm      RoleMetricsSummary
		)
		if err := rows.Scan(
			&roleStr, &rm.TurnCount, &rm.HumanInterruptions, &rm.BoundaryChars,
			&rm.InputTokens, &rm.CachedTokens, &rm.OutputTokens, &rm.ThoughtTokens,
		); err != nil {
			return nil, fmt.Errorf("store: scan daily metrics: %w", err)
		}
		summary.ByRole[MetricRole(roleStr)] = rm
		summary.TurnCount += rm.TurnCount
		summary.HumanInterruptions += rm.HumanInterruptions
		summary.BoundaryChars += rm.BoundaryChars
		summary.InputTokens += rm.InputTokens
		summary.CachedTokens += rm.CachedTokens
		summary.OutputTokens += rm.OutputTokens
		summary.ThoughtTokens += rm.ThoughtTokens
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate daily metrics: %w", err)
	}
	summary.TotalTokens = summary.InputTokens + summary.OutputTokens + summary.ThoughtTokens
	return summary, nil
}

// ListDailyMetrics returns per-day summaries for every inclusive day from
// fromDay through toDay (in fromDay.Location()).
func (s *Store) ListDailyMetrics(ctx context.Context, fromDay, toDay time.Time) ([]DailyMetricsSummary, error) {
	if fromDay.IsZero() || toDay.IsZero() {
		return nil, fmt.Errorf("%w: fromDay and toDay are required", ErrInvalidInput)
	}
	loc := fromDay.Location()
	start := time.Date(fromDay.Year(), fromDay.Month(), fromDay.Day(), 0, 0, 0, 0, loc)
	endDay := time.Date(toDay.In(loc).Year(), toDay.In(loc).Month(), toDay.In(loc).Day(), 0, 0, 0, 0, loc)
	if endDay.Before(start) {
		return nil, fmt.Errorf("%w: toDay must not precede fromDay", ErrInvalidInput)
	}

	var out []DailyMetricsSummary
	for cur := start; !cur.After(endDay); cur = cur.AddDate(0, 0, 1) {
		s, err := s.GetDailyMetrics(ctx, cur)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, nil
}
