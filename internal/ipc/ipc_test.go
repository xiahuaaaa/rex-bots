package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/store"
)

func tempSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "rbipc-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})
	return filepath.Join(dir, "d.sock")
}

// mockBackend implements all 6 modular IPC service interfaces for full routing verification.
type mockBackend struct {
	mu           sync.Mutex
	calls        []string
	largePayload string
	waitBlockCh  chan struct{}
	waitEntered  chan struct{}
}

func (m *mockBackend) record(name string) {
	m.mu.Lock()
	m.calls = append(m.calls, name)
	m.mu.Unlock()
}

func (m *mockBackend) SnapshotGet(_ context.Context, p SnapshotParams) (*SnapshotResult, error) {
	m.record("snapshot.get")
	summary := "ok"
	if m.largePayload != "" {
		summary = m.largePayload
	}
	return &SnapshotResult{
		Spaces:            []store.Space{{ID: "sp_1", Slug: "auth", Name: "Auth", Objective: summary}},
		Items:             []store.Item{{ID: "it_1", SpaceID: "sp_1", Title: "T1", Status: store.ItemStatusNeedsYou}},
		ActiveSlots:       2,
		MaxSlots:          4,
		SlotWeightUsed:    3,
		SlotWeightCap:     8,
		DeadLetterCount:   1,
		OutboxSeq:         42,
		QuotaLow:          true,
		QuotaRemainingPct: 15,
		QuotaResetsAt:     "2026-12-25T12:00:00Z",
		QuotaMessage:      "Quota 15% (<20%): background paused",
		GeneratedAt:       time.Now().UTC(),
	}, nil
}

func (m *mockBackend) ItemDecide(_ context.Context, p ItemDecideParams) (*ItemDecideResult, error) {
	m.record("item.decide")
	if p.ItemID == "locked" {
		return nil, store.ErrReviewLocked
	}
	return &ItemDecideResult{
		Item: &store.Item{ID: p.ItemID, SeenActed: true, Status: store.ItemStatusWorking},
	}, nil
}

func (m *mockBackend) DispatchStepIn(_ context.Context, p DispatchStepInParams) (*DispatchStepInResult, error) {
	m.record("dispatch.step_in")
	return &DispatchStepInResult{
		DispatchID:     p.DispatchID,
		ConversationID: "conv-uuid-42",
		WorktreePath:   "/tmp/wt/dsp_1",
		State:          store.DispatchStateHandedToHuman,
	}, nil
}

func (m *mockBackend) DispatchHandBack(_ context.Context, p DispatchHandBackParams) (*DispatchHandBackResult, error) {
	m.record("dispatch.hand_back")
	return &DispatchHandBackResult{
		Dispatch:    &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateDone},
		DiffSummary: "1 file changed",
	}, nil
}

func (m *mockBackend) DispatchOpenLeaf(_ context.Context, p DispatchOpenLeafParams) (*DispatchOpenLeafResult, error) {
	m.record("dispatch.open_leaf")
	return &DispatchOpenLeafResult{
		Mode:       p.Mode,
		Verdict:    "approved",
		TargetPath: p.Path,
	}, nil
}

func (m *mockBackend) DispatchProgress(_ context.Context, p DispatchProgressParams) (*DispatchProgressResult, error) {
	m.record("dispatch.progress")
	if p.DispatchID == "missing" {
		return nil, store.ErrNotFound
	}
	return &DispatchProgressResult{
		Dispatch:  &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateRunning},
		StepCount: 3,
		DiffStat:  "2 files changed, 10 insertions(+)",
		Events: []DispatchProgressEvent{
			{
				Seq:        1,
				Timestamp:  time.Now().UTC(),
				DispatchID: p.DispatchID,
				Kind:       "tool_call",
				Title:      "read_file: main.go",
				Status:     "completed",
			},
		},
	}, nil
}

func (m *mockBackend) SpaceCreate(_ context.Context, p SpaceCreateParams) (*store.Space, error) {
	m.record("space.create")
	return &store.Space{ID: "sp_new", Slug: p.Slug, Name: p.Name, ContextRevision: 1, Status: store.SpaceStatusActive}, nil
}

func (m *mockBackend) SpaceList(_ context.Context, _ SpaceListParams) (*SpaceListResult, error) {
	m.record("space.list")
	return &SpaceListResult{Spaces: []store.Space{{ID: "sp_1", Slug: "auth"}}}, nil
}

func (m *mockBackend) SpaceContextWrite(_ context.Context, p SpaceContextWriteParams) (*SpaceContextWriteResult, error) {
	m.record("space.context_write")
	if p.ExpectedRevision == 999 {
		return nil, store.ErrVersionConflict
	}
	return &SpaceContextWriteResult{
		Space: &store.Space{ID: p.SpaceID, ContextRevision: p.ExpectedRevision + 1},
	}, nil
}

func (m *mockBackend) StateAdd(_ context.Context, p StateAddParams) (*store.WorkingState, error) {
	m.record("state.add")
	return &store.WorkingState{ID: "ws_1", Scope: p.Scope, Kind: p.Kind, Content: p.Content, Status: store.WorkingStateStatusActive}, nil
}

func (m *mockBackend) StateSupersede(_ context.Context, p StateSupersedeParams) (*store.WorkingState, error) {
	m.record("state.supersede")
	return &store.WorkingState{ID: "ws_2", SupersedesID: p.OldID, Content: p.Replacement.Content, Status: store.WorkingStateStatusActive}, nil
}

func (m *mockBackend) StateDone(_ context.Context, _ StateDoneParams) (*OKResult, error) {
	m.record("state.done")
	return &OKResult{OK: true}, nil
}

