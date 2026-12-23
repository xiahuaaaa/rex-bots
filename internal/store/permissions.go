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

// PermissionStatus tracks lifecycle of an ACP session/request_permission record.
type PermissionStatus string

const (
	PermissionStatusPending  PermissionStatus = "pending"
	PermissionStatusResolved PermissionStatus = "resolved"
	PermissionStatusExpired  PermissionStatus = "expired"
)

func (st PermissionStatus) Valid() bool {
	return st == PermissionStatusPending || st == PermissionStatusResolved || st == PermissionStatusExpired
}

// PermissionOption matches the ACP session/request_permission option payload.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PendingPermission corresponds to the `pending_permissions` table.
type PendingPermission struct {
	ID             string
	DispatchID     string
	ItemID         string
	RPCRequestID   string // Raw json.RawMessage text, e.g. `"jetski-acp-front:2"`
	ToolName       string
	ToolTitle      string
	ToolArgsJSON   string
	OptionsJSON    string
	AutoReviewJSON string
	Status         PermissionStatus
	ChosenOptionID string
	CreatedAt      time.Time
	ResolvedAt     *time.Time
}

// CreatePendingPermissionParams configures persistence of a permission request.
type CreatePendingPermissionParams struct {
	ID             string
	DispatchID     string
	ItemID         string
	RPCRequestID   string // Must be valid raw JSON (e.g. `"jetski-acp-front:2"` or `2`)
	ToolName       string
	ToolTitle      string
	ToolArgsJSON   string
	OptionsJSON    string
	AutoReviewJSON string
	Actor          Actor
}

// ListPendingPermissionsFilter filters pending_permissions queries.
type ListPendingPermissionsFilter struct {
	Status     PermissionStatus
	DispatchID string
	ItemID     string
}

// CreatePendingPermission persists an ACP permission request (preserving raw
// json.RawMessage rpc_request_id verbatim) and writes a `permission_asked`
// item_event in the same transaction.
func (s *Store) CreatePendingPermission(ctx context.Context, p CreatePendingPermissionParams) (*PendingPermission, error) {
	if strings.TrimSpace(p.DispatchID) == "" || strings.TrimSpace(p.ItemID) == "" {
		return nil, fmt.Errorf("%w: dispatch_id and item_id are required", ErrInvalidInput)
	}
	rpcID := strings.TrimSpace(p.RPCRequestID)
	if rpcID == "" || !json.Valid([]byte(rpcID)) {
		return nil, fmt.Errorf("%w: rpc_request_id must be valid raw JSON text (e.g. `\"jetski-acp-front:2\"`), got %q", ErrInvalidInput, p.RPCRequestID)
	}
	if strings.TrimSpace(p.ToolName) == "" {
		return nil, fmt.Errorf("%w: tool_name is required", ErrInvalidInput)
	}

	toolArgs := strings.TrimSpace(p.ToolArgsJSON)
	if toolArgs == "" {
		toolArgs = "{}"
	}
	if !json.Valid([]byte(toolArgs)) {
		return nil, fmt.Errorf("%w: tool_args_json must be valid JSON", ErrInvalidInput)
	}
	optionsJSON := strings.TrimSpace(p.OptionsJSON)
	if optionsJSON == "" {
		optionsJSON = "[]"
	}
	if !json.Valid([]byte(optionsJSON)) {
		return nil, fmt.Errorf("%w: options_json must be valid JSON", ErrInvalidInput)
	}
	autoReview := strings.TrimSpace(p.AutoReviewJSON)
	if autoReview == "" {
		autoReview = "{}"
	}
	if !json.Valid([]byte(autoReview)) {
		return nil, fmt.Errorf("%w: auto_review_json must be valid JSON", ErrInvalidInput)
	}

	actor := p.Actor
	if actor == "" {
		actor = ActorWorker
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = "perm_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}

	now := nowUTC()
	nowStr := formatTime(now)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		disp, err := getDispatchTx(ctx, tx, p.DispatchID)
		if err != nil {
			return err
		}
		if disp.ItemID != p.ItemID {
			return fmt.Errorf("%w: dispatch %s belongs to item %s, not %s", ErrInvalidInput, p.DispatchID, disp.ItemID, p.ItemID)
		}

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO pending_permissions (
				id, dispatch_id, item_id, rpc_request_id, tool_name, tool_title,
				tool_args_json, options_json, auto_review_json, status,
				chosen_option_id, created_at, resolved_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, NULL)`,
			id, p.DispatchID, p.ItemID, rpcID, p.ToolName, p.ToolTitle,
			toolArgs, optionsJSON, autoReview, string(PermissionStatusPending), nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: pending_permission %s already exists", ErrConflict, id)
			}
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: dispatch %s or item %s does not exist", ErrNotFound, p.DispatchID, p.ItemID)
			}
			return fmt.Errorf("store: insert pending_permission: %w", execErr)
		}

		payload, _ := json.Marshal(map[string]any{
			"permission_id":  id,
			"dispatch_id":    p.DispatchID,
			"rpc_request_id": json.RawMessage(rpcID),
			"tool_name":      p.ToolName,
			"tool_title":     p.ToolTitle,
		})
		return insertItemEventTx(ctx, tx, p.ItemID, ItemEventPermissionAsked, actor, string(payload), nowStr)
	})
	if err != nil {
		return nil, err
	}

	return &PendingPermission{
		ID:             id,
		DispatchID:     p.DispatchID,
		ItemID:         p.ItemID,
		RPCRequestID:   rpcID,
		ToolName:       p.ToolName,
		ToolTitle:      p.ToolTitle,
		ToolArgsJSON:   toolArgs,
		OptionsJSON:    optionsJSON,
		AutoReviewJSON: autoReview,
		Status:         PermissionStatusPending,
		CreatedAt:      now,
	}, nil
}

// GetPendingPermission fetches a permission record by ID.
func (s *Store) GetPendingPermission(ctx context.Context, id string) (*PendingPermission, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, dispatch_id, item_id, rpc_request_id, tool_name, tool_title,
		       tool_args_json, options_json, auto_review_json, status,
		       chosen_option_id, created_at, resolved_at
		FROM pending_permissions WHERE id = ?`, id)
	pp, err := scanPendingPermission(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: pending_permission %s", ErrNotFound, id)
	}
	return pp, err
}

