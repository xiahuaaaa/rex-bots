package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// EnvHome overrides the default runtime directory (~/.local/share/rex-bots).
	EnvHome = "REX_BOTS_HOME"

	// MaxUnixSocketPathBytes is the strict upper bound (< 95B) for Unix domain
	// socket paths to stay safely below macOS sockaddr_un.sun_path (104B incl. NUL).
	MaxUnixSocketPathBytes = 94

	// DirPerm is the restrictive permission applied to runtime directories.
	DirPerm os.FileMode = 0o700

	// FilePerm is the restrictive permission applied to runtime state/config files.
	FilePerm os.FileMode = 0o600
)

var (
	// ErrEmptyHome is returned when an empty home path is supplied.
	ErrEmptyHome = errors.New("config: home path must not be empty")

	// ErrSocketPathTooLong is returned when a Unix socket path reaches or exceeds 95 bytes.
	ErrSocketPathTooLong = errors.New("config: unix socket path length must be < 95 bytes")

	// ErrInvalidIdentifier is returned when a slug or ID cannot be safely mapped to a path segment.
	ErrInvalidIdentifier = errors.New("config: invalid path identifier")
)

const (
	defaultSoulMD = `# SOUL.md

Chief behavioral principles and user preferences for rex-bots.
`
	defaultMemoryMD = `# MEMORY.md

Long-term indexed memory maintained for rex-bots.
`
	defaultForgottenMD = `# forgotten.md

Tombstones for user-deleted memories. Entries listed here must never be restored.
`
)

// Paths centralizes all runtime file and directory locations for a rex-bots instance.
type Paths struct {
	Home        string
	ConfigJSON  string
	StateDB     string
	DaemonSock  string
	DaemonPID   string
	SoulMD      string
	MemoryMD    string
	ForgottenMD string
	ChiefHome   string
	SpacesDir   string
	Worktrees   string
}

// Resolve determines the rex-bots runtime paths from REX_BOTS_HOME or defaults
// to ~/.local/share/rex-bots.
func Resolve() (*Paths, error) {
	raw := strings.TrimSpace(os.Getenv(EnvHome))
	if raw == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("config: resolve user home dir: %w", err)
		}
		raw = filepath.Join(homeDir, ".local", "share", "rex-bots")
	}
	return FromHome(raw)
}

// FromHome builds a Paths value anchored at the given home directory.
func FromHome(home string) (*Paths, error) {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil, ErrEmptyHome
	}
	expanded, err := expandTilde(home)
	if err != nil {
		return nil, err
	}
	absHome, err := filepath.Abs(expanded)
	if err != nil {
		return nil, fmt.Errorf("config: resolve absolute home path: %w", err)
	}
	absHome = filepath.Clean(absHome)

	return &Paths{
		Home:        absHome,
		ConfigJSON:  filepath.Join(absHome, "config.json"),
		StateDB:     filepath.Join(absHome, "state.sqlite"),
		DaemonSock:  filepath.Join(absHome, "daemon.sock"),
		DaemonPID:   filepath.Join(absHome, "daemon.pid"),
		SoulMD:      filepath.Join(absHome, "SOUL.md"),
		MemoryMD:    filepath.Join(absHome, "MEMORY.md"),
		ForgottenMD: filepath.Join(absHome, "forgotten.md"),
		ChiefHome:   filepath.Join(absHome, "chief-home"),
		SpacesDir:   filepath.Join(absHome, "spaces"),
		Worktrees:   filepath.Join(absHome, "worktrees"),
	}, nil
}

// ChiefAgentsDir returns the .agents directory inside chief-home.
func (p *Paths) ChiefAgentsDir() string {
	return filepath.Join(p.ChiefHome, ".agents")
}

// ChiefGeminiMD returns the GEMINI.md path inside chief-home.
func (p *Paths) ChiefGeminiMD() string {
	return filepath.Join(p.ChiefHome, "GEMINI.md")
}

// ChiefHooksJSON returns the hooks.json path inside chief-home/.agents.
func (p *Paths) ChiefHooksJSON() string {
	return filepath.Join(p.ChiefAgentsDir(), "hooks.json")
}

