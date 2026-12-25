package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

func TestAgyUsageQuotaProvider_ParsingCachingCircuitBreakerAndFailOpen(t *testing.T) {
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	t.Run("normal_above_threshold_and_cached", func(t *testing.T) {
		var calls atomic.Int32
		rawSample := "\r⠋ Fetching usage...\rQuota:\n" +
			"Gemini Models          Weekly Limit Remaining     40%   2026-12-29 11:24 CST\n" +
			"Gemini Models          Five Hour Limit Remaining  25%   2026-12-24 19:06 CST\n" +
			"Claude and GPT models  Weekly Limit Remaining     93%   2026-12-28 16:50 CST\n" +
			"Claude and GPT models  Five Hour Limit Remaining  100%\n"

		p := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			LowThresholdPct: 20,
			CheckInterval:   120 * time.Second,
			DefaultCooldown: 5 * time.Minute,
			Now:             nowFn,
			Runner: func(_ context.Context) (string, error) {
				calls.Add(1)
				return rawSample, nil
			},
		})
		defer p.Close()

		st1 := p.Refresh(context.Background())
		if !st1.Known || st1.Low || st1.RemainingPct != 25 {
			t.Fatalf("st1 = %+v, want Known=true Low=false RemainingPct=25", st1)
		}
		// Within cache interval -> CheckQuota returns cached immediately with no second CLI call.
		advance(30 * time.Second)
		st2 := p.CheckQuota(context.Background())
		if !st2.Known || st2.Low || st2.RemainingPct != 25 || calls.Load() != 1 {
			t.Fatalf("expected cached hit with 1 call, got st2=%+v calls=%d", st2, calls.Load())
		}
	})

	t.Run("below_threshold_triggers_low_and_boundary_20_passes", func(t *testing.T) {
		var outMu sync.Mutex
		output := "Quota:\nGemini Models Five Hour Limit Remaining 15%\n"
		p := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			LowThresholdPct: 20,
			CheckInterval:   60 * time.Second,
			Now:             nowFn,
			Runner: func(_ context.Context) (string, error) {
				outMu.Lock()
				defer outMu.Unlock()
				return output, nil
			},
		})
		defer p.Close()

		stLow := p.Refresh(context.Background())
		if !stLow.Known || !stLow.Low || stLow.RemainingPct != 15 || !strings.Contains(stLow.Message, "15%") {
			t.Fatalf("expected low quota circuit break at 15%%, got %+v", stLow)
		}

		// Advance past cache window and return exactly 20% -> NOT low (< 20 triggers).
		advance(61 * time.Second)
		outMu.Lock()
		output = "Quota:\nGemini Models Five Hour Limit Remaining 20%\n"
		outMu.Unlock()
		stBoundary := p.Refresh(context.Background())
		if !stBoundary.Known || stBoundary.Low || stBoundary.RemainingPct != 20 {
			t.Fatalf("expected 20%% to pass (<20 threshold), got %+v", stBoundary)
		}
	})

	t.Run("rate_limit_cooldown_overrides_and_expires", func(t *testing.T) {
		p := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			LowThresholdPct: 20,
			CheckInterval:   120 * time.Second,
			DefaultCooldown: 5 * time.Minute,
			Now:             nowFn,
			Runner: func(_ context.Context) (string, error) {
				return "Quota:\nGemini Models Five Hour Limit Remaining 85%\n", nil
			},
		})
		defer p.Close()

		st0 := p.Refresh(context.Background())
		if st0.Low {
			t.Fatalf("expected healthy quota before cooldown, got %+v", st0)
		}

		p.RecordRateLimit(2 * time.Minute)
		stCool := p.CheckQuota(context.Background())
		if !stCool.InCooldown || !stCool.Low || !strings.Contains(strings.ToLower(stCool.Message), "cooldown") {
			t.Fatalf("expected active cooldown, got %+v", stCool)
		}

		// Advance past cooldown -> recovers to healthy (refresh updates cache).
		advance(3 * time.Minute)
		stAfter := p.Refresh(context.Background())
		if stAfter.InCooldown || stAfter.Low || stAfter.RemainingPct != 85 {
			t.Fatalf("expected recovery after cooldown, got %+v", stAfter)
		}
	})

	t.Run("cli_error_or_unparseable_fails_open", func(t *testing.T) {
		pErr := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			Now: nowFn,
			Runner: func(_ context.Context) (string, error) {
				return "", errors.New("agy binary missing")
			},
		})
		defer pErr.Close()
		stErr := pErr.Refresh(context.Background())
		if stErr.Known || stErr.Low || stErr.InCooldown {
			t.Fatalf("expected fail-open on CLI error, got %+v", stErr)
		}

		pGarbage := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			Now: nowFn,
			Runner: func(_ context.Context) (string, error) {
				return "unexpected spinner output with no quota info", nil
			},
		})
		defer pGarbage.Close()
		stGarb := pGarbage.Refresh(context.Background())
		if stGarb.Known || stGarb.Low || stGarb.InCooldown {
			t.Fatalf("expected fail-open on unparseable output, got %+v", stGarb)
		}
	})

	t.Run("non_blocking_slow_runner_and_singleflight_and_clean_close", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{}, 1)
		release := make(chan struct{})

		p := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			LowThresholdPct: 20,
			CheckInterval:   120 * time.Second,
			Now:             nowFn,
			Runner: func(ctx context.Context) (string, error) {
				calls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return "Quota:\nGemini Models Five Hour Limit Remaining 12%\n", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		})
		defer p.Close()

		// 16 concurrent callers on cold cache MUST all return non-blocking (<50ms)
		// and trigger strictly ONE background refresh goroutine (singleflight).
		start := time.Now()
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st := p.CheckQuota(context.Background())
				if st.Low {
					t.Errorf("cold cache must fail-open non-blockingly, got %+v", st)
				}
			}()
		}
		wg.Wait()
		if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
			t.Fatalf("CheckQuota blocked for %s (must be <50ms non-blocking)", elapsed)
		}

		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatalf("expected background refresh goroutine to start")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected singleflight calls=1, got %d", got)
		}

		// Release slow runner and wait until async cache populates.
		close(release)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			st := p.CheckQuota(context.Background())
			if st.Known && st.Low && st.RemainingPct == 12 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		stPopulated := p.CheckQuota(context.Background())
		if !stPopulated.Known || !stPopulated.Low || stPopulated.RemainingPct != 12 {
			t.Fatalf("expected async cache to populate 12%% low quota, got %+v", stPopulated)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected still 1 runner call after cache populated, got %d", got)
		}

		// Verify Close cancels an in-flight slow runner cleanly without hanging.
		pCancel := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			Now: nowFn,
			Runner: func(ctx context.Context) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			},
		})
		_ = pCancel.CheckQuota(context.Background())
		closeStart := time.Now()
		pCancel.Close()
		if elapsed := time.Since(closeStart); elapsed > 500*time.Millisecond {
			t.Fatalf("Close() took %s to cancel in-flight probe", elapsed)
		}
	})

	t.Run("resets_at_parsing_formats_and_force_refresh_debounce", func(t *testing.T) {
		ref := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

		// 1. Real agy usage output with CST timestamps -> picks lowest remaining row's ResetsAt.
		rawCST := "Quota:\n" +
			"Gemini Models          Weekly Limit Remaining     40%   2026-12-29 11:24 CST\n" +
			"Gemini Models          Five Hour Limit Remaining  15%   2026-12-24 19:06 CST\n" +
			"Claude and GPT models  Weekly Limit Remaining     93%   2026-12-28 16:50 CST\n"
		parsed, ok := parseAgyUsage(rawCST, ref)
		if !ok || parsed.RemainingPct != 15 || parsed.ResetsAt.IsZero() {
			t.Fatalf("parseAgyUsage(CST) = %+v ok=%v", parsed, ok)
		}
		// 2026-12-24 19:06 +08:00 == 2026-12-24 11:06:00Z (on Asia/Shanghai or default CST=+0800).
		if parsed.ResetsAt.Location() != time.UTC {
			t.Fatalf("expected UTC ResetsAt, got %v", parsed.ResetsAt.Location())
		}

		// 2. RFC3339 / ISO8601 format
		parsedISO, ok := parseAgyUsage("Quota:\nModel Five Hour Limit Remaining 10% 2026-12-25T03:30:00Z\n", ref)
		wantISO := time.Date(2026, 12, 25, 3, 30, 0, 0, time.UTC)
		if !ok || parsedISO.RemainingPct != 10 || !parsedISO.ResetsAt.Equal(wantISO) {
			t.Fatalf("parseAgyUsage(ISO) = %+v, want %v", parsedISO, wantISO)
		}

		// 3. Explicit numeric offset +0800
		parsedOff, ok := parseAgyUsage("Quota:\nModel Limit Remaining 18% 2026-12-25 12:00 +0800\n", ref)
		wantOff := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
		if !ok || parsedOff.RemainingPct != 18 || !parsedOff.ResetsAt.Equal(wantOff) {
			t.Fatalf("parseAgyUsage(+0800) = %+v, want %v", parsedOff, wantOff)
		}

		// 4. Relative duration ("in 2h 30m")
		parsedRel, ok := parseAgyUsage("Quota:\nModel Limit Remaining 5% resets in 2h 30m\n", ref)
		wantRel := ref.Add(2*time.Hour + 30*time.Minute)
		if !ok || parsedRel.RemainingPct != 5 || !parsedRel.ResetsAt.Equal(wantRel) {
			t.Fatalf("parseAgyUsage(relative) = %+v, want %v", parsedRel, wantRel)
		}

		// 5. Missing/unknown reset timestamp -> zero time, no error.
		parsedNoTS, ok := parseAgyUsage("Quota:\nModel Limit Remaining 100%\n", ref)
		if !ok || parsedNoTS.RemainingPct != 100 || !parsedNoTS.ResetsAt.IsZero() {
			t.Fatalf("parseAgyUsage(no-ts) = %+v, want zero ResetsAt", parsedNoTS)
		}

		// 6. ForceRefresh updates cache immediately and honors ForceMinGap debounce.
		var forceCalls atomic.Int32
		var respMu sync.Mutex
		curResp := "Quota:\nModel Five Hour Limit Remaining 10% 2026-12-24T17:00:00Z\n"
		p := newAgyUsageQuotaProvider(agyUsageQuotaConfig{
			LowThresholdPct: 20,
			CheckInterval:   120 * time.Second,
			ForceMinGap:     10 * time.Second,
			Now:             nowFn,
			Runner: func(_ context.Context) (string, error) {
				forceCalls.Add(1)
				respMu.Lock()
				defer respMu.Unlock()
				return curResp, nil
			},
		})
		defer p.Close()

		stA := p.ForceRefresh(context.Background())
		if !stA.Known || !stA.Low || stA.RemainingPct != 10 || stA.Stale || !stA.ResetsAt.Equal(time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)) || forceCalls.Load() != 1 {
			t.Fatalf("ForceRefresh #1 = %+v calls=%d", stA, forceCalls.Load())
		}
		if gotReset := p.ResetsAt(); !gotReset.Equal(time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)) {
			t.Fatalf("ResetsAt = %v, want 2026-12-24T17:00:00Z", gotReset)
		}

		// Immediate second ForceRefresh within ForceMinGap is debounced (no extra runner call).
		respMu.Lock()
		curResp = "Quota:\nModel Five Hour Limit Remaining 95% 2026-12-24T22:00:00Z\n"
		respMu.Unlock()
		stDebounced := p.ForceRefresh(context.Background())
		if forceCalls.Load() != 1 || stDebounced.RemainingPct != 10 {
			t.Fatalf("expected debounced ForceRefresh, got st=%+v calls=%d", stDebounced, forceCalls.Load())
		}

		// After ForceMinGap elapses, ForceRefresh executes and updates to 95% + new ResetsAt.
		advance(11 * time.Second)
		stB := p.ForceRefresh(context.Background())
		wantResetB := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)
		if forceCalls.Load() != 2 || !stB.Known || stB.Low || stB.RemainingPct != 95 || stB.Stale || !stB.ResetsAt.Equal(wantResetB) {
			t.Fatalf("ForceRefresh after gap = %+v calls=%d", stB, forceCalls.Load())
		}
		snap := p.QuotaSnapshot(context.Background())
		if !snap.Known || snap.Stale || snap.RemainingPct != 95 || !snap.ResetsAt.Equal(wantResetB) {
			t.Fatalf("QuotaSnapshot = %+v", snap)
		}
		det := p.CachedDetail()
		if !det.Known || det.Stale || det.RemainingPct != 95 || !det.ResetsAt.Equal(wantResetB) {
			t.Fatalf("CachedDetail = %+v", det)
		}
	})
}

