package harness

import (
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrUnknownHarness is returned when a requested harness name is not registered.
	ErrUnknownHarness = errors.New("harness: unknown harness adapter")
	// ErrNoHarnessRegistered is returned when the registry contains no adapters.
	ErrNoHarnessRegistered = errors.New("harness: no harness adapters registered")
)

// PreferredOrder defines the default priority when auto-selecting an available harness.
var PreferredOrder = []string{"agy", "claude", "codex", "gemini", "opencode"}

// LookPathFunc resolves an executable name on PATH (defaults to exec.LookPath).
type LookPathFunc func(file string) (string, error)

// RegistryOption customizes a Registry.
type RegistryOption func(*Registry)

// WithLookPath overrides the PATH lookup function (primarily for unit tests).
func WithLookPath(fn LookPathFunc) RegistryOption {
	return func(r *Registry) {
		if fn != nil {
			r.lookPath = fn
		}
	}
}

// WithDefault sets the preferred default harness name if registered.
func WithDefault(name string) RegistryOption {
	return func(r *Registry) {
		r.defaultName = normalizeName(name)
	}
}

// HarnessStatus describes a registered adapter's PATH availability and capabilities.
type HarnessStatus struct {
	Name       string      `json:"name"`
	BinaryName string      `json:"binary_name"`
	BinaryPath string      `json:"binary_path,omitempty"`
	Available  bool        `json:"available"`
	Caps       HarnessCaps `json:"capabilities"`
}

// Registry is a thread-safe catalog of HarnessAdapter implementations that
// supports PATH discovery and default harness resolution.
type Registry struct {
	mu          sync.RWMutex
	adapters    map[string]HarnessAdapter
	defaultName string
	lookPath    LookPathFunc
}

// NewRegistry creates an empty thread-safe Registry.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		adapters: make(map[string]HarnessAdapter),
		lookPath: exec.LookPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func normalizeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Register adds or replaces an adapter in the registry under its normalized Name().
func (r *Registry) Register(adapter HarnessAdapter) error {
	if adapter == nil {
		return fmt.Errorf("%w: adapter is nil", ErrInvalidSpec)
	}
	name := normalizeName(adapter.Name())
	if name == "" {
		return fmt.Errorf("%w: adapter name is empty", ErrInvalidSpec)
	}
	r.mu.Lock()
	r.adapters[name] = adapter
	r.mu.Unlock()
	return nil
}

// Get retrieves a registered adapter by name (case-insensitive).
func (r *Registry) Get(name string) (HarnessAdapter, bool) {
	key := normalizeName(name)
	if key == "" {
		return nil, false
	}
	r.mu.RLock()
	a, ok := r.adapters[key]
	r.mu.RUnlock()
	return a, ok
}

// List returns the sorted names of all registered adapters.
func (r *Registry) List() []string {
	r.mu.RLock()
	names := make([]string, 0, len(r.adapters))
	for name := range r.adapters {
		names = append(names, name)
	}
	r.mu.RUnlock()
	sort.Strings(names)
	return names
}

// SetDefault configures an explicit default harness name. Passing "" clears the override.
func (r *Registry) SetDefault(name string) error {
	key := normalizeName(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if key == "" {
		r.defaultName = ""
		return nil
	}
	if _, ok := r.adapters[key]; !ok {
		return fmt.Errorf("%w: %q", ErrUnknownHarness, name)
	}
	r.defaultName = key
	return nil
}

// Default resolves the active default HarnessAdapter using this precedence:
//  1. Explicit configured default (if set and registered);
//  2. "agy" if registered and its binary is available on PATH;
//  3. First registered adapter available on PATH in PreferredOrder (then sorted);
//  4. "agy" if registered (even if binary is not currently on PATH);
//  5. First registered adapter in sorted order.
func (r *Registry) Default() (HarnessAdapter, error) {
	r.mu.RLock()
	if len(r.adapters) == 0 {
		r.mu.RUnlock()
		return nil, ErrNoHarnessRegistered
	}
	if r.defaultName != "" {
		if a, ok := r.adapters[r.defaultName]; ok {
			r.mu.RUnlock()
			return a, nil
		}
	}
	// Snapshot adapters and lookPath under lock to avoid holding lock during PATH probes.
	snap := make(map[string]HarnessAdapter, len(r.adapters))
	for k, v := range r.adapters {
		snap[k] = v
	}
	lp := r.lookPath
	r.mu.RUnlock()

	ordered := orderedNames(snap)
	for _, name := range ordered {
		a := snap[name]
		bin := binaryForAdapter(a)
		if bin != "" {
			if _, err := lp(bin); err == nil {
				return a, nil
			}
		}
	}

	if agy, ok := snap["agy"]; ok {
		return agy, nil
	}
	return snap[ordered[0]], nil
}

// DetectAvailable probes PATH via LookPath and returns the names of all registered
// adapters whose CLI binary is currently installed, in preferred priority order.
func (r *Registry) DetectAvailable() []string {
	statuses := r.Inspect()
	avail := make([]string, 0, len(statuses))
	for _, st := range statuses {
		if st.Available {
			avail = append(avail, st.Name)
		}
	}
	return avail
}

// Inspect probes PATH for every registered adapter and returns detailed status
// in preferred priority order.
func (r *Registry) Inspect() []HarnessStatus {
	r.mu.RLock()
	snap := make(map[string]HarnessAdapter, len(r.adapters))
	for k, v := range r.adapters {
		snap[k] = v
	}
	lp := r.lookPath
	r.mu.RUnlock()

	ordered := orderedNames(snap)
	out := make([]HarnessStatus, 0, len(ordered))
	for _, name := range ordered {
		a := snap[name]
		caps := CapabilitiesOf(a)
		bin := caps.BinaryName
		if bin == "" {
			bin = name
		}
		path, err := lp(bin)
		out = append(out, HarnessStatus{
			Name:       name,
			BinaryName: bin,
			BinaryPath: path,
			Available:  err == nil && path != "",
			Caps:       caps,
		})
	}
	return out
}

func binaryForAdapter(a HarnessAdapter) string {
	caps := CapabilitiesOf(a)
	if strings.TrimSpace(caps.BinaryName) != "" {
		return strings.TrimSpace(caps.BinaryName)
	}
	return normalizeName(a.Name())
}

func orderedNames(snap map[string]HarnessAdapter) []string {
	seen := make(map[string]bool, len(snap))
	out := make([]string, 0, len(snap))
	for _, pref := range PreferredOrder {
		if _, ok := snap[pref]; ok {
			out = append(out, pref)
			seen[pref] = true
		}
	}
	var rest []string
	for name := range snap {
		if !seen[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}
