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

// ItemStatus represents the business-level lifecycle of an item.
type ItemStatus string

const (
	ItemStatusPlanned   ItemStatus = "planned"
	ItemStatusWorking   ItemStatus = "working"
	ItemStatusTriage    ItemStatus = "triage"
	ItemStatusReviewing ItemStatus = "reviewing"
	ItemStatusNeedsYou  ItemStatus = "needs_you"
	ItemStatusDone      ItemStatus = "done"
	ItemStatusCanceled  ItemStatus = "canceled"
)

func (st ItemStatus) Valid() bool {
	switch st {
	case ItemStatusPlanned, ItemStatusWorking, ItemStatusTriage,
		ItemStatusReviewing, ItemStatusNeedsYou, ItemStatusDone, ItemStatusCanceled:
		return true
	default:
		return false
	}
}

func (st ItemStatus) IsTerminal() bool {
	return st == ItemStatusDone || st == ItemStatusCanceled
}

// CanTransitionItemStatus validates allowed state transitions in the item state machine.
func CanTransitionItemStatus(from, to ItemStatus) bool {
	if !from.Valid() || !to.Valid() {
		return false
	}
	if from == to {
		return !from.IsTerminal()
	}
	switch from {
	case ItemStatusPlanned:
		return to == ItemStatusWorking || to == ItemStatusNeedsYou || to == ItemStatusCanceled
	case ItemStatusWorking:
		return to == ItemStatusTriage || to == ItemStatusReviewing || to == ItemStatusNeedsYou || to == ItemStatusDone || to == ItemStatusCanceled
	case ItemStatusTriage:
		return to == ItemStatusWorking || to == ItemStatusNeedsYou || to == ItemStatusCanceled
	case ItemStatusReviewing:
		return to == ItemStatusWorking || to == ItemStatusNeedsYou || to == ItemStatusDone || to == ItemStatusCanceled
	case ItemStatusNeedsYou:
		return to == ItemStatusWorking || to == ItemStatusReviewing || to == ItemStatusDone || to == ItemStatusCanceled
	case ItemStatusDone, ItemStatusCanceled:
		return false
	default:
		return false
	}
}

// NeedsYouKind classifies why an item requires human input.
type NeedsYouKind string

const (
	NeedsYouPermission    NeedsYouKind = "permission"
	NeedsYouQuestion      NeedsYouKind = "question"
	NeedsYouPlanReview    NeedsYouKind = "plan_review"
	NeedsYouCodeReview    NeedsYouKind = "code_review"
	NeedsYouTriageTimeout NeedsYouKind = "triage_timeout"
)

func (k NeedsYouKind) Valid() bool {
	switch k {
	case NeedsYouPermission, NeedsYouQuestion, NeedsYouPlanReview, NeedsYouCodeReview, NeedsYouTriageTimeout:
		return true
	default:
		return false
	}
}

// ItemOption represents a structured human decision option stored in items.options_json.
type ItemOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

// ItemEventType enumerates audit event kinds in `item_events`.
type ItemEventType string

const (
	ItemEventCreated         ItemEventType = "created"
	ItemEventStatusChanged   ItemEventType = "status_changed"
	ItemEventPermissionAsked ItemEventType = "permission_asked"
	ItemEventUserDecided     ItemEventType = "user_decided"
	ItemEventVerdictRecorded ItemEventType = "verdict_recorded"
	ItemEventNote            ItemEventType = "note"
	ItemEventGiveUp          ItemEventType = "give_up"
)

func (et ItemEventType) Valid() bool {
	switch et {
	case ItemEventCreated, ItemEventStatusChanged, ItemEventPermissionAsked,
		ItemEventUserDecided, ItemEventVerdictRecorded, ItemEventNote, ItemEventGiveUp:
		return true
	default:
		return false
	}
}

// Actor identifies who performed an item mutation or audit event.
type Actor string

const (
	ActorChief    Actor = "chief"
	ActorWorker   Actor = "worker"
	ActorReviewer Actor = "reviewer"
	ActorUser     Actor = "user"
	ActorSystem   Actor = "system"
)

func (a Actor) Valid() bool {
	switch a {
	case ActorChief, ActorWorker, ActorReviewer, ActorUser, ActorSystem:
		return true
	default:
		return false
	}
}

