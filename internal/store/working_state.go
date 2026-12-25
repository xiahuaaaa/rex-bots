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

const (
	// GlobalScope is the default working_state scope applying across all spaces.
	GlobalScope = "global"
)

// SpaceScope returns the canonical working_state scope string for a space ID.
func SpaceScope(spaceID string) string {
	return "space:" + strings.TrimSpace(spaceID)
}

func validWorkingStateScope(scope string) bool {
	if scope == GlobalScope {
		return true
	}
	return strings.HasPrefix(scope, "space:") && len(scope) > len("space:")
}

// WorkingStateKind classifies ledger entries in working_state.
type WorkingStateKind string

const (
	WorkingStateKindCorrection   WorkingStateKind = "correction"
	WorkingStateKindConstraint   WorkingStateKind = "constraint"
	WorkingStateKindOpenQuestion WorkingStateKind = "open_question"
	WorkingStateKindContextGap   WorkingStateKind = "context_gap"
)

func (k WorkingStateKind) Valid() bool {
	switch k {
	case WorkingStateKindCorrection, WorkingStateKindConstraint, WorkingStateKindOpenQuestion, WorkingStateKindContextGap:
		return true
	default:
		return false
	}
}

// WorkingStateStatus tracks logical lifecycle without ever physically deleting rows.
type WorkingStateStatus string

const (
	WorkingStateStatusActive     WorkingStateStatus = "active"
	WorkingStateStatusSuperseded WorkingStateStatus = "superseded"
	WorkingStateStatusDone       WorkingStateStatus = "done"
)

func (st WorkingStateStatus) Valid() bool {
	switch st {
	case WorkingStateStatusActive, WorkingStateStatusSuperseded, WorkingStateStatusDone:
		return true
	default:
		return false
	}
}

// WorkingStateAuthor identifies who created a working_state entry.
type WorkingStateAuthor string

const (
	WorkingStateAuthorChief  WorkingStateAuthor = "chief"
	WorkingStateAuthorUser   WorkingStateAuthor = "user"
	WorkingStateAuthorSystem WorkingStateAuthor = "system"
)

func (a WorkingStateAuthor) Valid() bool {
	switch a {
	case WorkingStateAuthorChief, WorkingStateAuthorUser, WorkingStateAuthorSystem:
		return true
	default:
		return false
	}
}

