package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DispatchRole defines the role of a dispatched agent session.
type DispatchRole string

const (
	DispatchRoleWorker   DispatchRole = "worker"
	DispatchRoleReviewer DispatchRole = "reviewer"
	DispatchRoleReadonly DispatchRole = "readonly"
)

func (r DispatchRole) Valid() bool {
	return r == DispatchRoleWorker || r == DispatchRoleReviewer || r == DispatchRoleReadonly
}

// ThoughtLevel defines agy thought_level config option values.
type ThoughtLevel string

const (
	ThoughtLevelLow    ThoughtLevel = "low"
	ThoughtLevelMedium ThoughtLevel = "medium"
	ThoughtLevelHigh   ThoughtLevel = "high"
	ThoughtLevelXHigh  ThoughtLevel = "xhigh"
)

func (t ThoughtLevel) Valid() bool {
	switch t {
	case ThoughtLevelLow, ThoughtLevelMedium, ThoughtLevelHigh, ThoughtLevelXHigh:
		return true
	default:
		return false
	}
}

// DispatchMode defines agy session mode values.
type DispatchMode string

const (
	DispatchModeDefault     DispatchMode = "default"
	DispatchModeAcceptEdits DispatchMode = "accept-edits"
	DispatchModeAuto        DispatchMode = "auto"
	DispatchModePlan        DispatchMode = "plan"
)

func (m DispatchMode) Valid() bool {
	switch m {
	case DispatchModeDefault, DispatchModeAcceptEdits, DispatchModeAuto, DispatchModePlan:
		return true
	default:
		return false
	}
}

// DispatchState tracks the runtime lifecycle of a dispatch.
type DispatchState string

const (
	DispatchStateQueued        DispatchState = "queued"
	DispatchStateRunning       DispatchState = "running"
	DispatchStateBlockedPerm   DispatchState = "blocked_perm"
	DispatchStateHandedToHuman DispatchState = "handed_to_human"
	DispatchStateDone          DispatchState = "done"
	DispatchStateFailed        DispatchState = "failed"
	DispatchStateCanceled      DispatchState = "canceled"
	DispatchStateStopped       DispatchState = "stopped"
)

func (st DispatchState) Valid() bool {
	switch st {
	case DispatchStateQueued, DispatchStateRunning, DispatchStateBlockedPerm,
		DispatchStateHandedToHuman, DispatchStateDone, DispatchStateFailed,
		DispatchStateCanceled, DispatchStateStopped:
		return true
	default:
		return false
	}
}

// DoneCheck defines a deterministic, 0-token local verification check attached
// to a dispatch or item spec (file_exists | contains | not_contains | heading).
type DoneCheck struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Pattern string `json:"pattern,omitempty"`
	Label   string `json:"label,omitempty"`
}

// DispatchVerdict records the independent reviewer's verdict.
type DispatchVerdict string

const (
	DispatchVerdictPass    DispatchVerdict = "pass"
	DispatchVerdictRework  DispatchVerdict = "rework"
	DispatchVerdictBlocked DispatchVerdict = "blocked"
)

func (v DispatchVerdict) Valid() bool {
	return v == DispatchVerdictPass || v == DispatchVerdictRework || v == DispatchVerdictBlocked
}

// Workspace execution modes for dispatches.
const (
	WorkspaceModeAuto     = "auto"
	WorkspaceModeDirect   = "direct"
	WorkspaceModeWorktree = "worktree"
)

// ValidWorkspaceMode reports whether mode is one of auto, direct, or worktree.
func ValidWorkspaceMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case WorkspaceModeAuto, WorkspaceModeDirect, WorkspaceModeWorktree:
		return true
	default:
		return false
	}
}