// ListPendingPermissions queries permission records ordered by created_at ASC.
func (s *Store) ListPendingPermissions(ctx context.Context, f ListPendingPermissionsFilter) ([]PendingPermission, error) {
	var (
		clauses []string
		args    []any
	)
	if f.Status != "" {
		if !f.Status.Valid() {
			return nil, fmt.Errorf("%w: invalid permission status %q", ErrInvalidInput, f.Status)
		}
		clauses = append(clauses, "status = ?")
		args = append(args, string(f.Status))
	}
	if strings.TrimSpace(f.DispatchID) != "" {
		clauses = append(clauses, "dispatch_id = ?")
		args = append(args, strings.TrimSpace(f.DispatchID))
	}
	if strings.TrimSpace(f.ItemID) != "" {
		clauses = append(clauses, "item_id = ?")
		args = append(args, strings.TrimSpace(f.ItemID))
	}

	query := `
		SELECT id, dispatch_id, item_id, rpc_request_id, tool_name, tool_title,
		       tool_args_json, options_json, auto_review_json, status,
		       chosen_option_id, created_at, resolved_at
		FROM pending_permissions`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list pending_permissions: %w", err)
	}
	defer rows.Close()

	var out []PendingPermission
	for rows.Next() {
		pp, err := scanPendingPermission(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *pp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate pending_permissions: %w", err)
	}
	return out, nil
}