// WorkingState corresponds to the `working_state` table. Rows are never physically deleted.
type WorkingState struct {
	ID           string
	Scope        string
	Kind         WorkingStateKind
	Content      string
	Status       WorkingStateStatus
	SupersedesID string
	Author       WorkingStateAuthor
	ExpiresAt    *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// AddWorkingStateParams specifies inputs for inserting a working_state entry.
type AddWorkingStateParams struct {
	ID           string
	Scope        string
	Kind         WorkingStateKind
	Content      string
	SupersedesID string
	Author       WorkingStateAuthor
	ExpiresAt    *time.Time
}

// ListWorkingStateFilter filters working_state listings.
type ListWorkingStateFilter struct {
	Scopes         []string
	Statuses       []WorkingStateStatus
	IncludeExpired bool
	Now            time.Time
}

// WorkingStateBudgetResult contains active working_state rows trimmed to a token budget.
type WorkingStateBudgetResult struct {
	Entries      []WorkingState
	TotalTokens  int
	BudgetTokens int
	Truncated    bool
	OmittedCount int
}

// AddWorkingState inserts a new active entry into `working_state`. If
// SupersedesID is provided, the referenced active row is atomically marked as
// `superseded` in the same transaction (never deleted).
func (s *Store) AddWorkingState(ctx context.Context, p AddWorkingStateParams) (*WorkingState, error) {
	scope := strings.TrimSpace(p.Scope)
	if scope == "" {
		scope = GlobalScope
	}
	if !validWorkingStateScope(scope) {
		return nil, fmt.Errorf("%w: invalid working_state scope %q", ErrInvalidInput, scope)
	}
	if !p.Kind.Valid() {
		return nil, fmt.Errorf("%w: invalid working_state kind %q", ErrInvalidInput, p.Kind)
	}
	content := strings.TrimSpace(p.Content)
	if content == "" {
		return nil, fmt.Errorf("%w: working_state content must not be empty", ErrInvalidInput)
	}
	author := p.Author
	if author == "" {
		author = WorkingStateAuthorChief
	}
	if !author.Valid() {
		return nil, fmt.Errorf("%w: invalid working_state author %q", ErrInvalidInput, author)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = uuid.NewString()
	}
	supersedesID := strings.TrimSpace(p.SupersedesID)
	if supersedesID == id {
		return nil, fmt.Errorf("%w: working_state cannot supersede itself", ErrInvalidInput)
	}

	now := nowUTC()
	nowStr := formatTime(now)
	var expiresCopy *time.Time
	if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
		u := p.ExpiresAt.UTC()
		expiresCopy = &u
	}

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if supersedesID != "" {
			if err := markSupersededTx(ctx, tx, supersedesID, nowStr); err != nil {
				return err
			}
		}
		var supNull sql.NullString
		if supersedesID != "" {
			supNull = sql.NullString{String: supersedesID, Valid: true}
		}
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO working_state (
				id, scope, kind, content, status, supersedes_id, author, expires_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, scope, string(p.Kind), content, string(WorkingStateStatusActive),
			supNull, string(author), formatNullTime(expiresCopy), nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: working_state id %s already exists", ErrConflict, id)
			}
			return fmt.Errorf("store: insert working_state: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &WorkingState{
		ID:           id,
		Scope:        scope,
		Kind:         p.Kind,
		Content:      content,
		Status:       WorkingStateStatusActive,
		SupersedesID: supersedesID,
		Author:       author,
		ExpiresAt:    expiresCopy,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// SupersedeWorkingState atomically marks oldID as superseded and inserts the
// replacement entry linked via supersedes_id.
func (s *Store) SupersedeWorkingState(ctx context.Context, oldID string, replacement AddWorkingStateParams) (*WorkingState, error) {
	oldID = strings.TrimSpace(oldID)
	if oldID == "" {
		return nil, fmt.Errorf("%w: oldID is required", ErrInvalidInput)
	}
	replacement.SupersedesID = oldID
	return s.AddWorkingState(ctx, replacement)
}

func markSupersededTx(ctx context.Context, tx *sql.Tx, oldID, nowStr string) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE working_state
		SET status = ?, updated_at = ?
		WHERE id = ? AND status = ?`,
		string(WorkingStateStatusSuperseded), nowStr, oldID, string(WorkingStateStatusActive),
	)
	if err != nil {
		return fmt.Errorf("store: supersede working_state %s: %w", oldID, err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return nil
	}
	var existingStatus string
	checkErr := tx.QueryRowContext(ctx, `SELECT status FROM working_state WHERE id = ?`, oldID).Scan(&existingStatus)
	if errors.Is(checkErr, sql.ErrNoRows) {
		return fmt.Errorf("%w: working_state %s", ErrNotFound, oldID)
	}
	if checkErr != nil {
		return fmt.Errorf("store: check working_state %s: %w", oldID, checkErr)
	}
	return fmt.Errorf("%w: working_state %s is %q, not active", ErrInvalidTransition, oldID, existingStatus)
}

// MarkWorkingStateDone logically marks an active working_state row as done
// without physically deleting it.
func (s *Store) MarkWorkingStateDone(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: working_state id is required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE working_state
			SET status = ?, updated_at = ?
			WHERE id = ? AND status = ?`,
			string(WorkingStateStatusDone), nowStr, id, string(WorkingStateStatusActive),
		)
		if err != nil {
			return fmt.Errorf("store: mark working_state done: %w", err)
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			return nil
		}
		var existingStatus string
		checkErr := tx.QueryRowContext(ctx, `SELECT status FROM working_state WHERE id = ?`, id).Scan(&existingStatus)
		if errors.Is(checkErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: working_state %s", ErrNotFound, id)
		}
		if checkErr != nil {
			return fmt.Errorf("store: check working_state: %w", checkErr)
		}
		return fmt.Errorf("%w: working_state %s is %q, cannot transition to done", ErrInvalidTransition, id, existingStatus)
	})
}