// SpaceDir returns the absolute directory for a space (<spaces>/<slug>-<id8>).
func (p *Paths) SpaceDir(slug, spaceID string) (string, error) {
	dirName, err := spaceDirName(slug, spaceID)
	if err != nil {
		return "", err
	}
	return filepath.Join(p.SpacesDir, dirName), nil
}

// SpaceContextRelPath returns the relative context.md path stored in SQLite
// (spaces/<slug>-<id8>/context.md).
func SpaceContextRelPath(slug, spaceID string) (string, error) {
	dirName, err := spaceDirName(slug, spaceID)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(filepath.Join("spaces", dirName, "context.md")), nil
}

// SpaceContextPath returns the absolute context.md path for a space.
func (p *Paths) SpaceContextPath(slug, spaceID string) (string, error) {
	dir, err := p.SpaceDir(slug, spaceID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "context.md"), nil
}

// WorktreePath returns the isolated worktree path for a repo and dispatch ID.
func (p *Paths) WorktreePath(repoSlug, dispatchID string) (string, error) {
	r, err := sanitizeSegment(repoSlug)
	if err != nil {
		return "", fmt.Errorf("config: invalid repo slug %q: %w", repoSlug, err)
	}
	d, err := sanitizeSegment(dispatchID)
	if err != nil {
		return "", fmt.Errorf("config: invalid dispatch id %q: %w", dispatchID, err)
	}
	return filepath.Join(p.Worktrees, r, d), nil
}

// ValidateSocketPath verifies that sockPath is non-empty and strictly shorter
// than 95 bytes (leaving headroom under Unix sockaddr_un.sun_path limits).
func ValidateSocketPath(sockPath string) error {
	if strings.TrimSpace(sockPath) == "" {
		return fmt.Errorf("%w: empty path", ErrSocketPathTooLong)
	}
	if len(sockPath) > MaxUnixSocketPathBytes {
		return fmt.Errorf("%w: got %d bytes (max %d): %s", ErrSocketPathTooLong, len(sockPath), MaxUnixSocketPathBytes, sockPath)
	}
	return nil
}

// SafeSocketPath returns p.DaemonSock if it is < 95 bytes. Otherwise it returns
// a deterministic short fallback path under /tmp keyed by uid and p.Home so
// callers in deeply nested directories (such as t.TempDir()) never exceed the
// OS Unix socket path limit.
func (p *Paths) SafeSocketPath() (string, error) {
	return p.SafeSocketPathWithFallbackDir("/tmp")
}

