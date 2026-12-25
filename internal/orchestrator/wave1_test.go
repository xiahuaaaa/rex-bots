package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

type failingChiefDeliverer struct {
	mu          sync.Mutex
	failNext    int
	failErr     error
	delivered   []string
	inFlight    int32
	maxInFlight int32
}

func (f *failingChiefDeliverer) DeliverToChiefIfIdle(_ context.Context, text string) (bool, string, error) {
	cur := atomic.AddInt32(&f.inFlight, 1)
	for {
		prev := atomic.LoadInt32(&f.maxInFlight)
		if cur <= prev || atomic.CompareAndSwapInt32(&f.maxInFlight, prev, cur) {
			break
		}
	}
	defer atomic.AddInt32(&f.inFlight, -1)
	time.Sleep(15 * time.Millisecond)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return false, "err", f.failErr
	}
	f.delivered = append(f.delivered, text)
	return true, "ok", nil
}

type resetAwareQuotaProvider struct {
	mu           sync.Mutex
	status       QuotaStatus
	afterRefresh QuotaStatus
	forceCalls   int
}

func (r *resetAwareQuotaProvider) CheckQuota(_ context.Context) QuotaStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *resetAwareQuotaProvider) RecordRateLimit(cooldown time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.InCooldown = true
	r.status.CooldownEnd = time.Now().UTC().Add(cooldown)
}

func (r *resetAwareQuotaProvider) ForceRefresh(_ context.Context) QuotaStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forceCalls++
	r.status = r.afterRefresh
	return r.status
}

func TestWave1_LeaseInboxDeadLetterWatermarkAndStartupReclaim(t *testing.T) {
	ctx := context.Background()
	deliv := &failingChiefDeliverer{
		failNext: 3,
		failErr:  errors.New("pty disconnected"),
	}
	orch, _, st := newTestOrchestrator(t, &mockHarness{}, &mockRex{clientLive: true}, func(c *Config) {
		c.ChiefDeliverer = deliv
		c.ChiefInboxBatchWindow = -1 // immediate flush for deterministic tests
		c.ChiefInboxMaxWakeupsPerMin = 20
	})

	// 1. Enqueue 1 entry with default max_attempts=3; fail 3 times -> transitions to dead_letter!
	entry, err := st.EnqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
		IdempotencyKey: "wave1-dl-1",
		Summary:        "Important worker event",
	})
	if err != nil {
		t.Fatalf("EnqueueChiefInbox: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := orch.FlushChiefInbox(ctx); err == nil {
			t.Fatalf("expected failure on attempt %d", i+1)
		}
	}

	// SnapshotResult exposes DeadLetterCount=1; ChiefInboxDeadLetters lists it.
	snap, err := orch.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil || snap.DeadLetterCount != 1 {
		t.Fatalf("SnapshotGet DeadLetterCount = %d (err=%v), want 1", snap.DeadLetterCount, err)
	}
	dls, err := orch.ChiefInboxDeadLetters(ctx, ipc.ChiefInboxDeadLettersParams{Limit: 10})
	if err != nil || len(dls.Entries) != 1 || dls.Entries[0].ID != entry.ID {
		t.Fatalf("ChiefInboxDeadLetters = %+v err=%v", dls, err)
	}

	// 2. Requeue dead letter -> next FlushChiefInbox succeeds!
	rq, err := orch.ChiefInboxRequeue(ctx, ipc.ChiefInboxRequeueParams{ID: entry.ID})
	if err != nil || rq.Status != store.ChiefInboxPending {
		t.Fatalf("ChiefInboxRequeue = %+v err=%v", rq, err)
	}
	delivered, err := orch.FlushChiefInbox(ctx)
	if err != nil || delivered != 1 {
		t.Fatalf("FlushChiefInbox after requeue = (%d, %v), want (1, nil)", delivered, err)
	}

	// 3. Watermark advancement via IPC method expires old backlog and prevents wakeup.
	old1, _ := st.EnqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{Summary: "old backlog 1"})
	old2, _ := st.EnqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{Summary: "old backlog 2"})
	wmRes, err := orch.ChiefInboxWatermark(ctx, ipc.ChiefInboxWatermarkParams{Scope: store.GlobalScope})
	if err != nil || wmRes.StopWatermarkSeq < old2.Seq || wmRes.ExpiredCount != 2 {
		t.Fatalf("ChiefInboxWatermark = %+v err=%v", wmRes, err)
	}
	_ = old1
	if n, err := orch.FlushChiefInbox(ctx); err != nil || n != 0 {
		t.Fatalf("expected 0 delivered after watermark expired backlog, got (%d, %v)", n, err)
	}

	// 4. Simulate crashed daemon leaving an expired claimed lease -> ReconcileOnStartup reclaims & delivers.
	crashEntry, _ := st.EnqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{Summary: "survives crash"})
	_, err = st.ClaimPendingInbox(ctx, "dead-daemon-pid", time.Millisecond, 10)
	if err != nil {
		t.Fatalf("ClaimPendingInbox: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := orch.ReconcileOnStartup(ctx); err != nil {
		t.Fatalf("ReconcileOnStartup: %v", err)
	}
	nCrash, err := orch.FlushChiefInbox(ctx)
	if err != nil || nCrash != 1 {
		t.Fatalf("expected crashed lease reclaimed and delivered (1), got (%d, %v) for %s", nCrash, err, crashEntry.ID)
	}
}

