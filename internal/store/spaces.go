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
	"rex-bots/internal/config"
)

// SpaceStatus represents the lifecycle state of a work space.
type SpaceStatus string

const (
	SpaceStatusActive   SpaceStatus = "active"
	SpaceStatusArchived SpaceStatus = "archived"
)

func (st SpaceStatus) Valid() bool {
	return st == SpaceStatusActive || st == SpaceStatusArchived
}

// SpacePermissionPolicy controls approval strictness per space.
type SpacePermissionPolicy string

const (
	SpacePolicyStrict   SpacePermissionPolicy = "strict"
	SpacePolicyStandard SpacePermissionPolicy = "standard"
	SpacePolicyTrusted  SpacePermissionPolicy = "trusted"
)

func (p SpacePermissionPolicy) Valid() bool {
	return p == SpacePolicyStrict || p == SpacePolicyStandard || p == SpacePolicyTrusted
}

// Space corresponds to the `spaces` table.
type Space struct {
	ID                string
	Slug              string
	Name              string
	Objective         string
	RepoPaths         []string
	ContextPath       string
	ContextRevision   int64
	Status            SpaceStatus
	PermissionPolicy  SpacePermissionPolicy
	AutoReviewDefault bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// CreateSpaceParams specifies fields for creating a new space.
type CreateSpaceParams struct {
	ID                string
	Slug              string
	Name              string
	Objective         string
	RepoPaths         []string
	ContextPath       string
	Status            SpaceStatus
	PermissionPolicy  SpacePermissionPolicy
	AutoReviewDefault *bool
}

// UpdateSpaceParams updates mutable metadata on a space.
type UpdateSpaceParams struct {
	ID        string
	Name      string
	Objective string
	RepoPaths []string
	Status    SpaceStatus
}

// ListSpacesFilter filters space listings.
type ListSpacesFilter struct {
	Status SpaceStatus
}

// CreateSpace inserts a new space into `spaces`.
func (s *Store) CreateSpace(ctx context.Context, p CreateSpaceParams) (*Space, error) {
	slug := strings.TrimSpace(p.Slug)
	name := strings.TrimSpace(p.Name)
	if slug == "" || name == "" {
		return nil, fmt.Errorf("%w: space slug and name are required", ErrInvalidInput)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = uuid.NewString()
	}
	status := p.Status
	if status == "" {
		status = SpaceStatusActive
	}
	if !status.Valid() {
		return nil, fmt.Errorf("%w: invalid space status %q", ErrInvalidInput, status)
	}

	contextPath := strings.TrimSpace(p.ContextPath)
	if contextPath == "" {
		rel, err := config.SpaceContextRelPath(slug, id)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		contextPath = rel
	}

	repos := p.RepoPaths
	if repos == nil {
		repos = []string{}
	}
	reposJSON, err := json.Marshal(repos)
	if err != nil {
		return nil, fmt.Errorf("store: marshal repo_paths: %w", err)
	}

	policy := p.PermissionPolicy
	if policy == "" {
		policy = SpacePolicyStandard
	}
	if !policy.Valid() {
		return nil, fmt.Errorf("%w: invalid space permission_policy %q", ErrInvalidInput, policy)
	}
	autoReview := true
	if p.AutoReviewDefault != nil {
		autoReview = *p.AutoReviewDefault
	}

	now := nowUTC()
	nowStr := formatTime(now)

	err = s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO spaces (
				id, slug, name, objective, repo_paths_json, context_path,
				context_revision, status, permission_policy, auto_review_default, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
			id, slug, name, p.Objective, string(reposJSON), contextPath,
			string(status), string(policy), boolToInt(autoReview), nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: space slug or id already exists: %v", ErrConflict, execErr)
			}
			return fmt.Errorf("store: insert space: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &Space{
		ID:                id,
		Slug:              slug,
		Name:              name,
		Objective:         p.Objective,
		RepoPaths:         append([]string(nil), repos...),
		ContextPath:       contextPath,
		ContextRevision:   1,
		Status:            status,
		PermissionPolicy:  policy,
		AutoReviewDefault: autoReview,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, nil
}

// GetSpace fetches a space by ID.
func (s *Store) GetSpace(ctx context.Context, id string) (*Space, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, name, objective, repo_paths_json, context_path,
		       context_revision, status, permission_policy, auto_review_default, created_at, updated_at
		FROM spaces WHERE id = ?`, id)
	sp, err := scanSpace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: space %s", ErrNotFound, id)
	}
	return sp, err
}

// GetSpaceBySlug fetches a space by unique slug.
func (s *Store) GetSpaceBySlug(ctx context.Context, slug string) (*Space, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, name, objective, repo_paths_json, context_path,
		       context_revision, status, permission_policy, auto_review_default, created_at, updated_at
		FROM spaces WHERE slug = ?`, slug)
	sp, err := scanSpace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: space slug %s", ErrNotFound, slug)
	}
	return sp, err
}

