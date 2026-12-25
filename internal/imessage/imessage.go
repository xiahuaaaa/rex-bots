package imessage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// DefaultBotPrefix marks outbound rex-bots messages for deterministic Self-chat echo filtering.
	DefaultBotPrefix = "[rex-bots]"

	// DefaultEchoWindowTTL retains recently sent body hashes to catch echo rows
	// and correlate chat.db message.guid back to channel_outbox.
	DefaultEchoWindowTTL = 5 * time.Minute

	tapbackLike     = 2001 // 👍
	tapbackDislike  = 2002 // 👎
	tapbackEmojiAdd = 2006 // macOS 15+/27 custom emoji Tapback
)

// Apple CoreData epoch starts at 2001-01-01T00:00:00Z.
var appleEpoch = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

var (
	// ErrOutboxDismissed is returned when Send skips transmission because the
	// notification was already dismissed (either via OutboundMessage.Status or
	// the pre-send OutboxSendGuard check).
	ErrOutboxDismissed = errors.New("imessage: outbox entry dismissed; send suppressed")
)

// Config configures the macOS Self-chat iMessage channel adapter.
type Config struct {
	SelfHandle        string
	ChatDBPath        string
	BotPrefix         string
	EchoWindowTTL     time.Duration
	Transport         Transport
	Now               func() time.Time
	OnOutboundMatched func(bodySHA256, messageGUID string)
	PreSendGuard      OutboxSendGuard
	OnInboundDismiss  InboundDismissHandler
}

type sentFingerprint struct {
	sentAt time.Time
	guid   string
}

// Adapter implements Channel over macOS `chat.db` (read-only) + AppleScript send.
type Adapter struct {
	selfHandle        string
	chatDBPath        string
	botPrefix         string
	echoTTL           time.Duration
	transport         Transport
	now               func() time.Time
	onOutboundMatched func(bodySHA256, messageGUID string)
	preSendGuard      OutboxSendGuard
	onInboundDismiss  InboundDismissHandler

	mu       sync.Mutex
	sentHash map[string]sentFingerprint
	seenGUID map[string]struct{}
}

// NewAdapter constructs a validated Self-chat iMessage adapter.
// It fails closed when SelfHandle is empty.
func NewAdapter(cfg Config) (*Adapter, error) {
	handle := strings.TrimSpace(cfg.SelfHandle)
	if handle == "" {
		return nil, errors.New("imessage: self_handle is required")
	}

	dbPath := strings.TrimSpace(cfg.ChatDBPath)
	if dbPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("imessage: resolve user home: %w", err)
		}
		dbPath = filepath.Join(home, "Library", "Messages", "chat.db")
	}

	prefix := strings.TrimSpace(cfg.BotPrefix)
	if prefix == "" {
		prefix = DefaultBotPrefix
	}
	echoTTL := cfg.EchoWindowTTL
	if echoTTL <= 0 {
		echoTTL = DefaultEchoWindowTTL
	}
	transport := cfg.Transport
	if transport == nil {
		transport = NewAppleScriptTransport()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Adapter{
		selfHandle:        handle,
		chatDBPath:        filepath.Clean(dbPath),
		botPrefix:         prefix,
		echoTTL:           echoTTL,
		transport:         transport,
		now:               nowFn,
		onOutboundMatched: cfg.OnOutboundMatched,
		preSendGuard:      cfg.PreSendGuard,
		onInboundDismiss:  cfg.OnInboundDismiss,
		sentHash:          make(map[string]sentFingerprint),
		seenGUID:          make(map[string]struct{}),
	}, nil
}

// Name returns the channel identifier.
func (a *Adapter) Name() string {
	return "imessage"
}

// FormatOutboundBody ensures every bot-originated message starts with BotPrefix
// so Self-chat echo suppression is deterministic even across daemon restarts.
func (a *Adapter) FormatOutboundBody(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return a.botPrefix
	}
	if strings.HasPrefix(trimmed, a.botPrefix) {
		return trimmed
	}
	return a.botPrefix + " " + trimmed
}

