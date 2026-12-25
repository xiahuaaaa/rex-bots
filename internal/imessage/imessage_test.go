package imessage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

type fakeTransport struct {
	mu       sync.Mutex
	sent     []sentCall
	sendErr  error
	availErr error
}

type sentCall struct {
	handle string
	text   string
}

func (f *fakeTransport) SendText(_ context.Context, handle, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, sentCall{handle: handle, text: text})
	return nil
}

func (f *fakeTransport) CheckAvailable(_ context.Context) error {
	return f.availErr
}

// buildTestTypedStream constructs a synthetic Apple NSArchiver streamtyped blob
// matching the real macOS 27 message.attributedBody layout.
func buildTestTypedStream(text string, forceTag byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x04, 0x0b})
	buf.WriteString("streamtyped")
	buf.Write([]byte{0x81, 0xe8, 0x03, 0x84, 0x01, 0x40, 0x84, 0x84, 0x84, 0x12})
	buf.WriteString("NSAttributedString")
	buf.Write([]byte{0x00, 0x84, 0x84, 0x08})
	buf.WriteString("NSObject")
	buf.Write([]byte{0x00, 0x85, 0x92, 0x84, 0x84, 0x84, 0x08})
	buf.WriteString("NSString")
	buf.Write([]byte{0x01, 0x94, 0x84, 0x01, '+'})

	payload := []byte(text)
	switch {
	case forceTag == 0 && len(payload) < 0x80:
		buf.WriteByte(byte(len(payload)))
	case forceTag == 0x81 || (forceTag == 0 && len(payload) <= 0xFFFF):
		buf.WriteByte(0x81)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(len(payload)))
	case forceTag == 0x82:
		buf.WriteByte(0x82)
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	case forceTag == 0x83:
		buf.WriteByte(0x83)
		_ = binary.Write(&buf, binary.LittleEndian, uint64(len(payload)))
	}
	buf.Write(payload)
	buf.WriteByte(0x86) // end of object
	return buf.Bytes()
}