// Dispatch corresponds to the `dispatches` table.
type Dispatch struct {
	ID               string
	ItemID           string
	SpaceID          string
	Role             DispatchRole
	ReviewOfID       string
	Harness          string
	Model            string
	ThoughtLevel     ThoughtLevel
	Mode             DispatchMode
	ConversationID   string
	RepoPath         string
	WorktreePath     string
	BranchName       string
	BaseRef          string
	State            DispatchState
	RexBlockID       string
	Goal             string
	DoneWhen         string
	FinalSummary     string
	FinalReportPath  string
	Verdict          DispatchVerdict
	TriageAttempts   int
	ReviewRetryCount int
	AutoReview       bool
	DiffStat         string
	ChangedFiles     int
	WorkspaceMode    string
	VerbatimRequest  string
	MachineCheckJSON string
	DoneChecks       []DoneCheck
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CreateDispatchParams configures creation of a dispatch row.
type CreateDispatchParams struct {
	ID              string
	ItemID          string
	SpaceID         string
	Role            DispatchRole
	ReviewOfID      string
	Harness         string
	Model           string
	ThoughtLevel    ThoughtLevel
	Mode            DispatchMode
	ConversationID  string
	RepoPath        string
	WorktreePath    string
	BranchName      string
	BaseRef         string
	State           DispatchState
	AutoReview      *bool
	WorkspaceMode   string
	VerbatimRequest string
	Goal            string
	DoneWhen        string
	DoneChecks      []DoneCheck
}

// CreateReviewDispatchParams atomically creates an independent review dispatch
// linked via review_of_id and locks the parent item (review_locked=1).
type CreateReviewDispatchParams struct {
	ID                  string
	ReviewOfID          string
	Model               string
	ThoughtLevel        ThoughtLevel
	Mode                DispatchMode
	Goal                string
	DoneWhen            string
	ExpectedItemVersion int64 // optional: if > 0, enforces optimistic lock on the item
	Actor               Actor
}

// UpdateDispatchSessionParams updates runtime handles/worktree metadata.
type UpdateDispatchSessionParams struct {
	DispatchID       string
	ConversationID   *string
	RepoPath         *string
	WorktreePath     *string
	BranchName       *string
	BaseRef          *string
	RexBlockID       *string
	WorkspaceMode    *string
	MachineCheckJSON *string
}

// CompleteDispatchParams records terminal completion of a dispatch.
type CompleteDispatchParams struct {
	DispatchID       string
	State            DispatchState // done | failed | canceled
	FinalSummary     string
	FinalReportPath  string
	DiffStat         string
	ChangedFiles     int
	MachineCheckJSON string
	ResetDelivery    bool // when true, overwrite diff_stat, changed_files, and machine_check_json even if empty/zero
}

// ClaimReviewVerdictParams records a reviewer verdict and unlocks the item.
type ClaimReviewVerdictParams struct {
	ReviewDispatchID string
	Verdict          DispatchVerdict
	FinalSummary     string
	FinalReportPath  string
	NextItemStatus   ItemStatus   // optional: if set, transitions the item in the same tx
	NextNeedsYouKind NeedsYouKind // optional: used when NextItemStatus == ItemStatusNeedsYou
	Actor            Actor
}

// ListDispatchesFilter filters dispatch queries.
type ListDispatchesFilter struct {
	ItemID     string
	SpaceID    string
	Role       DispatchRole
	ReviewOfID string
	States     []DispatchState
}

func newDispatchID() string {
	return "dsp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
}

// CreateDispatch inserts a new dispatch record.
func (s *Store) CreateDispatch(ctx context.Context, p CreateDispatchParams) (*Dispatch, error) {
	if strings.TrimSpace(p.ItemID) == "" || strings.TrimSpace(p.SpaceID) == "" {
		return nil, fmt.Errorf("%w: dispatch item_id and space_id are required", ErrInvalidInput)
	}
	if !p.Role.Valid() {
		return nil, fmt.Errorf("%w: invalid dispatch role %q", ErrInvalidInput, p.Role)
	}
	if strings.TrimSpace(p.Model) == "" {
		return nil, fmt.Errorf("%w: dispatch model is required", ErrInvalidInput)
	}
	if !p.ThoughtLevel.Valid() {
		return nil, fmt.Errorf("%w: invalid thought_level %q", ErrInvalidInput, p.ThoughtLevel)
	}
	if !p.Mode.Valid() {
		return nil, fmt.Errorf("%w: invalid dispatch mode %q", ErrInvalidInput, p.Mode)
	}
	if strings.TrimSpace(p.Goal) == "" || strings.TrimSpace(p.DoneWhen) == "" {
		return nil, fmt.Errorf("%w: dispatch goal and done_when are required", ErrInvalidInput)
	}
	reviewOf := strings.TrimSpace(p.ReviewOfID)
	if reviewOf != "" && p.Role != DispatchRoleReviewer {
		return nil, fmt.Errorf("%w: review_of_id is only allowed for reviewer dispatches", ErrInvalidInput)
	}

	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = newDispatchID()
	}
	harness := strings.TrimSpace(p.Harness)
	if harness == "" {
		harness = "agy"
	}
	state := p.State
	if state == "" {
		state = DispatchStateQueued
	}
	if !state.Valid() {
		return nil, fmt.Errorf("%w: invalid dispatch state %q", ErrInvalidInput, state)
	}

	now := nowUTC()
	nowStr := formatTime(now)

	var reviewOfNull, convNull sql.NullString
	if reviewOf != "" {
		reviewOfNull = sql.NullString{String: reviewOf, Valid: true}
	}
	if strings.TrimSpace(p.ConversationID) != "" {
		convNull = sql.NullString{String: strings.TrimSpace(p.ConversationID), Valid: true}
	}

	autoReview := true
	if p.AutoReview != nil {
		autoReview = *p.AutoReview
	}
	wsMode := strings.ToLower(strings.TrimSpace(p.WorkspaceMode))
	if wsMode == "" {
		wsMode = WorkspaceModeAuto
	}
	if !ValidWorkspaceMode(wsMode) {
		return nil, fmt.Errorf("%w: invalid workspace_mode %q", ErrInvalidInput, p.WorkspaceMode)
	}
	verbatimReq := strings.TrimSpace(p.VerbatimRequest)
	doneChecksJSON := ""
	if len(p.DoneChecks) > 0 {
		raw, mErr := json.Marshal(p.DoneChecks)
		if mErr != nil {
			return nil, fmt.Errorf("store: marshal done_checks: %w", mErr)
		}
		doneChecksJSON = string(raw)
	}

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		curItem, err := getItemTx(ctx, tx, p.ItemID)
		if err != nil {
			return err
		}
		if curItem.SpaceID != p.SpaceID {
			return fmt.Errorf("%w: item %s belongs to space %s, not %s", ErrInvalidInput, p.ItemID, curItem.SpaceID, p.SpaceID)
		}
		if reviewOf != "" {
			origDisp, err := getDispatchTx(ctx, tx, reviewOf)
			if err != nil {
				return err
			}
			if origDisp.ItemID != p.ItemID || origDisp.SpaceID != p.SpaceID {
				return fmt.Errorf("%w: review_of dispatch %s belongs to item %s / space %s", ErrInvalidInput, reviewOf, origDisp.ItemID, origDisp.SpaceID)
			}
		}

		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO dispatches (
				id, item_id, space_id, role, review_of_id, harness, model, thought_level,
				mode, conversation_id, repo_path, worktree_path, branch_name, base_ref,
				state, rex_block_id, goal, done_when, final_summary, final_report_path,
				verdict, triage_attempts, review_retry_count, auto_review, diff_stat, changed_files,
				workspace_mode, verbatim_request, machine_check_json, done_checks_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, '', '', NULL, 0, 0, ?, '', 0, ?, ?, '', ?, ?, ?)`,
			id, p.ItemID, p.SpaceID, string(p.Role), reviewOfNull, harness, p.Model,
			string(p.ThoughtLevel), string(p.Mode), convNull, p.RepoPath, p.WorktreePath,
			p.BranchName, p.BaseRef, string(state), p.Goal, p.DoneWhen, boolToInt(autoReview),
			wsMode, verbatimReq, doneChecksJSON, nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: dispatch %s already exists", ErrConflict, id)
			}
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: referenced item, space, or review_of dispatch not found", ErrNotFound)
			}
			return fmt.Errorf("store: insert dispatch: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &Dispatch{
		ID:              id,
		ItemID:          p.ItemID,
		SpaceID:         p.SpaceID,
		Role:            p.Role,
		ReviewOfID:      reviewOf,
		Harness:         harness,
		Model:           p.Model,
		ThoughtLevel:    p.ThoughtLevel,
		Mode:            p.Mode,
		ConversationID:  strings.TrimSpace(p.ConversationID),
		RepoPath:        p.RepoPath,
		WorktreePath:    p.WorktreePath,
		BranchName:      p.BranchName,
		BaseRef:         p.BaseRef,
		State:           state,
		AutoReview:      autoReview,
		WorkspaceMode:   wsMode,
		VerbatimRequest: verbatimReq,
		Goal:            p.Goal,
		DoneWhen:        p.DoneWhen,
		DoneChecks:      append([]DoneCheck(nil), p.DoneChecks...),
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

// CreateReviewDispatch atomically creates an independent reviewer dispatch
// linked to ReviewOfID and sets review_locked=1 on the associated item so it
// cannot be closed until the review verdict is claimed.
func (s *Store) CreateReviewDispatch(ctx context.Context, p CreateReviewDispatchParams) (*Dispatch, *Item, error) {
	if strings.TrimSpace(p.ReviewOfID) == "" {
		return nil, nil, fmt.Errorf("%w: review_of_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(p.Model) == "" {
		return nil, nil, fmt.Errorf("%w: reviewer model is required", ErrInvalidInput)
	}
	if !p.ThoughtLevel.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid thought_level %q", ErrInvalidInput, p.ThoughtLevel)
	}
	mode := p.Mode
	if mode == "" {
		mode = DispatchModePlan
	}
	if !mode.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid mode %q", ErrInvalidInput, mode)
	}
	actor := p.Actor
	if actor == "" {
		actor = ActorChief
	}
	if !actor.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = newDispatchID()
	}

	nowStr := formatTime(nowUTC())
	var (
		createdDisp *Dispatch
		lockedItem  *Item
	)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		orig, err := getDispatchTx(ctx, tx, p.ReviewOfID)
		if err != nil {
			return err
		}
		if orig.Role == DispatchRoleReviewer {
			return fmt.Errorf("%w: cannot create a review of another reviewer dispatch %s", ErrInvalidInput, orig.ID)
		}

		curItem, err := getItemTx(ctx, tx, orig.ItemID)
		if err != nil {
			return err
		}
		if p.ExpectedItemVersion > 0 && curItem.Version != p.ExpectedItemVersion {
			return fmt.Errorf("%w: item %s expected version %d, actual %d", ErrVersionConflict, curItem.ID, p.ExpectedItemVersion, curItem.Version)
		}
		if !CanTransitionItemStatus(curItem.Status, ItemStatusReviewing) {
			return fmt.Errorf("%w: cannot transition item %s from %q to %q for review", ErrInvalidTransition, curItem.ID, curItem.Status, ItemStatusReviewing)
		}

		// Prevent concurrent active reviewers on the same item so review_locked ownership is unambiguous.
		var activeReviewers int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM dispatches
			WHERE item_id = ? AND role = ? AND state NOT IN ('done', 'failed', 'canceled', 'stopped')`,
			curItem.ID, string(DispatchRoleReviewer),
		).Scan(&activeReviewers); err != nil {
			return fmt.Errorf("store: check active reviewers: %w", err)
		}
		if activeReviewers > 0 {
			return fmt.Errorf("%w: item %s already has an active reviewer dispatch", ErrConflict, curItem.ID)
		}

		goal := strings.TrimSpace(p.Goal)
		if goal == "" {
			goal = orig.Goal
		}
		doneWhen := strings.TrimSpace(p.DoneWhen)
		if doneWhen == "" {
			doneWhen = orig.DoneWhen
		}

		wsMode := orig.WorkspaceMode
		if !ValidWorkspaceMode(wsMode) {
			wsMode = WorkspaceModeAuto
		}
		origDoneChecksJSON := ""
		if len(orig.DoneChecks) > 0 {
			if raw, mErr := json.Marshal(orig.DoneChecks); mErr == nil {
				origDoneChecksJSON = string(raw)
			}
		}
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO dispatches (
				id, item_id, space_id, role, review_of_id, harness, model, thought_level,
				mode, conversation_id, repo_path, worktree_path, branch_name, base_ref,
				state, rex_block_id, goal, done_when, final_summary, final_report_path,
				verdict, triage_attempts, review_retry_count, workspace_mode, verbatim_request,
				machine_check_json, done_checks_json, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, '', ?, ?, '', '', NULL, 0, 0, ?, ?, ?, ?, ?, ?)`,
			id, orig.ItemID, orig.SpaceID, string(DispatchRoleReviewer), orig.ID, orig.Harness,
			p.Model, string(p.ThoughtLevel), string(mode),
			orig.RepoPath, orig.WorktreePath, orig.BranchName, orig.BaseRef,
			string(DispatchStateQueued), goal, doneWhen,
			wsMode, orig.VerbatimRequest, orig.MachineCheckJSON, origDoneChecksJSON, nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: dispatch %s already exists", ErrConflict, id)
			}
			return fmt.Errorf("store: insert review dispatch: %w", execErr)
		}

		nextSeenActed := curItem.SeenActed
		if curItem.Status == ItemStatusNeedsYou {
			nextSeenActed = true
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE items
			SET status = ?, needs_you_kind = NULL, seen_acted = ?, active_dispatch_id = ?,
			    review_locked = 1, version = version + 1, updated_at = ?
			WHERE id = ? AND version = ?`,
			string(ItemStatusReviewing), boolToInt(nextSeenActed), id, nowStr, curItem.ID, curItem.Version,
		)
		if err != nil {
			return fmt.Errorf("store: lock item for review: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, curItem.ID)
		}

		payload, _ := json.Marshal(map[string]any{
			"from":               string(curItem.Status),
			"to":                 string(ItemStatusReviewing),
			"review_dispatch_id": id,
			"review_of_id":       orig.ID,
			"review_locked":      true,
		})
		if err := insertItemEventTx(ctx, tx, curItem.ID, ItemEventStatusChanged, actor, string(payload), nowStr); err != nil {
			return err
		}

		createdDisp, err = getDispatchTx(ctx, tx, id)
		if err != nil {
			return err
		}
		lockedItem, err = getItemTx(ctx, tx, curItem.ID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return createdDisp, lockedItem, nil
}

// ClaimReviewVerdict atomically records a reviewer's verdict (pass/rework/blocked),
// marks the review dispatch as done, writes a verdict_recorded audit event, and
// unlocks the associated item (review_locked=0).
func (s *Store) ClaimReviewVerdict(ctx context.Context, p ClaimReviewVerdictParams) (*Dispatch, *Item, error) {
	if strings.TrimSpace(p.ReviewDispatchID) == "" {
		return nil, nil, fmt.Errorf("%w: review_dispatch_id is required", ErrInvalidInput)
	}
	if !p.Verdict.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid verdict %q", ErrInvalidInput, p.Verdict)
	}
	if p.NextItemStatus != "" && !p.NextItemStatus.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid next_item_status %q", ErrInvalidInput, p.NextItemStatus)
	}
	if p.NextItemStatus == ItemStatusDone && p.Verdict != DispatchVerdictPass {
		return nil, nil, fmt.Errorf("%w: cannot mark item done with non-pass verdict %q", ErrInvalidTransition, p.Verdict)
	}
	if p.NextNeedsYouKind != "" && !p.NextNeedsYouKind.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid next_needs_you_kind %q", ErrInvalidInput, p.NextNeedsYouKind)
	}
	actor := p.Actor
	if actor == "" {
		actor = ActorReviewer
	}
	if !actor.Valid() {
		return nil, nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	truncatedSummary, _ := TruncateSummaryByTokens(p.FinalSummary, MaxDispatchSummaryTokens, DispatchSummaryHeadTokens, DispatchSummaryTailTokens)
	nowStr := formatTime(nowUTC())

	var (
		updatedDisp *Dispatch
		updatedItem *Item
	)

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		disp, err := getDispatchTx(ctx, tx, p.ReviewDispatchID)
		if err != nil {
			return err
		}
		if disp.Role != DispatchRoleReviewer {
			return fmt.Errorf("%w: dispatch %s has role %q, not reviewer", ErrInvalidInput, disp.ID, disp.Role)
		}
		if disp.Verdict != "" {
			return fmt.Errorf("%w: review dispatch %s verdict already recorded (%s)", ErrAlreadyResolved, disp.ID, disp.Verdict)
		}
		if disp.State == DispatchStateFailed || disp.State == DispatchStateCanceled || disp.State == DispatchStateStopped {
			return fmt.Errorf("%w: cannot claim verdict for %q reviewer dispatch %s", ErrInvalidTransition, disp.State, disp.ID)
		}

		curItem, err := getItemTx(ctx, tx, disp.ItemID)
		if err != nil {
			return err
		}
		nextStatus := curItem.Status
		if p.NextItemStatus != "" {
			if !CanTransitionItemStatus(curItem.Status, p.NextItemStatus) {
				return fmt.Errorf("%w: cannot transition item %s from %q to %q", ErrInvalidTransition, curItem.ID, curItem.Status, p.NextItemStatus)
			}
			nextStatus = p.NextItemStatus
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET state = ?, verdict = ?, final_summary = ?, final_report_path = ?, updated_at = ?
			WHERE id = ? AND verdict IS NULL AND state NOT IN ('failed', 'canceled', 'stopped')`,
			string(DispatchStateDone), string(p.Verdict), truncatedSummary, p.FinalReportPath, nowStr, disp.ID,
		)
		if err != nil {
			return fmt.Errorf("store: record review verdict: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: review dispatch %s already claimed or terminated", ErrAlreadyResolved, disp.ID)
		}

		// Keep review_locked=1 if another unfinished reviewer dispatch still exists on the item.
		var otherActiveReviewers int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM dispatches
			WHERE item_id = ? AND id != ? AND role = ? AND state NOT IN ('done', 'failed', 'canceled', 'stopped')`,
			curItem.ID, disp.ID, string(DispatchRoleReviewer),
		).Scan(&otherActiveReviewers); err != nil {
			return fmt.Errorf("store: check remaining active reviewers: %w", err)
		}
		nextReviewLocked := otherActiveReviewers > 0
		if nextReviewLocked && nextStatus == ItemStatusDone {
			return fmt.Errorf("%w: item %s still has active reviewer dispatches", ErrReviewLocked, curItem.ID)
		}

		nextSeenActed := curItem.SeenActed
		nextKind := curItem.NeedsYouKind
		if nextStatus == ItemStatusNeedsYou {
			nextSeenActed = false
			if p.NextNeedsYouKind != "" {
				nextKind = p.NextNeedsYouKind
			}
		} else if p.NextItemStatus != "" && nextStatus != ItemStatusNeedsYou {
			nextKind = ""
		}
		var nextKindNull sql.NullString
		if nextKind != "" {
			nextKindNull = sql.NullString{String: string(nextKind), Valid: true}
		}

		itemRes, err := tx.ExecContext(ctx, `
			UPDATE items
			SET status = ?, needs_you_kind = ?, seen_acted = ?, review_locked = ?,
			    version = version + 1, updated_at = ?
			WHERE id = ? AND version = ?`,
			string(nextStatus), nextKindNull, boolToInt(nextSeenActed), boolToInt(nextReviewLocked),
			nowStr, curItem.ID, curItem.Version,
		)
		if err != nil {
			return fmt.Errorf("store: unlock item after review verdict: %w", err)
		}
		in, _ := itemRes.RowsAffected()
		if in == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, curItem.ID)
		}

		payload, _ := json.Marshal(map[string]any{
			"review_dispatch_id": disp.ID,
			"review_of_id":       disp.ReviewOfID,
			"verdict":            string(p.Verdict),
			"report_path":        p.FinalReportPath,
			"unlocked":           !nextReviewLocked,
		})
		if err := insertItemEventTx(ctx, tx, curItem.ID, ItemEventVerdictRecorded, actor, string(payload), nowStr); err != nil {
			return err
		}

		updatedDisp, err = getDispatchTx(ctx, tx, disp.ID)
		if err != nil {
			return err
		}
		updatedItem, err = getItemTx(ctx, tx, curItem.ID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return updatedDisp, updatedItem, nil
}