// BodySHA256 returns the canonical SHA-256 hex digest of a cleaned message body.
func BodySHA256(body string) string {
	sum := sha256.Sum256([]byte(cleanMessageText(body)))
	return hex.EncodeToString(sum[:])
}

// RegisterSentBody registers an already-sent outbound body (e.g. loaded from
// persistent channel_outbox on daemon restart) into the echo-suppression cache.
func (a *Adapter) RegisterSentBody(body string, sentAt time.Time) string {
	formatted := a.FormatOutboundBody(body)
	hash := BodySHA256(formatted)
	a.mu.Lock()
	a.pruneEchoCacheLocked(a.now())
	a.sentHash[hash] = sentFingerprint{sentAt: sentAt}
	a.mu.Unlock()
	return hash
}

// Send delivers an outbound message strictly to the configured SelfHandle.
// Attempting to address any other recipient fails closed. Messages already marked
// `dismissed` (either on msg.Status or via Config.PreSendGuard) are never sent
// and return ErrOutboxDismissed.
func (a *Adapter) Send(ctx context.Context, msg OutboundMessage) error {
	recipient := strings.TrimSpace(msg.Recipient)
	if recipient == "" {
		recipient = a.selfHandle
	}
	if !strings.EqualFold(recipient, a.selfHandle) {
		return errors.New("imessage: refusing to send to non-allowlisted recipient outside self_handle")
	}

	if strings.EqualFold(strings.TrimSpace(msg.Status), "dismissed") {
		return fmt.Errorf("%w: status=dismissed", ErrOutboxDismissed)
	}
	if a.preSendGuard != nil {
		dismissed, reason, err := a.preSendGuard(ctx, msg)
		if err != nil {
			return fmt.Errorf("imessage: pre-send guard check failed: %w", err)
		}
		if dismissed {
			if strings.TrimSpace(reason) != "" {
				return fmt.Errorf("%w: %s", ErrOutboxDismissed, strings.TrimSpace(reason))
			}
			return ErrOutboxDismissed
		}
	}

	formatted := a.FormatOutboundBody(msg.Body)
	hash := BodySHA256(formatted)

	// Record echo fingerprint BEFORE invoking transport so an immediate Poll()
	// sees the outbound message even if APNs delivers quickly.
	a.mu.Lock()
	now := a.now()
	a.pruneEchoCacheLocked(now)
	a.sentHash[hash] = sentFingerprint{sentAt: now}
	a.mu.Unlock()

	if err := a.transport.SendText(ctx, a.selfHandle, formatted); err != nil {
		return err
	}
	return nil
}

// NotifyInboundDismissed invokes the registered cross-client dismissal callback
// (if configured) after an inbound iMessage action or feedback resolves a
// permission or item.
func (a *Adapter) NotifyInboundDismissed(ctx context.Context, ev InboundEvent, itemID, permissionID string) error {
	if a == nil || a.onInboundDismiss == nil {
		return nil
	}
	now := a.now().UTC()
	return a.onInboundDismiss(ctx, DismissalEvent{
		Channel:      a.Name(),
		MessageGUID:  ev.MessageGUID,
		TargetGUID:   ev.TargetGUID,
		ItemID:       strings.TrimSpace(itemID),
		PermissionID: strings.TrimSpace(permissionID),
		Action:       ev.Action,
		DismissedBy:  "imessage",
		OccurredAt:   now,
	})
}