// SafeSocketPathWithFallbackDir behaves like SafeSocketPath but allows
// specifying the base directory used when p.DaemonSock exceeds 94 bytes.
func (p *Paths) SafeSocketPathWithFallbackDir(fallbackBaseDir string) (string, error) {
	if err := ValidateSocketPath(p.DaemonSock); err == nil {
		return p.DaemonSock, nil
	}
	sum := sha256.Sum256([]byte(p.Home))
	shortHash := hex.EncodeToString(sum[:6]) // 12 hex chars
	dirName := fmt.Sprintf("rb-%d-%s", os.Getuid(), shortHash)
	candidate := filepath.Join(filepath.Clean(fallbackBaseDir), dirName, "d.sock")
	if err := ValidateSocketPath(candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

// EnsureSafeSocketPath computes SafeSocketPath and guarantees its parent
// directory exists with 0700 permissions.
func (p *Paths) EnsureSafeSocketPath() (string, error) {
	return p.EnsureSafeSocketPathWithFallbackDir("/tmp")
}

// EnsureSafeSocketPathWithFallbackDir computes SafeSocketPathWithFallbackDir
// and ensures its parent directory exists with 0700 permissions.
func (p *Paths) EnsureSafeSocketPathWithFallbackDir(fallbackBaseDir string) (string, error) {
	sockPath, err := p.SafeSocketPathWithFallbackDir(fallbackBaseDir)
	if err != nil {
		return "", err
	}
	if err := ensureDir(filepath.Dir(sockPath), DirPerm); err != nil {
		return "", err
	}
	return sockPath, nil
}

// Init creates all runtime directories with 0700 permissions and initializes
// missing baseline markdown files (SOUL.md, MEMORY.md, forgotten.md) with
// atomic 0600 permissions without overwriting existing content.
func (p *Paths) Init() error {
	dirs := []string{
		p.Home,
		p.ChiefHome,
		p.ChiefAgentsDir(),
		p.SpacesDir,
		p.Worktrees,
	}
	for _, d := range dirs {
		if err := ensureDir(d, DirPerm); err != nil {
			return err
		}
	}

	files := []struct {
		path    string
		content []byte
	}{
		{p.SoulMD, []byte(defaultSoulMD)},
		{p.MemoryMD, []byte(defaultMemoryMD)},
		{p.ForgottenMD, []byte(defaultForgottenMD)},
	}
	for _, f := range files {
		if err := EnsureFileAtomic(f.path, f.content, FilePerm); err != nil {
			return err
		}
	}
	return nil
}

// EnsureDir creates dir (including parents) and enforces perm via chmod.
func EnsureDir(dir string, perm os.FileMode) error {
	return ensureDir(dir, perm)
}

func ensureDir(dir string, perm os.FileMode) error {
	if err := os.MkdirAll(dir, perm); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", dir, err)
	}
	if err := os.Chmod(dir, perm); err != nil {
		return fmt.Errorf("config: chmod %s: %w", dir, err)
	}
	return nil
}

// EnsureFileAtomic creates path with perm and defaultContent if it does not
// already exist, using a temp file + chmod + hard link so concurrent readers
// never see a partially written file and existing files are never overwritten.
// If path already exists, its permissions are tightened to perm.
func EnsureFileAtomic(path string, defaultContent []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := ensureDir(dir, DirPerm); err != nil {
		return err
	}

	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("config: refusing to manage symlink at %s", path)
		}
		if err := os.Chmod(path, perm); err != nil {
			return fmt.Errorf("config: chmod existing file %s: %w", path, err)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("config: stat %s: %w", path, err)
	}

	tmpPath, err := writeTempFile(dir, filepath.Base(path), defaultContent, perm)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if err := os.Link(tmpPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.Chmod(path, perm)
		}
		return fmt.Errorf("config: link %s: %w", path, err)
	}
	return nil
}

// WriteFileAtomic atomically writes data to path with exact perm (typically 0600)
// by writing to a temp file in the same directory, syncing, and renaming.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := ensureDir(dir, DirPerm); err != nil {
		return err
	}

	tmpPath, err := writeTempFile(dir, filepath.Base(path), data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: rename temp file to %s: %w", path, err)
	}
	return nil
}

func writeTempFile(dir, base string, data []byte, perm os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("config: create temp file in %s: %w", dir, err)
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	if err := f.Chmod(perm); err != nil {
		cleanup()
		return "", fmt.Errorf("config: chmod temp file %s: %w", tmpPath, err)
	}
	if len(data) > 0 {
		if _, err := f.Write(data); err != nil {
			cleanup()
			return "", fmt.Errorf("config: write temp file %s: %w", tmpPath, err)
		}
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("config: sync temp file %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("config: close temp file %s: %w", tmpPath, err)
	}
	return tmpPath, nil
}

func expandTilde(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: resolve user home for tilde expansion: %w", err)
	}
	if path == "~" {
		return homeDir, nil
	}
	return filepath.Join(homeDir, path[2:]), nil
}

func spaceDirName(slug, spaceID string) (string, error) {
	cleanSlug, err := sanitizeSegment(slug)
	if err != nil {
		return "", fmt.Errorf("config: invalid space slug %q: %w", slug, err)
	}
	cleanID, err := sanitizeSegment(spaceID)
	if err != nil {
		return "", fmt.Errorf("config: invalid space id %q: %w", spaceID, err)
	}
	// Strip dashes from UUIDs before taking the 8-char prefix.
	compactID := strings.ReplaceAll(cleanID, "-", "")
	if len(compactID) > 8 {
		compactID = compactID[:8]
	}
	if compactID == "" {
		return "", fmt.Errorf("config: invalid space id %q: %w", spaceID, ErrInvalidIdentifier)
	}
	return cleanSlug + "-" + compactID, nil
}

func sanitizeSegment(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "." || s == ".." {
		return "", ErrInvalidIdentifier
	}
	if strings.ContainsAny(s, "/\\") || strings.Contains(s, "..") {
		return "", ErrInvalidIdentifier
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "", ErrInvalidIdentifier
	}
	return s, nil
}
