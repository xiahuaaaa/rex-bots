package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RuleScope defines the visibility of a permission rule.
type RuleScope string

const (
	RuleScopeGlobal   RuleScope = "global"
	RuleScopeSpace    RuleScope = "space"
	RuleScopeDispatch RuleScope = "dispatch"
)

func (sc RuleScope) Valid() bool {
	return sc == RuleScopeGlobal || sc == RuleScopeSpace || sc == RuleScopeDispatch
}

// PermissionRule corresponds to the `permission_rules` table (never physically deleted).
type PermissionRule struct {
	ID         string
	Scope      RuleScope
	SpaceID    string
	DispatchID string
	ToolClass  string // read | write | command
	MatchKind  string // path_prefix | exact_path | cmd_segment
	Pattern    string
	Signature  string
	Decision   string // allow | deny
	Reason     string
	ExpiresAt  *time.Time
	CreatedBy  string
	CreatedAt  time.Time
	RevokedAt  *time.Time
}

// AddPermissionRuleParams configures insertion of a permission rule.
type AddPermissionRuleParams struct {
	ID         string
	Scope      RuleScope
	SpaceID    string
	DispatchID string
	ToolClass  string
	MatchKind  string
	Pattern    string
	Signature  string
	Decision   string
	Reason     string
	ExpiresAt  *time.Time
	CreatedBy  string
}

// ListPermissionRulesFilter filters permission_rules queries.
type ListPermissionRulesFilter struct {
	Scope          RuleScope
	SpaceID        string
	DispatchID     string
	IncludeRevoked bool
	IncludeExpired bool
	Now            time.Time
}