func TestWave1_TransactionalOutboxCrossClientDismissalAndCursorSync(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)
	fakeChan := &fakeOutboundChannel{enabled: true}
	idleRex := &idleAwareMockRex{activeWithin: false} // away from desk -> L2 outbox rows

	orch, _, st := newTestOrchestrator(t, &mockHarness{}, nil, func(c *Config) {
		c.Rex = idleRex
		c.Channel = fakeChan
		c.ChannelRecipient = "self@example.com"
		c.IdleThreshold = 10 * time.Minute
	})
	subOutbox, _ := orch.Hub().Subscribe([]string{ipc.EventOutboxUpdated})
	defer subOutbox.Unsubscribe()

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "ob-sync", Name: "Outbox Sync", RepoPaths: []string{repo}})
	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Pending L2 alert"})

	// Move item into needs_you(code_review) so a non-immediate L2 outbox alert is persisted in SQLite.
	it, err := orch.ItemSetNeedsYou(ctx, ipc.ItemSetNeedsYouParams{
		ItemID:          it.ID,
		ExpectedVersion: it.Version,
		Kind:            store.NeedsYouCodeReview,
		Summary:         "Review ready for outbox test",
		Question:        "Approve or close?",
	})
	if err != nil {
		t.Fatalf("ItemSetNeedsYou: %v", err)
	}

	// SnapshotResult exposes OutboxSeq > 0; OutboxSince(0) returns the pending L2 entry.
	snap1, err := orch.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil || snap1.OutboxSeq == 0 {
		t.Fatalf("expected SnapshotGet OutboxSeq > 0, got %+v err=%v", snap1, err)
	}
	since1, err := orch.OutboxSince(ctx, ipc.OutboxSinceParams{SinceSeq: 0, Limit: 20})
	if err != nil || len(since1.Entries) != 1 || since1.Entries[0].Status != store.OutboxStatusPending || since1.Entries[0].Tier != store.OutboxTierL2 {
		t.Fatalf("OutboxSince(0) unexpected: %+v err=%v", since1, err)
	}
	cursorAfterEnqueue := since1.HeadSeq

	// Resolve item on desktop (ItemClose) BEFORE background FlushChannelOutbox runs ->
	// must atomically mark pending L2 outbox entry as dismissed AND broadcast EventOutboxUpdated!
	curIt, _ := st.GetItem(ctx, it.ID)
	if _, err := orch.ItemClose(ctx, ipc.ItemCloseParams{ItemID: curIt.ID, ExpectedVersion: curIt.Version}); err != nil {
		t.Fatalf("ItemClose: %v", err)
	}

	// Verify cursor sync since cursorAfterEnqueue delivers the dismissed transition.
	since2, err := orch.OutboxSince(ctx, ipc.OutboxSinceParams{SinceSeq: cursorAfterEnqueue, Limit: 20})
	if err != nil || len(since2.Entries) != 1 || since2.Entries[0].Status != store.OutboxStatusDismissed || since2.HeadSeq <= cursorAfterEnqueue {
		t.Fatalf("OutboxSince after close expected 1 dismissed entry, got %+v err=%v", since2, err)
	}

	// Verify background FlushChannelOutbox sends ZERO iMessages for the dismissed entry!
	sent, err := orch.FlushChannelOutbox(ctx)
	if err != nil || sent != 0 {
		t.Fatalf("FlushChannelOutbox should not send dismissed entry: sent=%d err=%v", sent, err)
	}
	fakeChan.mu.Lock()
	sentLen := len(fakeChan.sent)
	fakeChan.mu.Unlock()
	if sentLen != 0 {
		t.Fatalf("expected 0 external messages sent after cross-client dismissal, got %d", sentLen)
	}

	// Verify EventOutboxUpdated with dismissed action & latest outbox_seq was broadcast.
	sawDismissEvent := false
	deadline := time.After(300 * time.Millisecond)