func (m *mockBackend) StateList(_ context.Context, _ StateListParams) (*StateListResult, error) {
	m.record("state.list")
	return &StateListResult{Entries: []store.WorkingState{{ID: "ws_1"}}}, nil
}

func (m *mockBackend) ItemCreate(_ context.Context, p ItemCreateParams) (*store.Item, error) {
	m.record("item.create")
	return &store.Item{ID: "it_new", SpaceID: p.SpaceID, Title: p.Title, Status: store.ItemStatusPlanned, Version: 1}, nil
}

func (m *mockBackend) ItemSetNeedsYou(_ context.Context, p ItemSetNeedsYouParams) (*store.Item, error) {
	m.record("item.set_needs_you")
	return &store.Item{ID: p.ItemID, Status: store.ItemStatusNeedsYou, NeedsYouKind: p.Kind, Version: p.ExpectedVersion + 1}, nil
}

func (m *mockBackend) ItemClose(_ context.Context, p ItemCloseParams) (*store.Item, error) {
	m.record("item.close")
	if p.ItemID == "locked" {
		return nil, store.ErrReviewLocked
	}
	return &store.Item{ID: p.ItemID, Status: store.ItemStatusDone, Version: p.ExpectedVersion + 1}, nil
}

func (m *mockBackend) ItemList(_ context.Context, _ ItemListParams) (*ItemListResult, error) {
	m.record("item.list")
	return &ItemListResult{Items: []store.Item{{ID: "it_1"}}}, nil
}

func (m *mockBackend) DispatchStart(_ context.Context, p DispatchStartParams) (*store.Dispatch, error) {
	m.record("dispatch.start")
	return &store.Dispatch{
		ID:              "dsp_1",
		ItemID:          p.ItemID,
		Role:            p.Role,
		WorkspaceMode:   p.WorkspaceMode,
		VerbatimRequest: p.VerbatimRequest,
		State:           store.DispatchStateRunning,
	}, nil
}

func (m *mockBackend) DispatchReview(_ context.Context, p DispatchReviewParams) (*DispatchReviewResult, error) {
	m.record("dispatch.review")
	return &DispatchReviewResult{
		Dispatch: &store.Dispatch{ID: "dsp_rev1", Role: store.DispatchRoleReviewer, ReviewOfID: p.OfDispatchID},
		Item:     &store.Item{ID: "it_1", Status: store.ItemStatusReviewing, ReviewLocked: true},
	}, nil
}

func (m *mockBackend) DispatchClaimVerdict(_ context.Context, p DispatchClaimVerdictParams) (*DispatchClaimVerdictResult, error) {
	m.record("dispatch.claim_verdict")
	return &DispatchClaimVerdictResult{
		Dispatch: &store.Dispatch{ID: p.ReviewDispatchID, Verdict: store.DispatchVerdictPass, State: store.DispatchStateDone},
		Item:     &store.Item{ID: "it_1", ReviewLocked: false},
	}, nil
}

func (m *mockBackend) DispatchRework(_ context.Context, p DispatchReworkParams) (*store.Dispatch, error) {
	m.record("dispatch.rework")
	return &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateRunning}, nil
}

func (m *mockBackend) DispatchStatus(_ context.Context, _ DispatchStatusParams) (*DispatchStatusResult, error) {
	m.record("dispatch.status")
	return &DispatchStatusResult{Dispatches: []store.Dispatch{{ID: "dsp_1", State: store.DispatchStateRunning}}}, nil
}

