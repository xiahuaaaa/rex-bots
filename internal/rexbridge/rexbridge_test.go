package rexbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- OSC 7501 Tests ---

func TestOSC7501FormatAndParseRoundTrip(t *testing.T) {
	prog := 42
	cases := []struct {
		name string
		rec  OSC7501Record
	}{
		{
			name: "working_workers_subrecord",
			rec: OSC7501Record{
				State:    OSCStateWorking,
				App:      DefaultOSC7501App,
				ID:       RecordIDWorkers,
				Progress: &prog,
				Title:    "Workers",
				Msg:      "2 running · 中文测试",
			},
		},
		{
			name: "blocked_permission",
			rec: OSC7501Record{
				State: OSCStateBlocked,
				Kind:  OSCKindPermission,
				App:   DefaultOSC7501App,
				ID:    RecordIDNeedsYou,
				Title: "Needs You (2)",
				Msg:   "git push origin main (+1 more)",
			},
		},
		{
			name: "blocked_question",
			rec: OSC7501Record{
				State: OSCStateBlocked,
				Kind:  OSCKindQuestion,
				App:   DefaultOSC7501App,
				ID:    "needs-you/item-1",
				Title: "Question",
				Msg:   "Which database engine?",
			},
		},
		{
			name: "idle_root",
			rec: OSC7501Record{
				State: OSCStateIdle,
				App:   DefaultOSC7501App,
			},
		},
		{
			name: "clear_subrecord",
			rec: OSC7501Record{
				State: OSCStateClear,
				ID:    RecordIDNeedsYou,
			},
		},
		{
			name: "clear_all",
			rec: OSC7501Record{
				State: OSCStateClear,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seq, err := FormatOSC7501(tc.rec)
			if err != nil {
				t.Fatalf("FormatOSC7501 error: %v", err)
			}
			if !strings.HasPrefix(seq, OSC7501Prefix) || !strings.HasSuffix(seq, OSC7501ST) {
				t.Fatalf("unexpected envelope: %q", seq)
			}
			if len(seq) > MaxOSC7501SequenceBytes {
				t.Fatalf("sequence too long: %d > %d", len(seq), MaxOSC7501SequenceBytes)
			}
			got, err := ParseOSC7501(seq)
			if err != nil {
				t.Fatalf("ParseOSC7501 error: %v", err)
			}
			if got.State != tc.rec.State || got.ID != tc.rec.ID || got.Kind != tc.rec.Kind ||
				got.App != tc.rec.App || got.Title != tc.rec.Title || got.Msg != tc.rec.Msg {
				t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, tc.rec)
			}
			if (got.Progress == nil) != (tc.rec.Progress == nil) {
				t.Fatalf("progress nil mismatch: got=%v want=%v", got.Progress, tc.rec.Progress)
			}
			if got.Progress != nil && *got.Progress != *tc.rec.Progress {
				t.Fatalf("progress mismatch: got=%d want=%d", *got.Progress, *tc.rec.Progress)
			}
		})
	}
}

func TestOSC7501ControlStrippingAndTruncationLimits(t *testing.T) {
	// Include C0 controls, newlines, tabs, DEL, C1 controls, and bidi overrides.
	dirtyTitle := "Title\x00with\x1b[31m\n\tcontrols\x7f\u0085\u202E" + strings.Repeat("汉", 120)
	dirtyMsg := "Line1\r\nLine2\t\x07bell\u009Bcsi\u2066bidi " + strings.Repeat("测试数据ABCD", 400)

	seq, err := FormatOSC7501(OSC7501Record{
		State: OSCStateBlocked,
		Kind:  OSCKindPermission,
		App:   DefaultOSC7501App,
		ID:    RecordIDNeedsYou,
		Title: dirtyTitle,
		Msg:   dirtyMsg,
	})
	if err != nil {
		t.Fatalf("FormatOSC7501 failed: %v", err)
	}
	if len(seq) > MaxOSC7501SequenceBytes {
		t.Fatalf("sequence exceeded %d bytes: %d", MaxOSC7501SequenceBytes, len(seq))
	}

	// Verify raw encoded pair sizes directly.
	body := strings.TrimSuffix(strings.TrimPrefix(seq, OSC7501Prefix), OSC7501ST)
	for _, pair := range strings.Split(body, ":") {
		k, v, _ := strings.Cut(pair, "=")
		switch k {
		case "title":
			if len(v) > MaxOSC7501TitleEncodedBytes {
				t.Fatalf("encoded title length %d > %d", len(v), MaxOSC7501TitleEncodedBytes)
			}
		case "msg":
			if len(v) > MaxOSC7501MsgEncodedBytes {
				t.Fatalf("encoded msg length %d > %d", len(v), MaxOSC7501MsgEncodedBytes)
			}
		}
	}

	parsed, err := ParseOSC7501(seq)
	if err != nil {
		t.Fatalf("ParseOSC7501 failed: %v", err)
	}
	if len(parsed.Title) > MaxOSC7501TitleDecodedBytes {
		t.Fatalf("decoded title %d > %d", len(parsed.Title), MaxOSC7501TitleDecodedBytes)
	}
	if len(parsed.Msg) > MaxOSC7501MsgDecodedBytes {
		t.Fatalf("decoded msg %d > %d", len(parsed.Msg), MaxOSC7501MsgDecodedBytes)
	}
	if containsControlRune(parsed.Title) || containsControlRune(parsed.Msg) {
		t.Fatalf("control character leaked after sanitization: title=%q msg=%q", parsed.Title, parsed.Msg)
	}
	if strings.Contains(parsed.Title, "\u202E") || strings.Contains(parsed.Msg, "\u2066") {
		t.Fatalf("bidi override leaked after sanitization")
	}
	if !strings.HasPrefix(parsed.Msg, "Line1 Line2") {
		t.Fatalf("expected newline collapsed to space, got %q", parsed.Msg)
	}
}

func TestOSC7501RejectsInvalidInputsAndPayloads(t *testing.T) {
	if _, err := FormatOSC7501(OSC7501Record{State: "bogus"}); err == nil {
		t.Fatal("expected error for invalid state")
	}
	if _, err := FormatOSC7501(OSC7501Record{State: OSCStateWorking, ID: "bad:id"}); err == nil {
		t.Fatal("expected error for invalid id character")
	}
	if _, err := FormatOSC7501(OSC7501Record{State: OSCStateWorking, ID: "a/b/c/d/e/f/g/h/i"}); err == nil {
		t.Fatal("expected error for id depth > 8")
	}
	if _, err := FormatOSC7501(OSC7501Record{State: OSCStateBlocked, Kind: "unknown"}); err == nil {
		t.Fatal("expected error for invalid blocked kind")
	}
	badProg := 101
	if _, err := FormatOSC7501(OSC7501Record{State: OSCStateWorking, Progress: &badProg}); err == nil {
		t.Fatal("expected error for progress > 100")
	}

	// ParseOSC7501 must reject decoded control characters and invalid base64.
	ctrlB64 := base64.StdEncoding.EncodeToString([]byte("line1\nline2"))
	if _, err := ParseOSC7501(OSC7501Prefix + "state=working:msg=" + ctrlB64 + OSC7501ST); err == nil {
		t.Fatal("expected ParseOSC7501 to reject control char inside decoded msg")
	}
	if _, err := ParseOSC7501(OSC7501Prefix + "state=working:msg=%%%bad%%%" + OSC7501ST); err == nil {
		t.Fatal("expected ParseOSC7501 to reject invalid base64")
	}
	overMsg := strings.Repeat("A", MaxOSC7501MsgEncodedBytes+4)
	if _, err := ParseOSC7501(OSC7501Prefix + "state=working:msg=" + overMsg + OSC7501ST); err == nil {
		t.Fatal("expected ParseOSC7501 to reject msg over 2732 encoded bytes")
	}
}

