package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWave1_LeaseInboxWatermarksDeadLetterAndIdempotency(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	// 1. Default kind is "chief_digest"; IdempotencyKey guarantees duplicate writes return existing row without error.
	e1, err := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{
		IdempotencyKey: "idem-001",
		Summary:        "First persistent digest",
		MaxAttempts:    2,
	})
	if err != nil {
		t.Fatalf("EnqueueChiefInbox e1: %v", err)
	}
	if e1.Kind != DefaultChiefInboxKind || e1.Scope != DefaultChiefInboxScope || e1.MaxAttempts != 2 || e1.Seq <= 0 {
		t.Fatalf("unexpected e1 defaults: %+v", e1)
	}
	e1Dup, err := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{
		IdempotencyKey: "idem-001",
		Summary:        "Duplicate should return original row",
	})
	if err != nil || e1Dup.ID != e1.ID || e1Dup.Summary != e1.Summary {
		t.Fatalf("idempotency_key dedupe failed: e1=%+v dup=%+v err=%v", e1, e1Dup, err)
	}

	// 2. ClaimPendingInbox acquires lease with attempts=1; second owner sees nothing while lease is valid.
	claimed1, err := st.ClaimPendingInbox(ctx, "owner-A", 2*time.Minute, 10)
	if err != nil || len(claimed1) != 1 || claimed1[0].ID != e1.ID || claimed1[0].Status != ChiefInboxClaimed || claimed1[0].Attempts != 1 || claimed1[0].LeaseOwner != "owner-A" {
		t.Fatalf("ClaimPendingInbox owner-A unexpected: %+v err=%v", claimed1, err)
	}
	claimedConcurrent, err := st.ClaimPendingInbox(ctx, "owner-B", 2*time.Minute, 10)
	if err != nil || len(claimedConcurrent) != 0 {
		t.Fatalf("second owner should not claim active lease: %+v err=%v", claimedConcurrent, err)
	}

	// 3. Simulate lease expiry (owner-A crashed): ReclaimExpiredInboxLeases returns attempts=1 (< max=2) to pending!
	future := time.Now().UTC().Add(5 * time.Minute)
	rep1, err := st.ReclaimExpiredInboxLeases(ctx, future)
	if err != nil || rep1.ReclaimedToPending != 1 || rep1.DeadLettered != 0 {
		t.Fatalf("ReclaimExpiredInboxLeases #1 = %+v err=%v", rep1, err)
	}

	// 4. Owner-B re-claims (attempts becomes 2 == max_attempts=2) and fails -> transitions to dead_letter!
	claimed2, err := st.ClaimPendingInbox(ctx, "owner-B", 2*time.Minute, 10)
	if err != nil || len(claimed2) != 1 || claimed2[0].Attempts != 2 {
		t.Fatalf("ClaimPendingInbox owner-B unexpected: %+v err=%v", claimed2, err)
	}
	dlCount, err := st.FailClaimedInbox(ctx, "owner-B", []string{e1.ID}, "pty write timeout", true)
	if err != nil || dlCount != 1 {
		t.Fatalf("FailClaimedInbox expected 1 dead_letter, got %d err=%v", dlCount, err)
	}
	dlTotal, err := st.CountDeadLetterChiefInbox(ctx)
	if err != nil || dlTotal != 1 {
		t.Fatalf("CountDeadLetterChiefInbox = %d (err=%v), want 1", dlTotal, err)
	}
	dlList, err := st.ListChiefInbox(ctx, ChiefInboxDeadLetter, 10)
	if err != nil || len(dlList) != 1 || dlList[0].LastError != "pty write timeout" {
		t.Fatalf("ListChiefInbox(dead_letter) unexpected: %+v err=%v", dlList, err)
	}

	// 5. RequeueDeadLetterInbox resets dead_letter -> pending with attempts=0 & clears last_error.
	requeued, err := st.RequeueDeadLetterInbox(ctx, e1.ID)
	if err != nil || requeued.Status != ChiefInboxPending || requeued.Attempts != 0 || requeued.LastError != "" {
		t.Fatalf("RequeueDeadLetterInbox failed: %+v err=%v", requeued, err)
	}
	claimed3, err := st.ClaimPendingInbox(ctx, "owner-C", time.Minute, 10)
	if err != nil || len(claimed3) != 1 {
		t.Fatalf("ClaimPendingInbox after requeue: %+v err=%v", claimed3, err)
	}
	if err := st.CompleteClaimedInbox(ctx, "owner-C", []string{e1.ID}); err != nil {
		t.Fatalf("CompleteClaimedInbox: %v", err)
	}

	// 6. Watermark: enqueue two old rows, advance watermark, enqueue one new row.
	// Only the new row (> stop_watermark_seq) may be claimed; old rows are marked expired.
	old1, _ := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{Scope: "space:s1", Summary: "stale 1"})
	old2, _ := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{Scope: "space:s1", Summary: "stale 2"})
	wm, expiredCount, err := st.AdvanceInboxWatermark(ctx, "space:s1", old2.Seq)
	if err != nil || wm.StopWatermarkSeq != old2.Seq || expiredCount != 2 {
		t.Fatalf("AdvanceInboxWatermark = wm=%+v expired=%d err=%v", wm, expiredCount, err)
	}
	fresh, _ := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{Scope: "space:s1", Summary: "fresh after stop"})

	// Even if a stale row were manually reset to pending with seq <= watermark, ClaimPendingInbox expires it before claiming!
	_, _ = st.DB().ExecContext(ctx, `UPDATE chief_inbox SET status = 'pending' WHERE id = ?`, old1.ID)
	claimedAfterWM, err := st.ClaimPendingInbox(ctx, "owner-WM", time.Minute, 10)
	if err != nil || len(claimedAfterWM) != 1 || claimedAfterWM[0].ID != fresh.ID {
		t.Fatalf("ClaimPendingInbox after watermark expected only fresh row %s, got %+v err=%v", fresh.ID, claimedAfterWM, err)
	}
}