// Poll performs a read-only SQL query against `chat.db` strictly filtered at the
// SQL layer to `chat_identifier = self_handle AND service_name = 'iMessage'`
// (macOS 27 compatible; never hardcodes legacy `iMessage;-;` chat.guid prefixes).
func (a *Adapter) Poll(ctx context.Context, sinceRowID int64) ([]InboundEvent, int64, error) {
	db, err := openChatDBReadOnly(a.chatDBPath)
	if err != nil {
		return nil, sinceRowID, err
	}
	defer db.Close()

	// Note: optional column associated_message_emoji exists on macOS 15+/27;
	// check schema once per open so older/minimal test DBs without that column still work cleanly.
	hasEmojiCol := tableHasColumn(ctx, db, "message", "associated_message_emoji")
	emojiExpr := "''"
	if hasEmojiCol {
		emojiExpr = "COALESCE(m.associated_message_emoji, '')"
	}

	query := fmt.Sprintf(`
SELECT m.ROWID,
       COALESCE(m.guid, ''),
       COALESCE(m.text, ''),
       m.attributedBody,
       COALESCE(m.is_from_me, 0),
       COALESCE(m.date, 0),
       COALESCE(m.associated_message_type, 0),
       COALESCE(m.associated_message_guid, ''),
       %s,
       COALESCE(m.reply_to_guid, '')
FROM message m
JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
JOIN chat c ON c.ROWID = cmj.chat_id
WHERE LOWER(c.chat_identifier) = LOWER(?)
  AND c.service_name = 'iMessage'
  AND m.ROWID > ?
ORDER BY m.ROWID ASC
LIMIT 200`, emojiExpr)

	rows, err := db.QueryContext(ctx, query, a.selfHandle, sinceRowID)
	if err != nil {
		return nil, sinceRowID, fmt.Errorf("imessage: query chat.db: %w", err)
	}
	defer rows.Close()

	maxRowID := sinceRowID
	var events []InboundEvent

	for rows.Next() {
		var (
			rowID       int64
			guid        string
			textVal     string
			attrBody    []byte
			isFromMe    int
			rawDate     int64
			assocType   int
			assocGUID   string
			assocEmoji  string
			replyToGUID string
		)
		if err := rows.Scan(&rowID, &guid, &textVal, &attrBody, &isFromMe, &rawDate, &assocType, &assocGUID, &assocEmoji, &replyToGUID); err != nil {
			return nil, maxRowID, fmt.Errorf("imessage: scan chat.db row: %w", err)
		}
		if rowID > maxRowID {
			maxRowID = rowID
		}

		body := cleanMessageText(textVal)
		if body == "" && len(attrBody) > 0 {
			if decoded, decErr := DecodeAttributedBody(attrBody); decErr == nil {
				body = decoded
			}
		}

		// Tapback handling (👍 2001 / 👎 2002 / custom emoji 2006).
		if assocType != 0 {
			ev, ok := a.parseTapbackEvent(rowID, guid, rawDate, assocType, assocGUID, assocEmoji)
			if ok && a.markGUIDOnce(guid, rowID) {
				events = append(events, ev)
			}
			continue
		}

		if body == "" {
			continue
		}

		// Self-chat echo suppression: ignore bot-originated messages by prefix OR
		// recent 5-minute SHA-256 match, and backfill chat.db message.guid for Tapback correlation.
		if a.isBotEchoAndCorrelate(body, guid) {
			continue
		}

		if !a.markGUIDOnce(guid, rowID) {
			continue
		}

		ev := parseTextInboundEvent(rowID, guid, rawDate, body, ExtractTargetGUID(replyToGUID))
		events = append(events, ev)
	}

	if err := rows.Err(); err != nil {
		return nil, maxRowID, fmt.Errorf("imessage: iterate chat.db rows: %w", err)
	}
	return events, maxRowID, nil
}