// GetWorkingState retrieves a working_state entry by ID regardless of status.
func (s *Store) GetWorkingState(ctx context.Context, id string) (*WorkingState, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, scope, kind, content, status, supersedes_id, author, expires_at, created_at, updated_at
		FROM working_state WHERE id = ?`, id)
	ws, err := scanWorkingState(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: working_state %s", ErrNotFound, id)
	}
	return ws, err
}

// ListWorkingState queries working_state rows ordered by updated_at DESC, created_at DESC.
func (s *Store) ListWorkingState(ctx context.Context, f ListWorkingStateFilter) ([]WorkingState, error) {
	var (
		clauses []string
		args    []any
	)
	if len(f.Scopes) > 0 {
		placeholders := make([]string, len(f.Scopes))
		for i, sc := range f.Scopes {
			if !validWorkingStateScope(sc) {
				return nil, fmt.Errorf("%w: invalid scope %q", ErrInvalidInput, sc)
			}
			placeholders[i] = "?"
			args = append(args, sc)
		}
		clauses = append(clauses, "scope IN ("+strings.Join(placeholders, ",")+")")
	}
	if len(f.Statuses) > 0 {
		placeholders := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			if !st.Valid() {
				return nil, fmt.Errorf("%w: invalid status %q", ErrInvalidInput, st)
			}
			placeholders[i] = "?"
			args = append(args, string(st))
		}
		clauses = append(clauses, "status IN ("+strings.Join(placeholders, ",")+")")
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
		SELECT id, scope, kind, content, status, supersedes_id, author, expires_at, created_at, updated_at
		FROM working_state`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC, created_at DESC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list working_state: %w", err)
	}
	defer rows.Close()

	var out []WorkingState
	for rows.Next() {
		ws, err := scanWorkingState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ws)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate working_state: %w", err)
	}
	return out, nil
}