// GetDispatch retrieves a dispatch by ID.
func (s *Store) GetDispatch(ctx context.Context, id string) (*Dispatch, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, item_id, space_id, role, review_of_id, harness, model, thought_level,
		       mode, conversation_id, repo_path, worktree_path, branch_name, base_ref,
		       state, rex_block_id, goal, done_when, final_summary, final_report_path,
		       verdict, triage_attempts, review_retry_count, auto_review, diff_stat, changed_files,
		       workspace_mode, verbatim_request, machine_check_json, done_checks_json, created_at, updated_at
		FROM dispatches WHERE id = ?`, id)
	d, err := scanDispatch(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: dispatch %s", ErrNotFound, id)
	}
	return d, err
}

// ListDispatches returns dispatches matching filter ordered by created_at DESC.
func (s *Store) ListDispatches(ctx context.Context, f ListDispatchesFilter) ([]Dispatch, error) {
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(f.ItemID) != "" {
		clauses = append(clauses, "item_id = ?")
		args = append(args, strings.TrimSpace(f.ItemID))
	}
	if strings.TrimSpace(f.SpaceID) != "" {
		clauses = append(clauses, "space_id = ?")
		args = append(args, strings.TrimSpace(f.SpaceID))
	}
	if f.Role != "" {
		if !f.Role.Valid() {
			return nil, fmt.Errorf("%w: invalid dispatch role %q", ErrInvalidInput, f.Role)
		}
		clauses = append(clauses, "role = ?")
		args = append(args, string(f.Role))
	}
	if strings.TrimSpace(f.ReviewOfID) != "" {
		clauses = append(clauses, "review_of_id = ?")
		args = append(args, strings.TrimSpace(f.ReviewOfID))
	}
	if len(f.States) > 0 {
		ph := make([]string, len(f.States))
		for i, st := range f.States {
			if !st.Valid() {
				return nil, fmt.Errorf("%w: invalid dispatch state %q", ErrInvalidInput, st)
			}
			ph[i] = "?"
			args = append(args, string(st))
		}
		clauses = append(clauses, "state IN ("+strings.Join(ph, ",")+")")
	}

	query := `
		SELECT id, item_id, space_id, role, review_of_id, harness, model, thought_level,
		       mode, conversation_id, repo_path, worktree_path, branch_name, base_ref,
		       state, rex_block_id, goal, done_when, final_summary, final_report_path,
		       verdict, triage_attempts, review_retry_count, auto_review, diff_stat, changed_files,
		       workspace_mode, verbatim_request, machine_check_json, done_checks_json, created_at, updated_at
		FROM dispatches`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list dispatches: %w", err)
	}
	defer rows.Close()

	var out []Dispatch
	for rows.Next() {
		d, err := scanDispatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate dispatches: %w", err)
	}
	return out, nil
}

// UpdateDispatchState updates a dispatch's runtime state.
func (s *Store) UpdateDispatchState(ctx context.Context, dispatchID string, state DispatchState) (*Dispatch, error) {
	if strings.TrimSpace(dispatchID) == "" || !state.Valid() {
		return nil, fmt.Errorf("%w: valid dispatchID and state are required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var updated *Dispatch
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches SET state = ?, updated_at = ? WHERE id = ?`,
			string(state), nowStr, dispatchID,
		)
		if execErr != nil {
			return fmt.Errorf("store: update dispatch state: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, dispatchID)
		}
		var err error
		updated, err = getDispatchTx(ctx, tx, dispatchID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// UpdateDispatchSession updates session/worktree/Rex handle fields on a dispatch.
func (s *Store) UpdateDispatchSession(ctx context.Context, p UpdateDispatchSessionParams) (*Dispatch, error) {
	if strings.TrimSpace(p.DispatchID) == "" {
		return nil, fmt.Errorf("%w: dispatch_id is required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var updated *Dispatch
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getDispatchTx(ctx, tx, p.DispatchID)
		if err != nil {
			return err
		}
		next := *cur
		if p.ConversationID != nil {
			next.ConversationID = strings.TrimSpace(*p.ConversationID)
		}
		if p.RepoPath != nil {
			next.RepoPath = *p.RepoPath
		}
		if p.WorktreePath != nil {
			next.WorktreePath = *p.WorktreePath
		}
		if p.BranchName != nil {
			next.BranchName = *p.BranchName
		}
		if p.BaseRef != nil {
			next.BaseRef = *p.BaseRef
		}
		if p.RexBlockID != nil {
			next.RexBlockID = *p.RexBlockID
		}
		if p.WorkspaceMode != nil {
			wsMode := strings.ToLower(strings.TrimSpace(*p.WorkspaceMode))
			if !ValidWorkspaceMode(wsMode) {
				return fmt.Errorf("%w: invalid workspace_mode %q", ErrInvalidInput, *p.WorkspaceMode)
			}
			next.WorkspaceMode = wsMode
		}
		if p.MachineCheckJSON != nil {
			next.MachineCheckJSON = *p.MachineCheckJSON
		}

		var convNull sql.NullString
		if next.ConversationID != "" {
			convNull = sql.NullString{String: next.ConversationID, Valid: true}
		}
		_, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET conversation_id = ?, repo_path = ?, worktree_path = ?,
			    branch_name = ?, base_ref = ?, rex_block_id = ?,
			    workspace_mode = ?, machine_check_json = ?, updated_at = ?
			WHERE id = ?`,
			convNull, next.RepoPath, next.WorktreePath,
			next.BranchName, next.BaseRef, next.RexBlockID,
			next.WorkspaceMode, next.MachineCheckJSON, nowStr, p.DispatchID,
		)
		if execErr != nil {
			return fmt.Errorf("store: update dispatch session: %w", execErr)
		}
		updated, err = getDispatchTx(ctx, tx, p.DispatchID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// IncrementDispatchTriageAttempts atomically increments triage_attempts and returns the new value.
func (s *Store) IncrementDispatchTriageAttempts(ctx context.Context, dispatchID string) (int, error) {
	nowStr := formatTime(nowUTC())
	var attempts int
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET triage_attempts = triage_attempts + 1, updated_at = ?
			WHERE id = ?`,
			nowStr, dispatchID,
		)
		if execErr != nil {
			return fmt.Errorf("store: increment triage_attempts: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, dispatchID)
		}
		return tx.QueryRowContext(ctx, `SELECT triage_attempts FROM dispatches WHERE id = ?`, dispatchID).Scan(&attempts)
	})
	return attempts, err
}

// IncrementDispatchReviewRetryCount atomically increments review_retry_count
// on a dispatch and returns the new value.
func (s *Store) IncrementDispatchReviewRetryCount(ctx context.Context, dispatchID string) (int, error) {
	nowStr := formatTime(nowUTC())
	var retries int
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET review_retry_count = review_retry_count + 1, updated_at = ?
			WHERE id = ?`,
			nowStr, dispatchID,
		)
		if execErr != nil {
			return fmt.Errorf("store: increment review_retry_count: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, dispatchID)
		}
		return tx.QueryRowContext(ctx, `SELECT review_retry_count FROM dispatches WHERE id = ?`, dispatchID).Scan(&retries)
	})
	return retries, err
}

// CompleteDispatch marks a dispatch as done/failed/canceled/stopped and stores its
// final summary (automatically applying the >4k token head800+tail800 truncation).
func (s *Store) CompleteDispatch(ctx context.Context, p CompleteDispatchParams) (*Dispatch, error) {
	if strings.TrimSpace(p.DispatchID) == "" {
		return nil, fmt.Errorf("%w: dispatch_id is required", ErrInvalidInput)
	}
	switch p.State {
	case DispatchStateDone, DispatchStateFailed, DispatchStateCanceled, DispatchStateStopped:
	default:
		return nil, fmt.Errorf("%w: terminal dispatch state must be done, failed, canceled, or stopped, got %q", ErrInvalidInput, p.State)
	}

	summary, _ := TruncateSummaryByTokens(p.FinalSummary, MaxDispatchSummaryTokens, DispatchSummaryHeadTokens, DispatchSummaryTailTokens)
	nowStr := formatTime(nowUTC())

	var updated *Dispatch
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		resetFlag := boolToInt(p.ResetDelivery)
		res, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches
			SET state = ?, final_summary = ?, final_report_path = ?,
			    diff_stat = CASE WHEN ? = 1 OR ? != '' THEN ? ELSE diff_stat END,
			    changed_files = CASE WHEN ? = 1 OR ? > 0 THEN ? ELSE changed_files END,
			    machine_check_json = CASE WHEN ? = 1 OR ? != '' THEN ? ELSE machine_check_json END,
			    updated_at = ?
			WHERE id = ?`,
			string(p.State), summary, p.FinalReportPath,
			resetFlag, p.DiffStat, p.DiffStat,
			resetFlag, p.ChangedFiles, p.ChangedFiles,
			resetFlag, p.MachineCheckJSON, p.MachineCheckJSON,
			nowStr, p.DispatchID,
		)
		if execErr != nil {
			return fmt.Errorf("store: complete dispatch: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, p.DispatchID)
		}
		var err error
		updated, err = getDispatchTx(ctx, tx, p.DispatchID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// CountActiveDispatches returns the number of dispatches currently occupying
// active execution slots (running or handed_to_human).
// Dispatches waiting on human permissions (blocked_perm) release their slot so
// queued workers can keep executing without head-of-line blocking (Bunny §4.1).
// Optional role filters restrict the count to matching roles.
func (s *Store) CountActiveDispatches(ctx context.Context, roles ...DispatchRole) (int, error) {
	query := `SELECT COUNT(*) FROM dispatches WHERE state IN ('running', 'handed_to_human')`
	var args []any
	if len(roles) > 0 {
		ph := make([]string, len(roles))
		for i, r := range roles {
			if !r.Valid() {
				return 0, fmt.Errorf("%w: invalid dispatch role %q", ErrInvalidInput, r)
			}
			ph[i] = "?"
			args = append(args, string(r))
		}
		query += " AND role IN (" + strings.Join(ph, ",") + ")"
	}
	var count int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count active dispatches: %w", err)
	}
	return count, nil
}

// CountActiveWorktreeDispatches returns the number of active dispatches with an
// allocated git worktree path (enforcing the <= 4 worktree concurrency cap).
func (s *Store) CountActiveWorktreeDispatches(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM dispatches
		WHERE worktree_path != '' AND state IN ('running', 'handed_to_human')`,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("store: count active worktree dispatches: %w", err)
	}
	return count, nil
}

// ResolveWorkerWorkspaceMode atomically decides and persists whether a worker
// dispatch should run in "direct" or "worktree" mode.
// When requestedMode is "auto" (or empty), it checks inside a serialized SQLite
// write transaction whether any other active/paused write worker
// (running, handed_to_human, or blocked_perm) is already attached to the same
// normalized repoPath. If none exists, it selects "direct"; otherwise it selects
// "worktree" so concurrent write workers on the same repo never collide.
func (s *Store) ResolveWorkerWorkspaceMode(ctx context.Context, dispatchID, requestedMode, repoPath string) (string, error) {
	if strings.TrimSpace(dispatchID) == "" {
		return "", fmt.Errorf("%w: dispatch_id is required", ErrInvalidInput)
	}
	req := strings.ToLower(strings.TrimSpace(requestedMode))
	if req == "" {
		req = WorkspaceModeAuto
	}
	if !ValidWorkspaceMode(req) {
		return "", fmt.Errorf("%w: invalid workspace_mode %q", ErrInvalidInput, requestedMode)
	}

	nowStr := formatTime(nowUTC())
	var resolved string
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getDispatchTx(ctx, tx, dispatchID)
		if err != nil {
			return err
		}
		targetRepo := strings.TrimSpace(repoPath)
		if targetRepo == "" {
			targetRepo = strings.TrimSpace(cur.RepoPath)
		}
		normTarget := ""
		if targetRepo != "" {
			normTarget = filepath.Clean(targetRepo)
		}

		switch req {
		case WorkspaceModeDirect:
			resolved = WorkspaceModeDirect
		case WorkspaceModeWorktree:
			resolved = WorkspaceModeWorktree
		default:
			resolved = WorkspaceModeDirect
			if normTarget != "" {
				rows, qErr := tx.QueryContext(ctx, `
					SELECT repo_path FROM dispatches
					WHERE id != ? AND role = ? AND state IN ('running', 'handed_to_human', 'blocked_perm')`,
					dispatchID, string(DispatchRoleWorker),
				)
				if qErr != nil {
					return fmt.Errorf("store: check active repo workers: %w", qErr)
				}
				var conflict bool
				for rows.Next() {
					var otherRepo string
					if sErr := rows.Scan(&otherRepo); sErr != nil {
						_ = rows.Close()
						return fmt.Errorf("store: scan repo_path: %w", sErr)
					}
					otherRepo = strings.TrimSpace(otherRepo)
					if otherRepo != "" && filepath.Clean(otherRepo) == normTarget {
						conflict = true
						break
					}
				}
				if rErr := rows.Err(); rErr != nil {
					_ = rows.Close()
					return fmt.Errorf("store: iterate repo workers: %w", rErr)
				}
				_ = rows.Close()
				if conflict {
					resolved = WorkspaceModeWorktree
				}
			}
		}

		if _, execErr := tx.ExecContext(ctx, `
			UPDATE dispatches SET workspace_mode = ?, updated_at = ? WHERE id = ?`,
			resolved, nowStr, dispatchID,
		); execErr != nil {
			return fmt.Errorf("store: persist resolved workspace_mode: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return resolved, nil
}

// RoleWeight returns the weighted concurrency pool cost of a dispatch role:
// readonly = 1, reviewer = 1, worker = 2.
func RoleWeight(role DispatchRole) int {
	switch role {
	case DispatchRoleReadonly, DispatchRoleReviewer:
		return 1
	default:
		return 2
	}
}

// ActiveDispatchWeight returns the total concurrency weight currently occupied
// by active execution dispatches (running or handed_to_human).
// Dispatches in blocked_perm return their weight so queued dispatches can run.
func (s *Store) ActiveDispatchWeight(ctx context.Context) (int, error) {
	var weight int
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CASE role WHEN 'readonly' THEN 1 WHEN 'reviewer' THEN 1 ELSE 2 END), 0)
		FROM dispatches
		WHERE state IN ('running', 'handed_to_human')`,
	).Scan(&weight)
	if err != nil {
		return 0, fmt.Errorf("store: sum active dispatch weight: %w", err)
	}
	return weight, nil
}

// AcquireDispatchSlotWeight atomically checks whether active execution weight
// plus the dispatch's role weight fits within maxWeight and, if so, transitions
// dispatchID from `queued` to `running`.
func (s *Store) AcquireDispatchSlotWeight(ctx context.Context, dispatchID string, maxWeight int) (bool, error) {
	if strings.TrimSpace(dispatchID) == "" || maxWeight < 1 {
		return false, fmt.Errorf("%w: dispatchID and maxWeight >= 1 are required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var acquired bool
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var (
			curState string
			curRole  string
		)
		checkErr := tx.QueryRowContext(ctx, `SELECT state, role FROM dispatches WHERE id = ?`, dispatchID).Scan(&curState, &curRole)
		if errors.Is(checkErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, dispatchID)
		}
		if checkErr != nil {
			return fmt.Errorf("store: check dispatch state/role: %w", checkErr)
		}
		if DispatchState(curState) != DispatchStateQueued {
			acquired = false
			return nil
		}

		needWeight := RoleWeight(DispatchRole(curRole))
		var usedWeight int
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(CASE role WHEN 'readonly' THEN 1 WHEN 'reviewer' THEN 1 ELSE 2 END), 0)
			FROM dispatches
			WHERE state IN ('running', 'handed_to_human')`,
		).Scan(&usedWeight); err != nil {
			return fmt.Errorf("store: sum active weight: %w", err)
		}
		if usedWeight+needWeight > maxWeight {
			acquired = false
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE dispatches SET state = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(DispatchStateRunning), nowStr, dispatchID, string(DispatchStateQueued),
		)
		if err != nil {
			return fmt.Errorf("store: promote queued dispatch (weighted): %w", err)
		}
		n, _ := res.RowsAffected()
		acquired = n > 0
		return nil
	})
	return acquired, err
}

// AcquireDispatchSlot atomically checks whether active execution dispatches
// (running or handed_to_human) are below maxSlots and, if so, transitions
// dispatchID from `queued` to `running`.
// Returns acquired=false (nil error) when slots are full or the dispatch is no
// longer queued.
func (s *Store) AcquireDispatchSlot(ctx context.Context, dispatchID string, maxSlots int) (bool, error) {
	if strings.TrimSpace(dispatchID) == "" || maxSlots < 1 {
		return false, fmt.Errorf("%w: dispatchID and maxSlots >= 1 are required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var acquired bool
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var curState string
		checkErr := tx.QueryRowContext(ctx, `SELECT state FROM dispatches WHERE id = ?`, dispatchID).Scan(&curState)
		if errors.Is(checkErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: dispatch %s", ErrNotFound, dispatchID)
		}
		if checkErr != nil {
			return fmt.Errorf("store: check dispatch state: %w", checkErr)
		}
		if DispatchState(curState) != DispatchStateQueued {
			acquired = false
			return nil
		}

		var active int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM dispatches
			WHERE state IN ('running', 'handed_to_human')`,
		).Scan(&active); err != nil {
			return fmt.Errorf("store: count active slots: %w", err)
		}
		if active >= maxSlots {
			acquired = false
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE dispatches SET state = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(DispatchStateRunning), nowStr, dispatchID, string(DispatchStateQueued),
		)
		if err != nil {
			return fmt.Errorf("store: promote queued dispatch: %w", err)
		}
		n, _ := res.RowsAffected()
		acquired = n > 0
		return nil
	})
	return acquired, err
}