func (m *mockBackend) DispatchWait(ctx context.Context, _ DispatchWaitParams) (*DispatchStatusResult, error) {
	m.record("dispatch.wait")
	if m.waitEntered != nil {
		select {
		case m.waitEntered <- struct{}{}:
		default:
		}
	}
	if m.waitBlockCh != nil {
		select {
		case <-m.waitBlockCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &DispatchStatusResult{Dispatches: []store.Dispatch{{ID: "dsp_1", State: store.DispatchStateDone}}}, nil
}

func (m *mockBackend) ChiefPrompt(_ context.Context, p ChiefPromptParams) (*ChiefPromptResult, error) {
	m.record("chief.prompt")
	return &ChiefPromptResult{SessionID: "chief-1", StopReason: "end_turn", OutputText: "echo: " + p.Text}, nil
}

func (m *mockBackend) ChiefStream(_ context.Context, _ ChiefStreamParams) (*ChiefStreamResult, error) {
	m.record("chief.stream")
	// Return empty SubscriptionID so Server binds EventChiefStream automatically.
	return &ChiefStreamResult{}, nil
}

func (m *mockBackend) ItemMerge(_ context.Context, p ItemMergeParams) (*ItemMergeResult, error) {
	m.record("item.merge")
	return &ItemMergeResult{Item: &store.Item{ID: p.ItemID, Status: store.ItemStatusDone, DeliveryState: store.DeliveryStateMerged}, DispatchID: p.DispatchID, MergeCommit: "abc1234", CleanedUp: true}, nil
}

func (m *mockBackend) ItemCreatePR(_ context.Context, p ItemCreatePRParams) (*ItemCreatePRResult, error) {
	m.record("item.create_pr")
	return &ItemCreatePRResult{Item: &store.Item{ID: p.ItemID, DeliveryState: store.DeliveryStatePROpened, PRURL: "https://github.com/org/repo/pull/1"}, DispatchID: p.DispatchID, PRURL: "https://github.com/org/repo/pull/1"}, nil
}

func (m *mockBackend) ChiefInboxList(_ context.Context, _ ChiefInboxListParams) (*ChiefInboxListResult, error) {
	m.record("chief_inbox.list")
	return &ChiefInboxListResult{Entries: []store.ChiefInboxEntry{{ID: "cinb_1", Kind: "dispatch_done"}}}, nil
}

func (m *mockBackend) ChiefInboxAck(_ context.Context, _ ChiefInboxAckParams) (*OKResult, error) {
	m.record("chief_inbox.ack")
	return &OKResult{OK: true}, nil
}

func (m *mockBackend) ChiefInboxWatermark(_ context.Context, p ChiefInboxWatermarkParams) (*ChiefInboxWatermarkResult, error) {
	m.record("chief_inbox.watermark")
	scope := p.Scope
	if scope == "" {
		scope = store.GlobalScope
	}
	return &ChiefInboxWatermarkResult{
		Scope:            scope,
		StopWatermarkSeq: p.UpToSeq,
		ExpiredCount:     2,
		UpdatedAt:        time.Now().UTC(),
	}, nil
}

func (m *mockBackend) ChiefInboxDeadLetters(_ context.Context, _ ChiefInboxDeadLettersParams) (*ChiefInboxListResult, error) {
	m.record("chief_inbox.dead_letters")
	return &ChiefInboxListResult{Entries: []store.ChiefInboxEntry{{ID: "cinb_dl1", Status: store.ChiefInboxDeadLetter, LastError: "boom"}}}, nil
}

func (m *mockBackend) ChiefInboxRequeue(_ context.Context, p ChiefInboxRequeueParams) (*store.ChiefInboxEntry, error) {
	m.record("chief_inbox.requeue")
	return &store.ChiefInboxEntry{ID: p.ID, Status: store.ChiefInboxPending}, nil
}

func (m *mockBackend) OutboxSince(_ context.Context, p OutboxSinceParams) (*OutboxSinceResult, error) {
	m.record("outbox.since")
	return &OutboxSinceResult{
		Entries: []store.ChannelOutboxEntry{{Seq: p.SinceSeq + 1, ID: "outb_1", Tier: store.OutboxTierL2, Status: store.OutboxStatusDismissed}},
		HeadSeq: p.SinceSeq + 1,
	}, nil
}

func (m *mockBackend) HistorySearch(_ context.Context, p HistorySearchParams) (*HistorySearchResult, error) {
	m.record("history.search")
	return &HistorySearchResult{
		Query: p.Query,
		Hits: []store.TranscriptSearchHit{{
			Score: 1.5,
			Match: store.TranscriptTurn{TurnIndex: 3, Role: "user", Content: p.Query},
		}},
	}, nil
}

func (m *mockBackend) WatchAdd(_ context.Context, p WatchAddParams) (*store.ExternalWatch, error) {
	m.record("watch.add")
	return &store.ExternalWatch{ID: "wtch_1", SpaceID: p.SpaceID, Kind: p.Kind, ExternalRef: p.ExternalRef, Status: store.WatchStatusActive}, nil
}

func (m *mockBackend) WatchList(_ context.Context, _ WatchListParams) (*WatchListResult, error) {
	m.record("watch.list")
	return &WatchListResult{Watches: []store.ExternalWatch{{ID: "wtch_1", Kind: store.WatchKindStitchLoop}}}, nil
}

func (m *mockBackend) WatchRemove(_ context.Context, _ WatchRemoveParams) (*OKResult, error) {
	m.record("watch.remove")
	return &OKResult{OK: true}, nil
}

func (m *mockBackend) WatchPoll(_ context.Context, _ WatchPollParams) (*WatchPollResult, error) {
	m.record("watch.poll")
	return &WatchPollResult{Polled: 1, Changed: 1}, nil
}

func (m *mockBackend) PolicyRuleList(_ context.Context, _ PolicyRuleListParams) (*PolicyRuleListResult, error) {
	m.record("policy.rule_list")
	return &PolicyRuleListResult{Rules: []store.PermissionRule{{ID: "prul_1", Signature: "command:cmd_segment:npm:ci"}}}, nil
}

func (m *mockBackend) PolicyRuleRevoke(_ context.Context, _ PolicyRuleRevokeParams) (*OKResult, error) {
	m.record("policy.rule_revoke")
	return &OKResult{OK: true}, nil
}

func (m *mockBackend) SpaceSetPolicy(_ context.Context, p SpaceSetPolicyParams) (*store.Space, error) {
	m.record("space.set_policy")
	return &store.Space{ID: p.SpaceID, PermissionPolicy: p.PermissionPolicy}, nil
}

func (m *mockBackend) CronAdd(_ context.Context, p CronAddParams) (*store.CronJob, error) {
	m.record("cron.add")
	return &store.CronJob{ID: "cron_1", SpaceID: p.SpaceID, Name: p.Name, ScheduleExpr: p.ScheduleExpr, Enabled: true}, nil
}

func (m *mockBackend) CronList(_ context.Context, _ CronListParams) (*CronListResult, error) {
	m.record("cron.list")
	return &CronListResult{Jobs: []store.CronJob{{ID: "cron_1", Name: "nightly"}}}, nil
}

func (m *mockBackend) CronToggle(_ context.Context, p CronToggleParams) (*store.CronJob, error) {
	m.record("cron.toggle")
	return &store.CronJob{ID: "cron_1", Name: p.IDOrName, Enabled: p.Enabled}, nil
}

func (m *mockBackend) CronRunNow(_ context.Context, _ CronRunNowParams) (*CronRunNowResult, error) {
	m.record("cron.run_now")
	return &CronRunNowResult{Triggered: false, Reason: "precheck skipped"}, nil
}

func (m *mockBackend) ChannelStatus(_ context.Context, _ ChannelStatusParams) (*ChannelStatusResult, error) {
	m.record("channel.status")
	return &ChannelStatusResult{Channels: []ChannelStatusEntry{{Channel: "imessage", Enabled: true, Healthy: true}}}, nil
}

func (m *mockBackend) ChannelTest(_ context.Context, p ChannelTestParams) (*ChannelTestResult, error) {
	m.record("channel.test")
	return &ChannelTestResult{OK: true, DryRun: p.DryRun, Detail: "ok"}, nil
}

func TestServerSocketPermissionsPathValidationAndStaleCleanup(t *testing.T) {
	ctx := context.Background()

	// Path >= 95 bytes must be rejected.
	tooLong := "/" + strings.Repeat("a", 94)
	if _, err := NewServer(tooLong, Service{}, nil); !errors.Is(err, config.ErrSocketPathTooLong) {
		t.Fatalf("NewServer(95B) err = %v, want ErrSocketPathTooLong", err)
	}

	sock := tempSocketPath(t)
	srv, err := NewServer(sock, Service{}, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Verify 0600 socket permission and 0700 parent directory permission.
	sockInfo, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if sockInfo.Mode().Perm() != config.FilePerm {
		t.Fatalf("socket perm = %o, want %o", sockInfo.Mode().Perm(), config.FilePerm)
	}
	dirInfo, err := os.Stat(filepath.Dir(sock))
	if err != nil {
		t.Fatalf("stat socket dir: %v", err)
	}
	if dirInfo.Mode().Perm() != config.DirPerm {
		t.Fatalf("socket dir perm = %o, want %o", dirInfo.Mode().Perm(), config.DirPerm)
	}

	// Second server attempting to bind live socket must receive ErrSocketInUse,
	// and calling Shutdown() on that unstarted server MUST NOT unlink the live server's socket!
	srv2, err := NewServer(sock, Service{}, nil)
	if err != nil {
		t.Fatalf("NewServer2: %v", err)
	}
	if err := srv2.Start(ctx); !errors.Is(err, ErrSocketInUse) {
		t.Fatalf("second Start on live socket err = %v, want ErrSocketInUse", err)
	}
	shutCtx2, cancel2 := context.WithTimeout(ctx, time.Second)
	defer cancel2()
	if err := srv2.Shutdown(shutCtx2); err != nil {
		t.Fatalf("Shutdown on failed srv2: %v", err)
	}
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("srv2.Shutdown deleted live server's socket: %v", err)
	}
	// Confirm original live server still accepts connections cleanly.
	probeCli, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("live server unreachable after srv2.Shutdown: %v", err)
	}
	_ = probeCli.Close()

	// Graceful shutdown removes the socket file.
	shutCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still exists after Shutdown: %v", err)
	}

	// Stale socket left by a crashed process should be cleaned up automatically on Start.
	staleLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	// Detach file descriptor without removing the socket file on disk:
	// SetUnlinkOnClose(false) ensures the dead socket inode remains.
	staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = staleLn.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("expected stale socket inode to exist: %v", err)
	}

	srv3, err := NewServer(sock, Service{}, nil)
	if err != nil {
		t.Fatalf("NewServer3: %v", err)
	}
	if err := srv3.Start(ctx); err != nil {
		t.Fatalf("Start over stale socket failed: %v", err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv3.Shutdown(c)
	}()
}