// DeliveryState tracks the code delivery outcome of an item.
type DeliveryState string

const (
	DeliveryStateNone     DeliveryState = ""
	DeliveryStateReady    DeliveryState = "ready"
	DeliveryStateMerged   DeliveryState = "merged"
	DeliveryStatePROpened DeliveryState = "pr_opened"
)

func (d DeliveryState) Valid() bool {
	return d == DeliveryStateNone || d == DeliveryStateReady || d == DeliveryStateMerged || d == DeliveryStatePROpened
}

// Item corresponds to the `items` table.
type Item struct {
	ID               string
	SpaceID          string
	Title            string
	Status           ItemStatus
	NeedsYouKind     NeedsYouKind
	Summary          string
	Question         string
	Options          []ItemOption
	DetailPath       string
	ActiveDispatchID string
	ReviewLocked     bool
	SeenActed        bool
	SnoozedUntil     *time.Time
	DeliveryState    DeliveryState
	PRURL            string
	MergeCommit      string
	Version          int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// ItemEvent corresponds to the `item_events` table.
type ItemEvent struct {
	ID          int64
	ItemID      string
	EventType   ItemEventType
	Actor       Actor
	PayloadJSON string
	CreatedAt   time.Time
}

// CreateItemParams configures creation of a new item.
type CreateItemParams struct {
	ID           string
	SpaceID      string
	Title        string
	Status       ItemStatus
	NeedsYouKind NeedsYouKind
	Summary      string
	Question     string
	Options      []ItemOption
	DetailPath   string
	Actor        Actor
}

// UpdateItemParams performs an optimistic-locked update on mutable item fields.
type UpdateItemParams struct {
	ID               string
	ExpectedVersion  int64
	Title            *string
	Status           *ItemStatus
	NeedsYouKind     *NeedsYouKind
	Summary          *string
	Question         *string
	Options          []ItemOption
	ReplaceOptions   bool
	DetailPath       *string
	ActiveDispatchID *string
	SeenActed        *bool
	SnoozedUntil     *time.Time
	ClearSnooze      bool
	DeliveryState    *DeliveryState
	PRURL            *string
	MergeCommit      *string
	Actor            Actor
	EventNote        string
}

// SetNeedsYouParams puts an item into `needs_you` with structured prompts.
type SetNeedsYouParams struct {
	ItemID          string
	ExpectedVersion int64
	Kind            NeedsYouKind
	Summary         string
	Question        string
	Options         []ItemOption
	DetailPath      string
	Actor           Actor
}

// TransitionItemParams transitions an item's status under optimistic locking.
type TransitionItemParams struct {
	ItemID           string
	ExpectedVersion  int64
	ToStatus         ItemStatus
	NeedsYouKind     NeedsYouKind
	Summary          *string
	ActiveDispatchID *string
	Actor            Actor
	Note             string
}

// ListItemsFilter filters item queries.
type ListItemsFilter struct {
	SpaceID        string
	Statuses       []ItemStatus
	NeedsYouKind   NeedsYouKind
	OnlyUnacted    bool
	ExcludeSnoozed bool
	Now            time.Time
}

// AppendItemEventParams inserts an audit event into `item_events`.
type AppendItemEventParams struct {
	ItemID      string
	EventType   ItemEventType
	Actor       Actor
	PayloadJSON string
}

// CreateItem inserts a new item (truncating summary to <=300 runes) and records
// a `created` audit event in the same transaction.
func (s *Store) CreateItem(ctx context.Context, p CreateItemParams) (*Item, error) {
	spaceID := strings.TrimSpace(p.SpaceID)
	title := strings.TrimSpace(p.Title)
	if spaceID == "" || title == "" {
		return nil, fmt.Errorf("%w: item space_id and title are required", ErrInvalidInput)
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = uuid.NewString()
	}
	status := p.Status
	if status == "" {
		status = ItemStatusPlanned
	}
	if !status.Valid() {
		return nil, fmt.Errorf("%w: invalid item status %q", ErrInvalidInput, status)
	}
	if p.NeedsYouKind != "" && !p.NeedsYouKind.Valid() {
		return nil, fmt.Errorf("%w: invalid needs_you_kind %q", ErrInvalidInput, p.NeedsYouKind)
	}
	actor := p.Actor
	if actor == "" {
		actor = ActorChief
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	summary := TruncateRunes(p.Summary, MaxItemSummaryRunes)
	opts := p.Options
	if opts == nil {
		opts = []ItemOption{}
	}
	optsJSON, err := json.Marshal(opts)
	if err != nil {
		return nil, fmt.Errorf("store: marshal item options: %w", err)
	}

	var kindNull sql.NullString
	if p.NeedsYouKind != "" {
		kindNull = sql.NullString{String: string(p.NeedsYouKind), Valid: true}
	}

	now := nowUTC()
	nowStr := formatTime(now)

	err = s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			INSERT INTO items (
				id, space_id, title, status, needs_you_kind, summary, question,
				options_json, detail_path, active_dispatch_id, review_locked,
				seen_acted, snoozed_until, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, 0, 0, NULL, 1, ?, ?)`,
			id, spaceID, title, string(status), kindNull, summary, p.Question,
			string(optsJSON), p.DetailPath, nowStr, nowStr,
		)
		if execErr != nil {
			if isUniqueConstraintErr(execErr) {
				return fmt.Errorf("%w: item %s already exists", ErrConflict, id)
			}
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: space %s does not exist", ErrNotFound, spaceID)
			}
			return fmt.Errorf("store: insert item: %w", execErr)
		}

		payload, _ := json.Marshal(map[string]any{
			"title":  title,
			"status": string(status),
		})
		return insertItemEventTx(ctx, tx, id, ItemEventCreated, actor, string(payload), nowStr)
	})
	if err != nil {
		return nil, err
	}

	return &Item{
		ID:           id,
		SpaceID:      spaceID,
		Title:        title,
		Status:       status,
		NeedsYouKind: p.NeedsYouKind,
		Summary:      summary,
		Question:     p.Question,
		Options:      append([]ItemOption(nil), opts...),
		DetailPath:   p.DetailPath,
		ReviewLocked: false,
		SeenActed:    false,
		Version:      1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// GetItem fetches an item by ID. Reading an item never mutates seen_acted.
func (s *Store) GetItem(ctx context.Context, id string) (*Item, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, space_id, title, status, needs_you_kind, summary, question,
		       options_json, detail_path, active_dispatch_id, review_locked,
		       seen_acted, snoozed_until, delivery_state, pr_url, merge_commit,
		       version, created_at, updated_at
		FROM items WHERE id = ?`, id)
	it, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: item %s", ErrNotFound, id)
	}
	return it, err
}