func getDispatchTx(ctx context.Context, tx *sql.Tx, id string) (*Dispatch, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, item_id, space_id, role, review_of_id, harness, model, thought_level,
		       mode, conversation_id, repo_path, worktree_path, branch_name, base_ref,
		       state, rex_block_id, goal, done_when, final_summary, final_report_path,
		       verdict, triage_attempts, review_retry_count, auto_review, diff_stat, changed_files,
		       workspace_mode, verbatim_request, machine_check_json, done_checks_json, created_at, updated_at
		FROM dispatches WHERE id = ?`, id)
	d, err := scanDispatch(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: dispatch %s", ErrNotFound, id)
	}
	return d, err
}

func scanDispatch(r rowScanner) (*Dispatch, error) {
	var (
		d              Dispatch
		role           string
		reviewOf       sql.NullString
		thoughtLevel   string
		mode           string
		convID         sql.NullString
		state          string
		verdict        sql.NullString
		autoReview     int
		doneChecksJSON string
		createdStr     string
		updatedStr     string
	)
	if err := r.Scan(
		&d.ID, &d.ItemID, &d.SpaceID, &role, &reviewOf, &d.Harness, &d.Model,
		&thoughtLevel, &mode, &convID, &d.RepoPath, &d.WorktreePath,
		&d.BranchName, &d.BaseRef, &state, &d.RexBlockID, &d.Goal, &d.DoneWhen,
		&d.FinalSummary, &d.FinalReportPath, &verdict, &d.TriageAttempts, &d.ReviewRetryCount,
		&autoReview, &d.DiffStat, &d.ChangedFiles,
		&d.WorkspaceMode, &d.VerbatimRequest, &d.MachineCheckJSON, &doneChecksJSON, &createdStr, &updatedStr,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(doneChecksJSON) != "" {
		_ = json.Unmarshal([]byte(doneChecksJSON), &d.DoneChecks)
	}
	if d.WorkspaceMode == "" {
		d.WorkspaceMode = WorkspaceModeAuto
	}
	d.AutoReview = autoReview != 0
	d.Role = DispatchRole(role)
	if reviewOf.Valid {
		d.ReviewOfID = reviewOf.String
	}
	d.ThoughtLevel = ThoughtLevel(thoughtLevel)
	d.Mode = DispatchMode(mode)
	if convID.Valid {
		d.ConversationID = convID.String
	}
	d.State = DispatchState(state)
	if verdict.Valid {
		d.Verdict = DispatchVerdict(verdict.String)
	}
	var err error
	if d.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, err
	}
	if d.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, err
	}
	return &d, nil
}