func TestAllRoutesRawMessageIDsErrorsAndLargePayload(t *testing.T) {
	ctx := context.Background()
	sock := tempSocketPath(t)
	mock := &mockBackend{}

	// Mount everything except Chief first to verify Phase 0 L3 NotImplemented behavior.
	srv, err := NewServer(sock, Service{
		Dashboard:  mock,
		Delivery:   mock,
		ChiefInbox: mock,
		Outbox:     mock,
		History:    mock,
		Spaces:     mock,
		State:      mock,
		Items:      mock,
		Dispatches: mock,
		Watches:    mock,
		Policy:     mock,
		Cron:       mock,
		Channels:   mock,
		Chief:      nil,
	}, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()

	cli, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	// Verify raw string ID preservation (e.g. `"jetski-acp-front:2"`) and numeric ID.
	rawStrID := json.RawMessage(`"jetski-acp-front:2"`)
	respStr, err := cli.CallRaw(ctx, rawStrID, MethodSnapshotGet, SnapshotParams{})
	if err != nil || respStr.Error != nil {
		t.Fatalf("CallRaw(string id) err=%v rpcErr=%v", err, respStr.Error)
	}
	if string(respStr.ID) != string(rawStrID) {
		t.Fatalf("string ID echoed as %s, want %s", string(respStr.ID), string(rawStrID))
	}

	rawNumID := json.RawMessage(`42`)
	respNum, err := cli.CallRaw(ctx, rawNumID, MethodSpaceList, SpaceListParams{})
	if err != nil || respNum.Error != nil {
		t.Fatalf("CallRaw(num id) err=%v rpcErr=%v", err, respNum.Error)
	}
	if string(respNum.ID) != `42` {
		t.Fatalf("num ID echoed as %s, want 42", string(respNum.ID))
	}

	// Verify L3 reserved methods return CodeNotImplemented when Chief is nil.
	if _, err := cli.ChiefPrompt(ctx, ChiefPromptParams{Text: "hi"}); !IsCode(err, CodeNotImplemented) {
		t.Fatalf("ChiefPrompt with nil Chief err = %v, want CodeNotImplemented", err)
	}
	if _, err := cli.ChiefStream(ctx, ChiefStreamParams{}); !IsCode(err, CodeNotImplemented) {
		t.Fatalf("ChiefStream with nil Chief err = %v, want CodeNotImplemented", err)
	}

	// Verify domain error code mapping.
	if _, err := cli.ItemClose(ctx, ItemCloseParams{ItemID: "locked", ExpectedVersion: 1}); !IsCode(err, CodeReviewLocked) {
		t.Fatalf("ItemClose(locked) err = %v, want CodeReviewLocked", err)
	}
	if _, err := cli.SpaceContextWrite(ctx, SpaceContextWriteParams{SpaceID: "sp_1", ExpectedRevision: 999}); !IsCode(err, CodeConflict) {
		t.Fatalf("SpaceContextWrite(stale) err = %v, want CodeConflict", err)
	}
	if err := cli.Call(ctx, "no.such.method", nil, nil); !IsCode(err, CodeMethodNotFound) {
		t.Fatalf("unknown method err = %v, want CodeMethodNotFound", err)
	}

	// Exercise all §3.4 and chief-ctl 8-group RPC routes via typed client methods.
	if snap, err := cli.SnapshotGet(ctx, SnapshotParams{}); err != nil || len(snap.Spaces) != 1 || snap.MaxSlots != 4 {
		t.Fatalf("SnapshotGet failed: %+v err=%v", snap, err)
	}
	if dec, err := cli.ItemDecide(ctx, ItemDecideParams{ItemID: "it_1", Action: "approve"}); err != nil || !dec.Item.SeenActed {
		t.Fatalf("ItemDecide failed: %+v err=%v", dec, err)
	}
	if step, err := cli.DispatchStepIn(ctx, "dsp_1"); err != nil || step.ConversationID != "conv-uuid-42" {
		t.Fatalf("DispatchStepIn failed: %+v err=%v", step, err)
	}
	if hb, err := cli.DispatchHandBack(ctx, DispatchHandBackParams{DispatchID: "dsp_1"}); err != nil || hb.DiffSummary != "1 file changed" {
		t.Fatalf("DispatchHandBack failed: %+v err=%v", hb, err)
	}
	if lf, err := cli.DispatchOpenLeaf(ctx, DispatchOpenLeafParams{Mode: "review", Path: "/tmp/p"}); err != nil || lf.Verdict != "approved" {
		t.Fatalf("DispatchOpenLeaf failed: %+v err=%v", lf, err)
	}
	if dp, err := cli.DispatchProgress(ctx, DispatchProgressParams{DispatchID: "dsp_1", Limit: 50}); err != nil || dp.StepCount != 3 || len(dp.Events) != 1 || dp.Events[0].Kind != "tool_call" {
		t.Fatalf("DispatchProgress failed: %+v err=%v", dp, err)
	}
	if _, err := cli.DispatchProgress(ctx, DispatchProgressParams{DispatchID: "missing"}); !IsCode(err, CodeNotFound) {
		t.Fatalf("DispatchProgress(missing) err = %v, want CodeNotFound", err)
	}
	if sp, err := cli.SpaceCreate(ctx, SpaceCreateParams{Slug: "s1", Name: "S1"}); err != nil || sp.Slug != "s1" {
		t.Fatalf("SpaceCreate failed: %+v err=%v", sp, err)
	}
	if sl, err := cli.SpaceList(ctx, SpaceListParams{}); err != nil || len(sl.Spaces) != 1 {
		t.Fatalf("SpaceList failed: %+v err=%v", sl, err)
	}
	if cw, err := cli.SpaceContextWrite(ctx, SpaceContextWriteParams{SpaceID: "sp_1", ExpectedRevision: 1, Content: "# ctx"}); err != nil || cw.Space.ContextRevision != 2 {
		t.Fatalf("SpaceContextWrite failed: %+v err=%v", cw, err)
	}
	if ws, err := cli.StateAdd(ctx, StateAddParams{Scope: store.GlobalScope, Kind: store.WorkingStateKindConstraint, Content: "c1"}); err != nil || ws.ID != "ws_1" {
		t.Fatalf("StateAdd failed: %+v err=%v", ws, err)
	}
	if ws2, err := cli.StateSupersede(ctx, StateSupersedeParams{OldID: "ws_1", Replacement: StateAddParams{Content: "c2"}}); err != nil || ws2.SupersedesID != "ws_1" {
		t.Fatalf("StateSupersede failed: %+v err=%v", ws2, err)
	}
	if err := cli.StateDone(ctx, "ws_2"); err != nil {
		t.Fatalf("StateDone failed: %v", err)
	}
	if wl, err := cli.StateList(ctx, StateListParams{}); err != nil || len(wl.Entries) != 1 {
		t.Fatalf("StateList failed: %+v err=%v", wl, err)
	}
	if it, err := cli.ItemCreate(ctx, ItemCreateParams{SpaceID: "sp_1", Title: "New"}); err != nil || it.ID != "it_new" {
		t.Fatalf("ItemCreate failed: %+v err=%v", it, err)
	}
	if itNY, err := cli.ItemSetNeedsYou(ctx, ItemSetNeedsYouParams{ItemID: "it_1", ExpectedVersion: 1, Kind: store.NeedsYouQuestion}); err != nil || itNY.Status != store.ItemStatusNeedsYou {
		t.Fatalf("ItemSetNeedsYou failed: %+v err=%v", itNY, err)
	}
	if itDone, err := cli.ItemClose(ctx, ItemCloseParams{ItemID: "it_1", ExpectedVersion: 2}); err != nil || itDone.Status != store.ItemStatusDone {
		t.Fatalf("ItemClose failed: %+v err=%v", itDone, err)
	}
	if il, err := cli.ItemList(ctx, ItemListParams{}); err != nil || len(il.Items) != 1 {
		t.Fatalf("ItemList failed: %+v err=%v", il, err)
	}
	if ds, err := cli.DispatchStart(ctx, DispatchStartParams{ItemID: "it_1", Role: store.DispatchRoleWorker, Goal: "g", DoneWhen: "d"}); err != nil || ds.ID != "dsp_1" {
		t.Fatalf("DispatchStart failed: %+v err=%v", ds, err)
	}
	if dr, err := cli.DispatchReview(ctx, DispatchReviewParams{OfDispatchID: "dsp_1"}); err != nil || !dr.Item.ReviewLocked {
		t.Fatalf("DispatchReview failed: %+v err=%v", dr, err)
	}
	if cv, err := cli.DispatchClaimVerdict(ctx, DispatchClaimVerdictParams{ReviewDispatchID: "dsp_rev1", Verdict: store.DispatchVerdictPass}); err != nil || cv.Item.ReviewLocked {
		t.Fatalf("DispatchClaimVerdict failed: %+v err=%v", cv, err)
	}
	if rw, err := cli.DispatchRework(ctx, DispatchReworkParams{DispatchID: "dsp_1", Feedback: "fix"}); err != nil || rw.ID != "dsp_1" {
		t.Fatalf("DispatchRework failed: %+v err=%v", rw, err)
	}
	if stRes, err := cli.DispatchStatus(ctx, DispatchStatusParams{ItemID: "it_1"}); err != nil || len(stRes.Dispatches) != 1 {
		t.Fatalf("DispatchStatus failed: %+v err=%v", stRes, err)
	}
	if wtRes, err := cli.DispatchWait(ctx, DispatchWaitParams{ItemID: "it_1"}); err != nil || wtRes.Dispatches[0].State != store.DispatchStateDone {
		t.Fatalf("DispatchWait failed: %+v err=%v", wtRes, err)
	}
	if mr, err := cli.ItemMerge(ctx, ItemMergeParams{ItemID: "it_1", DispatchID: "dsp_1"}); err != nil || mr.MergeCommit != "abc1234" {
		t.Fatalf("ItemMerge failed: %+v err=%v", mr, err)
	}
	if pr, err := cli.ItemCreatePR(ctx, ItemCreatePRParams{ItemID: "it_1", DispatchID: "dsp_1"}); err != nil || pr.PRURL == "" {
		t.Fatalf("ItemCreatePR failed: %+v err=%v", pr, err)
	}
	if ci, err := cli.ChiefInboxList(ctx, ChiefInboxListParams{}); err != nil || len(ci.Entries) != 1 {
		t.Fatalf("ChiefInboxList failed: %+v err=%v", ci, err)
	}
	if err := cli.ChiefInboxAck(ctx, "cinb_1"); err != nil {
		t.Fatalf("ChiefInboxAck failed: %v", err)
	}
	if w, err := cli.WatchAdd(ctx, WatchAddParams{SpaceID: "sp_1", Kind: store.WatchKindStitchLoop, ExternalRef: "slxp-1"}); err != nil || w.ID != "wtch_1" {
		t.Fatalf("WatchAdd failed: %+v err=%v", w, err)
	}
	if wl, err := cli.WatchList(ctx, WatchListParams{}); err != nil || len(wl.Watches) != 1 {
		t.Fatalf("WatchList failed: %+v err=%v", wl, err)
	}
	if wp, err := cli.WatchPoll(ctx, WatchPollParams{}); err != nil || wp.Changed != 1 {
		t.Fatalf("WatchPoll failed: %+v err=%v", wp, err)
	}
	if err := cli.WatchRemove(ctx, "wtch_1"); err != nil {
		t.Fatalf("WatchRemove failed: %v", err)
	}
	if prl, err := cli.PolicyRuleList(ctx, PolicyRuleListParams{}); err != nil || len(prl.Rules) != 1 {
		t.Fatalf("PolicyRuleList failed: %+v err=%v", prl, err)
	}
	if err := cli.PolicyRuleRevoke(ctx, "prul_1"); err != nil {
		t.Fatalf("PolicyRuleRevoke failed: %v", err)
	}
	if spPol, err := cli.SpaceSetPolicy(ctx, SpaceSetPolicyParams{SpaceID: "sp_1", PermissionPolicy: store.SpacePolicyTrusted}); err != nil || spPol.PermissionPolicy != store.SpacePolicyTrusted {
		t.Fatalf("SpaceSetPolicy failed: %+v err=%v", spPol, err)
	}
	if cj, err := cli.CronAdd(ctx, CronAddParams{SpaceID: "sp_1", Name: "nightly", ScheduleExpr: "@every 10m", DispatchSpecJSON: "{}"}); err != nil || cj.ID != "cron_1" {
		t.Fatalf("CronAdd failed: %+v err=%v", cj, err)
	}
	if cl, err := cli.CronList(ctx, CronListParams{}); err != nil || len(cl.Jobs) != 1 {
		t.Fatalf("CronList failed: %+v err=%v", cl, err)
	}
	if ct, err := cli.CronToggle(ctx, CronToggleParams{IDOrName: "nightly", Enabled: false}); err != nil || ct.Enabled {
		t.Fatalf("CronToggle failed: %+v err=%v", ct, err)
	}
	if cr, err := cli.CronRunNow(ctx, "nightly"); err != nil || cr.Triggered {
		t.Fatalf("CronRunNow failed: %+v err=%v", cr, err)
	}
	if cs, err := cli.ChannelStatus(ctx, ChannelStatusParams{}); err != nil || len(cs.Channels) != 1 {
		t.Fatalf("ChannelStatus failed: %+v err=%v", cs, err)
	}
	if ct, err := cli.ChannelTest(ctx, ChannelTestParams{Channel: "imessage", DryRun: true}); err != nil || !ct.OK || !ct.DryRun {
		t.Fatalf("ChannelTest failed: %+v err=%v", ct, err)
	}

	// Verify >160KB single-line NDJSON payload passes cleanly without 64KB truncation.
	mock.largePayload = strings.Repeat("X", 180*1024)
	largeSnap, err := cli.SnapshotGet(ctx, SnapshotParams{})
	if err != nil || len(largeSnap.Spaces[0].Objective) != 180*1024 {
		t.Fatalf("large payload snapshot failed: err=%v len=%d", err, len(largeSnap.Spaces[0].Objective))
	}

	// Verify malformed JSON returns CodeParseError over raw connection without crashing server.
	rawConn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer func() { _ = rawConn.Close() }()
	_, _ = rawConn.Write([]byte("{not valid json\n"))
	line, err := bufio.NewReader(rawConn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read parse error response: %v", err)
	}
	var parseResp Response
	if err := json.Unmarshal(line, &parseResp); err != nil || parseResp.Error == nil || parseResp.Error.Code != CodeParseError {
		t.Fatalf("expected CodeParseError, got %s (err=%v)", string(line), err)
	}
}

func TestMultiClientEventBroadcastDisconnectCleanupAndChiefStream(t *testing.T) {
	ctx := context.Background()
	sock := tempSocketPath(t)
	mock := &mockBackend{}

	srv, err := NewServer(sock, Service{
		Dashboard: mock,
		Chief:     mock,
	}, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()

	cAll, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial cAll: %v", err)
	}
	defer func() { _ = cAll.Close() }()

	cItem, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial cItem: %v", err)
	}

	cChief, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial cChief: %v", err)
	}

	subAll, err := cAll.SubscribeEvents(ctx)
	if err != nil || subAll.SubscriptionID == "" {
		t.Fatalf("cAll SubscribeEvents: %+v err=%v", subAll, err)
	}
	if _, err := cItem.SubscribeEvents(ctx, EventItemUpdated); err != nil {
		t.Fatalf("cItem SubscribeEvents: %v", err)
	}
	if csRes, err := cChief.ChiefStream(ctx, ChiefStreamParams{}); err != nil || csRes.SubscriptionID == "" {
		t.Fatalf("cChief ChiefStream: %+v err=%v", csRes, err)
	}
	if cpRes, err := cChief.ChiefPrompt(ctx, ChiefPromptParams{Text: "hello L3"}); err != nil || cpRes.OutputText != "echo: hello L3" {
		t.Fatalf("cChief ChiefPrompt: %+v err=%v", cpRes, err)
	}

	if got := srv.Hub().SubscriberCount(); got != 3 {
		t.Fatalf("SubscriberCount = %d, want 3", got)
	}

	// Publish 3 different event types.
	if _, err := srv.Hub().Publish(EventItemUpdated, map[string]string{"item_id": "it_1"}); err != nil {
		t.Fatalf("Publish item.updated: %v", err)
	}
	if _, err := srv.Hub().Publish(EventPermissionRequested, map[string]string{"perm_id": "perm_1"}); err != nil {
		t.Fatalf("Publish permission.requested: %v", err)
	}
	if _, err := srv.Hub().Publish(EventChiefStream, map[string]string{"chunk": "delta"}); err != nil {
		t.Fatalf("Publish chief.stream: %v", err)
	}

	// cAll receives all 3 in strict sequence order.
	readEv := func(ch <-chan Event) Event {
		t.Helper()
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed unexpectedly")
			}
			return ev
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for event")
			return Event{}
		}
	}

	e1 := readEv(cAll.Events())
	e2 := readEv(cAll.Events())
	e3 := readEv(cAll.Events())
	if e1.Type != EventItemUpdated || e2.Type != EventPermissionRequested || e3.Type != EventChiefStream {
		t.Fatalf("cAll events = [%s, %s, %s]", e1.Type, e2.Type, e3.Type)
	}
	if !(e1.Seq < e2.Seq && e2.Seq < e3.Seq) {
		t.Fatalf("non-monotonic event seqs: %d, %d, %d", e1.Seq, e2.Seq, e3.Seq)
	}

	// cItem receives only item.updated; cChief receives only chief.stream.
	ei := readEv(cItem.Events())
	if ei.Type != EventItemUpdated {
		t.Fatalf("cItem got %s, want %s", ei.Type, EventItemUpdated)
	}
	ec := readEv(cChief.Events())
	if ec.Type != EventChiefStream {
		t.Fatalf("cChief got %s, want %s", ec.Type, EventChiefStream)
	}

	// Multiplex concurrent RPC calls alongside live event broadcast on cAll.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if _, err := cAll.SnapshotGet(ctx, SnapshotParams{}); err != nil {
				t.Errorf("concurrent SnapshotGet #%d: %v", n, err)
			}
		}(i)
	}
	for i := 0; i < 20; i++ {
		_, _ = srv.Hub().Publish(EventMetricsUpdated, map[string]int{"n": i})
	}
	wg.Wait()

	// Disconnect cItem and cChief abruptly without unsubscribing; hub must auto-clean them.
	_ = cItem.Close()
	_ = cChief.Close()

	waitUntil(t, 2*time.Second, func() bool {
		return srv.Hub().SubscriberCount() == 1
	}, func() string {
		return fmt.Sprintf("SubscriberCount = %d, want 1 after disconnects", srv.Hub().SubscriberCount())
	})

	// Explicit unsubscribe on cAll brings count to 0.
	if err := cAll.UnsubscribeEvents(ctx, subAll.SubscriptionID); err != nil {
		t.Fatalf("UnsubscribeEvents: %v", err)
	}
	if got := srv.Hub().SubscriberCount(); got != 0 {
		t.Fatalf("SubscriberCount after unsubscribe = %d, want 0", got)
	}

	// Verify server Shutdown disconnects remaining clients cleanly.
	shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-cAll.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("client did not observe server shutdown")
	}
}