func TestBoardStatusEmitterDeduplicatesAndTransitions(t *testing.T) {
	var buf bytes.Buffer
	em := NewStatusEmitter(&buf)

	s1 := BoardStatusSummary{RunningWorkers: 2}
	if err := em.EmitBoardStatus(s1); err != nil {
		t.Fatalf("emit s1: %v", err)
	}
	firstOut := buf.String()
	if !strings.Contains(firstOut, "state=working:app=rex-bots:id=workers") {
		t.Fatalf("expected workers working record, got %q", firstOut)
	}
	if !strings.Contains(firstOut, "state=clear:id=needs-you") {
		t.Fatalf("expected needs-you clear record, got %q", firstOut)
	}

	// Emitting the identical summary again writes nothing.
	buf.Reset()
	if err := em.EmitBoardStatus(s1); err != nil {
		t.Fatalf("emit duplicate s1: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected deduplicated empty write, got %q", buf.String())
	}

	// Escalate to Needs You while workers remain unchanged -> root updates to blocked and needs-you emits, workers unchanged.
	s2 := BoardStatusSummary{
		RunningWorkers:     2,
		NeedsYouCount:      3,
		FirstNeedsYouKind:  OSCKindPermission,
		FirstNeedsYouTitle: "git push origin feature",
	}
	if err := em.EmitBoardStatus(s2); err != nil {
		t.Fatalf("emit s2: %v", err)
	}
	out2 := buf.String()
	if strings.Contains(out2, "id=workers") {
		t.Fatalf("unchanged workers record should not re-emit, got %q", out2)
	}
	if !strings.Contains(out2, "state=blocked:kind=permission:app=rex-bots:msg=") {
		t.Fatalf("expected root record updated to blocked, got %q", out2)
	}
	if !strings.Contains(out2, "state=blocked:kind=permission:app=rex-bots:id=needs-you") {
		t.Fatalf("expected blocked needs-you record, got %q", out2)
	}

	// Return to idle -> clears both sub-records and emits idle root.
	buf.Reset()
	if err := em.EmitBoardStatus(BoardStatusSummary{}); err != nil {
		t.Fatalf("emit idle: %v", err)
	}
	out3 := buf.String()
	if !strings.Contains(out3, "state=idle:app=rex-bots") ||
		!strings.Contains(out3, "state=clear:id=workers") ||
		!strings.Contains(out3, "state=clear:id=needs-you") {
		t.Fatalf("expected idle + clear records, got %q", out3)
	}

	// Transitioning back from idle -> working must overwrite root idle record (no stale idle).
	buf.Reset()
	if err := em.EmitBoardStatus(BoardStatusSummary{RunningWorkers: 1}); err != nil {
		t.Fatalf("emit working after idle: %v", err)
	}
	out4 := buf.String()
	if !strings.Contains(out4, "state=working:app=rex-bots:msg=") ||
		!strings.Contains(out4, "state=working:app=rex-bots:id=workers") {
		t.Fatalf("expected root and workers updated to working after idle, got %q", out4)
	}
	if strings.Contains(out4, "state=idle") {
		t.Fatalf("root idle should not be emitted when active, got %q", out4)
	}

	buf.Reset()
	if err := em.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if buf.String() != OSC7501Prefix+"state=clear"+OSC7501ST {
		t.Fatalf("unexpected clear sequence: %q", buf.String())
	}
}

// --- Observer NDJSON, Reconcile, Reconnect, and Activity Tests ---

type fakeProcess struct {
	stdinBuf bytes.Buffer
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
	stderrR  *io.PipeReader
	stderrW  *io.PipeWriter

	mu      sync.Mutex
	waitCh  chan error
	killed  bool
	waited  bool
	onStart func(p *fakeProcess)
}

func newFakeProcess() *fakeProcess {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeProcess{
		stdoutR: outR,
		stdoutW: outW,
		stderrR: errR,
		stderrW: errW,
		waitCh:  make(chan error, 1),
	}
}

type bufWriteCloser struct {
	mu  sync.Mutex
	buf *bytes.Buffer
}

func (b *bufWriteCloser) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *bufWriteCloser) Close() error { return nil }

func (p *fakeProcess) Stdin() io.WriteCloser { return &bufWriteCloser{buf: &p.stdinBuf} }
func (p *fakeProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *fakeProcess) Stderr() io.ReadCloser { return p.stderrR }
func (p *fakeProcess) Wait() error {
	err := <-p.waitCh
	p.mu.Lock()
	p.waited = true
	p.mu.Unlock()
	return err
}
func (p *fakeProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.killed {
		p.killed = true
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		select {
		case p.waitCh <- errors.New("killed"):
		default:
		}
	}
	return nil
}
func (p *fakeProcess) finish(err error) {
	_ = p.stdoutW.Close()
	_ = p.stderrW.Close()
	select {
	case p.waitCh <- err:
	default:
	}
}

type mockRunner struct {
	mu      sync.Mutex
	runFn   func(ctx context.Context, spec CommandSpec) (CommandResult, error)
	startFn func(ctx context.Context, spec CommandSpec) (RunningProcess, error)
	calls   []CommandSpec
}

func (m *mockRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, spec)
	fn := m.runFn
	m.mu.Unlock()
	if fn == nil {
		return CommandResult{}, errors.New("unexpected Run call")
	}
	return fn(ctx, spec)
}

func (m *mockRunner) Start(ctx context.Context, spec CommandSpec) (RunningProcess, error) {
	m.mu.Lock()
	m.calls = append(m.calls, spec)
	fn := m.startFn
	m.mu.Unlock()
	if fn == nil {
		return nil, errors.New("unexpected Start call")
	}
	return fn(ctx, spec)
}