drain:
	for {
		select {
		case ev := <-subOutbox.Events:
			var body struct {
				Action    string `json:"action"`
				OutboxSeq int64  `json:"outbox_seq"`
			}
			if json.Unmarshal(ev.Data, &body) == nil && body.Action == "dismissed" && body.OutboxSeq == since2.HeadSeq {
				sawDismissEvent = true
				break drain
			}
		case <-deadline:
			break drain
		}
	}
	if !sawDismissEvent {
		t.Fatalf("expected EventOutboxUpdated(dismissed, outbox_seq=%d) broadcast", since2.HeadSeq)
	}
}

func TestWave1_HistorySearchWhitelistedTranscripts(t *testing.T) {
	ctx := context.Background()
	orch, paths, _ := newTestOrchestrator(t, &mockHarness{}, &mockRex{clientLive: true}, nil)

	// Place a transcript.jsonl inside chief-home (whitelisted) AND another outside rex-bots home (forbidden).
	chiefTx := filepath.Join(paths.ChiefHome, "transcript.jsonl")
	lines := []string{
		`{"role":"user","content":"Turn 1: planning architecture"}`,
		`{"role":"assistant","content":"Turn 2: drafting options"}`,
		`{"role":"user","content":"Turn 3: always preserve exact wire protocol backward compatibility"}`,
		`{"role":"assistant","content":"Turn 4: acknowledged wire protocol constraint"}`,
		`{"role":"user","content":"Turn 5: ready to implement"}`,
	}
	if err := os.WriteFile(chiefTx, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write chief transcript: %v", err)
	}

	// Forbidden file outside paths.Home must never be indexed.
	outsideDir := filepath.Join(t.TempDir(), ".gemini", "brain")
	_ = os.MkdirAll(outsideDir, 0o700)
	_ = os.WriteFile(filepath.Join(outsideDir, "transcript.jsonl"), []byte(`{"role":"user","content":"FORBIDDEN_OUTSIDE_SECRET_TOKEN"}`+"\n"), 0o600)

	res, err := orch.HistorySearch(ctx, ipc.HistorySearchParams{
		Query: "wire protocol backward compatibility",
		Limit: 5,
	})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("HistorySearch failed: %+v err=%v", res, err)
	}
	if res.Hits[0].Match.TurnIndex != 3 || len(res.Hits[0].Context) != 5 {
		t.Fatalf("unexpected hit or ±2 context window: %+v", res.Hits[0])
	}

	// Searching for the forbidden secret outside whitelisted roots yields 0 hits.
	resSec, err := orch.HistorySearch(ctx, ipc.HistorySearchParams{Query: "FORBIDDEN_OUTSIDE_SECRET_TOKEN"})
	if err != nil || len(resSec.Hits) != 0 {
		t.Fatalf("forbidden outside file should never be indexed: %+v err=%v", resSec, err)
	}
}