// LatestRowID returns the current MAX(ROWID) of the allowlisted Self-chat so a
// brand-new installation can initialize its cursor without replaying old history.
func (a *Adapter) LatestRowID(ctx context.Context) (int64, error) {
	db, err := openChatDBReadOnly(a.chatDBPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var maxID sql.NullInt64
	err = db.QueryRowContext(ctx, `
SELECT MAX(m.ROWID)
FROM message m
JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
JOIN chat c ON c.ROWID = cmj.chat_id
WHERE LOWER(c.chat_identifier) = LOWER(?)
  AND c.service_name = 'iMessage'`, a.selfHandle).Scan(&maxID)
	if err != nil {
		return 0, fmt.Errorf("imessage: query latest rowid: %w", err)
	}
	if !maxID.Valid {
		return 0, nil
	}
	return maxID.Int64, nil
}

// Doctor executes strictly read-only environment checks without sending any messages.
func (a *Adapter) Doctor(ctx context.Context) DoctorReport {
	rep := DoctorReport{
		Channel: a.Name(),
		Ready:   true,
	}
	add := func(name string, ok bool, detail string) {
		rep.Checks = append(rep.Checks, DoctorCheck{Name: name, OK: ok, Detail: detail})
		if !ok {
			rep.Ready = false
		}
	}

	add("self_handle", a.selfHandle != "", "self_handle configured")

	if _, err := os.Stat(a.chatDBPath); err != nil {
		add("chat_db_exists", false, fmt.Sprintf("chat.db unavailable: %v", err))
	} else {
		add("chat_db_exists", true, "chat.db file present")
		db, err := openChatDBReadOnly(a.chatDBPath)
		if err != nil {
			add("chat_db_readable", false, fmt.Sprintf("open read-only failed (check Full Disk Access): %v", err))
		} else {
			defer db.Close()
			var maxRow sql.NullInt64
			if qErr := db.QueryRowContext(ctx, "SELECT MAX(ROWID) FROM message").Scan(&maxRow); qErr != nil {
				add("chat_db_readable", false, fmt.Sprintf("query failed (check Full Disk Access): %v", qErr))
			} else {
				add("chat_db_readable", true, "read-only SQLite query succeeded")
				var selfChats int
				if cErr := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chat WHERE LOWER(chat_identifier) = LOWER(?) AND service_name = 'iMessage'", a.selfHandle).Scan(&selfChats); cErr == nil && selfChats > 0 {
					add("self_chat_exists", true, fmt.Sprintf("matched %d iMessage self-chat", selfChats))
				} else {
					add("self_chat_exists", true, "no existing self-chat row yet (will appear on first message)")
				}
			}
		}
	}

	if err := a.transport.CheckAvailable(ctx); err != nil {
		add("transport_available", false, err.Error())
	} else {
		add("transport_available", true, "outbound transport available")
	}

	return rep
}

func (a *Adapter) isBotEchoAndCorrelate(cleanBody, guid string) bool {
	hash := BodySHA256(cleanBody)
	hasPrefix := strings.HasPrefix(cleanBody, a.botPrefix)

	var notifyCallback func(string, string)
	matched := false

	a.mu.Lock()
	now := a.now()
	a.pruneEchoCacheLocked(now)
	if fp, ok := a.sentHash[hash]; ok {
		matched = true
		if fp.guid == "" && guid != "" {
			fp.guid = guid
			a.sentHash[hash] = fp
			notifyCallback = a.onOutboundMatched
		}
	} else if hasPrefix {
		matched = true
		if guid != "" {
			a.sentHash[hash] = sentFingerprint{sentAt: now, guid: guid}
			notifyCallback = a.onOutboundMatched
		}
	}
	a.mu.Unlock()

	if notifyCallback != nil && guid != "" {
		notifyCallback(hash, guid)
	}
	return matched
}

