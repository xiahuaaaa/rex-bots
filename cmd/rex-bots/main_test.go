package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/harness/agyacp"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
	"rex-bots/internal/tui"
)

func newTestApp(t *testing.T, home, sock string, stdin string) (*app, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	a := &app{
		stdin:      strings.NewReader(stdin),
		stdout:     &stdout,
		stderr:     &stderr,
		binaryPath: "/usr/local/bin/rex-bots-nonexistent-test",
		homeDir:    home,
		socketPath: sock,
		rpcTimeout: 5 * time.Second,
		now:        func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) },
	}
	return a, &stdout, &stderr
}

func TestCmdInitAndPrintRexLua(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")

	// 1. Plain JSON init + dry-run ensure-session
	a, stdout, stderr := newTestApp(t, home, "", "")
	code := a.run([]string{"init", "--ensure-session", "--dry-run", "--json"})
	if code != 0 {
		t.Fatalf("init exit=%d stderr=%s", code, stderr.String())
	}

	var res initResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode init json: %v (raw=%s)", err, stdout.String())
	}
	if res.Home != home || res.BotsSession == "" {
		t.Fatalf("unexpected initResult: %+v", res)
	}

	for _, mustExist := range []string{
		filepath.Join(home, "state.sqlite"),
		filepath.Join(home, "SOUL.md"),
		filepath.Join(home, "MEMORY.md"),
		filepath.Join(home, "forgotten.md"),
		filepath.Join(home, "chief-home", ".git"),
		filepath.Join(home, "chief-home", "GEMINI.md"),
		filepath.Join(home, "chief-home", ".agents", "hooks.json"),
		filepath.Join(home, "chief-home", ".agents", "rexbots-chief-guard.sh"),
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected %s to exist after init: %v", mustExist, err)
		}
	}

	// Verify SOUL.md was not overwritten if user customized it before re-running init.
	customSoul := "# Custom user preferences\n"
	if err := os.WriteFile(filepath.Join(home, "SOUL.md"), []byte(customSoul), config.FilePerm); err != nil {
		t.Fatal(err)
	}

	// 2. --print-rex-lua emits thin plugin snippet without mutating SOUL.md
	a2, stdout2, stderr2 := newTestApp(t, home, "", "")
	if code := a2.run([]string{"init", "--print-rex-lua"}); code != 0 {
		t.Fatalf("init --print-rex-lua exit=%d stderr=%s", code, stderr2.String())
	}
	if !strings.Contains(stdout2.String(), "rex.exec.session") || !strings.Contains(stdout2.String(), "rex_bots_inbox") {
		t.Fatalf("expected rex-bots.lua snippet in stdout, got:\n%s", stdout2.String())
	}
	gotSoul, err := os.ReadFile(filepath.Join(home, "SOUL.md"))
	if err != nil || string(gotSoul) != customSoul {
		t.Fatalf("SOUL.md was unexpectedly overwritten: %q", string(gotSoul))
	}
}