func TestDecodeAttributedBodyAndExtractTargetGUID(t *testing.T) {
	t.Run("len_1b_utf8_and_strip_ufffc", func(t *testing.T) {
		blob := buildTestTypedStream("\uFFFC你好, approve!\uFFFC", 0)
		got, err := DecodeAttributedBody(blob)
		if err != nil {
			t.Fatalf("DecodeAttributedBody: %v", err)
		}
		if got != "你好, approve!" {
			t.Fatalf("got %q, want %q", got, "你好, approve!")
		}
	})

	t.Run("len_u16_0x81", func(t *testing.T) {
		longText := strings.Repeat("hello-world-", 30)
		blob := buildTestTypedStream(longText, 0x81)
		got, err := DecodeAttributedBody(blob)
		if err != nil {
			t.Fatalf("DecodeAttributedBody(0x81): %v", err)
		}
		if got != longText {
			t.Fatalf("len=%d, want %d", len(got), len(longText))
		}
	})

	t.Run("len_u32_0x82", func(t *testing.T) {
		blob := buildTestTypedStream("encoded-with-u32", 0x82)
		got, err := DecodeAttributedBody(blob)
		if err != nil {
			t.Fatalf("DecodeAttributedBody(0x82): %v", err)
		}
		if got != "encoded-with-u32" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("len_u64_0x83", func(t *testing.T) {
		blob := buildTestTypedStream("encoded-with-u64", 0x83)
		got, err := DecodeAttributedBody(blob)
		if err != nil {
			t.Fatalf("DecodeAttributedBody(0x83): %v", err)
		}
		if got != "encoded-with-u64" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("rejects_corrupt_blobs", func(t *testing.T) {
		for _, bad := range [][]byte{nil, {}, []byte("bplist00..."), []byte("streamtyped no-marker")} {
			if _, err := DecodeAttributedBody(bad); err == nil {
				t.Fatalf("expected error for corrupt blob %q", string(bad))
			}
		}
	})

	t.Run("extract_target_guid_prefixes", func(t *testing.T) {
		const uid = "11111111-2222-3333-4444-555555555555"
		cases := map[string]string{
			"p:0/" + uid:    uid,
			"p:12/" + uid:   uid,
			"bp:" + uid:     uid,
			"p:0/bp:" + uid: uid,
			uid:             uid,
			"":              "",
		}
		for in, want := range cases {
			if got := ExtractTargetGUID(in); got != want {
				t.Fatalf("ExtractTargetGUID(%q) = %q, want %q", in, got, want)
			}
		}
	})
}

func setupMockChatDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "chat.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	schema := `
CREATE TABLE chat (
	ROWID INTEGER PRIMARY KEY AUTOINCREMENT,
	guid TEXT,
	style INTEGER,
	chat_identifier TEXT,
	service_name TEXT
);
CREATE TABLE message (
	ROWID INTEGER PRIMARY KEY AUTOINCREMENT,
	guid TEXT,
	text TEXT,
	attributedBody BLOB,
	is_from_me INTEGER DEFAULT 0,
	date INTEGER DEFAULT 0,
	associated_message_type INTEGER DEFAULT 0,
	associated_message_guid TEXT,
	associated_message_emoji TEXT,
	reply_to_guid TEXT
);
CREATE TABLE chat_message_join (
	chat_id INTEGER,
	message_id INTEGER
);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	// macOS 27 chat.guid format: any;-;<handle> (NOT legacy iMessage;-;<handle>)
	if _, err := db.Exec(`INSERT INTO chat (ROWID, guid, style, chat_identifier, service_name) VALUES
		(1, 'any;-;alice@example.com', 45, 'alice@example.com', 'iMessage'),
		(2, 'any;-;bob@example.com',   45, 'bob@example.com',   'iMessage'),
		(3, 'any;-;alice@example.com', 45, 'alice@example.com', 'SMS');`); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func insertMockMsg(t *testing.T, dbPath string, chatID int64, guid string, text sql.NullString, ab []byte, fromMe int, assocType int, assocGUID, assocEmoji, replyGUID string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	nowNS := time.Now().UTC().Sub(appleEpoch).Nanoseconds()
	res, err := db.Exec(`INSERT INTO message (guid, text, attributedBody, is_from_me, date, associated_message_type, associated_message_guid, associated_message_emoji, reply_to_guid)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		guid, text, ab, fromMe, nowNS, assocType, assocGUID, assocEmoji, replyGUID)
	if err != nil {
		t.Fatal(err)
	}
	mid, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO chat_message_join (chat_id, message_id) VALUES (?, ?)`, chatID, mid); err != nil {
		t.Fatal(err)
	}
	return mid
}

func TestAdapter_SQLHardFilter_EchoSuppression_Tapbacks_And_Shortcodes(t *testing.T) {
	dbPath := setupMockChatDB(t)
	tr := &fakeTransport{}

	var (
		matchedMu   sync.Mutex
		matchedGUID = map[string]string{}
	)

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	adapter, err := NewAdapter(Config{
		SelfHandle: "alice@example.com",
		ChatDBPath: dbPath,
		Transport:  tr,
		Now:        func() time.Time { return now },
		OnOutboundMatched: func(bodySHA, msgGUID string) {
			matchedMu.Lock()
			matchedGUID[bodySHA] = msgGUID
			matchedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	// Fail closed on non-allowlisted recipient.
	if err := adapter.Send(context.Background(), OutboundMessage{Recipient: "bob@example.com", Body: "hi"}); err == nil {
		t.Fatalf("expected error sending to non-self handle")
	}

	// Send outbound permission alert to self_handle.
	const botAlertBody = "Need approval: write_file deploy.yml (#perm_1)"
	if err := adapter.Send(context.Background(), OutboundMessage{
		DedupeKey: "perm_1",
		Body:      botAlertBody,
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(tr.sent) != 1 || tr.sent[0].handle != "alice@example.com" || !strings.HasPrefix(tr.sent[0].text, "[rex-bots] ") {
		t.Fatalf("unexpected transport call: %+v", tr.sent)
	}
	sentFormatted := tr.sent[0].text
	sentHash := BodySHA256(sentFormatted)

	// Simulate Self-chat echo rows (both is_from_me=1 outbound and is_from_me=0 loopback)
	// plus messages from other contacts (chat 2) and SMS (chat 3) that MUST be filtered out at SQL layer!
	const botMsgGUID = "AAAAAAAA-1111-2222-3333-444444444444"
	insertMockMsg(t, dbPath, 1, botMsgGUID, sql.NullString{}, buildTestTypedStream(sentFormatted, 0), 1, 0, "", "", "")
	insertMockMsg(t, dbPath, 1, "BBBBBBBB-1111-2222-3333-444444444444", sql.NullString{String: sentFormatted, Valid: true}, nil, 0, 0, "", "", "")
	// Unrelated contact & SMS channel MUST never appear.
	insertMockMsg(t, dbPath, 2, "CCCCCCCC-1111-2222-3333-444444444444", sql.NullString{String: "a", Valid: true}, nil, 0, 0, "", "", "")
	insertMockMsg(t, dbPath, 3, "DDDDDDDD-1111-2222-3333-444444444444", sql.NullString{String: "m", Valid: true}, nil, 0, 0, "", "", "")

	// User Tapbacks (👍 2001 with p:0/ prefix, 👎 2002 with bp: prefix, custom ✅ 2006, and removal 3001 ignored).
	insertMockMsg(t, dbPath, 1, "E1111111-1111-2222-3333-444444444444", sql.NullString{}, nil, 1, 2001, "p:0/"+botMsgGUID, "", "")
	insertMockMsg(t, dbPath, 1, "E2222222-1111-2222-3333-444444444444", sql.NullString{}, nil, 1, 2002, "bp:"+botMsgGUID, "", "")
	insertMockMsg(t, dbPath, 1, "E3333333-1111-2222-3333-444444444444", sql.NullString{}, nil, 1, 2006, "p:0/"+botMsgGUID, "✅", "")
	insertMockMsg(t, dbPath, 1, "E4444444-1111-2222-3333-444444444444", sql.NullString{}, nil, 1, 3001, "p:0/"+botMsgGUID, "", "")

	// User shortcodes & natural language (stored in attributedBody with NULL text!).
	insertMockMsg(t, dbPath, 1, "F1111111-1111-2222-3333-444444444444", sql.NullString{}, buildTestTypedStream("a", 0), 1, 0, "", "", botMsgGUID)
	insertMockMsg(t, dbPath, 1, "F2222222-1111-2222-3333-444444444444", sql.NullString{}, buildTestTypedStream("d", 0), 1, 0, "", "", "")
	insertMockMsg(t, dbPath, 1, "F3333333-1111-2222-3333-444444444444", sql.NullString{}, buildTestTypedStream("m", 0), 1, 0, "", "", botMsgGUID)
	insertMockMsg(t, dbPath, 1, "F4444444-1111-2222-3333-444444444444", sql.NullString{}, buildTestTypedStream("r fix edge case in parser", 0), 1, 0, "", "", botMsgGUID)
	insertMockMsg(t, dbPath, 1, "F5555555-1111-2222-3333-444444444444", sql.NullString{}, buildTestTypedStream("check deploy status please", 0), 1, 0, "", "", "")

	events, cursor, err := adapter.Poll(context.Background(), 0)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if cursor == 0 {
		t.Fatalf("expected cursor > 0")
	}

	// Verify outbound echo correlated chat.db message.guid back via callback.
	matchedMu.Lock()
	gotGUID := matchedGUID[sentHash]
	matchedMu.Unlock()
	if gotGUID != botMsgGUID {
		t.Fatalf("correlated outbound guid = %q, want %q", gotGUID, botMsgGUID)
	}

	// Expect exactly 8 events: 3 tapbacks (👍, 👎, ✅) + 5 user texts (a, d, m, r ..., natural language).
	// Zero echoes, zero chat 2/3 messages, zero removal tapback 3001.
	if len(events) != 8 {
		t.Fatalf("got %d events, want 8: %+v", len(events), events)
	}

	checks := []struct {
		kind   InboundKind
		action InboundAction
		target string
		text   string
	}{
		{InboundKindAction, ActionApprove, botMsgGUID, ""},
		{InboundKindAction, ActionDeny, botMsgGUID, ""},
		{InboundKindAction, ActionApprove, botMsgGUID, ""},
		{InboundKindAction, ActionApprove, botMsgGUID, "a"},
		{InboundKindAction, ActionDeny, "", "d"},
		{InboundKindAction, ActionMerge, botMsgGUID, "m"},
		{InboundKindFeedback, ActionRework, botMsgGUID, "fix edge case in parser"},
		{InboundKindCommand, ActionNone, "", "check deploy status please"},
	}
	for i, want := range checks {
		got := events[i]
		if got.Kind != want.kind || got.Action != want.action || got.TargetGUID != want.target || got.Text != want.text {
			t.Fatalf("event[%d] = %+v, want %+v", i, got, want)
		}
	}

	// Re-polling from cursor or from 0 must not replay already seen events.
	events2, cursor2, err := adapter.Poll(context.Background(), cursor)
	if err != nil {
		t.Fatalf("second Poll: %v", err)
	}
	if len(events2) != 0 || cursor2 != cursor {
		t.Fatalf("expected 0 events on re-poll from cursor, got %d (cursor %d -> %d)", len(events2), cursor, cursor2)
	}
	eventsReplay, _, err := adapter.Poll(context.Background(), 0)
	if err != nil {
		t.Fatalf("replay Poll: %v", err)
	}
	if len(eventsReplay) != 0 {
		t.Fatalf("expected 0 events on GUID-deduped replay, got %d", len(eventsReplay))
	}

	// Doctor diagnostic succeeds cleanly without calling transport.SendText.
	rep := adapter.Doctor(context.Background())
	if !rep.Ready || rep.Channel != "imessage" {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}
	if len(tr.sent) != 1 {
		t.Fatalf("Doctor must not send messages; sent count=%d", len(tr.sent))
	}
}

func TestAppleScriptTransport_ArgvNoInjectionAndNoActivate(t *testing.T) {
	if strings.Contains(strings.ToLower(sendAppleScript), "activate") {
		t.Fatalf("sendAppleScript must never call activate (lock-screen/focus safe)")
	}

	tmp := t.TempDir()
	outArgs := filepath.Join(tmp, "args.txt")
	outStdin := filepath.Join(tmp, "stdin.txt")
	stubBin := filepath.Join(tmp, "fake-osascript")
	stub := "#!/bin/sh\ncat > " + outStdin + "\nprintf '%s\\n%s\\n%s\\n' \"$1\" \"$2\" \"$3\" > " + outArgs + "\n"
	if err := os.WriteFile(stubBin, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	tr := &AppleScriptTransport{
		OSAScriptBin: stubBin,
		Timeout:      2 * time.Second,
	}
	evilText := `[rex-bots] quote " && do shell script "id"`
	if err := tr.SendText(context.Background(), "alice@example.com", evilText); err != nil {
		t.Fatalf("SendText: %v", err)
	}

	stdinBytes, err := os.ReadFile(outStdin)
	if err != nil {
		t.Fatal(err)
	}
	scriptSrc := string(stdinBytes)
	if strings.Contains(scriptSrc, "do shell script") || strings.Contains(scriptSrc, "alice@example.com") {
		t.Fatalf("untrusted user input leaked into AppleScript source:\n%s", scriptSrc)
	}
	for _, wantClause := range []string{
		"try",
		"1st account whose service type = iMessage and enabled = true",
		"on error",
		"1st account whose service type = iMessage",
		"end try",
	} {
		if !strings.Contains(scriptSrc, wantClause) {
			t.Fatalf("expected AppleScript source to contain %q, got:\n%s", wantClause, scriptSrc)
		}
	}
	argsBytes, err := os.ReadFile(outArgs)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(argsBytes), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "-" || lines[1] != "alice@example.com" || lines[2] != evilText {
		t.Fatalf("unexpected osascript argv: %#v", lines)
	}
}

func TestAdapter_DismissedOutboxSuppressedAndInboundDismissCallback(t *testing.T) {
	dbPath := setupMockChatDB(t)
	tr := &fakeTransport{}

	var (
		dismissedMu sync.Mutex
		dismissed   []DismissalEvent
		guardCalled int
	)

	adapter, err := NewAdapter(Config{
		SelfHandle: "alice@example.com",
		ChatDBPath: dbPath,
		Transport:  tr,
		PreSendGuard: func(_ context.Context, msg OutboundMessage) (bool, string, error) {
			guardCalled++
			if msg.OutboxID == "outb_dismissed_by_tui" {
				return true, "resolved on desktop TUI", nil
			}
			return false, "", nil
		},
		OnInboundDismiss: func(_ context.Context, ev DismissalEvent) error {
			dismissedMu.Lock()
			dismissed = append(dismissed, ev)
			dismissedMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	// 1. Outbound message explicitly carrying Status="dismissed" is never sent.
	err = adapter.Send(context.Background(), OutboundMessage{
		OutboxID: "outb_1",
		Status:   "dismissed",
		Body:     "stale notification",
	})
	if !errors.Is(err, ErrOutboxDismissed) {
		t.Fatalf("expected ErrOutboxDismissed for status=dismissed, got %v", err)
	}
	if len(tr.sent) != 0 {
		t.Fatalf("transport must not send dismissed status entry; sent=%d", len(tr.sent))
	}

	// 2. Outbound message caught by PreSendGuard is never sent.
	err = adapter.Send(context.Background(), OutboundMessage{
		OutboxID: "outb_dismissed_by_tui",
		Status:   "pending",
		Body:     "resolved elsewhere",
	})
	if !errors.Is(err, ErrOutboxDismissed) {
		t.Fatalf("expected ErrOutboxDismissed from PreSendGuard, got %v", err)
	}
	if guardCalled != 1 || len(tr.sent) != 0 {
		t.Fatalf("expected guardCalled=1 and 0 sends, got guard=%d sent=%d", guardCalled, len(tr.sent))
	}

	// 3. Pending non-dismissed message sends normally.
	if err := adapter.Send(context.Background(), OutboundMessage{
		OutboxID: "outb_active",
		Status:   "pending",
		Body:     "needs approval",
	}); err != nil {
		t.Fatalf("unexpected error sending active outbox entry: %v", err)
	}
	if len(tr.sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(tr.sent))
	}

	// 4. Inbound dismissal callback passes item/permission/guid metadata cleanly.
	ev := InboundEvent{
		MessageGUID: "INB-GUID-1",
		TargetGUID:  "BOT-GUID-1",
		Kind:        InboundKindAction,
		Action:      ActionApprove,
	}
	if err := adapter.NotifyInboundDismissed(context.Background(), ev, "itm_9", "prm_9"); err != nil {
		t.Fatalf("NotifyInboundDismissed: %v", err)
	}
	dismissedMu.Lock()
	defer dismissedMu.Unlock()
	if len(dismissed) != 1 {
		t.Fatalf("expected 1 dismissal event, got %d", len(dismissed))
	}
	got := dismissed[0]
	if got.Channel != "imessage" || got.DismissedBy != "imessage" || got.ItemID != "itm_9" || got.PermissionID != "prm_9" || got.Action != ActionApprove || got.TargetGUID != "BOT-GUID-1" {
		t.Fatalf("unexpected dismissal event: %+v", got)
	}
}
