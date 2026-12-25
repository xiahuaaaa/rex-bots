package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestV2MigrationUpgradesLegacy7TableDBAndReconcilesZombies(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.sqlite")

	// 1. Seed a pure legacy v1 7-table SQLite database without any v2 columns/tables.
	rawDB, err := sql.Open("sqlite", buildDSN(dbPath))
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, schemaDDL); err != nil {
		t.Fatalf("apply legacy schemaDDL: %v", err)
	}
	nowStr := formatTime(time.Now().UTC())
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO spaces (id, slug, name, objective, repo_paths_json, context_path, context_revision, status, created_at, updated_at)
		VALUES ('sp-leg', 'legacy-space', 'Legacy', 'obj', '[]', 'spaces/legacy/context.md', 1, 'active', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed legacy space: %v", err)
	}
	// Zombie item 1: item=working, worker dispatch=done with worktree -> should recover to needs_you(code_review) + delivery_state=ready.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO items (id, space_id, title, status, summary, question, options_json, detail_path, review_locked, seen_acted, version, created_at, updated_at)
		VALUES ('it-zombie-done', 'sp-leg', 'Zombie Done', 'working', '', '', '[]', '', 0, 0, 1, ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed zombie done item: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO dispatches (id, item_id, space_id, role, harness, model, thought_level, mode, repo_path, worktree_path, branch_name, state, goal, done_when, final_summary, created_at, updated_at)
		VALUES ('dsp-leg-1', 'it-zombie-done', 'sp-leg', 'worker', 'agy', 'gemini-4-neon', 'medium', 'auto', '/tmp/r', '/tmp/wt/1', 'rexbots/x', 'done', 'g', 'd', 'finished work', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed legacy done dispatch: %v", err)
	}
	// Zombie item 2: item=working, dispatch orphaned in blocked_perm + pending permission -> should fail dispatch, expire permission, recover item to needs_you(triage_timeout).
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO items (id, space_id, title, status, summary, question, options_json, detail_path, review_locked, seen_acted, version, created_at, updated_at)
		VALUES ('it-zombie-orphan', 'sp-leg', 'Zombie Orphan', 'working', '', '', '[]', '', 0, 0, 1, ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed zombie orphan item: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO dispatches (id, item_id, space_id, role, harness, model, thought_level, mode, state, goal, done_when, created_at, updated_at)
		VALUES ('dsp-leg-2', 'it-zombie-orphan', 'sp-leg', 'worker', 'agy', 'gemini-4-neon', 'medium', 'auto', 'blocked_perm', 'g', 'd', ?, ?)`, nowStr, nowStr); err != nil {
		t.Fatalf("seed legacy orphan dispatch: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO pending_permissions (id, dispatch_id, item_id, rpc_request_id, tool_name, tool_title, tool_args_json, options_json, status, created_at)
		VALUES ('perm-leg-1', 'dsp-leg-2', 'it-zombie-orphan', '"req:1"', 'run_command', 'git push', '{}', '[]', 'pending', ?)`, nowStr); err != nil {
		t.Fatalf("seed legacy perm: %v", err)
	}
	_ = rawDB.Close()

	// 2. Open via Store.Open -> idempotent v2 migration upgrades without losing legacy data.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB with v2 migration: %v", err)
	}
	defer func() { _ = st.Close() }()

	sp, err := st.GetSpace(ctx, "sp-leg")
	if err != nil {
		t.Fatalf("GetSpace legacy: %v", err)
	}
	if sp.PermissionPolicy != SpacePolicyStandard || !sp.AutoReviewDefault {
		t.Fatalf("unexpected migrated space defaults: %+v", sp)
	}
	legacyDisp, err := st.GetDispatch(ctx, "dsp-leg-1")
	if err != nil {
		t.Fatalf("GetDispatch legacy: %v", err)
	}
	if legacyDisp.WorkspaceMode != WorkspaceModeAuto || legacyDisp.VerbatimRequest != "" || legacyDisp.MachineCheckJSON != "" {
		t.Fatalf("unexpected migrated dispatch v3 defaults: %+v", legacyDisp)
	}
	var migV3 int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&migV3); err != nil || migV3 != 1 {
		t.Fatalf("expected schema_migrations version 3 recorded, count=%d err=%v", migV3, err)
	}

	// 3. Reconcile stale working items + orphaned dispatches.
	rep, err := st.ReconcileStaleWorkingItems(ctx)
	if err != nil {
		t.Fatalf("ReconcileStaleWorkingItems: %v", err)
	}
	if rep.FailedOrphanDispatches != 1 || rep.ExpiredPermissions != 1 || rep.RecoveredWorkingItems != 2 {
		t.Fatalf("unexpected reconcile report: %+v", rep)
	}

	itDone, err := st.GetItem(ctx, "it-zombie-done")
	if err != nil || itDone.Status != ItemStatusNeedsYou || itDone.NeedsYouKind != NeedsYouCodeReview || itDone.DeliveryState != DeliveryStateReady {
		t.Fatalf("expected recovered code_review ready item, got %+v (err=%v)", itDone, err)
	}
	itOrphan, err := st.GetItem(ctx, "it-zombie-orphan")
	if err != nil || itOrphan.Status != ItemStatusNeedsYou || itOrphan.NeedsYouKind != NeedsYouTriageTimeout {
		t.Fatalf("expected recovered triage_timeout item, got %+v (err=%v)", itOrphan, err)
	}
	permAfter, err := st.GetPendingPermission(ctx, "perm-leg-1")
	if err != nil || permAfter.Status != PermissionStatusExpired {
		t.Fatalf("expected expired orphan perm, got %+v (err=%v)", permAfter, err)
	}

	// Running reconcile a second time must be a strict no-op (idempotent).
	rep2, err := st.ReconcileStaleWorkingItems(ctx)
	if err != nil {
		t.Fatalf("second ReconcileStaleWorkingItems: %v", err)
	}
	if rep2.FailedOrphanDispatches != 0 || rep2.ExpiredPermissions != 0 || rep2.RecoveredWorkingItems != 0 {
		t.Fatalf("second reconcile was not idempotent: %+v", rep2)
	}
}