// ListSpaces lists spaces ordered by updated_at DESC, created_at DESC.
func (s *Store) ListSpaces(ctx context.Context, f ListSpacesFilter) ([]Space, error) {
	query := `
		SELECT id, slug, name, objective, repo_paths_json, context_path,
		       context_revision, status, permission_policy, auto_review_default, created_at, updated_at
		FROM spaces`
	var args []any
	if f.Status != "" {
		if !f.Status.Valid() {
			return nil, fmt.Errorf("%w: invalid space status %q", ErrInvalidInput, f.Status)
		}
		query += ` WHERE status = ?`
		args = append(args, string(f.Status))
	}
	query += ` ORDER BY updated_at DESC, created_at DESC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list spaces: %w", err)
	}
	defer rows.Close()

	var out []Space
	for rows.Next() {
		sp, err := scanSpace(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate spaces: %w", err)
	}
	return out, nil
}

// UpdateSpace updates mutable metadata fields of a space.
func (s *Store) UpdateSpace(ctx context.Context, p UpdateSpaceParams) (*Space, error) {
	if strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.Name) == "" {
		return nil, fmt.Errorf("%w: space id and name are required", ErrInvalidInput)
	}
	status := p.Status
	if status == "" {
		status = SpaceStatusActive
	}
	if !status.Valid() {
		return nil, fmt.Errorf("%w: invalid space status %q", ErrInvalidInput, status)
	}
	repos := p.RepoPaths
	if repos == nil {
		repos = []string{}
	}
	reposJSON, err := json.Marshal(repos)
	if err != nil {
		return nil, fmt.Errorf("store: marshal repo_paths: %w", err)
	}

	nowStr := formatTime(nowUTC())
	err = s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE spaces
			SET name = ?, objective = ?, repo_paths_json = ?, status = ?, updated_at = ?
			WHERE id = ?`,
			strings.TrimSpace(p.Name), p.Objective, string(reposJSON), string(status), nowStr, p.ID,
		)
		if execErr != nil {
			return fmt.Errorf("store: update space: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: space %s", ErrNotFound, p.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetSpace(ctx, p.ID)
}

// BumpSpaceContextRevision atomically increments context_revision using
// expectedRevision as an optimistic lock guard.
func (s *Store) BumpSpaceContextRevision(ctx context.Context, spaceID string, expectedRevision int64) (*Space, error) {
	if strings.TrimSpace(spaceID) == "" || expectedRevision < 1 {
		return nil, fmt.Errorf("%w: valid spaceID and expectedRevision >= 1 required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var updated *Space
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE spaces
			SET context_revision = context_revision + 1, updated_at = ?
			WHERE id = ? AND context_revision = ?`,
			nowStr, spaceID, expectedRevision,
		)
		if execErr != nil {
			return fmt.Errorf("store: bump context_revision: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			var curRev int64
			checkErr := tx.QueryRowContext(ctx, `SELECT context_revision FROM spaces WHERE id = ?`, spaceID).Scan(&curRev)
			if errors.Is(checkErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: space %s", ErrNotFound, spaceID)
			}
			if checkErr != nil {
				return fmt.Errorf("store: check space revision: %w", checkErr)
			}
			return fmt.Errorf("%w: space %s expected context_revision %d, actual %d", ErrVersionConflict, spaceID, expectedRevision, curRev)
		}
		sp, scanErr := scanSpace(tx.QueryRowContext(ctx, `
			SELECT id, slug, name, objective, repo_paths_json, context_path,
			       context_revision, status, permission_policy, auto_review_default, created_at, updated_at
			FROM spaces WHERE id = ?`, spaceID))
		if scanErr != nil {
			return scanErr
		}
		updated = sp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// SetSpacePolicy updates permission_policy and optional auto_review_default on a space.
func (s *Store) SetSpacePolicy(ctx context.Context, spaceID string, policy SpacePermissionPolicy, autoReviewDefault *bool) (*Space, error) {
	if strings.TrimSpace(spaceID) == "" {
		return nil, fmt.Errorf("%w: space_id is required", ErrInvalidInput)
	}
	if policy != "" && !policy.Valid() {
		return nil, fmt.Errorf("%w: invalid permission_policy %q", ErrInvalidInput, policy)
	}
	nowStr := formatTime(nowUTC())
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var curPolicy string
		var curAuto int
		if err := tx.QueryRowContext(ctx, `SELECT permission_policy, auto_review_default FROM spaces WHERE id = ?`, spaceID).Scan(&curPolicy, &curAuto); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: space %s", ErrNotFound, spaceID)
			}
			return fmt.Errorf("store: load space policy: %w", err)
		}
		nextPolicy := curPolicy
		if policy != "" {
			nextPolicy = string(policy)
		}
		nextAuto := curAuto
		if autoReviewDefault != nil {
			nextAuto = boolToInt(*autoReviewDefault)
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE spaces SET permission_policy = ?, auto_review_default = ?, updated_at = ?
			WHERE id = ?`, nextPolicy, nextAuto, nowStr, spaceID)
		if err != nil {
			return fmt.Errorf("store: update space policy: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetSpace(ctx, spaceID)
}

// ArchiveSpace sets a space's status to archived.
func (s *Store) ArchiveSpace(ctx context.Context, spaceID string) error {
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE spaces SET status = ?, updated_at = ? WHERE id = ?`,
			string(SpaceStatusArchived), nowStr, spaceID,
		)
		if err != nil {
			return fmt.Errorf("store: archive space: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: space %s", ErrNotFound, spaceID)
		}
		return nil
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSpace(r rowScanner) (*Space, error) {
	var (
		sp         Space
		reposJSON  string
		status     string
		policy     string
		autoReview int
		createdStr string
		updatedStr string
	)
	if err := r.Scan(
		&sp.ID, &sp.Slug, &sp.Name, &sp.Objective, &reposJSON, &sp.ContextPath,
		&sp.ContextRevision, &status, &policy, &autoReview, &createdStr, &updatedStr,
	); err != nil {
		return nil, err
	}
	sp.Status = SpaceStatus(status)
	sp.PermissionPolicy = SpacePermissionPolicy(policy)
	if sp.PermissionPolicy == "" {
		sp.PermissionPolicy = SpacePolicyStandard
	}
	sp.AutoReviewDefault = autoReview != 0
	if err := json.Unmarshal([]byte(reposJSON), &sp.RepoPaths); err != nil {
		return nil, fmt.Errorf("store: unmarshal space repo_paths_json: %w", err)
	}
	if sp.RepoPaths == nil {
		sp.RepoPaths = []string{}
	}
	var err error
	if sp.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, err
	}
	if sp.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, err
	}
	return &sp, nil
}
