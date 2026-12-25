package harness

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"sync"
	"testing"
)

type stubAdapter struct {
	name string
	caps HarnessCaps
	cmd  []string
}

func (s *stubAdapter) Name() string { return s.name }
func (s *stubAdapter) StartSession(context.Context, SessionSpec, PermissionHandler, UpdateHandler) (SessionHandle, error) {
	return nil, errors.New("not implemented")
}
func (s *stubAdapter) Capabilities() HarnessCaps { return s.caps }
func (s *stubAdapter) InteractiveCommand(sessionID, _ string) []string {
	if len(s.cmd) > 0 {
		return append(append([]string(nil), s.cmd...), sessionID)
	}
	return []string{s.name, sessionID}
}

type minimalStubAdapter struct {
	name string
}

func (m *minimalStubAdapter) Name() string { return m.name }
func (m *minimalStubAdapter) StartSession(context.Context, SessionSpec, PermissionHandler, UpdateHandler) (SessionHandle, error) {
	return nil, errors.New("not implemented")
}

func TestRegistryRegisterGetListAndDetect(t *testing.T) {
	installed := map[string]string{
		"claude": "/usr/local/bin/claude",
		"codex":  "/usr/local/bin/codex",
	}
	reg := NewRegistry(WithLookPath(func(bin string) (string, error) {
		if p, ok := installed[bin]; ok {
			return p, nil
		}
		return "", exec.ErrNotFound
	}))

	if _, err := reg.Default(); !errors.Is(err, ErrNoHarnessRegistered) {
		t.Fatalf("expected ErrNoHarnessRegistered, got %v", err)
	}

	adapters := []*stubAdapter{
		{name: "opencode", caps: HarnessCaps{BinaryName: "opencode", SupportsResume: true}},
		{name: "agy", caps: HarnessCaps{BinaryName: "agy", SupportsACP: true}},
		{name: "claude", caps: HarnessCaps{BinaryName: "claude", SupportsPreToolHooks: true}},
		{name: "codex", caps: HarnessCaps{BinaryName: "codex", SupportsSandbox: true}},
	}
	for _, a := range adapters {
		if err := reg.Register(a); err != nil {
			t.Fatalf("Register(%s) failed: %v", a.name, err)
		}
	}

	if got := reg.List(); !reflect.DeepEqual(got, []string{"agy", "claude", "codex", "opencode"}) {
		t.Fatalf("List() = %v", got)
	}

	got, ok := reg.Get("CLAUDE")
	if !ok || got.Name() != "claude" {
		t.Fatalf("Get(CLAUDE) = %v, %v", got, ok)
	}

	avail := reg.DetectAvailable()
	if !reflect.DeepEqual(avail, []string{"claude", "codex"}) {
		t.Fatalf("DetectAvailable() = %v, want [claude codex]", avail)
	}

	// Default prefers first available in PreferredOrder when agy is not installed.
	def, err := reg.Default()
	if err != nil {
		t.Fatalf("Default() error: %v", err)
	}
	if def.Name() != "claude" {
		t.Fatalf("Default() = %q, want claude", def.Name())
	}

	// When agy becomes available, Default prefers agy.
	installed["agy"] = "/usr/local/bin/agy"
	def, err = reg.Default()
	if err != nil {
		t.Fatalf("Default() error: %v", err)
	}
	if def.Name() != "agy" {
		t.Fatalf("Default() = %q, want agy", def.Name())
	}

	// Explicit SetDefault overrides auto-detection.
	if err := reg.SetDefault("codex"); err != nil {
		t.Fatalf("SetDefault(codex) error: %v", err)
	}
	def, err = reg.Default()
	if err != nil {
		t.Fatalf("Default() error: %v", err)
	}
	if def.Name() != "codex" {
		t.Fatalf("Default() = %q, want codex", def.Name())
	}

	// Unknown SetDefault fails.
	if err := reg.SetDefault("nonexistent"); !errors.Is(err, ErrUnknownHarness) {
		t.Fatalf("expected ErrUnknownHarness, got %v", err)
	}
}

func TestRegistryDefaultFallbackWhenNoneAvailable(t *testing.T) {
	reg := NewRegistry(WithLookPath(func(string) (string, error) {
		return "", exec.ErrNotFound
	}))
	_ = reg.Register(&stubAdapter{name: "claude", caps: HarnessCaps{BinaryName: "claude"}})
	_ = reg.Register(&stubAdapter{name: "agy", caps: HarnessCaps{BinaryName: "agy"}})

	def, err := reg.Default()
	if err != nil {
		t.Fatalf("Default() error: %v", err)
	}
	if def.Name() != "agy" {
		t.Fatalf("expected fallback to agy when none on PATH, got %q", def.Name())
	}
}

func TestCapabilitiesAndInteractiveCommandHelpers(t *testing.T) {
	min := &minimalStubAdapter{name: "legacy"}
	if caps := CapabilitiesOf(min); caps.BinaryName != "legacy" || caps.SupportsACP {
		t.Fatalf("unexpected minimal caps: %+v", caps)
	}
	if cmd := InteractiveCommandOf(min, "s1", "/tmp"); cmd != nil {
		t.Fatalf("expected nil InteractiveCommand for minimal adapter, got %v", cmd)
	}

	full := &stubAdapter{
		name: "claude",
		caps: HarnessCaps{BinaryName: "claude", SupportsPreToolHooks: true, SupportsResume: true},
		cmd:  []string{"claude", "--resume"},
	}
	if caps := CapabilitiesOf(full); !caps.SupportsPreToolHooks || !caps.SupportsResume {
		t.Fatalf("unexpected full caps: %+v", caps)
	}
	if cmd := InteractiveCommandOf(full, "sess-1", "/tmp"); !reflect.DeepEqual(cmd, []string{"claude", "--resume", "sess-1"}) {
		t.Fatalf("unexpected InteractiveCommand: %v", cmd)
	}
}

func TestRegistryConcurrentAccess(t *testing.T) {
	reg := NewRegistry(WithLookPath(func(bin string) (string, error) {
		return "/bin/" + bin, nil
	}))
	_ = reg.Register(&stubAdapter{name: "agy", caps: HarnessCaps{BinaryName: "agy"}})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = reg.Register(&stubAdapter{name: "claude", caps: HarnessCaps{BinaryName: "claude"}})
				_, _ = reg.Get("claude")
				_ = reg.List()
				_ = reg.DetectAvailable()
				_, _ = reg.Default()
			}
		}()
	}
	wg.Wait()
}