func TestCmdGuardHook(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")
	wt := filepath.Join(home, "worktrees", "demo", "dsp_1")

	cases := []struct {
		name     string
		args     []string
		stdin    string
		wantDec  guard.Decision
		wantCode int
	}{
		{
			name:     "worker_git_push_force_ask",
			args:     []string{"guard-hook", "--role", "worker", "--worktree", wt, "--home", home},
			stdin:    `{"cwd":"` + wt + `","toolCall":{"name":"run_command","args":{"CommandLine":"git push origin main"}}}`,
			wantDec:  guard.DecisionForceAsk,
			wantCode: 0,
		},
		{
			name:     "worker_rm_rf_root_deny",
			args:     []string{"guard-hook", "--role", "worker", "--worktree", wt, "--home", home},
			stdin:    `{"cwd":"` + wt + `","toolCall":{"name":"run_command","args":{"CommandLine":"rm -rf /"}}}`,
			wantDec:  guard.DecisionDeny,
			wantCode: 0,
		},
		{
			name:     "chief_ctl_allow",
			args:     []string{"guard-hook", "--role", "chief", "--chief-home", filepath.Join(home, "chief-home"), "--spaces-dir", filepath.Join(home, "spaces"), "--home", home},
			stdin:    `{"toolCall":{"name":"run_command","args":{"CommandLine":"rex-bots chief-ctl item list --json"}}}`,
			wantDec:  guard.DecisionAllow,
			wantCode: 0,
		},
		{
			name:     "chief_repo_edit_deny",
			args:     []string{"guard-hook", "--role", "chief", "--chief-home", filepath.Join(home, "chief-home"), "--spaces-dir", filepath.Join(home, "spaces"), "--home", home},
			stdin:    `{"toolCall":{"name":"write_file","args":{"Path":"/workspace/other/main.go"}}}`,
			wantDec:  guard.DecisionDeny,
			wantCode: 0,
		},
		{
			name:     "invalid_json_still_exits_0_force_ask",
			args:     []string{"guard-hook", "--role", "worker"},
			stdin:    `{invalid`,
			wantDec:  guard.DecisionForceAsk,
			wantCode: 0,
		},
		{
			name:     "unknown_role_still_exits_0_force_ask",
			args:     []string{"guard-hook", "--role", "bogus"},
			stdin:    `{}`,
			wantDec:  guard.DecisionForceAsk,
			wantCode: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, stdout, _ := newTestApp(t, home, "", tc.stdin)
			code := a.run(tc.args)
			if code != tc.wantCode {
				t.Fatalf("exit=%d, want %d", code, tc.wantCode)
			}
			var raw map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
				t.Fatalf("invalid json stdout %q: %v", stdout.String(), err)
			}
			if raw["decision"] != string(tc.wantDec) {
				t.Fatalf("decision=%v, want %q (full=%s)", raw["decision"], tc.wantDec, stdout.String())
			}
			for k := range raw {
				if k != "decision" && k != "reason" {
					t.Fatalf("unexpected non-protojson key %q", k)
				}
			}
		})
	}
}

// fakeIPCService records calls for testing all CLI client & chief-ctl commands over real Unix socket IPC.
type fakeIPCService struct {
	mu           sync.Mutex
	lastDecide   ipc.ItemDecideParams
	lastStepIn   ipc.DispatchStepInParams
	lastHandBack ipc.DispatchHandBackParams
	lastOpenLeaf ipc.DispatchOpenLeafParams
	lastSpaceNew ipc.SpaceCreateParams
	lastCtxWrite ipc.SpaceContextWriteParams
	lastStateAdd ipc.StateAddParams
	lastStateSup ipc.StateSupersedeParams
	lastStateDn  ipc.StateDoneParams
	lastItemNew  ipc.ItemCreateParams
	lastNeedsYou ipc.ItemSetNeedsYouParams
	lastItemCls  ipc.ItemCloseParams
	lastDispNew  ipc.DispatchStartParams
	lastReview   ipc.DispatchReviewParams
	lastVerdict  ipc.DispatchClaimVerdictParams
	lastRework   ipc.DispatchReworkParams
	lastWait     ipc.DispatchWaitParams
}

func (f *fakeIPCService) SnapshotGet(_ context.Context, _ ipc.SnapshotParams) (*ipc.SnapshotResult, error) {
	future := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	return &ipc.SnapshotResult{
		Spaces: []store.Space{
			{ID: "spc_1", Slug: "auth-refactor", Name: "Auth Refactor", Status: store.SpaceStatusActive},
		},
		Items: []store.Item{
			{
				ID:               "itm_perm",
				SpaceID:          "spc_1",
				Title:            "Push branch",
				Status:           store.ItemStatusNeedsYou,
				NeedsYouKind:     store.NeedsYouPermission,
				Summary:          "Worker wants to run git push",
				ActiveDispatchID: "", // Intentionally empty to verify fallback to perm.DispatchID
				Version:          2,
			},
			{
				ID:           "itm_snoozed",
				SpaceID:      "spc_1",
				Title:        "Later item",
				Status:       store.ItemStatusNeedsYou,
				NeedsYouKind: store.NeedsYouQuestion,
				SnoozedUntil: &future,
				Version:      1,
			},
			{
				ID:      "itm_working",
				SpaceID: "spc_1",
				Title:   "In progress",
				Status:  store.ItemStatusWorking,
				Version: 1,
			},
		},
		PendingPermissions: []store.PendingPermission{
			{
				ID:          "prm_1",
				DispatchID:  "dsp_1",
				ItemID:      "itm_perm",
				ToolName:    "run_command",
				ToolTitle:   "git push origin rexbots/auth-1",
				OptionsJSON: `[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]`,
				Status:      store.PermissionStatusPending,
			},
		},
		ActiveSlots: 1,
		MaxSlots:    4,
		GeneratedAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC),
	}, nil
}