func TestWave1_TransactionalOutboxCursorSyncAndDismissal(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	e0, _, err := st.EnqueueOutbox(ctx, EnqueueOutboxParams{
		Channel:   "audit",
		Tier:      OutboxTierL0,
		Kind:      "heartbeat",
		DedupeKey: "ob-l0-1",
		ItemID:    "it-1",
		Body:      "L0 silent log",
	})
	if err != nil || e0.Status != OutboxStatusSent || e0.Seq <= 0 {
		t.Fatalf("EnqueueOutbox L0 unexpected: %+v err=%v", e0, err)
	}
	e1, _, err := st.EnqueueOutbox(ctx, EnqueueOutboxParams{
		Channel:      "imessage",
		Tier:         OutboxTierL2,
		Kind:         "permission",
		DedupeKey:    "ob-l2-perm-1",
		Recipient:    "self@example.com",
		ItemID:       "it-1",
		DispatchID:   "dsp-1",
		PermissionID: "perm-1",
		Body:         "[rex-bots] Approve git push?",
	})
	if err != nil || e1.Status != OutboxStatusPending || e1.Seq <= e0.Seq {
		t.Fatalf("EnqueueOutbox L2 perm unexpected: %+v err=%v", e1, err)
	}
	e2, _, err := st.EnqueueOutbox(ctx, EnqueueOutboxParams{
		Channel:   "imessage",
		Tier:      OutboxTierL2,
		Kind:      "code_review",
		DedupeKey: "ob-l2-item-2",
		Recipient: "self@example.com",
		ItemID:    "it-2",
		Body:      "[rex-bots] Code review ready",
	})
	if err != nil || e2.Seq <= e1.Seq {
		t.Fatalf("EnqueueOutbox L2 item unexpected: %+v err=%v", e2, err)
	}

	// Cursor-based pull since e0.Seq returns e1, e2 in ascending order.
	rows, headSeq, err := st.ListOutboxSince(ctx, e0.Seq, "", 10)
	if err != nil || len(rows) != 2 || headSeq != e2.Seq || rows[0].ID != e1.ID || rows[1].ID != e2.ID {
		t.Fatalf("ListOutboxSince unexpected: len=%d head=%d err=%v", len(rows), headSeq, err)
	}

	// Cross-client dismissal by permission_id revokes e1 from due list AND bumps seq > old headSeq!
	dismissedN, newHead, err := st.DismissPendingOutboxByPermission(ctx, "perm-1", "tui:approve")
	if err != nil || dismissedN != 1 || newHead <= headSeq {
		t.Fatalf("DismissPendingOutboxByPermission = n=%d head=%d (prev %d) err=%v", dismissedN, newHead, headSeq, err)
	}

	// Cursor sync since previous headSeq now delivers the dismissed update!
	delta, deltaHead, err := st.ListOutboxSince(ctx, headSeq, "", 10)
	if err != nil || len(delta) != 1 || delta[0].ID != e1.ID || delta[0].Status != OutboxStatusDismissed || delta[0].DismissedBy != "tui:approve" || deltaHead != newHead {
		t.Fatalf("ListOutboxSince after dismissal unexpected: %+v head=%d err=%v", delta, deltaHead, err)
	}

	// ListDueOutbox must skip dismissed e1 and return only pending e2.
	due, err := st.ListDueOutbox(ctx, "imessage", time.Now().UTC(), 10)
	if err != nil || len(due) != 1 || due[0].ID != e2.ID {
		t.Fatalf("ListDueOutbox after dismissal expected only e2, got %+v err=%v", due, err)
	}

	// Dismissing by item_id cancels e2 cleanly.
	dismissedItemN, _, err := st.DismissPendingOutboxByItem(ctx, "it-2", "user:merge")
	if err != nil || dismissedItemN != 1 {
		t.Fatalf("DismissPendingOutboxByItem = %d err=%v", dismissedItemN, err)
	}
	dueAfter, err := st.ListDueOutbox(ctx, "imessage", time.Now().UTC(), 10)
	if err != nil || len(dueAfter) != 0 {
		t.Fatalf("expected 0 due outbox entries after item dismissal, got %+v err=%v", dueAfter, err)
	}
}