func TestObserverNDJSONReconcileAndActivityTracking(t *testing.T) {
	tracker := NewStateTracker()
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	// 1. Bootstrap snapshot with 1 session, 2 blocks, 1 status, 1 remote MacBook app client.
	snapLine := `{"v":1,"event":"snapshot","ts":1798020000,"sessions":[{"session_id":"session:s1","label":"bots"}],"blocks":{"session:s1":[{"block_id":"block:b1","label":"ui","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:1"},{"block_id":"block:b2","label":"worker","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:1"}]},"statuses":{"block:b2":[{"id":"workers","state":"working","app":"rex-bots","msg":"1 running"}]},"clients":[{"client_id":"client:macbook","info":{"kind":"app","name":"Rex.app","platform":"macos"},"principal":{"kind":"tailscale","transport":"tailscale","node":"macbook"},"connection_state":"connected"}]}`
	ev, err := ParseObserverLine([]byte(snapLine))
	if err != nil {
		t.Fatalf("ParseObserverLine snapshot: %v", err)
	}
	tracker.Apply(ev, t0)

	if len(tracker.PlacedBlocks("session:s1")) != 2 {
		t.Fatalf("expected 2 placed blocks, got %d", len(tracker.PlacedBlocks("session:s1")))
	}
	if len(tracker.ProgramStatuses("block:b2")) != 1 {
		t.Fatalf("expected 1 status on block:b2")
	}
	if !tracker.IsAnyClientActive(t0.Add(30*time.Second), 2*time.Minute) {
		t.Fatal("expected remote MacBook client active within idle threshold")
	}
	if tracker.IsAnyClientActive(t0.Add(5*time.Minute), 2*time.Minute) {
		t.Fatal("expected remote MacBook client idle after 5m")
	}

	// 2. session_reconciled detects undo_close-detached block:b2 immediately
	//    (before Rex's 1-minute block_closed event) and purges its stale status.
	reconcileLine := `{"v":1,"event":"session_reconciled","session_id":"session:s1","revision":5,"client_id":"client:macbook","added":[],"removed":[],"detached":["block:b2"],"placed_block_ids":["block:b1"]}`
	revEv, err := ParseObserverLine([]byte(reconcileLine))
	if err != nil {
		t.Fatalf("ParseObserverLine reconcile: %v", err)
	}
	t1 := t0.Add(4 * time.Minute)
	tracker.Apply(revEv, t1)

	placed := tracker.PlacedBlocks("session:s1")
	if len(placed) != 1 || placed[0].BlockID != "block:b1" {
		t.Fatalf("expected only block:b1 placed after undo_close reconcile, got %+v", placed)
	}
	if statuses := tracker.ProgramStatuses("block:b2"); len(statuses) != 0 {
		t.Fatalf("expected stale status evicted for detached block:b2, got %+v", statuses)
	}
	// Layout interaction refreshed remote client activity timestamp!
	if !tracker.IsAnyClientActive(t1.Add(30*time.Second), 2*time.Minute) {
		t.Fatal("expected remote client refreshed by session_reconciled")
	}

	// 3. Out-of-order lower revision (revision=3 < 5) must be ignored.
	staleRevLine := `{"v":1,"event":"session_reconciled","session_id":"session:s1","revision":3,"added":[{"block_id":"block:b2","placement":"placed"}],"removed":[],"detached":[],"placed_block_ids":["block:b1","block:b2"]}`
	staleEv, err := ParseObserverLine([]byte(staleRevLine))
	if err != nil {
		t.Fatalf("ParseObserverLine stale rev: %v", err)
	}
	tracker.Apply(staleEv, t1.Add(time.Second))
	if len(tracker.PlacedBlocks("session:s1")) != 1 {
		t.Fatalf("out-of-order lower revision should be ignored")
	}

	// 4. program_status_changed & program_status_removed.
	changedLine := `{"v":1,"event":"program_status_changed","session_id":"session:s1","block_id":"block:b1","id":"needs-you","record":{"id":"needs-you","state":"blocked","kind":"permission","app":"rex-bots","msg":"Approve push"}}`
	chEv, err := ParseObserverLine([]byte(changedLine))
	if err != nil {
		t.Fatalf("ParseObserverLine status changed: %v", err)
	}
	tracker.Apply(chEv, t1.Add(2*time.Second))
	if got := tracker.ProgramStatuses("block:b1"); len(got) != 1 || got[0].State != "blocked" {
		t.Fatalf("unexpected statuses on block:b1: %+v", got)
	}

	removedLine := `{"v":1,"event":"program_status_removed","session_id":"session:s1","block_id":"block:b1","ids":["needs-you"],"reason":"clear"}`
	rmEv, err := ParseObserverLine([]byte(removedLine))
	if err != nil {
		t.Fatalf("ParseObserverLine status removed: %v", err)
	}
	tracker.Apply(rmEv, t1.Add(3*time.Second))
	if got := tracker.ProgramStatuses("block:b1"); len(got) != 0 {
		t.Fatalf("expected statuses cleared on block:b1, got %+v", got)
	}

	// 5. Client disconnects -> no active clients remain (away mode triggers IM push).
	leftLine := `{"v":1,"event":"client_left","client_id":"client:macbook"}`
	leftEv, err := ParseObserverLine([]byte(leftLine))
	if err != nil {
		t.Fatalf("ParseObserverLine client_left: %v", err)
	}
	tracker.Apply(leftEv, t1.Add(4*time.Second))
	if tracker.IsAnyClientActive(t1.Add(5*time.Second), 2*time.Minute) {
		t.Fatal("expected inactive once all app clients leave")
	}

	// 6. Reject unsupported schema version.
	if _, err := ParseObserverLine([]byte(`{"v":2,"event":"snapshot"}`)); err == nil {
		t.Fatal("expected schema v=2 to be rejected")
	}
}

func TestObserverReconnectWithExponentialBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu       sync.Mutex
		attempts int
		sleeps   []time.Duration
		events   []ObserverEvent
	)

	runner := &mockRunner{
		startFn: func(ctx context.Context, spec CommandSpec) (RunningProcess, error) {
			if spec.Name != "rex" || strings.Join(spec.Args, " ") != "--autostart=false do --all -" {
				t.Errorf("unexpected observer invocation: %s %v", spec.Name, spec.Args)
			}
			mu.Lock()
			attempts++
			a := attempts
			mu.Unlock()

			// Attempt 1 & 2 fail to start -> exponential backoff 10ms, 20ms.
			if a <= 2 {
				return nil, errors.New("server offline")
			}
			// Attempt 3 succeeds, emits a snapshot + session_created, then exits -> backoff resets to 10ms.
			p := newFakeProcess()
			go func() {
				_, _ = io.WriteString(p.stdoutW, `{"v":1,"event":"snapshot","sessions":[{"session_id":"session:bots","label":"bots"}],"blocks":{},"statuses":{},"clients":[]}`+"\n")
				_, _ = io.WriteString(p.stdoutW, `{"v":1,"event":"session_created","session_id":"session:dev","label":"dev","blocks":[]}`+"\n")
				p.finish(errors.New("eof"))
			}()
			return p, nil
		},
	}

	obs := NewObserver(ObserverConfig{
		Runner:         runner,
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			n := len(sleeps)
			mu.Unlock()
			// Stop right after observing backoff reset post-successful run.
			if n >= 3 {
				cancel()
				return context.Canceled
			}
			return nil
		},
		OnEvent: func(ev ObserverEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})

	err := obs.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}
	wantSleeps := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 10 * time.Millisecond}
	if len(sleeps) != len(wantSleeps) {
		t.Fatalf("sleeps=%v want=%v", sleeps, wantSleeps)
	}
	for i := range wantSleeps {
		if sleeps[i] != wantSleeps[i] {
			t.Fatalf("sleep[%d]=%v want=%v (all=%v)", i, sleeps[i], wantSleeps[i], sleeps)
		}
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if _, ok := obs.Tracker().SessionByLabel("bots"); !ok {
		t.Fatal("expected tracker to contain bots session")
	}
	if _, ok := obs.Tracker().SessionByLabel("dev"); !ok {
		t.Fatal("expected tracker to contain dev session")
	}
}

// --- Bridge: EnsureBotsSession, StepInAgy, Leaf, and PTY Guard Tests ---