// ListItems queries items ordered by updated_at DESC, created_at DESC.
func (s *Store) ListItems(ctx context.Context, f ListItemsFilter) ([]Item, error) {
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(f.SpaceID) != "" {
		clauses = append(clauses, "space_id = ?")
		args = append(args, strings.TrimSpace(f.SpaceID))
	}
	if len(f.Statuses) > 0 {
		ph := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			if !st.Valid() {
				return nil, fmt.Errorf("%w: invalid item status %q", ErrInvalidInput, st)
			}
			ph[i] = "?"
			args = append(args, string(st))
		}
		clauses = append(clauses, "status IN ("+strings.Join(ph, ",")+")")
	}
	if f.NeedsYouKind != "" {
		if !f.NeedsYouKind.Valid() {
			return nil, fmt.Errorf("%w: invalid needs_you_kind %q", ErrInvalidInput, f.NeedsYouKind)
		}
		clauses = append(clauses, "needs_you_kind = ?")
		args = append(args, string(f.NeedsYouKind))
	}
	if f.OnlyUnacted {
		clauses = append(clauses, "seen_acted = 0")
	}
	if f.ExcludeSnoozed {
		now := f.Now
		if now.IsZero() {
			now = nowUTC()
		}
		clauses = append(clauses, "(snoozed_until IS NULL OR snoozed_until = '' OR snoozed_until <= ?)")
		args = append(args, formatTime(now))
	}

	query := `
		SELECT id, space_id, title, status, needs_you_kind, summary, question,
		       options_json, detail_path, active_dispatch_id, review_locked,
		       seen_acted, snoozed_until, delivery_state, pr_url, merge_commit,
		       version, created_at, updated_at
		FROM items`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC, created_at DESC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list items: %w", err)
	}
	defer rows.Close()

	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate items: %w", err)
	}
	return out, nil
}