func TestWave1_EpisodicTranscriptArchiveFTS5BM25AndWhitelist(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	root := t.TempDir()
	allowedRoot := filepath.Join(root, "chief-home")
	forbiddenRoot := filepath.Join(root, ".gemini", "antigravity-cli", "brain", "abc")
	if err := os.MkdirAll(allowedRoot, 0o700); err != nil {
		t.Fatalf("mkdir allowedRoot: %v", err)
	}
	if err := os.MkdirAll(forbiddenRoot, 0o700); err != nil {
		t.Fatalf("mkdir forbiddenRoot: %v", err)
	}

	// Security whitelist: ~/.gemini/ or paths outside allowedRoots MUST be rejected.
	forbiddenPath := filepath.Join(forbiddenRoot, "transcript.jsonl")
	_ = os.WriteFile(forbiddenPath, []byte(`{"role":"user","content":"secret outside whitelist"}`+"\n"), 0o600)
	if _, err := st.IndexTranscriptFile(ctx, TranscriptSource{
		FilePath:   forbiddenPath,
		SourceKind: "chief",
	}, []string{allowedRoot}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for non-whitelisted transcript path, got %v", err)
	}

	// Symlink escape inside allowedRoot pointing to forbiddenPath MUST ALSO be rejected!
	symlinkEscape := filepath.Join(allowedRoot, "escape-dir")
	if err := os.Symlink(forbiddenRoot, symlinkEscape); err == nil {
		if _, err := st.IndexTranscriptFile(ctx, TranscriptSource{
			FilePath:   filepath.Join(symlinkEscape, "transcript.jsonl"),
			SourceKind: "chief",
		}, []string{allowedRoot}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for symlink escape transcript path, got %v", err)
		}
	}

	// Write 6 turns to a whitelisted transcript.jsonl and index incrementally.
	txPath := filepath.Join(allowedRoot, "transcript.jsonl")
	initialLines := []string{
		`{"role":"user","content":"Turn 1: initial greeting and context setup"}`,
		`{"role":"assistant","content":"Turn 2: checking repository structure"}`,
		`{"role":"user","content":"Turn 3: please configure exponential backoff jitter for webhook retries"}`,
		`{"role":"assistant","content":"Turn 4: updated retry policy with exponential backoff jitter"}`,
		`{"role":"user","content":"Turn 5: verify unit tests pass under race detector"}`,
	}
	if err := os.WriteFile(txPath, []byte(strings.Join(initialLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript.jsonl: %v", err)
	}

	stats1, err := st.IndexTranscriptFile(ctx, TranscriptSource{
		FilePath:   txPath,
		SourceKind: "chief",
		SpaceID:    "sp-search",
	}, []string{allowedRoot})
	if err != nil || stats1.AddedTurns != 5 || stats1.Skipped {
		t.Fatalf("IndexTranscriptFile #1 = %+v err=%v", stats1, err)
	}

	// Second call with unchanged file must be an instant no-op (Skipped=true).
	stats2, err := st.IndexTranscriptFile(ctx, TranscriptSource{
		FilePath:   txPath,
		SourceKind: "chief",
		SpaceID:    "sp-search",
	}, []string{allowedRoot})
	if err != nil || !stats2.Skipped || stats2.AddedTurns != 0 {
		t.Fatalf("IndexTranscriptFile unchanged expected Skipped=true, got %+v err=%v", stats2, err)
	}

	// Append 2 more turns (including Chinese phrasing) and verify incremental byte_offset indexing!
	f, err := os.OpenFile(txPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString(`{"role":"assistant","content":"Turn 6: all tests green"}` + "\n")
	_, _ = f.WriteString(`{"role":"user","content":"Turn 7: 请保留原有登录超时配置，不要改字段名"}` + "\n")
	_ = f.Close()

	stats3, err := st.IndexTranscriptFile(ctx, TranscriptSource{
		FilePath:   txPath,
		SourceKind: "chief",
		SpaceID:    "sp-search",
	}, []string{allowedRoot})
	if err != nil || stats3.AddedTurns != 2 || stats3.NewByteOffset <= stats1.NewByteOffset {
		t.Fatalf("IndexTranscriptFile incremental #3 = %+v err=%v", stats3, err)
	}

	// BM25 FTS5 search for "exponential backoff jitter" returns Turn 3/4 with ±2 context window!
	hits, err := st.SearchTranscript(ctx, "exponential backoff jitter", "sp-search", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("SearchTranscript FTS5 returned %+v err=%v", hits, err)
	}
	top := hits[0]
	if top.Match.TurnIndex != 3 && top.Match.TurnIndex != 4 {
		t.Fatalf("unexpected top hit turn_index=%d: %+v", top.Match.TurnIndex, top.Match)
	}
	// Verify ±2 context turns are attached (e.g., for turn 3 -> turns 1..5).
	if len(top.Context) != 5 {
		t.Fatalf("expected 5 context turns (±2 around turn %d), got %d: %+v", top.Match.TurnIndex, len(top.Context), top.Context)
	}
	if top.Context[0].TurnIndex != top.Match.TurnIndex-2 || top.Context[len(top.Context)-1].TurnIndex != top.Match.TurnIndex+2 {
		t.Fatalf("context window bounds wrong for turn %d: got [%d..%d]",
			top.Match.TurnIndex, top.Context[0].TurnIndex, top.Context[len(top.Context)-1].TurnIndex)
	}

	// Space filter isolates results cleanly.
	emptyHits, err := st.SearchTranscript(ctx, "exponential backoff jitter", "other-space", 5)
	if err != nil || len(emptyHits) != 0 {
		t.Fatalf("expected 0 hits for other-space, got %d err=%v", len(emptyHits), err)
	}

	// CJK query hits Turn 7 via fallback / FTS5 and returns trailing context window (turns 5..7).
	zhHits, err := st.SearchTranscript(ctx, "登录超时配置", "sp-search", 5)
	if err != nil || len(zhHits) != 1 || zhHits[0].Match.TurnIndex != 7 || len(zhHits[0].Context) != 3 {
		t.Fatalf("CJK SearchTranscript unexpected: %+v err=%v", zhHits, err)
	}
}

func TestWave1_WeightedConcurrencyAdmission(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, _ := st.CreateSpace(ctx, CreateSpaceParams{Slug: "wt-pool", Name: "Weight Pool"})
	it, _ := st.CreateItem(ctx, CreateItemParams{SpaceID: sp.ID, Title: "Weights", Status: ItemStatusWorking})

	// Cap weight = 4 (e.g., maxSlots=2 -> maxWeight=4).
	// Worker = 2, Reviewer = 1, Readonly = 1.
	w1, _ := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID: it.ID, SpaceID: sp.ID, Role: DispatchRoleWorker, Model: "m", ThoughtLevel: ThoughtLevelMedium, Mode: DispatchModeAuto, Goal: "w1", DoneWhen: "d",
	})
	ro1, _ := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID: it.ID, SpaceID: sp.ID, Role: DispatchRoleReadonly, Model: "m", ThoughtLevel: ThoughtLevelMedium, Mode: DispatchModePlan, Goal: "ro1", DoneWhen: "d",
	})
	rev1, _, err := st.CreateReviewDispatch(ctx, CreateReviewDispatchParams{
		ReviewOfID: w1.ID, Model: "m", ThoughtLevel: ThoughtLevelLow,
	})
	if err != nil {
		t.Fatalf("CreateReviewDispatch: %v", err)
	}
	w2, _ := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID: it.ID, SpaceID: sp.ID, Role: DispatchRoleWorker, Model: "m", ThoughtLevel: ThoughtLevelMedium, Mode: DispatchModeAuto, Goal: "w2", DoneWhen: "d",
	})
	ro2, _ := st.CreateDispatch(ctx, CreateDispatchParams{
		ItemID: it.ID, SpaceID: sp.ID, Role: DispatchRoleReadonly, Model: "m", ThoughtLevel: ThoughtLevelMedium, Mode: DispatchModePlan, Goal: "ro2", DoneWhen: "d",
	})

	const maxWeight = 4
	// Admit w1 (weight 2 -> used 2/4), ro1 (weight 1 -> used 3/4), rev1 (weight 1 -> used 4/4).
	for _, d := range []*Dispatch{w1, ro1, rev1} {
		ok, aErr := st.AcquireDispatchSlotWeight(ctx, d.ID, maxWeight)
		if aErr != nil || !ok {
			t.Fatalf("expected %s (%s) admitted, ok=%v err=%v", d.ID, d.Role, ok, aErr)
		}
	}
	if used, err := st.ActiveDispatchWeight(ctx); err != nil || used != 4 {
		t.Fatalf("ActiveDispatchWeight = %d (err=%v), want 4", used, err)
	}

	// Both w2 (weight 2) and ro2 (weight 1) are rejected while 4/4 used.
	if ok, _ := st.AcquireDispatchSlotWeight(ctx, w2.ID, maxWeight); ok {
		t.Fatalf("w2 should not fit when weight is 4/4")
	}
	if ok, _ := st.AcquireDispatchSlotWeight(ctx, ro2.ID, maxWeight); ok {
		t.Fatalf("ro2 should not fit when weight is 4/4")
	}

	// When w1 enters blocked_perm, it returns weight 2 (used drops to 2/4), allowing w2 (weight 2) immediately!
	if _, err := st.UpdateDispatchState(ctx, w1.ID, DispatchStateBlockedPerm); err != nil {
		t.Fatalf("UpdateDispatchState blocked_perm: %v", err)
	}
	if used, err := st.ActiveDispatchWeight(ctx); err != nil || used != 2 {
		t.Fatalf("ActiveDispatchWeight after w1 blocked_perm = %d (err=%v), want 2", used, err)
	}
	if ok, err := st.AcquireDispatchSlotWeight(ctx, w2.ID, maxWeight); err != nil || !ok {
		t.Fatalf("expected w2 admitted after w1 returned weight 2: ok=%v err=%v", ok, err)
	}
	if used, err := st.ActiveDispatchWeight(ctx); err != nil || used != 4 {
		t.Fatalf("ActiveDispatchWeight = %d (err=%v), want 4", used, err)
	}
	_ = fmt.Sprintf
}