// AddPermissionRule inserts an active permission rule (idempotent when an
// identical active rule with the same scope/space/dispatch/signature exists).
func (s *Store) AddPermissionRule(ctx context.Context, p AddPermissionRuleParams) (*PermissionRule, error) {
	scope := p.Scope
	if scope == "" {
		scope = RuleScopeSpace
	}
	if !scope.Valid() {
		return nil, fmt.Errorf("%w: invalid rule scope %q", ErrInvalidInput, scope)
	}
	spaceID := strings.TrimSpace(p.SpaceID)
	dispatchID := strings.TrimSpace(p.DispatchID)
	if scope == RuleScopeSpace && spaceID == "" {
		return nil, fmt.Errorf("%w: space_id is required for space-scoped permission rule", ErrInvalidInput)
	}
	if scope == RuleScopeDispatch && dispatchID == "" {
		return nil, fmt.Errorf("%w: dispatch_id is required for dispatch-scoped permission rule", ErrInvalidInput)
	}
	sig := strings.TrimSpace(p.Signature)
	if sig == "" {
		return nil, fmt.Errorf("%w: permission rule signature is required", ErrInvalidInput)
	}
	decision := strings.ToLower(strings.TrimSpace(p.Decision))
	if decision == "" {
		decision = "allow"
	}
	if decision != "allow" && decision != "deny" {
		return nil, fmt.Errorf("%w: invalid permission rule decision %q", ErrInvalidInput, decision)
	}
	createdBy := strings.TrimSpace(p.CreatedBy)
	if createdBy == "" {
		createdBy = "user"
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "prul_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}

	now := nowUTC()
	nowStr := formatTime(now)
	var expCopy *time.Time
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		u := p.ExpiresAt.UTC()
		expCopy = &u
	}

	var out *PermissionRule
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		existing, scanErr := scanPermissionRule(tx.QueryRowContext(ctx, `
			SELECT id, scope, space_id, dispatch_id, tool_class, match_kind, pattern,
			       signature, decision, reason, expires_at, created_by, created_at, revoked_at
			FROM permission_rules
			WHERE scope = ? AND space_id = ? AND dispatch_id = ? AND signature = ? AND revoked_at IS NULL`,
			string(scope), spaceID, dispatchID, sig,
		))
		if scanErr == nil {
			out = existing
			return nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO permission_rules (
				id, scope, space_id, dispatch_id, tool_class, match_kind, pattern,
				signature, decision, reason, expires_at, created_by, created_at, revoked_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
			id, string(scope), spaceID, dispatchID, strings.TrimSpace(p.ToolClass),
			strings.TrimSpace(p.MatchKind), strings.TrimSpace(p.Pattern), sig,
			decision, strings.TrimSpace(p.Reason), formatNullTime(expCopy), createdBy, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: permission rule conflict", ErrConflict)
			}
			return fmt.Errorf("store: insert permission_rule: %w", execErr)
		}
		out = &PermissionRule{
			ID:         id,
			Scope:      scope,
			SpaceID:    spaceID,
			DispatchID: dispatchID,
			ToolClass:  strings.TrimSpace(p.ToolClass),
			MatchKind:  strings.TrimSpace(p.MatchKind),
			Pattern:    strings.TrimSpace(p.Pattern),
			Signature:  sig,
			Decision:   decision,
			Reason:     strings.TrimSpace(p.Reason),
			ExpiresAt:  expCopy,
			CreatedBy:  createdBy,
			CreatedAt:  now,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListPermissionRules returns permission rules matching filter.
func (s *Store) ListPermissionRules(ctx context.Context, f ListPermissionRulesFilter) ([]PermissionRule, error) {
	var (
		clauses []string
		args    []any
	)
	if f.Scope != "" {
		if !f.Scope.Valid() {
			return nil, fmt.Errorf("%w: invalid rule scope %q", ErrInvalidInput, f.Scope)
		}
		clauses = append(clauses, "scope = ?")
		args = append(args, string(f.Scope))
	}
	if strings.TrimSpace(f.SpaceID) != "" {
		clauses = append(clauses, "space_id = ?")
		args = append(args, strings.TrimSpace(f.SpaceID))
	}
	if strings.TrimSpace(f.DispatchID) != "" {
		clauses = append(clauses, "dispatch_id = ?")
		args = append(args, strings.TrimSpace(f.DispatchID))
	}
	if !f.IncludeRevoked {
		clauses = append(clauses, "revoked_at IS NULL")
	}
	if !f.IncludeExpired {
		now := f.Now
		if now.IsZero() {
			now = nowUTC()
		}
		clauses = append(clauses, "(expires_at IS NULL OR expires_at = '' OR expires_at > ?)")
		args = append(args, formatTime(now))
	}

	query := `
		SELECT id, scope, space_id, dispatch_id, tool_class, match_kind, pattern,
		       signature, decision, reason, expires_at, created_by, created_at, revoked_at
		FROM permission_rules`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list permission_rules: %w", err)
	}
	defer rows.Close()

	var out []PermissionRule
	for rows.Next() {
		r, err := scanPermissionRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListApplicablePermissionRules returns all active, non-expired rules applicable
// to (spaceID, dispatchID), including global, space-level, and dispatch-level rules.
func (s *Store) ListApplicablePermissionRules(ctx context.Context, spaceID, dispatchID string, now time.Time) ([]PermissionRule, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope, space_id, dispatch_id, tool_class, match_kind, pattern,
		       signature, decision, reason, expires_at, created_by, created_at, revoked_at
		FROM permission_rules
		WHERE revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at = '' OR expires_at > ?)
		  AND (
		        scope = 'global'
		        OR (scope = 'space' AND space_id = ?)
		        OR (scope = 'dispatch' AND dispatch_id = ?)
		      )
		ORDER BY created_at ASC, id ASC`,
		formatTime(now), strings.TrimSpace(spaceID), strings.TrimSpace(dispatchID),
	)
	if err != nil {
		return nil, fmt.Errorf("store: list applicable permission_rules: %w", err)
	}
	defer rows.Close()

	var out []PermissionRule
	for rows.Next() {
		r, err := scanPermissionRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// RevokePermissionRule logically revokes an active permission rule (never deleted).
func (s *Store) RevokePermissionRule(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: permission_rule id is required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE permission_rules SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
			nowStr, id,
		)
		if err != nil {
			return fmt.Errorf("store: revoke permission_rule: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			var existing string
			checkErr := tx.QueryRowContext(ctx, `SELECT id FROM permission_rules WHERE id = ?`, id).Scan(&existing)
			if errors.Is(checkErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: permission_rule %s", ErrNotFound, id)
			}
			return fmt.Errorf("%w: permission_rule %s already revoked", ErrAlreadyResolved, id)
		}
		return nil
	})
}

func scanPermissionRule(r rowScanner) (*PermissionRule, error) {
	var (
		pr      PermissionRule
		scope   string
		exp     sql.NullString
		created string
		revoked sql.NullString
	)
	if err := r.Scan(
		&pr.ID, &scope, &pr.SpaceID, &pr.DispatchID, &pr.ToolClass, &pr.MatchKind,
		&pr.Pattern, &pr.Signature, &pr.Decision, &pr.Reason, &exp, &pr.CreatedBy,
		&created, &revoked,
	); err != nil {
		return nil, err
	}
	pr.Scope = RuleScope(scope)
	var err error
	if pr.ExpiresAt, err = parseNullTime(exp); err != nil {
		return nil, err
	}
	if pr.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if pr.RevokedAt, err = parseNullTime(revoked); err != nil {
		return nil, err
	}
	return &pr, nil
}