// QueryActiveWorkingStateBudget returns active, non-expired working_state rows
// for the specified scopes (defaulting to global) truncated to fit within
// maxTokens (defaulting to DefaultWorkingStateBudgetTokens = 500).
//
// Bunny §3.2 70/30 dual-bucket guaranteed quota:
//   - Bucket A (70% floor): constraint & correction entries
//   - Bucket B (30% floor): open_question & context_gap entries
//
// Within each bucket, most recently updated entries take priority. Any unused
// tokens from either bucket are automatically lent to the other bucket so total
// budget utilization stays maximized while guaranteeing neither bucket starves
// the other.
func (s *Store) QueryActiveWorkingStateBudget(ctx context.Context, scopes []string, maxTokens int, now time.Time) (WorkingStateBudgetResult, error) {
	if len(scopes) == 0 {
		scopes = []string{GlobalScope}
	}
	if maxTokens <= 0 {
		maxTokens = DefaultWorkingStateBudgetTokens
	}
	if now.IsZero() {
		now = nowUTC()
	}

	entries, err := s.ListWorkingState(ctx, ListWorkingStateFilter{
		Scopes:         scopes,
		Statuses:       []WorkingStateStatus{WorkingStateStatusActive},
		IncludeExpired: false,
		Now:            now,
	})
	if err != nil {
		return WorkingStateBudgetResult{}, err
	}

	res := WorkingStateBudgetResult{
		BudgetTokens: maxTokens,
	}
	if len(entries) == 0 {
		return res, nil
	}

	type indexedEntry struct {
		origIdx int
		entry   WorkingState
		tokens  int
	}

	var bucketA, bucketB []indexedEntry
	for i, e := range entries {
		ie := indexedEntry{
			origIdx: i,
			entry:   e,
			tokens:  EstimateTokens(e.Content) + 4, // ~4 tokens for kind/scope framing
		}
		switch e.Kind {
		case WorkingStateKindOpenQuestion, WorkingStateKindContextGap:
			bucketB = append(bucketB, ie)
		default:
			// constraint, correction (and any future guardrails) go to Bucket A (70%).
			bucketA = append(bucketA, ie)
		}
	}

	budgetA := (maxTokens * 70) / 100
	budgetB := maxTokens - budgetA

	var picked []indexedEntry
	usedA, usedB := 0, 0
	idxA, idxB := 0, 0
	trimmedAny := false

	// Phase 1: Fill each bucket up to its guaranteed floor in recency order.
	for idxA < len(bucketA) && usedA+bucketA[idxA].tokens <= budgetA {
		picked = append(picked, bucketA[idxA])
		usedA += bucketA[idxA].tokens
		idxA++
	}
	for idxB < len(bucketB) && usedB+bucketB[idxB].tokens <= budgetB {
		picked = append(picked, bucketB[idxB])
		usedB += bucketB[idxB].tokens
		idxB++
	}

	// Floor guarantee for single oversized head entry when the other bucket
	// consumes enough budget that Phase 2 borrowing could not fit it whole.
	if len(bucketB) > 0 && idxB == 0 && budgetB > 4 && bucketB[0].tokens > maxTokens-usedA {
		trimmed := bucketB[0]
		trimmed.entry.Content = truncateToTokenBudget(trimmed.entry.Content, budgetB-4)
		trimmed.tokens = EstimateTokens(trimmed.entry.Content) + 4
		picked = append(picked, trimmed)
		usedB += trimmed.tokens
		idxB = 1
		trimmedAny = true
	}
	if len(bucketA) > 0 && idxA == 0 && budgetA > 4 && bucketA[0].tokens > maxTokens-usedB {
		trimmed := bucketA[0]
		trimmed.entry.Content = truncateToTokenBudget(trimmed.entry.Content, budgetA-4)
		trimmed.tokens = EstimateTokens(trimmed.entry.Content) + 4
		picked = append(picked, trimmed)
		usedA += trimmed.tokens
		idxA = 1
		trimmedAny = true
	}

	// Phase 2: Lend unused budget across buckets in global recency order.
	used := usedA + usedB
	for idxA < len(bucketA) || idxB < len(bucketB) {
		canA := idxA < len(bucketA) && used+bucketA[idxA].tokens <= maxTokens
		canB := idxB < len(bucketB) && used+bucketB[idxB].tokens <= maxTokens
		if !canA && !canB {
			break
		}
		if canA && (!canB || bucketA[idxA].origIdx < bucketB[idxB].origIdx) {
			picked = append(picked, bucketA[idxA])
			used += bucketA[idxA].tokens
			idxA++
		} else {
			picked = append(picked, bucketB[idxB])
			used += bucketB[idxB].tokens
			idxB++
		}
	}

	// Ultimate fallback: if even the highest-priority entry exceeded maxTokens,
	// return one budget-fitted truncated entry so callers never get an empty list.
	if len(picked) == 0 && maxTokens > 4 {
		trimmed := entries[0]
		trimmed.Content = truncateToTokenBudget(trimmed.Content, maxTokens-4)
		toks := EstimateTokens(trimmed.Content) + 4
		picked = append(picked, indexedEntry{origIdx: 0, entry: trimmed, tokens: toks})
		used = toks
		trimmedAny = true
	}

	// Restore global recency ordering (origIdx ASC matches updated_at DESC).
	for i := 1; i < len(picked); i++ {
		cur := picked[i]
		j := i - 1
		for j >= 0 && picked[j].origIdx > cur.origIdx {
			picked[j+1] = picked[j]
			j--
		}
		picked[j+1] = cur
	}

	res.Entries = make([]WorkingState, 0, len(picked))
	for _, p := range picked {
		res.Entries = append(res.Entries, p.entry)
	}
	res.TotalTokens = used
	res.OmittedCount = len(entries) - len(picked)
	res.Truncated = trimmedAny || res.OmittedCount > 0
	return res, nil
}

func scanWorkingState(r rowScanner) (*WorkingState, error) {
	var (
		ws         WorkingState
		kind       string
		status     string
		sup        sql.NullString
		author     string
		expires    sql.NullString
		createdStr string
		updatedStr string
	)
	if err := r.Scan(
		&ws.ID, &ws.Scope, &kind, &ws.Content, &status, &sup, &author, &expires, &createdStr, &updatedStr,
	); err != nil {
		return nil, err
	}
	ws.Kind = WorkingStateKind(kind)
	ws.Status = WorkingStateStatus(status)
	if sup.Valid {
		ws.SupersedesID = sup.String
	}
	ws.Author = WorkingStateAuthor(author)
	var err error
	if ws.ExpiresAt, err = parseNullTime(expires); err != nil {
		return nil, err
	}
	if ws.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, err
	}
	if ws.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, err
	}
	return &ws, nil
}