func TestEnsureBotsSessionExistingAndCreate(t *testing.T) {
	t.Run("reuses_existing", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if len(spec.Args) >= 4 && spec.Args[3] == "session.list" {
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:dev","label":"dev"},{"session_id":"session:bots-1","label":"bots"}]}`}, nil
				}
				return CommandResult{}, errors.New("unexpected method: " + strings.Join(spec.Args, " "))
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		sess, err := b.EnsureBotsSession(context.Background())
		if err != nil {
			t.Fatalf("EnsureBotsSession error: %v", err)
		}
		if sess.SessionID != "session:bots-1" || sess.Label != "bots" {
			t.Fatalf("unexpected session: %+v", sess)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("expected 1 rex call, got %d", len(runner.calls))
		}
	})

	t.Run("creates_when_missing", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:dev","label":"dev"}]}`}, nil
				case "session.create":
					if !strings.Contains(spec.Args[4], `"label":"bots"`) {
						t.Errorf("expected bots label in payload: %s", spec.Args[4])
					}
					return CommandResult{Stdout: `{"session_id":"session:new-bots"}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method")
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		sess, err := b.EnsureBotsSession(context.Background())
		if err != nil {
			t.Fatalf("EnsureBotsSession error: %v", err)
		}
		if sess.SessionID != "session:new-bots" {
			t.Fatalf("unexpected created session: %+v", sess)
		}
	})
}

func TestStepInAgyMockAndDryRun(t *testing.T) {
	t.Run("dry_run_never_invokes_cli", func(t *testing.T) {
		runner := &mockRunner{}
		b := NewBridge(BridgeConfig{DryRun: true, Runner: runner})
		res, err := b.StepInAgy(context.Background(), "11111111-2222-3333-4444-555555555555", "/tmp/wt-1")
		if err != nil {
			t.Fatalf("dry-run StepInAgy error: %v", err)
		}
		if !res.DryRun || len(runner.calls) != 0 {
			t.Fatalf("dry-run should not invoke runner: res=%+v calls=%d", res, len(runner.calls))
		}
		if strings.Join(res.Command, " ") != "agy --conversation 11111111-2222-3333-4444-555555555555" {
			t.Fatalf("unexpected command: %v", res.Command)
		}
	})

	t.Run("opens_window_in_bots_session_without_stealing_focus", func(t *testing.T) {
		var capturedNewWindow map[string]any
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`}, nil
				case "session.new_window":
					if err := json.Unmarshal([]byte(spec.Args[4]), &capturedNewWindow); err != nil {
						t.Errorf("unmarshal new_window payload: %v", err)
					}
					return CommandResult{Stdout: `{"window_id":"win:step1","block_ids":["block:agy1"],"revision":9}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		res, err := b.StepInAgy(context.Background(), "conv-12345678-abcd", "/tmp/worktree/auth")
		if err != nil {
			t.Fatalf("StepInAgy error: %v", err)
		}
		if res.SessionID != "session:bots" || res.WindowID != "win:step1" || res.BlockID != "block:agy1" {
			t.Fatalf("unexpected StepInResult: %+v", res)
		}
		if focus, _ := capturedNewWindow["focus"].(bool); focus {
			t.Fatal("StepInAgy must set focus=false so unrelated sessions/windows are not hijacked")
		}
		// Verify command & cwd in layout.
		rawPayload, _ := json.Marshal(capturedNewWindow)
		if !strings.Contains(string(rawPayload), `"/tmp/worktree/auth"`) ||
			!strings.Contains(string(rawPayload), `"--conversation","conv-12345678-abcd"`) {
			t.Fatalf("unexpected layout payload: %s", rawPayload)
		}
	})

	t.Run("rejects_flag_injection_in_conversation_id", func(t *testing.T) {
		b := NewBridge(BridgeConfig{DryRun: true})
		if _, err := b.StepInAgy(context.Background(), "--malicious", "/tmp/wt"); err == nil {
			t.Fatal("expected error for leading dash conversationID")
		}
	})
}

func TestOpenLeafReviewAndPlan(t *testing.T) {
	t.Run("review_with_base_ref_and_changes_requested", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if spec.Name != "leaf" {
					t.Errorf("expected leaf binary, got %q", spec.Name)
				}
				if spec.Dir != "/tmp/wt-auth" {
					t.Errorf("expected Dir=/tmp/wt-auth, got %q", spec.Dir)
				}
				wantArgs := "review --wait --base origin/main"
				if strings.Join(spec.Args, " ") != wantArgs {
					t.Errorf("args=%q want=%q", strings.Join(spec.Args, " "), wantArgs)
				}
				return CommandResult{
					Stdout: "Verdict: Request Changes\n- Fix nil pointer in auth.go:42\n- Add unit test\n",
				}, nil
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		v, err := b.OpenLeafReview(context.Background(), "/tmp/wt-auth", "origin/main")
		if err != nil {
			t.Fatalf("OpenLeafReview error: %v", err)
		}
		if v.Outcome != LeafOutcomeChangesRequested || len(v.Comments) != 2 {
			t.Fatalf("unexpected verdict: %+v", v)
		}
	})

	t.Run("review_without_base_ref_uses_branch_and_parses_json", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if strings.Join(spec.Args, " ") != "review --wait --branch" {
					t.Errorf("unexpected args: %v", spec.Args)
				}
				return CommandResult{
					Stdout: `{"verdict":"approved","summary":"LGTM","comments":[]}`,
				}, nil
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		v, err := b.OpenLeafReview(context.Background(), "/tmp/wt-auth", "")
		if err != nil {
			t.Fatalf("OpenLeafReview error: %v", err)
		}
		if v.Outcome != LeafOutcomeApproved || v.Summary != "LGTM" {
			t.Fatalf("unexpected verdict: %+v", v)
		}
	})

	t.Run("plan_with_reply_to_block_and_cancel", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				wantArgs := "plan --wait --reply-to block:chief1 /tmp/plans/p1.md"
				if strings.Join(spec.Args, " ") != wantArgs {
					t.Errorf("args=%q want=%q", strings.Join(spec.Args, " "), wantArgs)
				}
				return CommandResult{ExitCode: 1, Stderr: "review cancelled by user"}, errors.New("exit status 1")
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		v, err := b.OpenLeafPlanWithOptions(context.Background(), "/tmp/plans/p1.md", LeafOptions{ReplyToBlockID: "block:chief1"})
		if err != nil {
			t.Fatalf("expected graceful canceled verdict, got err: %v", err)
		}
		if v.Outcome != LeafOutcomeCanceled {
			t.Fatalf("expected canceled outcome, got %+v", v)
		}
	})
}

func TestPTYDeliveryGuardAllFourChecks(t *testing.T) {
	makeBridge := func(blocksJSON, procJSON, screenText string, delivered *bool) *Bridge {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list_blocks":
					return CommandResult{Stdout: blocksJSON}, nil
				case terminalCreatorName + ".process":
					return CommandResult{Stdout: procJSON}, nil
				case terminalCreatorName + ".format":
					b, _ := json.Marshal(map[string]string{"content": screenText})
					return CommandResult{Stdout: string(b)}, nil
				case terminalCreatorName + ".input":
					if delivered != nil {
						*delivered = true
					}
					return CommandResult{Stdout: `{"bytes_written":12}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		return NewBridge(BridgeConfig{Runner: runner})
	}

	placedBlocks := `{"blocks":[{"block_id":"block:1","label":"agy","creator_name":"com.superlogical.terminal","placement":"placed"}]}`
	detachedBlocks := `{"blocks":[{"block_id":"block:1","label":"agy","creator_name":"com.superlogical.terminal","placement":"detached"}]}`
	agyProc := `{"foreground":{"pid":500,"user_id":501,"name":"agy","argv0":"agy","invoked_path":"/usr/local/bin/agy"},"last_exit":null}`
	claudeVersionProc := `{"foreground":{"pid":501,"user_id":501,"name":"2.1.332","argv0":"claude","invoked_path":"/usr/local/bin/claude"},"last_exit":null}`
	zshProc := `{"foreground":{"pid":502,"user_id":501,"name":"zsh","argv0":"-zsh"},"last_exit":null}`
	cleanAgyScreen := "Antigravity CLI v1.6.2\n─────────────────────────\n❯ Ask anything…\n"
	draftAgyScreen := "Antigravity CLI v1.6.2\n─────────────────────────\n❯ half typed message by human\n"
	shellPromptScreen := "tester@devhost ~/repo %\n"

	t.Run("passes_all_four_and_delivers", func(t *testing.T) {
		delivered := false
		b := makeBridge(placedBlocks, agyProc, cleanAgyScreen, &delivered)
		rep, err := b.SafeDeliverPTY(context.Background(), PTYDeliverRequest{
			SessionID:     "session:bots",
			BlockID:       "block:1",
			ExpectedAgent: "agy",
			Text:          "Continue task",
			Submit:        true,
		})
		if err != nil {
			t.Fatalf("expected SafeDeliverPTY pass, got %v", err)
		}
		if !rep.Passed || len(rep.Checks) != 4 || !delivered {
			t.Fatalf("unexpected report=%+v delivered=%v", rep, delivered)
		}
	})

	t.Run("matches_claude_when_process_name_is_version", func(t *testing.T) {
		b := makeBridge(placedBlocks, claudeVersionProc, cleanAgyScreen, nil)
		rep, err := b.CheckPTYDeliveryGuard(context.Background(), PTYDeliveryCheckRequest{
			SessionID:     "session:bots",
			BlockID:       "block:1",
			ExpectedAgent: "claude",
		})
		if err != nil || !rep.Passed {
			t.Fatalf("expected claude version proc to match via argv0/invoked_path, err=%v rep=%+v", err, rep)
		}
	})

	t.Run("fails_check1_detached_block", func(t *testing.T) {
		delivered := false
		b := makeBridge(detachedBlocks, agyProc, cleanAgyScreen, &delivered)
		_, err := b.SafeDeliverPTY(context.Background(), PTYDeliverRequest{
			SessionID: "session:bots", BlockID: "block:1", ExpectedAgent: "agy", Text: "hi",
		})
		var ge *PTYGuardError
		if !errors.As(err, &ge) || ge.Check != CheckBlockExists || delivered {
			t.Fatalf("expected CheckBlockExists failure without delivery, err=%v delivered=%v", err, delivered)
		}
	})

	t.Run("fails_check2_wrong_foreground_process", func(t *testing.T) {
		delivered := false
		b := makeBridge(placedBlocks, zshProc, cleanAgyScreen, &delivered)
		_, err := b.SafeDeliverPTY(context.Background(), PTYDeliverRequest{
			SessionID: "session:bots", BlockID: "block:1", ExpectedAgent: "agy", Text: "hi",
		})
		var ge *PTYGuardError
		if !errors.As(err, &ge) || ge.Check != CheckExpectedAgent || delivered {
			t.Fatalf("expected CheckExpectedAgent failure without delivery, err=%v delivered=%v", err, delivered)
		}
	})

	t.Run("fails_check3_shell_prompt_on_screen", func(t *testing.T) {
		delivered := false
		b := makeBridge(placedBlocks, agyProc, shellPromptScreen, &delivered)
		_, err := b.SafeDeliverPTY(context.Background(), PTYDeliverRequest{
			SessionID: "session:bots", BlockID: "block:1", ExpectedAgent: "agy", Text: "hi",
		})
		var ge *PTYGuardError
		if !errors.As(err, &ge) || ge.Check != CheckNotShellPrompt || delivered {
			t.Fatalf("expected CheckNotShellPrompt failure without delivery, err=%v delivered=%v", err, delivered)
		}
	})

	t.Run("fails_check4_unsent_user_draft", func(t *testing.T) {
		delivered := false
		b := makeBridge(placedBlocks, agyProc, draftAgyScreen, &delivered)
		_, err := b.SafeDeliverPTY(context.Background(), PTYDeliverRequest{
			SessionID: "session:bots", BlockID: "block:1", ExpectedAgent: "agy", Text: "hi",
		})
		var ge *PTYGuardError
		if !errors.As(err, &ge) || ge.Check != CheckNoDraft || delivered {
			t.Fatalf("expected CheckNoDraft failure without delivery, err=%v delivered=%v", err, delivered)
		}
	})
}