func (f *fakeIPCService) ItemDecide(_ context.Context, p ipc.ItemDecideParams) (*ipc.ItemDecideResult, error) {
	f.mu.Lock()
	f.lastDecide = p
	f.mu.Unlock()
	return &ipc.ItemDecideResult{Item: &store.Item{ID: p.ItemID, Status: store.ItemStatusWorking, SeenActed: true}}, nil
}

func (f *fakeIPCService) DispatchStepIn(_ context.Context, p ipc.DispatchStepInParams) (*ipc.DispatchStepInResult, error) {
	f.mu.Lock()
	f.lastStepIn = p
	f.mu.Unlock()
	return &ipc.DispatchStepInResult{
		DispatchID:     p.DispatchID,
		ConversationID: "conv-1234",
		WorktreePath:   "/tmp/wt",
		State:          store.DispatchStateHandedToHuman,
	}, nil
}

func (f *fakeIPCService) DispatchHandBack(_ context.Context, p ipc.DispatchHandBackParams) (*ipc.DispatchHandBackResult, error) {
	f.mu.Lock()
	f.lastHandBack = p
	f.mu.Unlock()
	return &ipc.DispatchHandBackResult{
		Dispatch:    &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateRunning},
		DiffSummary: "2 files changed",
	}, nil
}

func (f *fakeIPCService) DispatchOpenLeaf(_ context.Context, p ipc.DispatchOpenLeafParams) (*ipc.DispatchOpenLeafResult, error) {
	f.mu.Lock()
	f.lastOpenLeaf = p
	f.mu.Unlock()
	return &ipc.DispatchOpenLeafResult{Mode: p.Mode, Verdict: "approved", TargetPath: p.Path}, nil
}

func (f *fakeIPCService) DispatchProgress(_ context.Context, p ipc.DispatchProgressParams) (*ipc.DispatchProgressResult, error) {
	return &ipc.DispatchProgressResult{
		Dispatch: &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateRunning},
		Events:   []ipc.DispatchProgressEvent{},
	}, nil
}

func (f *fakeIPCService) SpaceCreate(_ context.Context, p ipc.SpaceCreateParams) (*store.Space, error) {
	f.mu.Lock()
	f.lastSpaceNew = p
	f.mu.Unlock()
	return &store.Space{ID: "spc_new", Slug: p.Slug, Name: p.Name, ContextRevision: 1, Status: store.SpaceStatusActive}, nil
}

func (f *fakeIPCService) SpaceList(_ context.Context, _ ipc.SpaceListParams) (*ipc.SpaceListResult, error) {
	return &ipc.SpaceListResult{Spaces: []store.Space{{ID: "spc_1", Slug: "auth-refactor", Name: "Auth", Status: store.SpaceStatusActive}}}, nil
}

func (f *fakeIPCService) SpaceContextWrite(_ context.Context, p ipc.SpaceContextWriteParams) (*ipc.SpaceContextWriteResult, error) {
	f.mu.Lock()
	f.lastCtxWrite = p
	f.mu.Unlock()
	return &ipc.SpaceContextWriteResult{Space: &store.Space{ID: p.SpaceID, ContextRevision: p.ExpectedRevision + 1}}, nil
}

func (f *fakeIPCService) StateAdd(_ context.Context, p ipc.StateAddParams) (*store.WorkingState, error) {
	f.mu.Lock()
	f.lastStateAdd = p
	f.mu.Unlock()
	return &store.WorkingState{ID: "ws_1", Scope: p.Scope, Kind: p.Kind, Content: p.Content, Status: store.WorkingStateStatusActive}, nil
}

func (f *fakeIPCService) StateSupersede(_ context.Context, p ipc.StateSupersedeParams) (*store.WorkingState, error) {
	f.mu.Lock()
	f.lastStateSup = p
	f.mu.Unlock()
	return &store.WorkingState{ID: "ws_2", SupersedesID: p.OldID, Content: p.Replacement.Content}, nil
}

func (f *fakeIPCService) StateDone(_ context.Context, p ipc.StateDoneParams) (*ipc.OKResult, error) {
	f.mu.Lock()
	f.lastStateDn = p
	f.mu.Unlock()
	return &ipc.OKResult{OK: true}, nil
}

