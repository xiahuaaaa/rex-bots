package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"rex-bots/internal/config"
	"rex-bots/internal/imessage"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

type fakeP0P3IPCService struct {
	fakeIPCService

	lastMerge       ipc.ItemMergeParams
	lastCreatePR    ipc.ItemCreatePRParams
	lastWatchAdd    ipc.WatchAddParams
	lastWatchRemove ipc.WatchRemoveParams
	lastWatchPoll   ipc.WatchPollParams
	lastPolicyList  ipc.PolicyRuleListParams
	lastRuleRevoke  ipc.PolicyRuleRevokeParams
	lastSpacePolicy ipc.SpaceSetPolicyParams
	lastCronAdd     ipc.CronAddParams
	lastCronToggle  ipc.CronToggleParams
	lastCronRun     ipc.CronRunNowParams
	lastInboxList   ipc.ChiefInboxListParams
	lastInboxAck    ipc.ChiefInboxAckParams
	lastInboxWM     ipc.ChiefInboxWatermarkParams
	lastInboxDLQ    ipc.ChiefInboxDeadLettersParams
	lastInboxReq    ipc.ChiefInboxRequeueParams
	lastHistSearch  ipc.HistorySearchParams
	lastChanStatus  ipc.ChannelStatusParams
	lastChanTest    ipc.ChannelTestParams
}

func (f *fakeP0P3IPCService) ItemMerge(_ context.Context, p ipc.ItemMergeParams) (*ipc.ItemMergeResult, error) {
	f.mu.Lock()
	f.lastMerge = p
	f.mu.Unlock()
	return &ipc.ItemMergeResult{
		Item:         &store.Item{ID: p.ItemID, Status: store.ItemStatusDone, DeliveryState: store.DeliveryStateMerged},
		DispatchID:   p.DispatchID,
		TargetBranch: "main",
		SourceBranch: "rexbots/feat-1",
		MergeCommit:  "abc1234",
		CleanedUp:    true,
	}, nil
}

func (f *fakeP0P3IPCService) ItemCreatePR(_ context.Context, p ipc.ItemCreatePRParams) (*ipc.ItemCreatePRResult, error) {
	f.mu.Lock()
	f.lastCreatePR = p
	f.mu.Unlock()
	return &ipc.ItemCreatePRResult{
		Item:       &store.Item{ID: p.ItemID, DeliveryState: store.DeliveryStatePROpened, PRURL: "https://github.com/example/repo/pull/42"},
		DispatchID: p.DispatchID,
		Branch:     "rexbots/feat-1",
		PRURL:      "https://github.com/example/repo/pull/42",
	}, nil
}

func (f *fakeP0P3IPCService) ChiefInboxList(_ context.Context, p ipc.ChiefInboxListParams) (*ipc.ChiefInboxListResult, error) {
	f.mu.Lock()
	f.lastInboxList = p
	f.mu.Unlock()
	return &ipc.ChiefInboxListResult{
		Entries: []store.ChiefInboxEntry{
			{ID: "inb_1", Kind: "worker_done", Summary: "Worker finished", Status: store.ChiefInboxPending},
		},
	}, nil
}

func (f *fakeP0P3IPCService) ChiefInboxAck(_ context.Context, p ipc.ChiefInboxAckParams) (*ipc.OKResult, error) {
	f.mu.Lock()
	f.lastInboxAck = p
	f.mu.Unlock()
	return &ipc.OKResult{OK: true}, nil
}

func (f *fakeP0P3IPCService) ChiefInboxWatermark(_ context.Context, p ipc.ChiefInboxWatermarkParams) (*ipc.ChiefInboxWatermarkResult, error) {
	f.mu.Lock()
	f.lastInboxWM = p
	f.mu.Unlock()
	scope := p.Scope
	if scope == "" {
		scope = "global"
	}
	return &ipc.ChiefInboxWatermarkResult{
		Scope:            scope,
		StopWatermarkSeq: p.UpToSeq,
		ExpiredCount:     3,
		UpdatedAt:        time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
	}, nil
}