// UpdateItem applies optimistic-locked updates to an item, enforcing summary
// <= 300 runes, valid state transitions, and the review_locked hard block.
func (s *Store) UpdateItem(ctx context.Context, p UpdateItemParams) (*Item, error) {
	if strings.TrimSpace(p.ID) == "" || p.ExpectedVersion < 1 {
		return nil, fmt.Errorf("%w: item id and expectedVersion >= 1 are required", ErrInvalidInput)
	}
	actor := p.Actor
	if actor == "" {
		actor = ActorSystem
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}

	var updated *Item
	nowStr := formatTime(nowUTC())

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getItemTx(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if cur.Version != p.ExpectedVersion {
			return fmt.Errorf("%w: item %s expected version %d, actual %d", ErrVersionConflict, p.ID, p.ExpectedVersion, cur.Version)
		}

		next := *cur
		if p.Title != nil {
			t := strings.TrimSpace(*p.Title)
			if t == "" {
				return fmt.Errorf("%w: item title must not be empty", ErrInvalidInput)
			}
			next.Title = t
		}
		statusChanged := false
		if p.Status != nil {
			if !CanTransitionItemStatus(cur.Status, *p.Status) {
				return fmt.Errorf("%w: cannot transition item %s from %q to %q", ErrInvalidTransition, p.ID, cur.Status, *p.Status)
			}
			if *p.Status == ItemStatusDone && cur.ReviewLocked {
				return fmt.Errorf("%w: item %s", ErrReviewLocked, p.ID)
			}
			statusChanged = cur.Status != *p.Status
			next.Status = *p.Status
			if *p.Status == ItemStatusNeedsYou {
				next.SeenActed = false
			} else if cur.Status == ItemStatusNeedsYou {
				next.SeenActed = true
			}
		}
		if p.NeedsYouKind != nil {
			if *p.NeedsYouKind != "" && !p.NeedsYouKind.Valid() {
				return fmt.Errorf("%w: invalid needs_you_kind %q", ErrInvalidInput, *p.NeedsYouKind)
			}
			next.NeedsYouKind = *p.NeedsYouKind
		} else if statusChanged && next.Status != ItemStatusNeedsYou {
			next.NeedsYouKind = ""
		}
		if p.Summary != nil {
			next.Summary = TruncateRunes(*p.Summary, MaxItemSummaryRunes)
		}
		if p.Question != nil {
			next.Question = *p.Question
		}
		if p.ReplaceOptions {
			if p.Options == nil {
				next.Options = []ItemOption{}
			} else {
				next.Options = append([]ItemOption(nil), p.Options...)
			}
		}
		if p.DetailPath != nil {
			next.DetailPath = *p.DetailPath
		}
		if p.ActiveDispatchID != nil {
			next.ActiveDispatchID = *p.ActiveDispatchID
		}
		if p.SeenActed != nil {
			next.SeenActed = *p.SeenActed
		}
		if p.ClearSnooze {
			next.SnoozedUntil = nil
		} else if p.SnoozedUntil != nil {
			u := p.SnoozedUntil.UTC()
			next.SnoozedUntil = &u
		}
		if p.DeliveryState != nil {
			if !p.DeliveryState.Valid() {
				return fmt.Errorf("%w: invalid delivery_state %q", ErrInvalidInput, *p.DeliveryState)
			}
			next.DeliveryState = *p.DeliveryState
		}
		if p.PRURL != nil {
			next.PRURL = strings.TrimSpace(*p.PRURL)
		}
		if p.MergeCommit != nil {
			next.MergeCommit = strings.TrimSpace(*p.MergeCommit)
		}

		optsJSON, err := json.Marshal(next.Options)
		if err != nil {
			return fmt.Errorf("store: marshal item options: %w", err)
		}
		var kindNull sql.NullString
		if next.NeedsYouKind != "" {
			kindNull = sql.NullString{String: string(next.NeedsYouKind), Valid: true}
		}
		var activeDispNull sql.NullString
		if strings.TrimSpace(next.ActiveDispatchID) != "" {
			activeDispNull = sql.NullString{String: next.ActiveDispatchID, Valid: true}
		}

		var (
			res     sql.Result
			execErr error
		)
		if next.Status == ItemStatusDone {
			// Defense-in-depth SQL guard alongside the Go check above.
			res, execErr = tx.ExecContext(ctx, `
				UPDATE items
				SET title = ?, status = ?, needs_you_kind = ?, summary = ?, question = ?,
				    options_json = ?, detail_path = ?, active_dispatch_id = ?,
				    seen_acted = ?, snoozed_until = ?, delivery_state = ?, pr_url = ?, merge_commit = ?,
				    version = version + 1, updated_at = ?
				WHERE id = ? AND version = ? AND review_locked = 0`,
				next.Title, string(next.Status), kindNull, next.Summary, next.Question,
				string(optsJSON), next.DetailPath, activeDispNull,
				boolToInt(next.SeenActed), formatNullTime(next.SnoozedUntil),
				string(next.DeliveryState), next.PRURL, next.MergeCommit, nowStr,
				p.ID, p.ExpectedVersion,
			)
		} else {
			res, execErr = tx.ExecContext(ctx, `
				UPDATE items
				SET title = ?, status = ?, needs_you_kind = ?, summary = ?, question = ?,
				    options_json = ?, detail_path = ?, active_dispatch_id = ?,
				    seen_acted = ?, snoozed_until = ?, delivery_state = ?, pr_url = ?, merge_commit = ?,
				    version = version + 1, updated_at = ?
				WHERE id = ? AND version = ?`,
				next.Title, string(next.Status), kindNull, next.Summary, next.Question,
				string(optsJSON), next.DetailPath, activeDispNull,
				boolToInt(next.SeenActed), formatNullTime(next.SnoozedUntil),
				string(next.DeliveryState), next.PRURL, next.MergeCommit, nowStr,
				p.ID, p.ExpectedVersion,
			)
		}
		if execErr != nil {
			return fmt.Errorf("store: update item: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, p.ID)
		}

		if statusChanged {
			payload, _ := json.Marshal(map[string]any{
				"from": string(cur.Status),
				"to":   string(next.Status),
				"note": p.EventNote,
			})
			if err := insertItemEventTx(ctx, tx, p.ID, ItemEventStatusChanged, actor, string(payload), nowStr); err != nil {
				return err
			}
		} else if p.EventNote != "" {
			payload, _ := json.Marshal(map[string]any{"note": p.EventNote})
			if err := insertItemEventTx(ctx, tx, p.ID, ItemEventNote, actor, string(payload), nowStr); err != nil {
				return err
			}
		}

		updated, err = getItemTx(ctx, tx, p.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// TransitionItemStatus moves an item to ToStatus under optimistic locking.
func (s *Store) TransitionItemStatus(ctx context.Context, p TransitionItemParams) (*Item, error) {
	status := p.ToStatus
	up := UpdateItemParams{
		ID:               p.ItemID,
		ExpectedVersion:  p.ExpectedVersion,
		Status:           &status,
		Summary:          p.Summary,
		ActiveDispatchID: p.ActiveDispatchID,
		Actor:            p.Actor,
		EventNote:        p.Note,
	}
	if p.NeedsYouKind != "" {
		k := p.NeedsYouKind
		up.NeedsYouKind = &k
	}
	return s.UpdateItem(ctx, up)
}

// SetItemNeedsYou puts an item into `needs_you`, resets seen_acted=false, and
// truncates summary to <= 300 runes.
func (s *Store) SetItemNeedsYou(ctx context.Context, p SetNeedsYouParams) (*Item, error) {
	if !p.Kind.Valid() {
		return nil, fmt.Errorf("%w: valid needs_you_kind required, got %q", ErrInvalidInput, p.Kind)
	}
	st := ItemStatusNeedsYou
	kind := p.Kind
	seenActed := false
	actor := p.Actor
	if actor == "" {
		actor = ActorChief
	}
	up := UpdateItemParams{
		ID:              p.ItemID,
		ExpectedVersion: p.ExpectedVersion,
		Status:          &st,
		NeedsYouKind:    &kind,
		Summary:         &p.Summary,
		Question:        &p.Question,
		Options:         p.Options,
		ReplaceOptions:  true,
		DetailPath:      &p.DetailPath,
		SeenActed:       &seenActed,
		ClearSnooze:     true,
		Actor:           actor,
	}
	return s.UpdateItem(ctx, up)
}

// SetItemReviewLock sets or clears review_locked under optimistic locking.
func (s *Store) SetItemReviewLock(ctx context.Context, itemID string, locked bool, expectedVersion int64) (*Item, error) {
	if strings.TrimSpace(itemID) == "" || expectedVersion < 1 {
		return nil, fmt.Errorf("%w: itemID and expectedVersion >= 1 are required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var updated *Item
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getItemTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if cur.Version != expectedVersion {
			return fmt.Errorf("%w: item %s expected version %d, actual %d", ErrVersionConflict, itemID, expectedVersion, cur.Version)
		}
		res, execErr := tx.ExecContext(ctx, `
			UPDATE items
			SET review_locked = ?, version = version + 1, updated_at = ?
			WHERE id = ? AND version = ?`,
			boolToInt(locked), nowStr, itemID, expectedVersion,
		)
		if execErr != nil {
			return fmt.Errorf("store: set review_locked: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, itemID)
		}
		updated, err = getItemTx(ctx, tx, itemID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ReleaseItemReviewLockOnGiveUp atomically releases review_locked=0 after
// bounded auto-review retries are exhausted, transitions the item out of
// reviewing deadlock into needs_you(code_review) so the human can act, and
// appends an explicit `give_up` audit event recording the failure reason and
// who can close the item.
func (s *Store) ReleaseItemReviewLockOnGiveUp(ctx context.Context, itemID, reviewDispatchID, reviewOfID, reason string, retries int, actor Actor) (*Item, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, fmt.Errorf("%w: item_id is required", ErrInvalidInput)
	}
	if actor == "" {
		actor = ActorSystem
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "auto-reviewer exhausted retry budget without valid verdict"
	}

	nowStr := formatTime(nowUTC())
	var updated *Item

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getItemTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if cur.Status.IsTerminal() {
			updated = cur
			return nil
		}

		summary := TruncateRunes(fmt.Sprintf("Auto-review gave up after %d attempt(s): %s", retries, reason), MaxItemSummaryRunes)
		question := "Auto-review retries exhausted and review lock released. Review diff manually, retry, or close/cancel item?"
		optsJSON, _ := json.Marshal([]ItemOption{
			{ID: "approve", Label: "Approve & Close", Kind: "allow"},
			{ID: "dismiss", Label: "Cancel", Kind: "reject"},
		})

		res, execErr := tx.ExecContext(ctx, `
			UPDATE items
			SET status = ?, needs_you_kind = ?, summary = ?, question = ?,
			    options_json = ?, review_locked = 0, seen_acted = 0, snoozed_until = NULL,
			    version = version + 1, updated_at = ?
			WHERE id = ? AND version = ?`,
			string(ItemStatusNeedsYou), string(NeedsYouCodeReview), summary, question,
			string(optsJSON), nowStr, cur.ID, cur.Version,
		)
		if execErr != nil {
			return fmt.Errorf("store: release review_locked on give_up: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, cur.ID)
		}

		payload, _ := json.Marshal(map[string]any{
			"reason":             reason,
			"review_dispatch_id": reviewDispatchID,
			"review_of_id":       reviewOfID,
			"retries":            retries,
			"review_locked":      false,
			"can_close_by":       []string{string(ActorUser), string(ActorChief)},
		})
		if err := insertItemEventTx(ctx, tx, cur.ID, ItemEventGiveUp, actor, string(payload), nowStr); err != nil {
			return err
		}

		updated, err = getItemTx(ctx, tx, cur.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// MarkItemSeenActed records an explicit user action (ADR-0011: Seen = Acted)
// and appends a `user_decided` event.
func (s *Store) MarkItemSeenActed(ctx context.Context, itemID string, expectedVersion int64, actor Actor, decision string) (*Item, error) {
	if actor == "" {
		actor = ActorUser
	}
	if !actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, actor)
	}
	if strings.TrimSpace(itemID) == "" || expectedVersion < 1 {
		return nil, fmt.Errorf("%w: itemID and expectedVersion >= 1 are required", ErrInvalidInput)
	}
	nowStr := formatTime(nowUTC())
	var updated *Item
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := getItemTx(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if cur.Version != expectedVersion {
			return fmt.Errorf("%w: item %s expected version %d, actual %d", ErrVersionConflict, itemID, expectedVersion, cur.Version)
		}
		res, execErr := tx.ExecContext(ctx, `
			UPDATE items
			SET seen_acted = 1, version = version + 1, updated_at = ?
			WHERE id = ? AND version = ?`,
			nowStr, itemID, expectedVersion,
		)
		if execErr != nil {
			return fmt.Errorf("store: mark seen_acted: %w", execErr)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("%w: item %s concurrent modification", ErrVersionConflict, itemID)
		}
		payload, _ := json.Marshal(map[string]any{"decision": decision})
		if err := insertItemEventTx(ctx, tx, itemID, ItemEventUserDecided, actor, string(payload), nowStr); err != nil {
			return err
		}
		updated, err = getItemTx(ctx, tx, itemID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// SnoozeItem marks an item as snoozed until the given timestamp and sets seen_acted=true.
func (s *Store) SnoozeItem(ctx context.Context, itemID string, expectedVersion int64, until time.Time, actor Actor) (*Item, error) {
	if until.IsZero() {
		return nil, fmt.Errorf("%w: snooze until time is required", ErrInvalidInput)
	}
	if actor == "" {
		actor = ActorUser
	}
	acted := true
	u := until.UTC()
	return s.UpdateItem(ctx, UpdateItemParams{
		ID:              itemID,
		ExpectedVersion: expectedVersion,
		SeenActed:       &acted,
		SnoozedUntil:    &u,
		Actor:           actor,
		EventNote:       "snoozed until " + formatTime(u),
	})
}

// CloseItem transitions an item to `done`. It hard-rejects with ErrReviewLocked
// whenever review_locked=1.
func (s *Store) CloseItem(ctx context.Context, itemID string, expectedVersion int64, actor Actor, note string) (*Item, error) {
	if actor == "" {
		actor = ActorChief
	}
	done := ItemStatusDone
	acted := true
	return s.UpdateItem(ctx, UpdateItemParams{
		ID:              itemID,
		ExpectedVersion: expectedVersion,
		Status:          &done,
		SeenActed:       &acted,
		ClearSnooze:     true,
		Actor:           actor,
		EventNote:       note,
	})
}

// CancelItem transitions an item to `canceled`.
func (s *Store) CancelItem(ctx context.Context, itemID string, expectedVersion int64, actor Actor, reason string) (*Item, error) {
	if actor == "" {
		actor = ActorUser
	}
	canceled := ItemStatusCanceled
	acted := true
	return s.UpdateItem(ctx, UpdateItemParams{
		ID:              itemID,
		ExpectedVersion: expectedVersion,
		Status:          &canceled,
		SeenActed:       &acted,
		ClearSnooze:     true,
		Actor:           actor,
		EventNote:       reason,
	})
}

// AppendItemEvent records an explicit audit event into `item_events`.
func (s *Store) AppendItemEvent(ctx context.Context, p AppendItemEventParams) (*ItemEvent, error) {
	itemID := strings.TrimSpace(p.ItemID)
	if itemID == "" {
		return nil, fmt.Errorf("%w: item_id is required", ErrInvalidInput)
	}
	if !p.EventType.Valid() {
		return nil, fmt.Errorf("%w: invalid item event type %q", ErrInvalidInput, p.EventType)
	}
	if !p.Actor.Valid() {
		return nil, fmt.Errorf("%w: invalid actor %q", ErrInvalidInput, p.Actor)
	}
	payload := strings.TrimSpace(p.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	if !json.Valid([]byte(payload)) {
		return nil, fmt.Errorf("%w: payload_json must be valid JSON", ErrInvalidInput)
	}

	now := nowUTC()
	nowStr := formatTime(now)
	var insertedID int64

	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, `
			INSERT INTO item_events (item_id, event_type, actor, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)`,
			itemID, string(p.EventType), string(p.Actor), payload, nowStr,
		)
		if execErr != nil {
			if isForeignKeyErr(execErr) {
				return fmt.Errorf("%w: item %s does not exist", ErrNotFound, itemID)
			}
			return fmt.Errorf("store: insert item_event: %w", execErr)
		}
		insertedID, _ = res.LastInsertId()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ItemEvent{
		ID:          insertedID,
		ItemID:      itemID,
		EventType:   p.EventType,
		Actor:       p.Actor,
		PayloadJSON: payload,
		CreatedAt:   now,
	}, nil
}

// ListItemEvents returns audit events for an item ordered chronologically (id ASC).
func (s *Store) ListItemEvents(ctx context.Context, itemID string, limit int) ([]ItemEvent, error) {
	query := `
		SELECT id, item_id, event_type, actor, payload_json, created_at
		FROM item_events
		WHERE item_id = ?
		ORDER BY id ASC`
	args := []any{itemID}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list item_events: %w", err)
	}
	defer rows.Close()

	var out []ItemEvent
	for rows.Next() {
		var (
			ev         ItemEvent
			evType     string
			actor      string
			createdStr string
		)
		if err := rows.Scan(&ev.ID, &ev.ItemID, &evType, &actor, &ev.PayloadJSON, &createdStr); err != nil {
			return nil, fmt.Errorf("store: scan item_event: %w", err)
		}
		ev.EventType = ItemEventType(evType)
		ev.Actor = Actor(actor)
		var err error
		if ev.CreatedAt, err = parseTime(createdStr); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate item_events: %w", err)
	}
	return out, nil
}

func insertItemEventTx(ctx context.Context, tx *sql.Tx, itemID string, evType ItemEventType, actor Actor, payloadJSON, nowStr string) error {
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO item_events (item_id, event_type, actor, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?)`,
		itemID, string(evType), string(actor), payloadJSON, nowStr,
	)
	if err != nil {
		return fmt.Errorf("store: insert item_event: %w", err)
	}
	return nil
}

func getItemTx(ctx context.Context, tx *sql.Tx, id string) (*Item, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, space_id, title, status, needs_you_kind, summary, question,
		       options_json, detail_path, active_dispatch_id, review_locked,
		       seen_acted, snoozed_until, delivery_state, pr_url, merge_commit,
		       version, created_at, updated_at
		FROM items WHERE id = ?`, id)
	it, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: item %s", ErrNotFound, id)
	}
	return it, err
}

func scanItem(r rowScanner) (*Item, error) {
	var (
		it            Item
		status        string
		needsYouKind  sql.NullString
		optionsJSON   string
		activeDisp    sql.NullString
		reviewLocked  int
		seenActed     int
		snoozedUntil  sql.NullString
		deliveryState string
		createdStr    string
		updatedStr    string
	)
	if err := r.Scan(
		&it.ID, &it.SpaceID, &it.Title, &status, &needsYouKind, &it.Summary,
		&it.Question, &optionsJSON, &it.DetailPath, &activeDisp,
		&reviewLocked, &seenActed, &snoozedUntil, &deliveryState, &it.PRURL, &it.MergeCommit,
		&it.Version, &createdStr, &updatedStr,
	); err != nil {
		return nil, err
	}
	it.Status = ItemStatus(status)
	it.DeliveryState = DeliveryState(deliveryState)
	if needsYouKind.Valid {
		it.NeedsYouKind = NeedsYouKind(needsYouKind.String)
	}
	if err := json.Unmarshal([]byte(optionsJSON), &it.Options); err != nil {
		return nil, fmt.Errorf("store: unmarshal item options_json: %w", err)
	}
	if it.Options == nil {
		it.Options = []ItemOption{}
	}
	if activeDisp.Valid {
		it.ActiveDispatchID = activeDisp.String
	}
	it.ReviewLocked = reviewLocked != 0
	it.SeenActed = seenActed != 0
	var err error
	if it.SnoozedUntil, err = parseNullTime(snoozedUntil); err != nil {
		return nil, err
	}
	if it.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, err
	}
	if it.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, err
	}
	return &it, nil
}
