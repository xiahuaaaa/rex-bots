package main

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rex-bots/internal/config"

	_ "modernc.org/sqlite"
)

func createFakeSummariesDB(t *testing.T, rows []struct {
	id         string
	stepCount  int
	lastMod    string
	lastInput  string
	parentID   string
	workspaces []string
}) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			preview text NOT NULL DEFAULT "",
			step_count integer NOT NULL DEFAULT 0,
			last_modified_time datetime NOT NULL,
			workspace_uris text NOT NULL,
			status text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT "",
			last_user_input_time datetime NOT NULL
		)`)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range rows {
		uris := make([]string, 0, len(r.workspaces))
		for _, ws := range r.workspaces {
			u := &url.URL{Scheme: "file", Path: filepath.ToSlash(ws)}
			uris = append(uris, u.String())
		}
		urisJSON, _ := json.Marshal(uris)
		_, err := db.Exec(`
			INSERT INTO conversation_summaries
				(conversation_id, step_count, last_modified_time, workspace_uris, parent_conversation_id, last_user_input_time)
			VALUES (?, ?, ?, ?, ?, ?)`,
			r.id, r.stepCount, r.lastMod, string(urisJSON), r.parentID, r.lastInput,
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func TestCmdChiefConversationDiscoveryNewAndSessionStartPinning(t *testing.T) {
	const (
		uuidOldChief    = "11111111-1111-4111-8111-111111111111"
		uuidLatestChief = "22222222-2222-4222-8222-222222222222"
		uuidSubagent    = "33333333-3333-4333-8333-333333333333"
		uuidOtherRepo   = "44444444-4444-4444-8444-444444444444"
		uuidSiblingDir  = "55555555-5555-4555-8555-555555555555"
		uuidPinnedNew   = "66666666-6666-4666-8666-666666666666"
		uuidExplicit    = "77777777-7777-4777-8777-777777777777"
	)

	home := filepath.Join(t.TempDir(), "rb-chief-test")
	chiefHome := filepath.Join(home, "chief-home")
	convFile := filepath.Join(chiefHome, chiefConvIDFileName)

	fakeDB := createFakeSummariesDB(t, []struct {
		id         string
		stepCount  int
		lastMod    string
		lastInput  string
		parentID   string
		workspaces []string
	}{
		{
			id:         uuidOldChief,
			stepCount:  8,
			lastMod:    "2026-12-22 09:00:00+00:00",
			lastInput:  "2026-12-22 08:59:00+00:00",
			workspaces: []string{chiefHome},
		},
		{
			id:         uuidLatestChief,
			stepCount:  12,
			lastMod:    "2026-12-23 06:44:51+00:00",
			lastInput:  "2026-12-23 06:44:33+00:00",
			workspaces: []string{chiefHome},
		},
		{
			// Subagent is newer than latest Chief but must be ignored because parent_conversation_id != ''.
			id:         uuidSubagent,
			stepCount:  5,
			lastMod:    "2026-12-23 09:00:00+00:00",
			lastInput:  "2026-12-23 09:00:00+00:00",
			parentID:   uuidLatestChief,
			workspaces: []string{chiefHome},
		},
		{
			// Sibling directory sharing a string prefix must NOT match chief-home.
			id:         uuidSiblingDir,
			stepCount:  20,
			lastMod:    "2026-12-23 10:00:00+00:00",
			lastInput:  "2026-12-23 10:00:00+00:00",
			workspaces: []string{chiefHome + "-2"},
		},
		{
			id:         uuidOtherRepo,
			stepCount:  30,
			lastMod:    "2026-12-23 11:00:00+00:00",
			lastInput:  "2026-12-23 11:00:00+00:00",
			workspaces: []string{"/workspace/unrelated"},
		},
	})

	fakeAgy := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	runLaunch := func(db string, args ...string) ([]string, int, string) {
		t.Helper()
		var argv []string
		a, _, stderr := newTestApp(t, home, "", "")
		a.agySummariesDB = db
		a.execFn = func(_ string, gotArgv []string, _ []string) error {
			argv = append([]string(nil), gotArgv...)
			return nil
		}
		cmdArgs := append([]string{"chief", "--agy", fakeAgy, "--autostart=false"}, args...)
		code := a.run(cmdArgs)
		return argv, code, stderr.String()
	}

	runDry := func(db string, args ...string) (map[string]any, int, string) {
		t.Helper()
		a, out, stderr := newTestApp(t, home, "", "")
		a.agySummariesDB = db
		code := a.run(append([]string{"chief", "--dry-run"}, args...))
		if code != 0 {
			return nil, code, stderr.String()
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("decode chief dry-run json: %v (%s)", err, out.String())
		}
		return m, 0, ""
	}

	// 0. Dry-run auto-discovers uuidLatestChief strictly read-only WITHOUT creating home or writing .conversation-id.
	resDry, code, errStr := runDry(fakeDB)
	if code != 0 {
		t.Fatalf("chief dry-run auto-discover failed exit=%d stderr=%s", code, errStr)
	}
	if resDry["conversation_id"] != uuidLatestChief || resDry["discovered"] != true {
		t.Fatalf("expected dry-run discovered %s, got %+v", uuidLatestChief, resDry)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("dry-run discovery must not create/mutate home dir %s, err=%v", home, err)
	}

	// 0b. Dry-run with explicit --conversation also leaves disk untouched.
	resDryExp, code, errStr := runDry(fakeDB, "--conversation", uuidExplicit)
	if code != 0 || resDryExp["conversation_id"] != uuidExplicit {
		t.Fatalf("chief dry-run explicit failed exit=%d res=%+v stderr=%s", code, resDryExp, errStr)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("dry-run --conversation must not create/mutate home dir %s, err=%v", home, err)
	}

	// 1. Real launch with empty .conversation-id auto-discovers uuidLatestChief from read-only DB and pins it.
	argv1, code, errStr := runLaunch(fakeDB)
	if code != 0 {
		t.Fatalf("chief auto-discover failed exit=%d stderr=%s", code, errStr)
	}
	if !strings.Contains(strings.Join(argv1, " "), "--conversation "+uuidLatestChief) {
		t.Fatalf("expected --conversation %s in argv %v", uuidLatestChief, argv1)
	}
	rawPinned, err := os.ReadFile(convFile)
	if err != nil || strings.TrimSpace(string(rawPinned)) != uuidLatestChief {
		t.Fatalf("expected .conversation-id persisted to %s, got %q err=%v", uuidLatestChief, string(rawPinned), err)
	}
	if info, err := os.Stat(convFile); err != nil || info.Mode().Perm() != config.FilePerm {
		t.Fatalf("expected 0600 perms on .conversation-id, got %o err=%v", info.Mode().Perm(), err)
	}

	// 2. Subsequent launch reuses pinned .conversation-id without hitting DB discovery (even if DB path is missing).
	res2, code, errStr := runDry(filepath.Join(t.TempDir(), "nonexistent.db"))
	if code != 0 {
		t.Fatalf("chief pinned reuse failed exit=%d stderr=%s", code, errStr)
	}
	if res2["conversation_id"] != uuidLatestChief || res2["discovered"] != false {
		t.Fatalf("expected pinned reuse of %s, got %+v", uuidLatestChief, res2)
	}

	// 3. --new clears old .conversation-id and omits --conversation (does not query DB).
	argvNew, code, errStr := runLaunch(fakeDB, "--new")
	if code != 0 {
		t.Fatalf("chief --new failed exit=%d stderr=%s", code, errStr)
	}
	if strings.Contains(strings.Join(argvNew, " "), "--conversation") {
		t.Fatalf("expected no --conversation with --new, got argv %v", argvNew)
	}
	if _, err := os.Stat(convFile); !os.IsNotExist(err) {
		t.Fatalf("expected .conversation-id removed by --new, err=%v", err)
	}

	// 4. Simulate fresh agy firing SessionStart hook via `rex-bots guard-hook --role chief`,
	// then verify next `rex-bots chief` resumes the newly pinned UUID.
	aHook, outHook, errHook := newTestApp(t, home, "", `{"hookEventName":"SessionStart","conversationId":"`+uuidPinnedNew+`","cwd":"`+chiefHome+`"}`)
	if hCode := aHook.run([]string{"guard-hook", "--role", "chief", "--chief-home", chiefHome, "--home", home}); hCode != 0 {
		t.Fatalf("guard-hook SessionStart exit=%d stderr=%s", hCode, errHook.String())
	}
	if strings.TrimSpace(outHook.String()) != "{}" {
		t.Fatalf("expected {} stdout from SessionStart guard-hook, got %q", outHook.String())
	}
	resAfterHook, code, errStr := runDry(filepath.Join(t.TempDir(), "nonexistent.db"))
	if code != 0 {
		t.Fatalf("chief after SessionStart hook failed exit=%d stderr=%s", code, errStr)
	}
	if resAfterHook["conversation_id"] != uuidPinnedNew {
		t.Fatalf("expected resumed %s pinned by SessionStart, got %+v", uuidPinnedNew, resAfterHook)
	}

	// 5. Explicit --conversation overrides pinned ID; invalid UUID and --new+--conversation fail fast.
	resExp, code, errStr := runDry(fakeDB, "--conversation", uuidExplicit)
	if code != 0 {
		t.Fatalf("chief --conversation failed exit=%d stderr=%s", code, errStr)
	}
	if resExp["conversation_id"] != uuidExplicit {
		t.Fatalf("expected explicit %s, got %+v", uuidExplicit, resExp)
	}
	if _, code, _ := runDry(fakeDB, "--conversation", "not-a-uuid"); code == 0 {
		t.Fatal("expected error for invalid --conversation UUID")
	}
	if _, code, _ := runDry(fakeDB, "--new", "--conversation", uuidExplicit); code == 0 {
		t.Fatal("expected error combining --new and --conversation")
	}

	// 6. Corrupt .conversation-id degrades cleanly and falls back to read-only DB discovery.
	if err := os.WriteFile(convFile, []byte("corrupt-non-uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resRecover, code, errStr := runDry(fakeDB)
	if code != 0 {
		t.Fatalf("chief corrupt recovery failed exit=%d stderr=%s", code, errStr)
	}
	if resRecover["conversation_id"] != uuidLatestChief || resRecover["discovered"] != true {
		t.Fatalf("expected recovery to %s from DB, got %+v", uuidLatestChief, resRecover)
	}

	// 7. Missing DB with no pinned ID degrades silently to fresh launch without error.
	if err := os.Remove(convFile); err != nil {
		t.Fatal(err)
	}
	resFresh, code, errStr := runDry(filepath.Join(t.TempDir(), "missing.db"))
	if code != 0 {
		t.Fatalf("chief with missing DB should degrade silently, exit=%d stderr=%s", code, errStr)
	}
	if resFresh["conversation_id"] != "" {
		t.Fatalf("expected empty conversation_id when DB missing, got %+v", resFresh)
	}
}
