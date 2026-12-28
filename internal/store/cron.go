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

// CronJob corresponds to the `cron_jobs` table.
type CronJob struct {
	ID               string
	SpaceID          string
	Name             string
	ScheduleExpr     string
	PrecheckCmd      string
	DispatchSpecJSON string
	ActiveHours      string
	Timezone         string
	Enabled          bool
	LastRunAt        *time.Time
	NextRunAt        time.Time
	LastStatus       string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CreateCronJobParams configures creation of a scheduled job.
type CreateCronJobParams struct {
	ID               string
	SpaceID          string
	Name             string
	ScheduleExpr     string
	PrecheckCmd      string
	DispatchSpecJSON string
	ActiveHours      string
	Timezone         string
	Enabled          *bool
	NextRunAt        time.Time
}

// CreateCronJob inserts a cron_jobs row.
func (s *Store) CreateCronJob(ctx context.Context, p CreateCronJobParams) (*CronJob, error) {
	spaceID := strings.TrimSpace(p.SpaceID)
	name := strings.TrimSpace(p.Name)
	sched := strings.TrimSpace(p.ScheduleExpr)
	if spaceID == "" || name == "" || sched == "" {
		return nil, fmt.Errorf("%w: cron space_id, name, and schedule_expr are required", ErrInvalidInput)
	}
	specJSON := strings.TrimSpace(p.DispatchSpecJSON)
	if specJSON == "" {
		specJSON = "{}"
	}
	if !json.Valid([]byte(specJSON)) {
		return nil, fmt.Errorf("%w: dispatch_spec_json must be valid JSON", ErrInvalidInput)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "cron_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	now := nowUTC()
	nextRun := p.NextRunAt
	if nextRun.IsZero() {
		nextRun = now
	}
	nowStr := formatTime(now)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO cron_jobs (
				id, space_id, name, schedule_expr, precheck_cmd, dispatch_spec_json,
				active_hours, timezone, enabled, last_run_at, next_run_at, last_status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, '', ?, ?)`,
			id, spaceID, name, sched, strings.TrimSpace(p.PrecheckCmd), specJSON,
			strings.TrimSpace(p.ActiveHours), strings.TrimSpace(p.Timezone),
			boolToInt(enabled), formatTime(nextRun), nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: cron job %q already exists", ErrConflict, name)
			}
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: space %s not found", ErrNotFound, spaceID)
			}
			return fmt.Errorf("store: insert cron_job: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &CronJob{
		ID:               id,
		SpaceID:          spaceID,
		Name:             name,
		ScheduleExpr:     sched,
		PrecheckCmd:      strings.TrimSpace(p.PrecheckCmd),
		DispatchSpecJSON: specJSON,
		ActiveHours:      strings.TrimSpace(p.ActiveHours),
		Timezone:         strings.TrimSpace(p.Timezone),
		Enabled:          enabled,
		NextRunAt:        nextRun.UTC(),
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

// GetCronJob fetches a cron job by ID or name.
func (s *Store) GetCronJob(ctx context.Context, idOrName string) (*CronJob, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, space_id, name, schedule_expr, precheck_cmd, dispatch_spec_json,
		       active_hours, timezone, enabled, last_run_at, next_run_at, last_status, created_at, updated_at
		FROM cron_jobs WHERE id = ? OR name = ?`, idOrName, idOrName)
	j, err := scanCronJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: cron_job %s", ErrNotFound, idOrName)
	}
	return j, err
}

// ListCronJobs returns cron jobs optionally filtered by spaceID.
func (s *Store) ListCronJobs(ctx context.Context, spaceID string) ([]CronJob, error) {
	query := `
		SELECT id, space_id, name, schedule_expr, precheck_cmd, dispatch_spec_json,
		       active_hours, timezone, enabled, last_run_at, next_run_at, last_status, created_at, updated_at
		FROM cron_jobs`
	var args []any
	if strings.TrimSpace(spaceID) != "" {
		query += ` WHERE space_id = ?`
		args = append(args, strings.TrimSpace(spaceID))
	}
	query += ` ORDER BY name ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list cron_jobs: %w", err)
	}
	defer rows.Close()

	var out []CronJob
	for rows.Next() {
		j, err := scanCronJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// ListDueCronJobs returns enabled jobs with next_run_at <= now.
func (s *Store) ListDueCronJobs(ctx context.Context, now time.Time) ([]CronJob, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, space_id, name, schedule_expr, precheck_cmd, dispatch_spec_json,
		       active_hours, timezone, enabled, last_run_at, next_run_at, last_status, created_at, updated_at
		FROM cron_jobs
		WHERE enabled = 1 AND next_run_at <= ?
		ORDER BY next_run_at ASC, id ASC`, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("store: list due cron_jobs: %w", err)
	}
	defer rows.Close()

	var out []CronJob
	for rows.Next() {
		j, err := scanCronJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// SetCronJobEnabled toggles a cron job's enabled state.
func (s *Store) SetCronJobEnabled(ctx context.Context, idOrName string, enabled bool) (*CronJob, error) {
	nowStr := formatTime(nowUTC())
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE cron_jobs SET enabled = ?, updated_at = ? WHERE id = ? OR name = ?`,
			boolToInt(enabled), nowStr, idOrName, idOrName,
		)
		if err != nil {
			return fmt.Errorf("store: toggle cron_job: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: cron_job %s", ErrNotFound, idOrName)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetCronJob(ctx, idOrName)
}

// RecordCronJobRun updates last_run_at, next_run_at, and last_status after execution or skip.
func (s *Store) RecordCronJobRun(ctx context.Context, id string, ranAt, nextRunAt time.Time, status string) (*CronJob, error) {
	if ranAt.IsZero() {
		ranAt = nowUTC()
	}
	if nextRunAt.IsZero() {
		nextRunAt = ranAt.Add(time.Hour)
	}
	ranStr := formatTime(ranAt)
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE cron_jobs
			SET last_run_at = ?, next_run_at = ?, last_status = ?, updated_at = ?
			WHERE id = ?`,
			ranStr, formatTime(nextRunAt), strings.TrimSpace(status), ranStr, id,
		)
		if err != nil {
			return fmt.Errorf("store: record cron_job run: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: cron_job %s", ErrNotFound, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetCronJob(ctx, id)
}

func scanCronJob(r rowScanner) (*CronJob, error) {
	var (
		j       CronJob
		enabled int
		lastRun sql.NullString
		nextRun string
		created string
		updated string
	)
	if err := r.Scan(
		&j.ID, &j.SpaceID, &j.Name, &j.ScheduleExpr, &j.PrecheckCmd, &j.DispatchSpecJSON,
		&j.ActiveHours, &j.Timezone, &enabled, &lastRun, &nextRun, &j.LastStatus, &created, &updated,
	); err != nil {
		return nil, err
	}
	j.Enabled = enabled != 0
	var err error
	if j.LastRunAt, err = parseNullTime(lastRun); err != nil {
		return nil, err
	}
	if j.NextRunAt, err = parseTime(nextRun); err != nil {
		return nil, err
	}
	if j.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if j.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	return &j, nil
}