func TestChiefCtlDispatchStart_WorkspaceAndUserRequestFlags(t *testing.T) {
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
		Dispatches: svc,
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

	runExpectCode := func(wantCode int, args ...string) string {
		t.Helper()
		a, stdout, stderr := newTestApp(t, home, sock, "")
		code := a.run(args)
		if code != wantCode {
			t.Fatalf("args=%v exit=%d want=%d stderr=%s stdout=%s", args, code, wantCode, stderr.String(), stdout.String())
		}
		return stderr.String()
	}

	// 1. --workspace auto + --user-request
	runExpectCode(0, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--repo", "/workspace/app",
		"--workspace", "auto",
		"--user-request", "Please preserve exact error format",
		"--goal", "fix parser", "--done-when", "tests pass", "--json")
	if svc.lastDispNew.WorkspaceMode != store.WorkspaceModeAuto || svc.lastDispNew.VerbatimRequest != "Please preserve exact error format" {
		t.Fatalf("unexpected auto dispatch params: %+v", svc.lastDispNew)
	}

	// 2. --direct shorthand
	runExpectCode(0, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--repo", "/workspace/app",
		"--direct", "--goal", "quick edit", "--done-when", "done", "--json")
	if svc.lastDispNew.WorkspaceMode != store.WorkspaceModeDirect {
		t.Fatalf("expected WorkspaceMode=direct, got %+v", svc.lastDispNew)
	}

	// 3. --worktree shorthand
	runExpectCode(0, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--repo", "/workspace/app",
		"--worktree", "--goal", "isolated edit", "--done-when", "done", "--json")
	if svc.lastDispNew.WorkspaceMode != store.WorkspaceModeWorktree {
		t.Fatalf("expected WorkspaceMode=worktree, got %+v", svc.lastDispNew)
	}

	// 4. Mutually exclusive flags rejected
	errMsg := runExpectCode(1, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--direct", "--worktree",
		"--goal", "bad", "--done-when", "bad")
	if !strings.Contains(errMsg, "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error, got %q", errMsg)
	}
	errMsg2 := runExpectCode(1, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--workspace", "auto", "--direct",
		"--goal", "bad", "--done-when", "bad")
	if !strings.Contains(errMsg2, "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error for --workspace + --direct, got %q", errMsg2)
	}

	// 5. Invalid workspace value rejected
	errMsg3 := runExpectCode(1, "chief-ctl", "dispatch", "start",
		"--item", "itm_1", "--workspace", "invalid",
		"--goal", "bad", "--done-when", "bad")
	if !strings.Contains(errMsg3, "invalid --workspace") {
		t.Fatalf("expected invalid --workspace error, got %q", errMsg3)
	}
}