func TestNoHeadOfLineBlockingDuringDispatchWait(t *testing.T) {
	ctx := context.Background()
	sock := tempSocketPath(t)
	mock := &mockBackend{
		waitBlockCh: make(chan struct{}),
		waitEntered: make(chan struct{}, 1),
	}

	srv, err := NewServer(sock, Service{
		Dashboard:  mock,
		ChiefInbox: mock,
		Outbox:     mock,
		History:    mock,
		Dispatches: mock,
	}, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var unblockOnce sync.Once
	unblock := func() {
		unblockOnce.Do(func() {
			close(mock.waitBlockCh)
		})
	}
	defer func() {
		unblock()
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()

	cli, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	// Launch a blocking dispatch.wait on the connection.
	waitDone := make(chan error, 1)
	go func() {
		_, wErr := cli.DispatchWait(ctx, DispatchWaitParams{ItemID: "it_1"})
		waitDone <- wErr
	}()

	select {
	case <-mock.waitEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("dispatch.wait did not reach handler")
	}

	// While dispatch.wait is blocked, another RPC on the SAME connection must return promptly.
	fastCtx, fastCancel := context.WithTimeout(ctx, time.Second)
	defer fastCancel()
	if _, err := cli.SnapshotGet(fastCtx, SnapshotParams{}); err != nil {
		t.Fatalf("SnapshotGet was head-of-line blocked by dispatch.wait: %v", err)
	}

	// Unblock dispatch.wait and confirm it completes cleanly.
	unblock()
	select {
	case wErr := <-waitDone:
		if wErr != nil {
			t.Fatalf("DispatchWait returned error: %v", wErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("DispatchWait did not finish after unblock")
	}
}

func TestBunnyContractFieldsRoundTrip(t *testing.T) {
	ctx := context.Background()
	sock := tempSocketPath(t)
	mock := &mockBackend{}

	srv, err := NewServer(sock, Service{
		Dashboard:  mock,
		ChiefInbox: mock,
		Outbox:     mock,
		History:    mock,
		Dispatches: mock,
	}, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()

	cli, err := Dial(ctx, sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	snap, err := cli.SnapshotGet(ctx, SnapshotParams{})
	if err != nil {
		t.Fatalf("SnapshotGet: %v", err)
	}
	if !snap.QuotaLow || snap.QuotaRemainingPct != 15 || !strings.Contains(snap.QuotaMessage, "15%") {
		t.Fatalf("Quota snapshot fields lost in IPC round-trip: %+v", snap)
	}
	if snap.DeadLetterCount != 1 || snap.OutboxSeq != 42 || snap.SlotWeightUsed != 3 || snap.SlotWeightCap != 8 || snap.QuotaResetsAt != "2026-12-25T12:00:00Z" {
		t.Fatalf("Wave 1 SnapshotResult fields lost in IPC round-trip: %+v", snap)
	}

	wm, err := cli.ChiefInboxWatermark(ctx, ChiefInboxWatermarkParams{Scope: "global", UpToSeq: 7})
	if err != nil || wm.StopWatermarkSeq != 7 || wm.ExpiredCount != 2 {
		t.Fatalf("ChiefInboxWatermark failed: %+v err=%v", wm, err)
	}
	dls, err := cli.ChiefInboxDeadLetters(ctx, ChiefInboxDeadLettersParams{Limit: 10})
	if err != nil || len(dls.Entries) != 1 || dls.Entries[0].Status != store.ChiefInboxDeadLetter {
		t.Fatalf("ChiefInboxDeadLetters failed: %+v err=%v", dls, err)
	}
	rq, err := cli.ChiefInboxRequeue(ctx, "cinb_dl1")
	if err != nil || rq.Status != store.ChiefInboxPending {
		t.Fatalf("ChiefInboxRequeue failed: %+v err=%v", rq, err)
	}
	ob, err := cli.OutboxSince(ctx, OutboxSinceParams{SinceSeq: 10, Limit: 20})
	if err != nil || ob.HeadSeq != 11 || len(ob.Entries) != 1 || ob.Entries[0].Status != store.OutboxStatusDismissed {
		t.Fatalf("OutboxSince failed: %+v err=%v", ob, err)
	}
	hs, err := cli.HistorySearch(ctx, HistorySearchParams{Query: "timeout config", Limit: 5})
	if err != nil || len(hs.Hits) != 1 || hs.Hits[0].Match.Content != "timeout config" {
		t.Fatalf("HistorySearch failed: %+v err=%v", hs, err)
	}

	disp, err := cli.DispatchStart(ctx, DispatchStartParams{
		ItemID:          "it_1",
		Role:            store.DispatchRoleWorker,
		WorkspaceMode:   store.WorkspaceModeDirect,
		VerbatimRequest: "Keep existing API signature verbatim",
		Goal:            "Update handler",
		DoneWhen:        "Tests pass",
	})
	if err != nil {
		t.Fatalf("DispatchStart: %v", err)
	}
	if disp.WorkspaceMode != store.WorkspaceModeDirect || disp.VerbatimRequest != "Keep existing API signature verbatim" {
		t.Fatalf("DispatchStart Bunny fields lost in IPC round-trip: %+v", disp)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, failMsg func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(failMsg())
}