func (f *fakeP0P3IPCService) ChiefInboxDeadLetters(_ context.Context, p ipc.ChiefInboxDeadLettersParams) (*ipc.ChiefInboxListResult, error) {
	f.mu.Lock()
	f.lastInboxDLQ = p
	f.mu.Unlock()
	return &ipc.ChiefInboxListResult{
		Entries: []store.ChiefInboxEntry{
			{
				ID:          "inb_dlq_1",
				Kind:        "chief_digest",
				Summary:     "Delivery failed 3 times",
				Status:      store.ChiefInboxDeadLetter,
				Attempts:    3,
				MaxAttempts: 3,
				LastError:   "chief pane offline",
			},
		},
	}, nil
}

func (f *fakeP0P3IPCService) ChiefInboxRequeue(_ context.Context, p ipc.ChiefInboxRequeueParams) (*store.ChiefInboxEntry, error) {
	f.mu.Lock()
	f.lastInboxReq = p
	f.mu.Unlock()
	return &store.ChiefInboxEntry{
		ID:       p.ID,
		Kind:     "chief_digest",
		Status:   store.ChiefInboxPending,
		Attempts: 0,
	}, nil
}

func (f *fakeP0P3IPCService) HistorySearch(_ context.Context, p ipc.HistorySearchParams) (*ipc.HistorySearchResult, error) {
	f.mu.Lock()
	f.lastHistSearch = p
	f.mu.Unlock()
	return &ipc.HistorySearchResult{
		Query: p.Query,
		Hits: []store.TranscriptSearchHit{
			{
				Score: -1.42,
				Match: store.TranscriptTurn{
					FilePath:   "/workspace/chief-home/transcript.jsonl",
					SourceKind: "chief",
					SpaceID:    p.SpaceID,
					TurnIndex:  5,
					Role:       "user",
					Content:    "Keep error format exact for quota parser",
				},
				Context: []store.TranscriptTurn{
					{TurnIndex: 4, Role: "assistant", Content: "Checking options"},
					{TurnIndex: 5, Role: "user", Content: "Keep error format exact for quota parser"},
					{TurnIndex: 6, Role: "assistant", Content: "Locked in context.md"},
				},
			},
		},
	}, nil
}

func (f *fakeP0P3IPCService) WatchAdd(_ context.Context, p ipc.WatchAddParams) (*store.ExternalWatch, error) {
	f.mu.Lock()
	f.lastWatchAdd = p
	f.mu.Unlock()
	return &store.ExternalWatch{
		ID:          "wtc_1",
		SpaceID:     p.SpaceID,
		ItemID:      p.ItemID,
		Kind:        p.Kind,
		ExternalRef: p.ExternalRef,
		Status:      store.WatchStatusActive,
	}, nil
}

func (f *fakeP0P3IPCService) WatchList(_ context.Context, _ ipc.WatchListParams) (*ipc.WatchListResult, error) {
	return &ipc.WatchListResult{
		Watches: []store.ExternalWatch{
			{ID: "wtc_1", Kind: store.WatchKindGitHubPR, Status: store.WatchStatusActive, ExternalRef: "example/repo#42"},
		},
	}, nil
}

func (f *fakeP0P3IPCService) WatchRemove(_ context.Context, p ipc.WatchRemoveParams) (*ipc.OKResult, error) {
	f.mu.Lock()
	f.lastWatchRemove = p
	f.mu.Unlock()
	return &ipc.OKResult{OK: true}, nil
}

func (f *fakeP0P3IPCService) WatchPoll(_ context.Context, p ipc.WatchPollParams) (*ipc.WatchPollResult, error) {
	f.mu.Lock()
	f.lastWatchPoll = p
	f.mu.Unlock()
	return &ipc.WatchPollResult{Polled: 1, Changed: 1}, nil
}

func (f *fakeP0P3IPCService) PolicyRuleList(_ context.Context, p ipc.PolicyRuleListParams) (*ipc.PolicyRuleListResult, error) {
	f.mu.Lock()
	f.lastPolicyList = p
	f.mu.Unlock()
	return &ipc.PolicyRuleListResult{
		Rules: []store.PermissionRule{
			{ID: "rul_1", Scope: store.RuleScopeSpace, SpaceID: "spc_1", ToolClass: "command", MatchKind: "cmd_segment", Pattern: "npm:ci"},
		},
	}, nil
}