func (a *Adapter) markGUIDOnce(guid string, rowID int64) bool {
	key := strings.TrimSpace(guid)
	if key == "" {
		key = fmt.Sprintf("rowid:%d", rowID)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.seenGUID[key]; exists {
		return false
	}
	a.seenGUID[key] = struct{}{}
	return true
}

func (a *Adapter) pruneEchoCacheLocked(now time.Time) {
	for k, fp := range a.sentHash {
		if now.Sub(fp.sentAt) > a.echoTTL {
			delete(a.sentHash, k)
		}
	}
}

func (a *Adapter) parseTapbackEvent(rowID int64, guid string, rawDate int64, assocType int, assocGUID, assocEmoji string) (InboundEvent, bool) {
	target := ExtractTargetGUID(assocGUID)
	if target == "" {
		return InboundEvent{}, false
	}

	var action InboundAction
	switch assocType {
	case tapbackLike:
		action = ActionApprove
	case tapbackDislike:
		action = ActionDeny
	case tapbackEmojiAdd:
		switch strings.TrimSpace(assocEmoji) {
		case "👍", "👍🏻", "👍🏼", "👍🏽", "👍🏾", "👍🏿", "✅":
			action = ActionApprove
		case "👎", "👎🏻", "👎🏼", "👎🏽", "👎🏾", "👎🏿", "❌":
			action = ActionDeny
		default:
			return InboundEvent{}, false
		}
	default:
		// Ignore removals (3000-3006) and non-decision reactions (❤️/😂/!!/?).
		return InboundEvent{}, false
	}

	return InboundEvent{
		MessageGUID: guid,
		RowID:       rowID,
		Timestamp:   decodeAppleDate(rawDate),
		Kind:        InboundKindAction,
		Action:      action,
		TargetGUID:  target,
	}, true
}

func parseTextInboundEvent(rowID int64, guid string, rawDate int64, body, replyTargetGUID string) InboundEvent {
	trimmed := strings.TrimSpace(body)
	lower := strings.ToLower(trimmed)
	ts := decodeAppleDate(rawDate)

	switch lower {
	case "a", "approve", "y", "yes":
		return InboundEvent{
			MessageGUID: guid,
			RowID:       rowID,
			Timestamp:   ts,
			Kind:        InboundKindAction,
			Action:      ActionApprove,
			TargetGUID:  replyTargetGUID,
			Text:        trimmed,
			RawText:     body,
		}
	case "d", "deny", "n", "no":
		return InboundEvent{
			MessageGUID: guid,
			RowID:       rowID,
			Timestamp:   ts,
			Kind:        InboundKindAction,
			Action:      ActionDeny,
			TargetGUID:  replyTargetGUID,
			Text:        trimmed,
			RawText:     body,
		}
	case "m", "merge":
		return InboundEvent{
			MessageGUID: guid,
			RowID:       rowID,
			Timestamp:   ts,
			Kind:        InboundKindAction,
			Action:      ActionMerge,
			TargetGUID:  replyTargetGUID,
			Text:        trimmed,
			RawText:     body,
		}
	}

	// Rework feedback shortcodes: "r <feedback>" or "rework <feedback>"
	if strings.HasPrefix(lower, "r ") || strings.HasPrefix(lower, "rework ") {
		idx := strings.IndexByte(trimmed, ' ')
		feedback := strings.TrimSpace(trimmed[idx+1:])
		if feedback != "" {
			return InboundEvent{
				MessageGUID: guid,
				RowID:       rowID,
				Timestamp:   ts,
				Kind:        InboundKindFeedback,
				Action:      ActionRework,
				TargetGUID:  replyTargetGUID,
				Text:        feedback,
				RawText:     body,
			}
		}
	}

	// Natural language command routed to Chief.
	return InboundEvent{
		MessageGUID: guid,
		RowID:       rowID,
		Timestamp:   ts,
		Kind:        InboundKindCommand,
		Action:      ActionNone,
		TargetGUID:  replyTargetGUID,
		Text:        trimmed,
		RawText:     body,
	}
}

func decodeAppleDate(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	// macOS High Sierra+ stores nanoseconds since 2001-01-01 (18 digits);
	// older databases stored seconds (~9-10 digits).
	if raw > 1e12 {
		return appleEpoch.Add(time.Duration(raw))
	}
	return appleEpoch.Add(time.Duration(raw) * time.Second)
}

func openChatDBReadOnly(path string) (*sql.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("imessage: empty chat.db path")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("imessage: stat chat.db: %w", err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "mode=ro&_busy_timeout=3000",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("imessage: open read-only chat.db: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func tableHasColumn(ctx context.Context, db *sql.DB, table, col string) bool {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid       int
			name      string
			typ       string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err == nil {
			if strings.EqualFold(name, col) {
				return true
			}
		}
	}
	return false
}