func TestEnsureBotsWorkspace(t *testing.T) {
	t.Run("dry_run_never_invokes_cli", func(t *testing.T) {
		runner := &mockRunner{}
		b := NewBridge(BridgeConfig{DryRun: true, Runner: runner})
		res, err := b.EnsureBotsWorkspace(context.Background(), BotsWorkspaceOptions{
			Binary: "/usr/local/bin/rex-bots",
		})
		if err != nil {
			t.Fatalf("dry-run EnsureBotsWorkspace error: %v", err)
		}
		if !res.DryRun || !res.Created || len(runner.calls) != 0 {
			t.Fatalf("unexpected dry-run result: %+v calls=%d", res, len(runner.calls))
		}
	})

	t.Run("reuses_existing_board_and_chief", func(t *testing.T) {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`}, nil
				case "session.list_blocks":
					return CommandResult{Stdout: `{"blocks":[
						{"block_id":"block:board","label":"rex-bots-board","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:main"},
						{"block_id":"block:chief","label":"rex-bots-chief","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:main"}
					]}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		res, err := b.EnsureBotsWorkspace(context.Background(), BotsWorkspaceOptions{Binary: "/opt/bin/rex-bots"})
		if err != nil {
			t.Fatalf("EnsureBotsWorkspace error: %v", err)
		}
		if res.Created || res.BoardBlockID != "block:board" || res.ChiefBlockID != "block:chief" || res.WindowID != "win:main" {
			t.Fatalf("unexpected reused workspace: %+v", res)
		}
		if len(runner.calls) != 2 {
			t.Fatalf("expected 2 calls (list + list_blocks), got %d", len(runner.calls))
		}
	})

	t.Run("creates_split_workspace_and_closes_lone_empty_shell_tab", func(t *testing.T) {
		var createdWindowPayload map[string]any
		closedWindowID := ""
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`}, nil
				case "session.list_blocks":
					return CommandResult{Stdout: `{"blocks":[
						{"block_id":"block:empty-shell","label":"shell","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:empty"}
					]}`}, nil
				case terminalCreatorName + ".process":
					return CommandResult{Stdout: `{"foreground":{"pid":999,"user_id":501,"name":"fish","argv0":"fish"},"last_exit":null}`}, nil
				case "session.new_window":
					if err := json.Unmarshal([]byte(spec.Args[4]), &createdWindowPayload); err != nil {
						t.Errorf("unmarshal new_window: %v", err)
					}
					return CommandResult{Stdout: `{"window_id":"win:rb","block_ids":["block:b-new","block:c-new"],"revision":5}`}, nil
				case "session.close_window":
					var p struct {
						WindowID string `json:"window_id"`
					}
					_ = json.Unmarshal([]byte(spec.Args[4]), &p)
					closedWindowID = p.WindowID
					return CommandResult{Stdout: `{"revision":6}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		res, err := b.EnsureBotsWorkspace(context.Background(), BotsWorkspaceOptions{
			Binary:    "/Users/tester/.local/bin/rex-bots",
			Home:      "/tmp/rb-home",
			ChiefHome: "/tmp/rb-home/chief-home",
		})
		if err != nil {
			t.Fatalf("EnsureBotsWorkspace error: %v", err)
		}
		if !res.Created || !res.ClosedEmptyWindow || closedWindowID != "win:empty" {
			t.Fatalf("expected created=true and empty shell window closed, got res=%+v closed=%q", res, closedWindowID)
		}
		if res.WindowID != "win:rb" || res.BoardBlockID != "block:b-new" || res.ChiefBlockID != "block:c-new" {
			t.Fatalf("unexpected created IDs: %+v", res)
		}
		if focus, _ := createdWindowPayload["focus"].(bool); focus {
			t.Fatal("EnsureBotsWorkspace must pass focus=false")
		}
		if createdWindowPayload["window_label"] != WorkspaceWindowLabel {
			t.Fatalf("unexpected window_label: %v", createdWindowPayload["window_label"])
		}
		raw, _ := json.Marshal(createdWindowPayload)
		s := string(raw)
		for _, want := range []string{
			`"ratio":0.42`,
			`"direction":"horizontal"`,
			`"label":"rex-bots-board"`,
			`"label":"rex-bots-chief"`,
			`"/Users/tester/.local/bin/rex-bots","--home","/tmp/rb-home","ui"`,
			`"/Users/tester/.local/bin/rex-bots","--home","/tmp/rb-home","chief"`,
			`"cwd":"/tmp/rb-home/chief-home"`,
		} {
			if !strings.Contains(s, want) {
				t.Errorf("workspace layout missing %s\npayload: %s", want, s)
			}
		}
	})

	t.Run("does_not_close_shell_tab_running_non_shell_program", func(t *testing.T) {
		closedCalled := false
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`}, nil
				case "session.list_blocks":
					return CommandResult{Stdout: `{"blocks":[
						{"block_id":"block:busy","label":"shell","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:busy"}
					]}`}, nil
				case terminalCreatorName + ".process":
					return CommandResult{Stdout: `{"foreground":{"pid":1000,"user_id":501,"name":"vim","argv0":"vim"},"last_exit":null}`}, nil
				case "session.new_window":
					return CommandResult{Stdout: `{"window_id":"win:rb","block_ids":["block:b-new","block:c-new"],"revision":5}`}, nil
				case "session.close_window":
					closedCalled = true
					return CommandResult{Stdout: `{"revision":6}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		res, err := b.EnsureBotsWorkspace(context.Background(), BotsWorkspaceOptions{Binary: "rex-bots"})
		if err != nil {
			t.Fatalf("EnsureBotsWorkspace error: %v", err)
		}
		if closedCalled || res.ClosedEmptyWindow {
			t.Fatal("must not close existing tab when foreground process is not an idle shell")
		}
	})

	t.Run("splits_missing_chief_beside_existing_board", func(t *testing.T) {
		var splitPayload map[string]any
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`}, nil
				case "session.list_blocks":
					return CommandResult{Stdout: `{"blocks":[
						{"block_id":"block:board","label":"rex-bots-board","creator_name":"com.superlogical.terminal","placement":"placed","window_id":"win:main"}
					]}`}, nil
				case "session.new_split":
					_ = json.Unmarshal([]byte(spec.Args[4]), &splitPayload)
					return CommandResult{Stdout: `{"anchor_id":"block:board","block_ids":["block:chief-new"],"split_ids":["sp:1"],"revision":3}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		res, err := b.EnsureBotsWorkspace(context.Background(), BotsWorkspaceOptions{Binary: "rex-bots"})
		if err != nil {
			t.Fatalf("EnsureBotsWorkspace error: %v", err)
		}
		if !res.Created || res.BoardBlockID != "block:board" || res.ChiefBlockID != "block:chief-new" {
			t.Fatalf("unexpected split result: %+v", res)
		}
		if splitPayload["anchor_id"] != "block:board" || splitPayload["side"] != "after" || splitPayload["focus"] != false {
			t.Fatalf("unexpected split payload: %+v", splitPayload)
		}
	})
}