func (f *fakeP0P3IPCService) PolicyRuleRevoke(_ context.Context, p ipc.PolicyRuleRevokeParams) (*ipc.OKResult, error) {
	f.mu.Lock()
	f.lastRuleRevoke = p
	f.mu.Unlock()
	return &ipc.OKResult{OK: true}, nil
}

func (f *fakeP0P3IPCService) SpaceSetPolicy(_ context.Context, p ipc.SpaceSetPolicyParams) (*store.Space, error) {
	f.mu.Lock()
	f.lastSpacePolicy = p
	f.mu.Unlock()
	autoRev := true
	if p.AutoReviewDefault != nil {
		autoRev = *p.AutoReviewDefault
	}
	return &store.Space{ID: p.SpaceID, PermissionPolicy: p.PermissionPolicy, AutoReviewDefault: autoRev}, nil
}

func (f *fakeP0P3IPCService) CronAdd(_ context.Context, p ipc.CronAddParams) (*store.CronJob, error) {
	f.mu.Lock()
	f.lastCronAdd = p
	f.mu.Unlock()
	en := true
	if p.Enabled != nil {
		en = *p.Enabled
	}
	return &store.CronJob{ID: "crn_1", SpaceID: p.SpaceID, Name: p.Name, ScheduleExpr: p.ScheduleExpr, Enabled: en}, nil
}

func (f *fakeP0P3IPCService) CronList(_ context.Context, _ ipc.CronListParams) (*ipc.CronListResult, error) {
	return &ipc.CronListResult{
		Jobs: []store.CronJob{
			{ID: "crn_1", Name: "nightly-check", ScheduleExpr: "@every 1h", Enabled: true},
		},
	}, nil
}

func (f *fakeP0P3IPCService) CronToggle(_ context.Context, p ipc.CronToggleParams) (*store.CronJob, error) {
	f.mu.Lock()
	f.lastCronToggle = p
	f.mu.Unlock()
	return &store.CronJob{ID: "crn_1", Name: p.IDOrName, Enabled: p.Enabled}, nil
}

func (f *fakeP0P3IPCService) CronRunNow(_ context.Context, p ipc.CronRunNowParams) (*ipc.CronRunNowResult, error) {
	f.mu.Lock()
	f.lastCronRun = p
	f.mu.Unlock()
	return &ipc.CronRunNowResult{Triggered: true, DispatchID: "dsp_cron_1", Reason: "precheck passed"}, nil
}

func (f *fakeP0P3IPCService) ChannelStatus(_ context.Context, p ipc.ChannelStatusParams) (*ipc.ChannelStatusResult, error) {
	f.mu.Lock()
	f.lastChanStatus = p
	f.mu.Unlock()
	return &ipc.ChannelStatusResult{
		Channels: []ipc.ChannelStatusEntry{
			{Channel: "imessage", Enabled: true, Healthy: true, PendingOut: 0, Detail: "ready"},
		},
	}, nil
}

func (f *fakeP0P3IPCService) ChannelTest(_ context.Context, p ipc.ChannelTestParams) (*ipc.ChannelTestResult, error) {
	f.mu.Lock()
	f.lastChanTest = p
	f.mu.Unlock()
	return &ipc.ChannelTestResult{OK: true, DryRun: p.DryRun, Detail: "ok"}, nil
}