func (f *fakeIPCService) StateList(_ context.Context, _ ipc.StateListParams) (*ipc.StateListResult, error) {
	return &ipc.StateListResult{Entries: []store.WorkingState{{ID: "ws_1", Scope: "global", Kind: store.WorkingStateKindConstraint, Content: "no prod push"}}}, nil
}

func (f *fakeIPCService) ItemCreate(_ context.Context, p ipc.ItemCreateParams) (*store.Item, error) {
	f.mu.Lock()
	f.lastItemNew = p
	f.mu.Unlock()
	return &store.Item{ID: "itm_new", SpaceID: p.SpaceID, Title: p.Title, Status: store.ItemStatusPlanned, Version: 1}, nil
}

func (f *fakeIPCService) ItemSetNeedsYou(_ context.Context, p ipc.ItemSetNeedsYouParams) (*store.Item, error) {
	f.mu.Lock()
	f.lastNeedsYou = p
	f.mu.Unlock()
	return &store.Item{ID: p.ItemID, Status: store.ItemStatusNeedsYou, NeedsYouKind: p.Kind, Version: p.ExpectedVersion + 1}, nil
}

func (f *fakeIPCService) ItemClose(_ context.Context, p ipc.ItemCloseParams) (*store.Item, error) {
	f.mu.Lock()
	f.lastItemCls = p
	f.mu.Unlock()
	return &store.Item{ID: p.ItemID, Status: store.ItemStatusDone, Version: p.ExpectedVersion + 1}, nil
}

func (f *fakeIPCService) ItemList(_ context.Context, _ ipc.ItemListParams) (*ipc.ItemListResult, error) {
	return &ipc.ItemListResult{Items: []store.Item{{ID: "itm_1", Title: "Demo", Status: store.ItemStatusWorking}}}, nil
}

func (f *fakeIPCService) DispatchStart(_ context.Context, p ipc.DispatchStartParams) (*store.Dispatch, error) {
	f.mu.Lock()
	f.lastDispNew = p
	f.mu.Unlock()
	return &store.Dispatch{ID: "dsp_new", ItemID: p.ItemID, Role: p.Role, State: store.DispatchStateRunning}, nil
}

func (f *fakeIPCService) DispatchReview(_ context.Context, p ipc.DispatchReviewParams) (*ipc.DispatchReviewResult, error) {
	f.mu.Lock()
	f.lastReview = p
	f.mu.Unlock()
	return &ipc.DispatchReviewResult{
		Dispatch: &store.Dispatch{ID: "dsp_rev", ReviewOfID: p.OfDispatchID, Role: store.DispatchRoleReviewer},
		Item:     &store.Item{ID: "itm_1", ReviewLocked: true},
	}, nil
}

func (f *fakeIPCService) DispatchClaimVerdict(_ context.Context, p ipc.DispatchClaimVerdictParams) (*ipc.DispatchClaimVerdictResult, error) {
	f.mu.Lock()
	f.lastVerdict = p
	f.mu.Unlock()
	return &ipc.DispatchClaimVerdictResult{
		Dispatch: &store.Dispatch{ID: p.ReviewDispatchID, Verdict: p.Verdict, State: store.DispatchStateDone},
		Item:     &store.Item{ID: "itm_1", ReviewLocked: false},
	}, nil
}

func (f *fakeIPCService) DispatchRework(_ context.Context, p ipc.DispatchReworkParams) (*store.Dispatch, error) {
	f.mu.Lock()
	f.lastRework = p
	f.mu.Unlock()
	return &store.Dispatch{ID: p.DispatchID, State: store.DispatchStateRunning}, nil
}

func (f *fakeIPCService) DispatchStatus(_ context.Context, _ ipc.DispatchStatusParams) (*ipc.DispatchStatusResult, error) {
	return &ipc.DispatchStatusResult{Dispatches: []store.Dispatch{{ID: "dsp_1", ItemID: "itm_1", Role: store.DispatchRoleWorker, State: store.DispatchStateRunning}}}, nil
}

func (f *fakeIPCService) DispatchWait(_ context.Context, p ipc.DispatchWaitParams) (*ipc.DispatchStatusResult, error) {
	f.mu.Lock()
	f.lastWait = p
	f.mu.Unlock()
	return &ipc.DispatchStatusResult{Dispatches: []store.Dispatch{{ID: p.DispatchID, State: store.DispatchStateDone}}}, nil
}