func TestWave1_ResetAwareQuotaWatchdogAndWeightedConcurrency(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// Part A: Reset-aware quota watchdog resumes paused_low_quota auto-review & cron once ResetsAt passes.
	resetAt := time.Now().UTC().Add(-2 * time.Second) // reset boundary just crossed
	qp := &resetAwareQuotaProvider{
		status: QuotaStatus{
			Known:        true,
			RemainingPct: 10,
			ResetsAt:     resetAt,
		},
		afterRefresh: QuotaStatus{
			Known:        true,
			RemainingPct: 100,
			ResetsAt:     time.Now().UTC().Add(5 * time.Hour),
		},
	}

	var reviewerRuns atomic.Int32
	mh := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				reviewerRuns.Add(1)
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "Verified.\nVERDICT: pass"}, nil
			}
			if strings.Contains(s.spec.SystemAppend, "Read-only mode") {
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "cron ran after quota reset"}, nil
			}
			// Modify Go code (non-trivial) so auto-review is required.
			_ = os.WriteFile(filepath.Join(s.spec.CWD, "app.go"), []byte("package app\nfunc Feature() int { return 7 }\n"), 0o644)
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "implemented Feature"}, nil
		},
	}

	orch, _, st := newTestOrchestrator(t, mh, &mockRex{clientLive: true}, func(c *Config) {
		c.QuotaProvider = qp
		c.QuotaLowThresholdPct = 20
		c.MaxSlots = 2 // -> MaxWeight = 4
	})

	// SnapshotResult exposes QuotaResetsAt (RFC3339) and SlotWeightCap=4.
	snap, err := orch.SnapshotGet(ctx, ipc.SnapshotParams{})
	if err != nil || snap.QuotaResetsAt != resetAt.Format(time.RFC3339) || snap.SlotWeightCap != 4 {
		t.Fatalf("SnapshotGet unexpected quota/weight fields: resets=%q cap=%d err=%v", snap.QuotaResetsAt, snap.SlotWeightCap, err)
	}

	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "q-reset", Name: "Quota Reset", RepoPaths: []string{repo}})
	cj, _ := st.CreateCronJob(ctx, store.CreateCronJobParams{
		SpaceID:          sp.ID,
		Name:             "quota-cron",
		ScheduleExpr:     "@every 10m",
		DispatchSpecJSON: `{"role":"readonly","goal":"cron check","done_when":"done"}`,
		NextRunAt:        time.Now().UTC().Add(-time.Minute),
	})
	if n := orch.RunDueCronJobs(ctx); n != 0 {
		t.Fatalf("cron should pause under low quota, triggered=%d", n)
	}

	it, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Code needing review"})
	d, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   it.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "Implement Feature",
		DoneWhen: "Done",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: d.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait: %v", err)
	}
	if reviewerRuns.Load() != 0 {
		t.Fatalf("auto-reviewer should be paused while quota=10%%")
	}

	// Watchdog fires: sees now >= ResetsAt -> triggers ForceRefresh -> quota=100% -> resumes BOTH paused auto-review and paused cron!
	resumed := orch.CheckQuotaWatchdog(ctx)
	if resumed < 2 {
		t.Fatalf("CheckQuotaWatchdog resumed = %d, want >= 2 (auto-review + cron)", resumed)
	}
	qp.mu.Lock()
	fc := qp.forceCalls
	qp.mu.Unlock()
	if fc != 1 {
		t.Fatalf("expected ForceRefresh called once on reset crossing, got %d", fc)
	}

	// Wait for resumed auto-reviewer to run & pass.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if reviewerRuns.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if reviewerRuns.Load() != 1 {
		t.Fatalf("resumed auto-reviewer did not run: count=%d", reviewerRuns.Load())
	}
	cjAfter, _ := st.GetCronJob(ctx, cj.ID)
	if !strings.HasPrefix(cjAfter.LastStatus, "dispatched:") {
		t.Fatalf("paused cron did not resume: LastStatus=%q", cjAfter.LastStatus)
	}

	// Part B: Weighted admission in Orchestrator (MaxWeight=4: 1 worker(2) + 2 readonly(1+1) = 4 run concurrently!).
	gate := make(chan struct{})
	var running atomic.Int32
	threeUp := make(chan struct{})
	var once sync.Once
	mhW := &mockHarness{
		promptFn: func(pctx context.Context, s *mockSession, _ string) (harness.TurnResult, error) {
			if running.Add(1) == 3 {
				once.Do(func() { close(threeUp) })
			}
			defer running.Add(-1)
			select {
			case <-gate:
			case <-pctx.Done():
				return harness.TurnResult{}, pctx.Err()
			}
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "ok"}, nil
		},
	}
	orchW, _, _ := newTestOrchestrator(t, mhW, &mockRex{clientLive: true}, func(c *Config) {
		c.MaxSlots = 2 // MaxWeight = 4 (would block 3rd task under flat slots=2, succeeds under weight 2+1+1=4!)
	})
	spW, _ := orchW.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "w-adm", Name: "W", RepoPaths: []string{repo}})
	itW, _ := orchW.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: spW.ID, Title: "Weighted"})

	_, _ = orchW.DispatchStart(ctx, ipc.DispatchStartParams{ItemID: itW.ID, RepoPath: repo, Role: store.DispatchRoleWorker, NoReview: true, Goal: "w1", DoneWhen: "d"})
	_, _ = orchW.DispatchStart(ctx, ipc.DispatchStartParams{ItemID: itW.ID, RepoPath: repo, Role: store.DispatchRoleReadonly, Goal: "r1", DoneWhen: "d"})
	_, _ = orchW.DispatchStart(ctx, ipc.DispatchStartParams{ItemID: itW.ID, RepoPath: repo, Role: store.DispatchRoleReadonly, Goal: "r2", DoneWhen: "d"})

	select {
	case <-threeUp:
	case <-time.After(3 * time.Second):
		t.Fatalf("weighted admission did not run 1 worker + 2 readonly concurrently under MaxWeight=4")
	}
	snapW, _ := orchW.SnapshotGet(ctx, ipc.SnapshotParams{})
	if snapW.SlotWeightUsed != 4 || snapW.SlotWeightCap != 4 {
		t.Fatalf("expected SlotWeightUsed=4/4, got %d/%d", snapW.SlotWeightUsed, snapW.SlotWeightCap)
	}
	close(gate)
	_, _ = orchW.DispatchWait(ctx, ipc.DispatchWaitParams{ItemID: itW.ID, TimeoutMS: 3000})
}