func TestChiefCtlP0ToP3SubcommandsAndChannelCLI(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")
	paths, err := config.FromHome(home)
	if err != nil {
		t.Fatal(err)
	}
	sock, err := paths.EnsureSafeSocketPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if strings.HasPrefix(sock, "/tmp/rb-") {
			_ = os.RemoveAll(filepath.Dir(sock))
		}
	})

	svc := &fakeP0P3IPCService{}
	hub := ipc.NewEventHub(16)
	srv, err := ipc.NewServer(sock, ipc.Service{
		Dashboard:  svc,
		Delivery:   svc,
		ChiefInbox: svc,
		History:    svc,
		Spaces:     svc,
		State:      svc,
		Items:      svc,
		Dispatches: svc,
		Watches:    svc,
		Policy:     svc,
		Cron:       svc,
		Channels:   svc,
	}, hub)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(shutCtx)
		cancel()
	})

	runCLI := func(args ...string) string {
		t.Helper()
		a, stdout, stderr := newTestApp(t, home, sock, "")
		code := a.run(args)
		if code != 0 {
			t.Fatalf("args=%v exit=%d stderr=%s stdout=%s", args, code, stderr.String(), stdout.String())
		}
		return stdout.String()
	}

	// 1. dispatch start --no-review
	runCLI("chief-ctl", "dispatch", "start", "--item", "itm_1", "--repo", "/workspace/app", "--no-review", "--goal", "docs update", "--done-when", "readme updated", "--json")
	if !svc.lastDispNew.NoReview {
		t.Fatalf("expected DispatchStartParams.NoReview=true")
	}

	// 2. item merge & item pr
	outMerge := runCLI("chief-ctl", "item", "merge", "--item", "itm_1", "--dispatch", "dsp_1", "--strategy", "ff_only", "--json")
	if svc.lastMerge.ItemID != "itm_1" || svc.lastMerge.Strategy != "ff_only" || !strings.Contains(outMerge, `"abc1234"`) {
		t.Fatalf("unexpected merge call=%+v out=%s", svc.lastMerge, outMerge)
	}
	outPR := runCLI("chief-ctl", "item", "pr", "--item", "itm_1", "--title", "feat: add X", "--draft", "--json")
	if svc.lastCreatePR.ItemID != "itm_1" || !svc.lastCreatePR.Draft || !strings.Contains(outPR, "pull/42") {
		t.Fatalf("unexpected pr call=%+v out=%s", svc.lastCreatePR, outPR)
	}

	// 3. decide --remember-rule --rule-scope space
	runCLI("decide", "itm_perm", "--approve", "--remember-rule", "--rule-scope", "space", "--json")
	if !svc.lastDecide.RememberRule || svc.lastDecide.RuleScope != "space" {
		t.Fatalf("unexpected decide params: %+v", svc.lastDecide)
	}

	// 4. watch add | list | poll | remove
	runCLI("chief-ctl", "watch", "add", "--space", "spc_1", "--kind", "github_pr", "--ref", "example/repo#42", "--interval", "30", "--json")
	if svc.lastWatchAdd.Kind != store.WatchKindGitHubPR || svc.lastWatchAdd.PollIntervalSec != 30 {
		t.Fatalf("unexpected watch add: %+v", svc.lastWatchAdd)
	}
	outWatchList := runCLI("chief-ctl", "watch", "list", "--space", "spc_1", "--json")
	if !strings.Contains(outWatchList, "wtc_1") {
		t.Fatalf("unexpected watch list: %s", outWatchList)
	}
	runCLI("chief-ctl", "watch", "poll", "--id", "wtc_1", "--json")
	if svc.lastWatchPoll.ID != "wtc_1" {
		t.Fatalf("unexpected watch poll: %+v", svc.lastWatchPoll)
	}
	runCLI("chief-ctl", "watch", "remove", "wtc_1", "--json")
	if svc.lastWatchRemove.ID != "wtc_1" {
		t.Fatalf("unexpected watch remove: %+v", svc.lastWatchRemove)
	}

	// 5. policy list | revoke | set-space
	runCLI("chief-ctl", "policy", "list", "--space", "spc_1", "--json")
	if svc.lastPolicyList.SpaceID != "spc_1" {
		t.Fatalf("unexpected policy list: %+v", svc.lastPolicyList)
	}
	runCLI("chief-ctl", "policy", "revoke", "rul_1", "--json")
	if svc.lastRuleRevoke.ID != "rul_1" {
		t.Fatalf("unexpected policy revoke: %+v", svc.lastRuleRevoke)
	}
	runCLI("chief-ctl", "policy", "set-space", "--space", "spc_1", "--policy", "trusted", "--auto-review", "false", "--json")
	if svc.lastSpacePolicy.PermissionPolicy != store.SpacePolicyTrusted || svc.lastSpacePolicy.AutoReviewDefault == nil || *svc.lastSpacePolicy.AutoReviewDefault {
		t.Fatalf("unexpected space set-policy: %+v", svc.lastSpacePolicy)
	}

	// 6. cron add | list | toggle | run
	runCLI("chief-ctl", "cron", "add", "--space", "spc_1", "--name", "nightly", "--schedule", "@every 1h", "--precheck", "git status -s", "--spec-json", `{"goal":"check"}`, "--json")
	if svc.lastCronAdd.Name != "nightly" || svc.lastCronAdd.PrecheckCmd != "git status -s" {
		t.Fatalf("unexpected cron add: %+v", svc.lastCronAdd)
	}
	runCLI("chief-ctl", "cron", "list", "--json")
	runCLI("chief-ctl", "cron", "toggle", "nightly", "--disable", "--json")
	if svc.lastCronToggle.IDOrName != "nightly" || svc.lastCronToggle.Enabled {
		t.Fatalf("unexpected cron toggle: %+v", svc.lastCronToggle)
	}
	runCLI("chief-ctl", "cron", "run", "nightly", "--json")
	if svc.lastCronRun.IDOrName != "nightly" {
		t.Fatalf("unexpected cron run: %+v", svc.lastCronRun)
	}

	// 7. inbox list | ack | watermark | dead-letters | requeue
	outInbox := runCLI("chief-ctl", "inbox", "list", "--status", "pending", "--limit", "10", "--json")
	if svc.lastInboxList.Status != store.ChiefInboxPending || !strings.Contains(outInbox, "inb_1") {
		t.Fatalf("unexpected inbox list: %+v out=%s", svc.lastInboxList, outInbox)
	}
	runCLI("chief-ctl", "inbox", "ack", "inb_1", "--json")
	if svc.lastInboxAck.ID != "inb_1" {
		t.Fatalf("unexpected inbox ack: %+v", svc.lastInboxAck)
	}
	outWM := runCLI("chief-ctl", "inbox", "watermark", "--scope", "global", "--up-to", "42", "--json")
	if svc.lastInboxWM.Scope != "global" || svc.lastInboxWM.UpToSeq != 42 || !strings.Contains(outWM, `"expired_count": 3`) {
		t.Fatalf("unexpected inbox watermark: %+v out=%s", svc.lastInboxWM, outWM)
	}
	outDLQ := runCLI("chief-ctl", "inbox", "dead-letters", "--limit", "15", "--json")
	if svc.lastInboxDLQ.Limit != 15 || !strings.Contains(outDLQ, "inb_dlq_1") {
		t.Fatalf("unexpected inbox dead-letters: %+v out=%s", svc.lastInboxDLQ, outDLQ)
	}
	outRequeue := runCLI("chief-ctl", "inbox", "requeue", "inb_dlq_1", "--json")
	if svc.lastInboxReq.ID != "inb_dlq_1" || !strings.Contains(outRequeue, `"Status": "pending"`) {
		t.Fatalf("unexpected inbox requeue: %+v out=%s", svc.lastInboxReq, outRequeue)
	}

	// 7b. history search (text & JSON modes)
	outHistText := runCLI("chief-ctl", "history", "search", "quota parser", "--space", "spc_1", "--limit", "5")
	if svc.lastHistSearch.Query != "quota parser" || svc.lastHistSearch.SpaceID != "spc_1" || svc.lastHistSearch.Limit != 5 {
		t.Fatalf("unexpected history search params: %+v", svc.lastHistSearch)
	}
	if !strings.Contains(outHistText, ">> [t5 user]") || !strings.Contains(outHistText, "[t4 assistant]") || !strings.Contains(outHistText, "[t6 assistant]") {
		t.Fatalf("expected ±2 turn context in text output, got:\n%s", outHistText)
	}
	outHistJSON := runCLI("chief-ctl", "history", "search", "quota parser", "--space", "spc_1", "--json")
	if !strings.Contains(outHistJSON, `"turn_index": 5`) {
		t.Fatalf("unexpected history search json: %s", outHistJSON)
	}

	// 8. channel status & channel test (dry-run by default)
	outChanStatus := runCLI("channel", "status", "--channel", "imessage", "--json")
	if svc.lastChanStatus.Channel != "imessage" || !strings.Contains(outChanStatus, `"healthy": true`) {
		t.Fatalf("unexpected channel status: %+v out=%s", svc.lastChanStatus, outChanStatus)
	}
	runCLI("channel", "test", "--channel", "imessage", "--message", "hello", "--json")
	if !svc.lastChanTest.DryRun || svc.lastChanTest.Channel != "imessage" {
		t.Fatalf("expected channel test to default to dry_run=true, got %+v", svc.lastChanTest)
	}

	// 9. channel doctor (strictly read-only against mock chat.db in t.TempDir)
	chatDBPath := filepath.Join(t.TempDir(), "chat.db")
	db, err := sql.Open("sqlite", chatDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, guid TEXT, chat_identifier TEXT, service_name TEXT);
		CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT);
		INSERT INTO chat VALUES (1, 'any;-;alice@example.com', 'alice@example.com', 'iMessage');
	`)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	rtCfg := config.DefaultRuntimeConfig()
	rtCfg.IMessage.Enabled = true
	rtCfg.IMessage.SelfHandle = "alice@example.com"
	rtCfg.IMessage.ChatDBPath = chatDBPath
	if err := paths.SaveRuntimeConfig(rtCfg); err != nil {
		t.Fatal(err)
	}

	outDoctor := runCLI("channel", "doctor", "--channel", "imessage", "--json")
	var rep imessage.DoctorReport
	if err := json.Unmarshal([]byte(outDoctor), &rep); err != nil {
		t.Fatalf("decode doctor json: %v (raw=%s)", err, outDoctor)
	}
	if rep.Channel != "imessage" || len(rep.Checks) < 3 {
		t.Fatalf("unexpected doctor report: %+v", rep)
	}
}

func TestChannelStatusAndDryRunNeverAutostartDaemon(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fresh-home")
	sock := filepath.Join(t.TempDir(), "absent.sock")

	spawned := 0
	runWithAutostartEnabled := func(args ...string) string {
		t.Helper()
		a, stdout, stderr := newTestApp(t, home, sock, "")
		a.autostart = true
		a.spawnDaemonFn = func(_ *config.Paths, _, _ string) (spawnedDaemon, error) {
			spawned++
			t.Errorf("read-only command %v must never spawn a background daemon", args)
			return spawnedDaemon{}, nil
		}
		code := a.run(args)
		if code != 0 {
			t.Fatalf("args=%v exit=%d stderr=%s stdout=%s", args, code, stderr.String(), stdout.String())
		}
		return stdout.String()
	}

	outStatus := runWithAutostartEnabled("channel", "status", "--json")
	if !strings.Contains(outStatus, `"channel": "imessage"`) || !strings.Contains(outStatus, `"daemon offline`) {
		t.Fatalf("unexpected offline channel status output: %s", outStatus)
	}

	outDoctor := runWithAutostartEnabled("channel", "doctor", "--json")
	if !strings.Contains(outDoctor, `"self_handle"`) {
		t.Fatalf("unexpected offline channel doctor output: %s", outDoctor)
	}

	outTest := runWithAutostartEnabled("channel", "test", "--json")
	if !strings.Contains(outTest, `"dry_run": true`) {
		t.Fatalf("unexpected offline channel test dry-run output: %s", outTest)
	}

	if spawned != 0 {
		t.Fatalf("expected 0 daemon spawns, got %d", spawned)
	}
	if _, err := os.Stat(filepath.Join(home, "daemon.pid")); !os.IsNotExist(err) {
		t.Fatalf("expected no daemon.pid created on read-only channel commands")
	}
	if _, err := os.Stat(filepath.Join(home, "state.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("expected no state.sqlite created on read-only channel commands")
	}
}