func TestFocusBlock(t *testing.T) {
	t.Run("dry_run_never_invokes_cli", func(t *testing.T) {
		runner := &mockRunner{}
		b := NewBridge(BridgeConfig{DryRun: true, Runner: runner})
		if err := b.FocusBlock(context.Background(), "session:bots", "block:chief"); err != nil {
			t.Fatalf("dry-run FocusBlock error: %v", err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected 0 runner calls in dry-run, got %d", len(runner.calls))
		}
	})

	t.Run("calls_session_focus_block", func(t *testing.T) {
		var payload map[string]any
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				if spec.Args[3] != "session.focus_block" {
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
				if err := json.Unmarshal([]byte(spec.Args[4]), &payload); err != nil {
					t.Errorf("unmarshal focus_block payload: %v", err)
				}
				return CommandResult{Stdout: `{"revision":7}`}, nil
			},
		}
		b := NewBridge(BridgeConfig{Runner: runner})
		if err := b.FocusBlock(context.Background(), "session:bots", "block:chief"); err != nil {
			t.Fatalf("FocusBlock error: %v", err)
		}
		if payload["session_id"] != "session:bots" || payload["block_id"] != "block:chief" {
			t.Fatalf("unexpected focus_block payload: %+v", payload)
		}
	})

	t.Run("validates_arguments", func(t *testing.T) {
		b := NewBridge(BridgeConfig{DryRun: true})
		if err := b.FocusBlock(context.Background(), "", "block:chief"); err == nil {
			t.Fatal("expected error for empty sessionID")
		}
		if err := b.FocusBlock(context.Background(), "session:bots", "--bad"); err == nil {
			t.Fatal("expected error for leading dash blockID")
		}
	})
}