func TestWave1_SessionSchedulerTrivialDocReviewSkipAndPrefixFreeze(t *testing.T) {
	ctx := context.Background()
	repo := initTempRepo(t)

	// 1. SessionScheduler: strict FIFO serialization within same sessionKey, parallel across distinct keys.
	sched := NewSessionScheduler(ctx)
	defer sched.Close()

	var (
		orderMu    sync.Mutex
		order      []int
		sameActive int32
		maxSame    int32
	)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			_ = sched.Do(ctx, "session-A", func(_ context.Context) error {
				cur := atomic.AddInt32(&sameActive, 1)
				if cur > atomic.LoadInt32(&maxSame) {
					atomic.StoreInt32(&maxSame, cur)
				}
				time.Sleep(5 * time.Millisecond)
				orderMu.Lock()
				order = append(order, idx)
				orderMu.Unlock()
				atomic.AddInt32(&sameActive, -1)
				return nil
			})
		}()
	}
	wg.Wait()
	if maxSame != 1 || len(order) != 6 {
		t.Fatalf("same sessionKey was not strictly serialized: maxSame=%d count=%d", maxSame, len(order))
	}

	// Distinct session keys run concurrently without blocking each other.
	enteredB := make(chan struct{})
	releaseA := make(chan struct{})
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		_ = sched.Do(ctx, "key-A", func(_ context.Context) error {
			<-releaseA
			return nil
		})
	}()
	go func() {
		_ = sched.Do(ctx, "key-B", func(_ context.Context) error {
			close(enteredB)
			return nil
		})
	}()
	select {
	case <-enteredB:
	case <-time.After(time.Second):
		t.Fatalf("distinct sessionKey key-B was head-of-line blocked by key-A")
	}
	close(releaseA)
	<-doneA

	// 2. Tiered review gate: small pure doc change (README.md, <=40 lines) skips heavy auto-reviewer -> review_skipped_trivial!
	var reviewerCalled atomic.Int32
	mhDoc := &mockHarness{
		promptFn: func(_ context.Context, s *mockSession, text string) (harness.TurnResult, error) {
			if strings.Contains(s.spec.SystemAppend, "Independent Verification Role") {
				reviewerCalled.Add(1)
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "VERDICT: pass"}, nil
			}
			if strings.Contains(text, "DOC_SMALL") {
				_ = os.WriteFile(filepath.Join(s.spec.CWD, "README.md"), []byte("# Guide\nSmall typo fix.\n"), 0o644)
				return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "updated README.md"}, nil
			}
			// Large doc change (>40 lines) MUST NOT skip auto-review!
			var big strings.Builder
			for i := 0; i < 45; i++ {
				big.WriteString(fmt.Sprintf("Line %d of large doc change.\n", i+1))
			}
			_ = os.WriteFile(filepath.Join(s.spec.CWD, "LARGE.md"), []byte(big.String()), 0o644)
			return harness.TurnResult{SessionID: s.id, StopReason: "end_turn", OutputText: "updated LARGE.md"}, nil
		},
	}

	orch, _, st := newTestOrchestrator(t, mhDoc, &mockRex{clientLive: true}, nil)
	sp, _ := orch.SpaceCreate(ctx, ipc.SpaceCreateParams{Slug: "tier-rev", Name: "Tiered Review", RepoPaths: []string{repo}})
	itSmall, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Small README tweak"})

	dSmall, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   itSmall.ID,
		RepoPath: repo,
		Role:     store.DispatchRoleWorker,
		Goal:     "DOC_SMALL: fix typo in README",
		DoneWhen: "README updated",
	})
	if err != nil {
		t.Fatalf("DispatchStart small doc: %v", err)
	}
	if _, err := orch.DispatchWait(ctx, ipc.DispatchWaitParams{DispatchID: dSmall.ID, TimeoutMS: 3000}); err != nil {
		t.Fatalf("DispatchWait small doc: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if reviewerCalled.Load() != 0 {
		t.Fatalf("small pure doc edit should skip heavy auto-review, got reviewerCalled=%d", reviewerCalled.Load())
	}
	progSmall, _ := orch.DispatchProgress(ctx, ipc.DispatchProgressParams{DispatchID: dSmall.ID, Limit: 50})
	sawTrivialSkip := false
	for _, ev := range progSmall.Events {
		if ev.Title == "review_skipped_trivial" {
			sawTrivialSkip = true
		}
	}
	if !sawTrivialSkip {
		t.Fatalf("expected review_skipped_trivial progress event, got %+v", progSmall.Events)
	}
	itSmallAfter, _ := st.GetItem(ctx, itSmall.ID)
	if itSmallAfter.Status != store.ItemStatusNeedsYou || itSmallAfter.DeliveryState != store.DeliveryStateReady {
		t.Fatalf("trivial doc item did not converge to needs_you/ready: %+v", itSmallAfter)
	}

	// >40-line doc change MUST trigger auto-reviewer!
	repo2 := initTempRepo(t)
	itLarge, _ := orch.ItemCreate(ctx, ipc.ItemCreateParams{SpaceID: sp.ID, Title: "Large doc rewrite"})
	if _, err := orch.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:   itLarge.ID,
		RepoPath: repo2,
		Role:     store.DispatchRoleWorker,
		Goal:     "DOC_LARGE: write 45 lines",
		DoneWhen: "LARGE.md written",
	}); err != nil {
		t.Fatalf("DispatchStart large doc: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if reviewerCalled.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if reviewerCalled.Load() != 1 {
		t.Fatalf(">40-line doc edit MUST still trigger auto-reviewer, got %d", reviewerCalled.Load())
	}

	// 3. Prefix-freeze byte-level stability audit for buildSystemAppend:
	// Two different dispatches (different IDs, different timestamps, and even after adding
	// new working_state entries) MUST share the exact same byte-for-byte static prefix up to
	// the dynamic working_state / Dispatch Metadata tail!
	dA := &store.Dispatch{ID: "dsp_aaaa1111", Role: store.DispatchRoleWorker, SpaceID: sp.ID}
	dB := &store.Dispatch{ID: "dsp_bbbb2222", Role: store.DispatchRoleWorker, SpaceID: sp.ID}

	sys1, err := orch.buildSystemAppend(ctx, sp, dA)
	if err != nil {
		t.Fatalf("buildSystemAppend dA: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	_, _ = orch.StateAdd(ctx, ipc.StateAddParams{
		Scope:   store.SpaceScope(sp.ID),
		Kind:    store.WorkingStateKindConstraint,
		Content: "Added later dynamic constraint",
	})
	sys2, err := orch.buildSystemAppend(ctx, sp, dB)
	if err != nil {
		t.Fatalf("buildSystemAppend dB: %v", err)
	}

	// Extract static prefix before the dynamic tail sections.
	cutStatic := func(s string) string {
		if idx := strings.Index(s, "\n## Active Working State Constraints"); idx >= 0 {
			return s[:idx]
		}
		if idx := strings.Index(s, "\n## Dispatch Metadata"); idx >= 0 {
			return s[:idx]
		}
		return s
	}
	prefix1 := cutStatic(sys1)
	prefix2 := cutStatic(sys2)
	if prefix1 == "" || prefix1 != prefix2 {
		t.Fatalf("buildSystemAppend static prefix drifted (KV cache busted!):\n--- prefix1 ---\n%s\n--- prefix2 ---\n%s", prefix1, prefix2)
	}
	if strings.Contains(prefix1, dA.ID) || strings.Contains(prefix2, dB.ID) {
		t.Fatalf("static prefix must NOT contain per-dispatch random ID:\n%s", prefix1)
	}
	if !strings.HasSuffix(strings.TrimSpace(sys1), "- Dispatch ID: "+dA.ID) || !strings.HasSuffix(strings.TrimSpace(sys2), "- Dispatch ID: "+dB.ID) {
		t.Fatalf("dispatch ID must be appended at the very end of SystemAppend:\nsys1=%s\nsys2=%s", sys1, sys2)
	}
}