func startTestIPCServer(t *testing.T, fake *fakeIPCService) string {
	t.Helper()
	// Use a short socket path under /tmp to stay safely below 95 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "rbcli-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")

	svc := ipc.Service{
		Dashboard:  fake,
		Spaces:     fake,
		State:      fake,
		Items:      fake,
		Dispatches: fake,
	}
	srv, err := ipc.NewServer(sockPath, svc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return sockPath
}

func TestIPCClientCommandsAndChiefCtl(t *testing.T) {
	fake := &fakeIPCService{}
	sockPath := startTestIPCServer(t, fake)
	home := t.TempDir()

	runOK := func(args ...string) string {
		t.Helper()
		a, stdout, stderr := newTestApp(t, home, sockPath, "")
		if code := a.run(args); code != 0 {
			t.Fatalf("args=%v failed exit=%d stderr=%s", args, code, stderr.String())
		}
		return stdout.String()
	}

	// 1. inbox --json matches rex-bots.lua schema and excludes snoozed items by default
	rawInbox := runOK("inbox", "--json")
	var inbox inboxOutput
	if err := json.Unmarshal([]byte(rawInbox), &inbox); err != nil {
		t.Fatalf("unmarshal inbox: %v (%s)", err, rawInbox)
	}
	if len(inbox.Items) != 1 || inbox.Items[0].ID != "itm_perm" || inbox.Items[0].SpaceSlug != "auth-refactor" {
		t.Fatalf("unexpected inbox items: %+v", inbox.Items)
	}
	if inbox.Items[0].ActiveDispatchID != "dsp_1" {
		t.Fatalf("expected active_dispatch_id backfilled from pending permission, got %q", inbox.Items[0].ActiveDispatchID)
	}
	if len(inbox.Items[0].Options) != 2 || inbox.Items[0].Options[0].OptionID != "allow" {
		t.Fatalf("expected mapped permission options, got %+v", inbox.Items[0].Options)
	}

	// 2. decide (both positional and rex-bots.lua --item styles)
	runOK("decide", "itm_perm", "--approve", "--json")
	if fake.lastDecide.ItemID != "itm_perm" || fake.lastDecide.Action != "approve" {
		t.Fatalf("unexpected decide params: %+v", fake.lastDecide)
	}
	runOK("decide", "--item", "itm_perm", "--option", "allow")
	if fake.lastDecide.Action != "select" || fake.lastDecide.OptionID != "allow" {
		t.Fatalf("unexpected decide --option params: %+v", fake.lastDecide)
	}
	runOK("decide", "--item", "itm_perm", "--action", "snooze")
	if fake.lastDecide.Action != "snooze" || fake.lastDecide.SnoozeUntil == nil {
		t.Fatalf("expected default 30m snooze timestamp, got %+v", fake.lastDecide)
	}
	runOK("decide", "--item", "itm_perm", "--action", "reply", "--reply", "use option A")
	if fake.lastDecide.Action != "reply" || fake.lastDecide.ReplyText != "use option A" {
		t.Fatalf("unexpected reply params: %+v", fake.lastDecide)
	}

	// 3. step-in, hand-back, review
	runOK("step-in", "dsp_1", "--json")
	if fake.lastStepIn.DispatchID != "dsp_1" {
		t.Fatalf("unexpected step-in: %+v", fake.lastStepIn)
	}
	runOK("hand-back", "--dispatch", "dsp_1", "--summary", "fixed manually", "--json")
	if fake.lastHandBack.DispatchID != "dsp_1" || fake.lastHandBack.Summary != "fixed manually" {
		t.Fatalf("unexpected hand-back: %+v", fake.lastHandBack)
	}
	runOK("review", "dsp_1", "--base", "main", "--json")
	if fake.lastOpenLeaf.DispatchID != "dsp_1" || fake.lastOpenLeaf.Mode != "review" || fake.lastOpenLeaf.BaseRef != "main" {
		t.Fatalf("unexpected review: %+v", fake.lastOpenLeaf)
	}
	runOK("review", "--item", "itm_1", "--path", "/tmp/plan.md", "--json")
	if fake.lastOpenLeaf.Mode != "plan" || fake.lastOpenLeaf.Path != "/tmp/plan.md" {
		t.Fatalf("unexpected plan review: %+v", fake.lastOpenLeaf)
	}

	// 4. chief-ctl all 8 control groups
	runOK("chief-ctl", "space", "create", "--slug", "payments", "--name", "Payments", "--repo", "/tmp/r1", "--repo", "/tmp/r2", "--json")
	if fake.lastSpaceNew.Slug != "payments" || len(fake.lastSpaceNew.RepoPaths) != 2 {
		t.Fatalf("unexpected space create: %+v", fake.lastSpaceNew)
	}
	runOK("chief-ctl", "space", "list", "--status", "active", "--json")

	ctxFile := filepath.Join(home, "ctx.md")
	if err := os.WriteFile(ctxFile, []byte("# Brief\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runOK("chief-ctl", "space", "context-write", "--space", "spc_1", "--expected-revision", "1", "--file", ctxFile, "--json")
	if fake.lastCtxWrite.SpaceID != "spc_1" || fake.lastCtxWrite.ExpectedRevision != 1 || fake.lastCtxWrite.Content != "# Brief\n" {
		t.Fatalf("unexpected context-write: %+v", fake.lastCtxWrite)
	}

	runOK("chief-ctl", "state", "add", "--scope", "global", "--kind", "constraint", "--content", "no force push", "--expires", "2h", "--json")
	if fake.lastStateAdd.Kind != store.WorkingStateKindConstraint || fake.lastStateAdd.ExpiresAt == nil {
		t.Fatalf("unexpected state add: %+v", fake.lastStateAdd)
	}
	// Missing --kind on state supersede must fail fast on CLI validation.
	badApp, _, badErr := newTestApp(t, home, sockPath, "")
	if code := badApp.run([]string{"chief-ctl", "state", "supersede", "--id", "ws_1", "--content", "missing kind"}); code == 0 || !strings.Contains(badErr.String(), "--kind") {
		t.Fatalf("expected non-zero exit mentioning --kind, got code=%d stderr=%s", code, badErr.String())
	}

	runOK("chief-ctl", "state", "supersede", "--id", "ws_1", "--kind", "constraint", "--content", "updated rule", "--json")
	if fake.lastStateSup.OldID != "ws_1" || fake.lastStateSup.Replacement.Content != "updated rule" {
		t.Fatalf("unexpected state supersede: %+v", fake.lastStateSup)
	}
	runOK("chief-ctl", "state", "done", "--id", "ws_2", "--json")
	if fake.lastStateDn.ID != "ws_2" {
		t.Fatalf("unexpected state done: %+v", fake.lastStateDn)
	}
	runOK("chief-ctl", "state", "list", "--scope", "global", "--json")

	runOK("chief-ctl", "item", "create", "--space", "spc_1", "--title", "Fix flaky test", "--json")
	if fake.lastItemNew.SpaceID != "spc_1" || fake.lastItemNew.Title != "Fix flaky test" {
		t.Fatalf("unexpected item create: %+v", fake.lastItemNew)
	}
	runOK("chief-ctl", "item", "set-needs-you", "--item", "itm_1", "--expected-version", "1", "--kind", "question", "--summary", "Need choice", "--question", "A or B?", "--options-json", `[{"id":"a","label":"Option A","kind":"choose"}]`, "--json")
	if fake.lastNeedsYou.Kind != store.NeedsYouQuestion || len(fake.lastNeedsYou.Options) != 1 {
		t.Fatalf("unexpected set-needs-you: %+v", fake.lastNeedsYou)
	}
	runOK("chief-ctl", "item", "close", "--item", "itm_1", "--expected-version", "2", "--note", "merged", "--json")
	if fake.lastItemCls.ItemID != "itm_1" || fake.lastItemCls.ExpectedVersion != 2 {
		t.Fatalf("unexpected item close: %+v", fake.lastItemCls)
	}
	runOK("chief-ctl", "item", "list", "--space", "spc_1", "--status", "working,needs_you", "--json")

	runOK("chief-ctl", "dispatch", "start", "--item", "itm_1", "--repo", "/tmp/repo", "--role", "worker", "--model", "gemini-4-carbon", "--thought", "high", "--goal", "Fix bug", "--done-when", "go test passes", "--json")
	if fake.lastDispNew.Model != "gemini-4-carbon" || fake.lastDispNew.ThoughtLevel != store.ThoughtLevelHigh {
		t.Fatalf("unexpected dispatch start: %+v", fake.lastDispNew)
	}
	runOK("chief-ctl", "dispatch", "review", "--of", "dsp_1", "--json")
	if fake.lastReview.OfDispatchID != "dsp_1" {
		t.Fatalf("unexpected dispatch review: %+v", fake.lastReview)
	}
	runOK("chief-ctl", "dispatch", "claim-verdict", "--review", "dsp_rev", "--verdict", "pass", "--json")
	if fake.lastVerdict.ReviewDispatchID != "dsp_rev" || fake.lastVerdict.Verdict != store.DispatchVerdictPass {
		t.Fatalf("unexpected claim-verdict: %+v", fake.lastVerdict)
	}
	runOK("chief-ctl", "dispatch", "rework", "--id", "dsp_1", "--feedback", "add unit test", "--json")
	if fake.lastRework.DispatchID != "dsp_1" || fake.lastRework.Feedback != "add unit test" {
		t.Fatalf("unexpected rework: %+v", fake.lastRework)
	}
	runOK("chief-ctl", "dispatch", "status", "--item", "itm_1", "--json")
	runOK("chief-ctl", "dispatch", "wait", "--id", "dsp_1", "--timeout", "10s", "--json")
	if fake.lastWait.DispatchID != "dsp_1" || fake.lastWait.TimeoutMS != 10000 {
		t.Fatalf("unexpected wait: %+v", fake.lastWait)
	}
}

func TestCmdChiefAndUI(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-home")

	// 1. Chief --dry-run previews command without touching disk (zero side effects).
	a, stdout, stderr := newTestApp(t, home, "", "")
	code := a.run([]string{"chief", "--conversation", "11111111-2222-3333-4444-555555555555", "--dry-run"})
	if code != 0 {
		t.Fatalf("chief --dry-run exit=%d stderr=%s", code, stderr.String())
	}
	var dry map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &dry); err != nil {
		t.Fatalf("decode chief dry-run: %v", err)
	}
	if dry["conversation_id"] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("unexpected dry conversation_id: %v", dry["conversation_id"])
	}
	if dry["idle_nudge_env"] != agyacp.IdleNudgeEnvKey+"="+agyacp.IdleNudgeEnvValue {
		t.Fatalf("missing idle nudge env: %v", dry["idle_nudge_env"])
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("chief --dry-run must not create or mutate home dir %s, err=%v", home, err)
	}

	// 2. Real chief launch with --conversation pins ID, and subsequent launch without --conversation resumes it via execFn.
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	aPin, _, stderrPin := newTestApp(t, home, "", "")
	aPin.execFn = func(string, []string, []string) error { return nil }
	if code := aPin.run([]string{"chief", "--agy", fakeAgy, "--conversation", "11111111-2222-3333-4444-555555555555"}); code != 0 {
		t.Fatalf("chief pin exec exit=%d stderr=%s", code, stderrPin.String())
	}

	var capturedArgv []string
	var capturedEnv []string
	a2, _, stderr2 := newTestApp(t, home, "", "")
	a2.execFn = func(argv0 string, argv []string, envv []string) error {
		capturedArgv = append([]string(nil), argv...)
		capturedEnv = append([]string(nil), envv...)
		return nil
	}
	if code := a2.run([]string{"chief", "--agy", fakeAgy}); code != 0 {
		t.Fatalf("chief exec exit=%d stderr=%s", code, stderr2.String())
	}
	joinedArgv := strings.Join(capturedArgv, " ")
	for _, want := range []string{
		"--model gemini-4-neon",
		"--effort low",
		`--settings {"showFeedbackSurvey":false}`,
		"--conversation 11111111-2222-3333-4444-555555555555",
	} {
		if !strings.Contains(joinedArgv, want) {
			t.Fatalf("expected %q in argv %q", want, joinedArgv)
		}
	}
	foundNudge := false
	for _, kv := range capturedEnv {
		if kv == agyacp.IdleNudgeEnvKey+"="+agyacp.IdleNudgeEnvValue {
			foundNudge = true
		}
	}
	if !foundNudge {
		t.Fatalf("expected %s=%s in chief exec env", agyacp.IdleNudgeEnvKey, agyacp.IdleNudgeEnvValue)
	}

	// 3. UI subcommand respects --no-osc7501 and invokes Bubble Tea runner
	calledUI := false
	a3, _, stderr3 := newTestApp(t, home, "/tmp/test-ui.sock", "")
	a3.runTUIFn = func(model tui.Model, _ io.Reader, _ io.Writer) error {
		calledUI = true
		_ = model
		return nil
	}
	if code := a3.run([]string{"ui", "--no-osc7501", "--host", "test-mini"}); code != 0 {
		t.Fatalf("ui exit=%d stderr=%s", code, stderr3.String())
	}
	if !calledUI {
		t.Fatal("expected runTUIFn to be invoked")
	}
}

func TestDaemonEndToEndLifecycle(t *testing.T) {
	home := filepath.Join(t.TempDir(), "rb-daemon-home")
	sockDir, err := os.MkdirTemp("/tmp", "rbd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")

	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	daemonErrCh := make(chan error, 1)

	daemonApp, _, _ := newTestApp(t, home, sockPath, "")
	go func() {
		daemonErrCh <- daemonApp.runDaemon(daemonCtx, daemonOptions{
			NoObserver: true,
			DryRunRex:  true,
			ReadyCh:    readyCh,
		})
	}()

	select {
	case bound := <-readyCh:
		if bound != sockPath {
			t.Fatalf("bound=%q, want %q", bound, sockPath)
		}
	case err := <-daemonErrCh:
		t.Fatalf("daemon exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon startup")
	}

	// Verify daemon.pid and 0600 socket exist.
	pidPath := filepath.Join(home, "daemon.pid")
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected daemon.pid to exist: %v", err)
	}
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("expected daemon socket to exist: %v", err)
	}
	if perm := sockInfo.Mode().Perm(); perm != config.FilePerm {
		t.Fatalf("socket perm=%o, want %o", perm, config.FilePerm)
	}

	// Drive real orchestrator via CLI commands over Unix socket.
	runCLI := func(args ...string) string {
		t.Helper()
		cliApp, out, errBuf := newTestApp(t, home, sockPath, "")
		if code := cliApp.run(args); code != 0 {
			t.Fatalf("CLI %v failed exit=%d stderr=%s", args, code, errBuf.String())
		}
		return out.String()
	}

	spRaw := runCLI("chief-ctl", "space", "create", "--slug", "e2e-cli", "--name", "E2E CLI", "--json")
	var sp store.Space
	if err := json.Unmarshal([]byte(spRaw), &sp); err != nil || sp.ID == "" {
		t.Fatalf("decode space: %v (%s)", err, spRaw)
	}

	itRaw := runCLI("chief-ctl", "item", "create", "--space", sp.ID, "--title", "Verify daemon wiring", "--json")
	var it store.Item
	if err := json.Unmarshal([]byte(itRaw), &it); err != nil || it.ID == "" {
		t.Fatalf("decode item: %v (%s)", err, itRaw)
	}

	runCLI("chief-ctl", "item", "set-needs-you",
		"--item", it.ID,
		"--expected-version", "1",
		"--kind", "question",
		"--summary", "Ready to ship?",
		"--question", "Approve phase 0 wiring?",
		"--json",
	)

	inboxRaw := runCLI("inbox", "--json")
	var inbox inboxOutput
	if err := json.Unmarshal([]byte(inboxRaw), &inbox); err != nil {
		t.Fatalf("decode inbox: %v (%s)", err, inboxRaw)
	}
	if len(inbox.Items) != 1 || inbox.Items[0].ID != it.ID || inbox.Items[0].SpaceSlug != "e2e-cli" {
		t.Fatalf("unexpected live daemon inbox: %+v", inbox.Items)
	}

	runCLI("decide", it.ID, "--approve", "--json")

	inboxAfterRaw := runCLI("inbox", "--json")
	var inboxAfter inboxOutput
	if err := json.Unmarshal([]byte(inboxAfterRaw), &inboxAfter); err != nil {
		t.Fatalf("decode inbox after decide: %v", err)
	}
	if len(inboxAfter.Items) != 0 {
		t.Fatalf("expected empty inbox after approve, got %+v", inboxAfter.Items)
	}

	// Shut down daemon cleanly and verify PID & socket cleanup.
	daemonCancel()
	select {
	case err := <-daemonErrCh:
		if err != nil {
			t.Fatalf("daemon returned error on clean shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown")
	}

	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("expected daemon.pid to be removed on shutdown, err=%v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected daemon socket to be removed on shutdown, err=%v", err)
	}
}