func TestObserverLuaEmptyObjectCompatibilityAndFailClosed(t *testing.T) {
	tracker := NewStateTracker()
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	// 1. Snapshot containing Lua `{}` for empty sessions/blocks[sid]/statuses[bid]/clients/session_ids.
	snapEmpty := `{"v":1,"event":"snapshot","ts":1798020000,"sessions":[{"session_id":"session:s1","label":"bots"},{"session_id":"session:empty","label":"empty"}],"blocks":{"session:s1":[{"block_id":"block:b1","label":"ui","creator_name":"com.superlogical.terminal","placement":"placed"}],"session:empty":{}},"statuses":{"block:b1":{}},"clients":[{"client_id":"client:app1","info":{"kind":"app","name":"Rex.app"},"connection_state":"connected","session_ids":{}}]}`
	ev, err := ParseObserverLine([]byte(snapEmpty))
	if err != nil {
		t.Fatalf("ParseObserverLine snapshot with Lua {}: %v", err)
	}
	if len(ev.Blocks["session:empty"]) != 0 {
		t.Fatalf("expected empty blocks for session:empty, got %+v", ev.Blocks["session:empty"])
	}
	if len(ev.Statuses["block:b1"]) != 0 {
		t.Fatalf("expected empty statuses for block:b1, got %+v", ev.Statuses["block:b1"])
	}
	if len(ev.Clients) != 1 || ev.Clients[0].SessionIDs == nil || len(ev.Clients[0].SessionIDs) != 0 {
		t.Fatalf("expected client with non-nil empty session_ids, got %+v", ev.Clients)
	}
	tracker.Apply(ev, t0)

	// 2. session_reconciled with Lua `{}` for added/removed/detached/placed_block_ids:
	//    must decode cleanly, evict remaining placed blocks (because placed_block_ids is non-nil empty),
	//    and refresh client activity!
	reconcileAllEmptyObj := `{"v":1,"event":"session_reconciled","session_id":"session:s1","revision":2,"client_id":"client:app1","added":{},"removed":{},"detached":{},"placed_block_ids":{}}`
	recEv, err := ParseObserverLine([]byte(reconcileAllEmptyObj))
	if err != nil {
		t.Fatalf("ParseObserverLine reconcile with Lua {}: %v", err)
	}
	if recEv.PlacedBlockIDs == nil || len(recEv.PlacedBlockIDs) != 0 {
		t.Fatalf("expected non-nil empty PlacedBlockIDs, got %#v", recEv.PlacedBlockIDs)
	}
	t1 := t0.Add(5 * time.Minute)
	tracker.Apply(recEv, t1)
	if got := tracker.PlacedBlocks("session:s1"); len(got) != 0 {
		t.Fatalf("expected block:b1 evicted when placed_block_ids={}, got %+v", got)
	}
	if !tracker.IsAnyClientActive(t1.Add(30*time.Second), 2*time.Minute) {
		t.Fatal("expected session_reconciled with Lua {} to refresh client activity")
	}

	// 3. session_reconciled with omitted optional empty lists (observer.lua non_empty_list output).
	reconcileOmitted := `{"v":1,"event":"session_reconciled","session_id":"session:s1","revision":3,"client_id":"client:app1","placed_block_ids":["block:b1"]}`
	if _, err := ParseObserverLine([]byte(reconcileOmitted)); err != nil {
		t.Fatalf("ParseObserverLine reconcile omitted empty lists: %v", err)
	}

	// 4. session_created with Lua `"blocks":{}` must map to SessionBlocks (not snapshot Blocks map).
	createdEmptyObj := `{"v":1,"event":"session_created","session_id":"session:new","label":"new","blocks":{}}`
	crEv, err := ParseObserverLine([]byte(createdEmptyObj))
	if err != nil {
		t.Fatalf("ParseObserverLine session_created blocks={}: %v", err)
	}
	if crEv.Blocks != nil {
		t.Fatalf("session_created must not populate snapshot Blocks map, got %+v", crEv.Blocks)
	}
	if crEv.SessionBlocks == nil || len(crEv.SessionBlocks) != 0 {
		t.Fatalf("expected empty SessionBlocks slice, got %#v", crEv.SessionBlocks)
	}

	// 5. program_status_removed with Lua `"ids":{}` decodes cleanly.
	rmEmptyObj := `{"v":1,"event":"program_status_removed","session_id":"session:s1","block_id":"block:b1","ids":{}}`
	if _, err := ParseObserverLine([]byte(rmEmptyObj)); err != nil {
		t.Fatalf("ParseObserverLine program_status_removed ids={}: %v", err)
	}

	// 6. Fail-closed: non-empty objects in slice fields MUST still fail to decode.
	badCases := []string{
		`{"v":1,"event":"session_reconciled","session_id":"session:s1","added":{"unexpected":1}}`,
		`{"v":1,"event":"session_reconciled","session_id":"session:s1","detached":{"k":"v"}}`,
		`{"v":1,"event":"program_status_removed","session_id":"session:s1","block_id":"block:b1","ids":{"x":true}}`,
		`{"v":1,"event":"session_created","session_id":"session:s2","label":"bad","blocks":{"not":"a_list"}}`,
	}
	for _, raw := range badCases {
		if _, err := ParseObserverLine([]byte(raw)); err == nil {
			t.Fatalf("expected non-empty object to fail-closed, but decoded cleanly: %s", raw)
		}
	}
}