type fakeMetaOutboundChannel struct {
	fakeOutboundChannel
	mu        sync.Mutex
	seenIDs   []string
	dismissID string
}

func (f *fakeMetaOutboundChannel) SendOutbox(_ context.Context, entry store.ChannelOutboxEntry) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seenIDs = append(f.seenIDs, entry.ID)
	if entry.ID == f.dismissID {
		return "", true, nil
	}
	f.sent = append(f.sent, entry.Recipient+"|"+entry.Body)
	return "meta-" + entry.ID, false, nil
}

func TestWave1_OutboundChannelWithMetaPassesOutboxIDAndSkipsDismissed(t *testing.T) {
	ctx := context.Background()
	ch := &fakeMetaOutboundChannel{
		fakeOutboundChannel: fakeOutboundChannel{enabled: true},
	}
	orch, _, st := newTestOrchestrator(t, &mockHarness{}, &mockRex{clientLive: false}, func(c *Config) {
		c.Channel = ch
		c.ChannelRecipient = "self@example.com"
	})

	e1, _, err := st.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
		Channel:   "imessage",
		Tier:      store.OutboxTierL2,
		Kind:      "permission",
		DedupeKey: "meta-dismiss-1",
		ItemID:    "it-m1",
		Body:      "[rex-bots] Will be dismissed in PreSendGuard",
	})
	if err != nil {
		t.Fatalf("EnqueueOutbox e1: %v", err)
	}
	e2, _, err := st.EnqueueOutbox(ctx, store.EnqueueOutboxParams{
		Channel:   "imessage",
		Tier:      store.OutboxTierL2,
		Kind:      "permission",
		DedupeKey: "meta-send-2",
		ItemID:    "it-m2",
		Body:      "[rex-bots] Should send normally",
	})
	if err != nil {
		t.Fatalf("EnqueueOutbox e2: %v", err)
	}

	// Simulate race where PreSendGuard catches dismissal of e1 right before transport.
	ch.mu.Lock()
	ch.dismissID = e1.ID
	ch.mu.Unlock()

	sent, err := orch.FlushChannelOutbox(ctx)
	if err != nil || sent != 1 {
		t.Fatalf("FlushChannelOutbox = (%d, %v), want (1, nil)", sent, err)
	}

	ch.mu.Lock()
	gotSeen := append([]string(nil), ch.seenIDs...)
	ch.mu.Unlock()
	if len(gotSeen) != 2 || gotSeen[0] != e1.ID || gotSeen[1] != e2.ID {
		t.Fatalf("SendOutbox did not receive exact outbox IDs: got %v, want [%s %s]", gotSeen, e1.ID, e2.ID)
	}

	// Dismissed e1 must NOT have retry attempts incremented or status flipped to sent/failed.
	var e1Status string
	var e1Attempts int
	if err := st.DB().QueryRowContext(ctx, `SELECT status, attempts FROM channel_outbox WHERE id = ?`, e1.ID).Scan(&e1Status, &e1Attempts); err != nil {
		t.Fatalf("query e1: %v", err)
	}
	if e1Status != string(store.OutboxStatusPending) || e1Attempts != 0 {
		t.Fatalf("dismissed e1 should remain untouched (no retry/sent): status=%q attempts=%d", e1Status, e1Attempts)
	}
	e2Status, err := st.GetOutboxStatus(ctx, e2.ID)
	if err != nil || e2Status != store.OutboxStatusSent {
		t.Fatalf("e2 expected sent, got %q err=%v", e2Status, err)
	}
}