// ResolvePendingPermission atomically transitions a pending permission to
// `resolved` with chosenOptionID. Only one concurrent caller can win; all
// subsequent attempts receive ErrAlreadyResolved.
func (s *Store) ResolvePendingPermission(ctx context.Context, id, chosenOptionID string, actor Actor) (*PendingPermission, error) {
	id = strings.TrimSpace(id)
	chosenOptionID = strings.TrimSpace(chosenOptionID)
	if id == "" || chosenOptionID == "" {
		return nil, fmt.Errorf("%w: permission id and chosen_option_id are required", ErrInvalidInput)
	}
	if actor == "" {
		actor = ActorUser
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	nowStr := formatTime(nowUTC())
	var resolved *PendingPermission

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getPendingPermissionTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur.Status != PermissionStatusPending {
			return fmt.Errorf("%w: pending_permission %s is %q", ErrAlreadyResolved, id, cur.Status)
		}
		if err := validateChosenPermissionOption(cur.OptionsJSON, chosenOptionID); err != nil {
			return err
		}

		res, execErr := tx.ExecContext(ctx, `
			UPDATE pending_permissions
			SET status = ?, chosen_option_id = ?, resolved_at = ?
			WHERE id = ? AND status = ?`,
			string(PermissionStatusResolved), chosenOptionID, nowStr, id, string(PermissionStatusPending),
		)
		if execErr != nil {
			return fmt.Errorf("store: resolve pending_permission: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: pending_permission %s already resolved", ErrAlreadyResolved, id)
		}

		payload, _ := json.Marshal(map[string]any{
			"permission_id":    id,
			"dispatch_id":      cur.DispatchID,
			"chosen_option_id": chosenOptionID,
		})
		if err := insertItemEventTx(ctx, tx, cur.ItemID, ItemEventUserDecided, actor, string(payload), nowStr); err != nil {
			return err
		}

		resolved, err = getPendingPermissionTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return resolved, nil
}

// ExpirePendingPermission atomically marks a pending permission as expired.
func (s *Store) ExpirePendingPermission(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: permission id is required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getPendingPermissionTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur.Status != PermissionStatusPending {
			return fmt.Errorf("%w: pending_permission %s is %q", ErrAlreadyResolved, id, cur.Status)
		}
		res, execErr := tx.ExecContext(ctx, `
			UPDATE pending_permissions
			SET status = ?, resolved_at = ?
			WHERE id = ? AND status = ?`,
			string(PermissionStatusExpired), nowStr, id, string(PermissionStatusPending),
		)
		if execErr != nil {
			return fmt.Errorf("store: expire pending_permission: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: pending_permission %s already resolved", ErrAlreadyResolved, id)
		}
		return nil
	})
}

func validateChosenPermissionOption(optionsJSON, chosenOptionID string) error {
	var opts []PermissionOption
	if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
		// Non-standard options payload; allow chosenOptionID since JSON validity was checked on insert.
		return nil
	}
	if len(opts) == 0 {
		return nil
	}
	hasOptionIDs := false
	for _, o := range opts {
		if o.OptionID != "" {
			hasOptionIDs = true
			if o.OptionID == chosenOptionID {
				return nil
			}
		}
	}
	if !hasOptionIDs {
		return nil
	}
	return fmt.Errorf("%w: chosen_option_id %q not found in permission options", ErrInvalidInput, chosenOptionID)
}

func getPendingPermissionTx(ctx context.Context, tx *sql.Tx, id string) (*PendingPermission, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, dispatch_id, item_id, rpc_request_id, tool_name, tool_title,
		       tool_args_json, options_json, auto_review_json, status,
		       chosen_option_id, created_at, resolved_at
		FROM pending_permissions WHERE id = ?`, id)
	pp, err := scanPendingPermission(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: pending_permission %s", ErrNotFound, id)
	}
	return pp, err
}

func scanPendingPermission(r rowScanner) (*PendingPermission, error) {
	var (
		pp         PendingPermission
		status     string
		chosen     sql.NullString
		createdStr string
		resolved   sql.NullString
	)
	if err := r.Scan(
		&pp.ID, &pp.DispatchID, &pp.ItemID, &pp.RPCRequestID, &pp.ToolName,
		&pp.ToolTitle, &pp.ToolArgsJSON, &pp.OptionsJSON, &pp.AutoReviewJSON,
		&status, &chosen, &createdStr, &resolved,
	); err != nil {
		return nil, err
	}
	pp.Status = PermissionStatus(status)
	if chosen.Valid {
		pp.ChosenOptionID = chosen.String
	}
	var err error
	if pp.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, err
	}
	if pp.ResolvedAt, err = parseNullTime(resolved); err != nil {
		return nil, err
	}
	return &pp, nil
}