func TestChiefFiveGateDeliveryGuardAndDeliverToChiefIfIdle(t *testing.T) {
	now := time.Date(2026, 12, 24, 11, 10, 0, 0, time.UTC)
	idleOldTS := now.Add(-15 * time.Second).Format(time.RFC3339Nano)
	idleFreshTS := now.Add(-500 * time.Millisecond).Format(time.RFC3339Nano)

	sessionsJSON := `{"sessions":[{"session_id":"session:bots","label":"bots"}]}`
	placedChiefBlocks := `{"blocks":[
		{"block_id":"block:board","label":"rex-bots-board","creator_name":"com.superlogical.terminal","placement":"placed"},
		{"block_id":"block:chief","label":"rex-bots-chief","creator_name":"com.superlogical.terminal","placement":"placed"}
	]}`
	agyProc := `{"child":{"pid":40358,"name":"agy"},"foreground":{"pid":40358,"user_id":501,"name":"agy","argv0":"/opt/homebrew/bin/agy","invoked_path":"/opt/homebrew/bin/agy"},"last_exit":null}`
	fishProc := `{"child":{"pid":100,"name":"login"},"foreground":{"pid":200,"user_id":501,"name":"fish","argv0":"fish","invoked_path":"fish"},"last_exit":null}`

	idleStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":40358},"state":"idle","updated_at":"` + idleOldTS + `"}]}`
	doneStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":40358},"state":"done","updated_at":"` + idleOldTS + `"}]}`
	workingStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":40358},"state":"working","updated_at":"` + idleOldTS + `"}]}`
	blockedStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":40358},"state":"blocked","kind":"permission","updated_at":"` + idleOldTS + `"}]}`
	stalePIDStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":99999},"state":"idle","updated_at":"` + idleOldTS + `"}]}`
	freshIdleStatus := `{"records":[{"app":"antigravity","effective_app":"antigravity","owner":{"name":"agy","pid":40358},"state":"idle","updated_at":"` + idleFreshTS + `"}]}`
	emptyStatus := `{"records":{}}`

	// Real-world idle agy composer screen (top pure rule, bare `>`, bottom rule with `ctx 24%`, shortcuts bar).
	cleanAgyChiefScreen := strings.Join([]string{
		"Summary of previous task",
		"────────────────────────────────────────────────────────",
		">",
		"────────────────────────────────────────── ctx 24% ─────",
		"? for shortcuts             auto · Gemini Neon · low · ▄ 48%(4d)",
	}, "\n")

	// Real-world Switch Model modal overlay captured when OSC 7501 still reports state=idle.
	switchModelModalScreen := strings.Join([]string{
		"Switch Model",
		"  Search:",
		"          ────────────────────",
		"  Gemini Neon       (current)",
		"  Gemini Carbon",
		"> Gemini Helium",
		"  Gemini Hydrogen",
		"  Orchestrator",
		"  Claude Opus 5.5",
		"  Claude Sonnet 5.5",
		"  Effort  ◂      ●━━━━━━━━━━◉──────────○──────────○      ▸",
		"                low      medium      high       xhigh",
		"Keyboard: ↑/↓ Navigate  ←/→ Effort  enter Select  esc Go Back",
		"                                   auto · Gemini Neon · low · ▄ 48%(4d)",
	}, "\n")

	busyCancelOverlayScreen := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		">",
		"────────────────────────────────────────── ctx 37% ─────",
		"esc to cancel               auto · Gemini Neon · medium · 2 s",
	}, "\n")

	noComposerScreen := strings.Join([]string{
		"Previous output line 1",
		"Previous output line 2",
		"? for shortcuts",
	}, "\n")

	singleLineDraftScreen := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		"> please check the migration before merging",
		"────────────────────────────────────────── ctx 24% ─────",
		"? for shortcuts",
	}, "\n")

	multiLineDraftScreen := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		">",
		"second line of unsent multiline user draft",
		"────────────────────────────────────────── ctx 24% ─────",
		"? for shortcuts",
	}, "\n")

	markdownBlockquoteAboveNoComposer := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		"> quoted text in conversation",
		"Some explanation line",
		"────────────────────────────────────────────────────────",
		"Footer without composer",
		"────────────────────────────────────────────────────────",
		"? for shortcuts",
	}, "\n")

	makeChiefBridge := func(sessJSON, blkJSON, procJSON, statusJSON, screenText string, deliveredText *string) *Bridge {
		runner := &mockRunner{
			runFn: func(ctx context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[3] {
				case "session.list":
					return CommandResult{Stdout: sessJSON}, nil
				case "session.list_blocks":
					return CommandResult{Stdout: blkJSON}, nil
				case terminalCreatorName + ".process":
					return CommandResult{Stdout: procJSON}, nil
				case terminalCreatorName + ".program_status":
					return CommandResult{Stdout: statusJSON}, nil
				case terminalCreatorName + ".format":
					b, _ := json.Marshal(map[string]string{"content": screenText})
					return CommandResult{Stdout: string(b)}, nil
				case terminalCreatorName + ".input":
					if deliveredText != nil {
						*deliveredText = spec.Args[4]
					}
					return CommandResult{Stdout: `{"bytes_written":32}`}, nil
				default:
					return CommandResult{}, errors.New("unexpected method: " + spec.Args[3])
				}
			},
		}
		return NewBridge(BridgeConfig{
			Runner: runner,
			Now:    func() time.Time { return now },
		})
	}

	t.Run("passes_all_five_gates_on_idle_and_delivers_atomically", func(t *testing.T) {
		var delivered string
		b := makeChiefBridge(sessionsJSON, placedChiefBlocks, agyProc, idleStatus, cleanAgyChiefScreen, &delivered)
		ok, reason, err := b.DeliverToChiefIfIdle(context.Background(), "[rex-bots-inbox] 1 item ready for review")
		if err != nil || !ok || reason != "" {
			t.Fatalf("expected DeliverToChiefIfIdle pass, got ok=%v reason=%q err=%v", ok, reason, err)
		}
		if !strings.Contains(delivered, `"block_id":"block:chief"`) ||
			!strings.Contains(delivered, `[rex-bots-inbox] 1 item ready for review`) ||
			!strings.Contains(delivered, `"key":"enter"`) {
			t.Fatalf("unexpected PTY delivery payload: %s", delivered)
		}
	})

	t.Run("passes_all_five_gates_on_done_state", func(t *testing.T) {
		var delivered string
		b := makeChiefBridge(sessionsJSON, placedChiefBlocks, agyProc, doneStatus, cleanAgyChiefScreen, &delivered)
		rep, err := b.DeliverToChiefIfIdleWithReport(context.Background(), "Worker finished")
		if err != nil {
			t.Fatalf("expected done state pass, got %v", err)
		}
		if !rep.Passed || len(rep.Checks) != 5 || delivered == "" {
			t.Fatalf("expected 5 passing checks and delivery, got rep=%+v delivered=%q", rep, delivered)
		}
	})

	t.Run("dry_run_skips_cli", func(t *testing.T) {
		runner := &mockRunner{}
		b := NewBridge(BridgeConfig{DryRun: true, Runner: runner})
		ok, reason, err := b.DeliverToChiefIfIdle(context.Background(), "hello")
		if err != nil || !ok || reason != "" {
			t.Fatalf("dry-run unexpected result: ok=%v reason=%q err=%v", ok, reason, err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("dry-run should not invoke runner, got %d calls", len(runner.calls))
		}
	})

	blockedCases := []struct {
		name       string
		sessJSON   string
		blkJSON    string
		procJSON   string
		statusJSON string
		screen     string
		wantCheck  PTYGuardCheck
	}{
		{
			name:       "gate1_missing_bots_session",
			sessJSON:   `{"sessions":[]}`,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckBlockExists,
		},
		{
			name:       "gate1_chief_block_detached",
			sessJSON:   sessionsJSON,
			blkJSON:    `{"blocks":[{"block_id":"block:chief","label":"rex-bots-chief","creator_name":"com.superlogical.terminal","placement":"detached"}]}`,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckBlockExists,
		},
		{
			name:       "gate2_stale_osc7501_after_exit_to_fish_shell",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   fishProc,
			statusJSON: idleStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckExpectedAgent,
		},
		{
			name:       "gate3_osc7501_working",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: workingStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckOSC7501Ready,
		},
		{
			name:       "gate3_osc7501_blocked",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: blockedStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckOSC7501Ready,
		},
		{
			name:       "gate3_osc7501_stale_pid_mismatch",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: stalePIDStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckOSC7501Ready,
		},
		{
			name:       "gate3_osc7501_within_2s_idle_grace",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: freshIdleStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckOSC7501Ready,
		},
		{
			name:       "gate3_osc7501_empty_records_fail_closed",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: emptyStatus,
			screen:     cleanAgyChiefScreen,
			wantCheck:  CheckOSC7501Ready,
		},
		{
			name:       "gate4_switch_model_modal_while_osc7501_idle",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     switchModelModalScreen,
			wantCheck:  CheckComposerReady,
		},
		{
			name:       "gate4_esc_to_cancel_busy_bar",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     busyCancelOverlayScreen,
			wantCheck:  CheckComposerReady,
		},
		{
			name:       "gate4_missing_framed_composer_fail_closed",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     noComposerScreen,
			wantCheck:  CheckComposerReady,
		},
		{
			name:       "gate4_markdown_blockquote_not_mistaken_for_composer",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     markdownBlockquoteAboveNoComposer,
			wantCheck:  CheckComposerReady,
		},
		{
			name:       "gate5_single_line_unsent_draft",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     singleLineDraftScreen,
			wantCheck:  CheckNoDraft,
		},
		{
			name:       "gate5_multi_line_unsent_draft",
			sessJSON:   sessionsJSON,
			blkJSON:    placedChiefBlocks,
			procJSON:   agyProc,
			statusJSON: idleStatus,
			screen:     multiLineDraftScreen,
			wantCheck:  CheckNoDraft,
		},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			var delivered string
			b := makeChiefBridge(tc.sessJSON, tc.blkJSON, tc.procJSON, tc.statusJSON, tc.screen, &delivered)
			// Verify DeliverToChiefIfIdleWithReport exposes typed *PTYGuardError.
			_, rerr := b.DeliverToChiefIfIdleWithReport(context.Background(), "wake up chief")
			var ge *PTYGuardError
			if !errors.As(rerr, &ge) || ge.Check != tc.wantCheck {
				t.Fatalf("want PTYGuardError[%s], got err=%v", tc.wantCheck, rerr)
			}
			// Verify DeliverToChiefIfIdle satisfies orchestrator.ChiefDeliverer: (false, reason, nil).
			ok, reason, err := b.DeliverToChiefIfIdle(context.Background(), "wake up chief")
			if err != nil || ok || !strings.Contains(reason, "["+string(tc.wantCheck)+"]") {
				t.Fatalf("want deferred (false, [%s]..., nil), got ok=%v reason=%q err=%v", tc.wantCheck, ok, reason, err)
			}
			if delivered != "" {
				t.Fatalf("must not write PTY bytes on guard failure, got %s", delivered)
			}
		})
	}
}