func TestV2TablesCRUDChiefInboxRulesWatchesCronChannels(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()

	sp, err := st.CreateSpace(ctx, CreateSpaceParams{Slug: "v2-space", Name: "V2 Space"})
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	autoOff := false
	spPol, err := st.SetSpacePolicy(ctx, sp.ID, SpacePolicyTrusted, &autoOff)
	if err != nil || spPol.PermissionPolicy != SpacePolicyTrusted || spPol.AutoReviewDefault {
		t.Fatalf("SetSpacePolicy failed: %+v err=%v", spPol, err)
	}

	// 1. chief_inbox: dedupe, count, mark delivered, ack.
	c1, err := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{
		DedupeKey: "disp-done-1",
		Kind:      "dispatch_done",
		SpaceID:   sp.ID,
		Summary:   "Worker finished auth refactor",
	})
	if err != nil {
		t.Fatalf("EnqueueChiefInbox c1: %v", err)
	}
	cDup, err := st.EnqueueChiefInbox(ctx, EnqueueChiefInboxParams{
		DedupeKey: "disp-done-1",
		Kind:      "dispatch_done",
		SpaceID:   sp.ID,
		Summary:   "Duplicate should return existing",
	})
	if err != nil || cDup.ID != c1.ID {
		t.Fatalf("chief_inbox dedupe failed: c1=%s cDup=%+v err=%v", c1.ID, cDup, err)
	}
	cnt, err := st.CountPendingChiefInbox(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("CountPendingChiefInbox = %d (err=%v), want 1", cnt, err)
	}
	if err := st.IncrementChiefInboxAttempts(ctx, []string{c1.ID}); err != nil {
		t.Fatalf("IncrementChiefInboxAttempts: %v", err)
	}
	if err := st.MarkChiefInboxDelivered(ctx, []string{c1.ID}); err != nil {
		t.Fatalf("MarkChiefInboxDelivered: %v", err)
	}
	if err := st.AckChiefInbox(ctx, c1.ID); err != nil {
		t.Fatalf("AckChiefInbox: %v", err)
	}

	// 2. permission_rules: idempotent insert, applicable lookup, logical revoke.
	r1, err := st.AddPermissionRule(ctx, AddPermissionRuleParams{
		Scope:     RuleScopeSpace,
		SpaceID:   sp.ID,
		ToolClass: "command",
		MatchKind: "cmd_segment",
		Pattern:   "npm:ci",
		Signature: "command:cmd_segment:npm:ci",
		Decision:  "allow",
		Reason:    "approved via [A]",
	})
	if err != nil {
		t.Fatalf("AddPermissionRule: %v", err)
	}
	rDup, err := st.AddPermissionRule(ctx, AddPermissionRuleParams{
		Scope:     RuleScopeSpace,
		SpaceID:   sp.ID,
		ToolClass: "command",
		MatchKind: "cmd_segment",
		Pattern:   "npm:ci",
		Signature: "command:cmd_segment:npm:ci",
	})
	if err != nil || rDup.ID != r1.ID {
		t.Fatalf("AddPermissionRule dedupe failed: %+v vs %+v (err=%v)", rDup, r1, err)
	}
	appRules, err := st.ListApplicablePermissionRules(ctx, sp.ID, "dsp_any", time.Now().UTC())
	if err != nil || len(appRules) != 1 {
		t.Fatalf("ListApplicablePermissionRules len=%d err=%v", len(appRules), err)
	}
	if err := st.RevokePermissionRule(ctx, r1.ID); err != nil {
		t.Fatalf("RevokePermissionRule: %v", err)
	}
	if err := st.RevokePermissionRule(ctx, r1.ID); !errors.Is(err, ErrAlreadyResolved) {
		t.Fatalf("double revoke err=%v, want ErrAlreadyResolved", err)
	}
	appRulesAfter, _ := st.ListApplicablePermissionRules(ctx, sp.ID, "dsp_any", time.Now().UTC())
	if len(appRulesAfter) != 0 {
		t.Fatalf("expected 0 active rules after revoke, got %d", len(appRulesAfter))
	}

	// 3. external_watches: create, list due, update poll, remove.
	w, err := st.CreateWatch(ctx, CreateWatchParams{
		SpaceID:         sp.ID,
		Kind:            WatchKindStitchLoop,
		ExternalRef:     "slxp-1234",
		Title:           "Cloud task",
		PollIntervalSec: 30,
	})
	if err != nil {
		t.Fatalf("CreateWatch: %v", err)
	}
	due, err := st.ListDueWatches(ctx, time.Now().UTC().Add(time.Second))
	if err != nil || len(due) != 1 {
		t.Fatalf("ListDueWatches len=%d err=%v", len(due), err)
	}
	updatedW, err := st.UpdateWatchPoll(ctx, UpdateWatchPollParams{
		ID:              w.ID,
		Status:          WatchStatusDone,
		ExternalState:   "done",
		LastSummary:     "COMPLETED with PR",
		LastFingerprint: "fp-1",
		NextPollAt:      time.Now().UTC().Add(time.Minute),
	})
	if err != nil || updatedW.ExternalState != "done" || updatedW.Status != WatchStatusDone {
		t.Fatalf("UpdateWatchPoll failed: %+v err=%v", updatedW, err)
	}
	if err := st.RemoveWatch(ctx, w.ID); err != nil {
		t.Fatalf("RemoveWatch: %v", err)
	}

	// 4. cron_jobs: create, list due, record run, toggle.
	cj, err := st.CreateCronJob(ctx, CreateCronJobParams{
		SpaceID:          sp.ID,
		Name:             "nightly-audit",
		ScheduleExpr:     "@every 10m",
		PrecheckCmd:      "test -f trigger",
		DispatchSpecJSON: `{"role":"readonly","goal":"audit","done_when":"done"}`,
	})
	if err != nil {
		t.Fatalf("CreateCronJob: %v", err)
	}
	dueCron, err := st.ListDueCronJobs(ctx, time.Now().UTC().Add(time.Second))
	if err != nil || len(dueCron) != 1 {
		t.Fatalf("ListDueCronJobs len=%d err=%v", len(dueCron), err)
	}
	if _, err := st.RecordCronJobRun(ctx, cj.ID, time.Now().UTC(), time.Now().UTC().Add(10*time.Minute), "skipped_precheck"); err != nil {
		t.Fatalf("RecordCronJobRun: %v", err)
	}
	toggled, err := st.SetCronJobEnabled(ctx, cj.Name, false)
	if err != nil || toggled.Enabled {
		t.Fatalf("SetCronJobEnabled failed: %+v err=%v", toggled, err)
	}

	// 5. channel_state & channel_outbox: cursor upsert, idempotent enqueue, sent, echo match.
	cs, err := st.UpsertChannelState(ctx, "imessage", "4200", `{"self_handle":"self@example.com"}`)
	if err != nil || cs.Cursor != "4200" {
		t.Fatalf("UpsertChannelState: %+v err=%v", cs, err)
	}
	gotCS, err := st.GetChannelState(ctx, "imessage")
	if err != nil || gotCS.Cursor != "4200" {
		t.Fatalf("GetChannelState: %+v err=%v", gotCS, err)
	}
	ob, created, err := st.EnqueueOutbox(ctx, EnqueueOutboxParams{
		Channel:   "imessage",
		DedupeKey: "perm-notify-1",
		Recipient: "self@example.com",
		ItemID:    "it-1",
		Body:      "[rex-bots] Approval needed",
	})
	if err != nil || !created {
		t.Fatalf("EnqueueOutbox: created=%v err=%v", created, err)
	}
	obDup, createdDup, err := st.EnqueueOutbox(ctx, EnqueueOutboxParams{
		Channel:   "imessage",
		DedupeKey: "perm-notify-1",
		Recipient: "self@example.com",
		Body:      "[rex-bots] Approval needed",
	})
	if err != nil || createdDup || obDup.ID != ob.ID {
		t.Fatalf("EnqueueOutbox dedupe failed: created=%v id=%s err=%v", createdDup, obDup.ID, err)
	}
	if err := st.MarkOutboxSent(ctx, ob.ID, "ext-formatted-sha256"); err != nil {
		t.Fatalf("MarkOutboxSent: %v", err)
	}
	// Verify MatchOutboxEchoGUID matches by external_msg_id (formatted body sha256) as well as raw body_sha256.
	matched, err := st.MatchOutboxEchoGUID(ctx, "imessage", "ext-formatted-sha256", "GUID-1234", time.Now().UTC().Add(-5*time.Minute))
	if err != nil || matched.MatchedMsgGUID != "GUID-1234" {
		t.Fatalf("MatchOutboxEchoGUID(external_msg_id): %+v err=%v", matched, err)
	}
	byGUID, err := st.FindOutboxByMatchedGUID(ctx, "GUID-1234")
	if err != nil || byGUID.ID != ob.ID {
		t.Fatalf("FindOutboxByMatchedGUID: %+v err=%v", byGUID, err)
	}
}
