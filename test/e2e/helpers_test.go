package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"rex-bots/internal/config"
	"rex-bots/internal/ipc"
	"rex-bots/internal/tui"
)

var (
	buildOnce     sync.Once
	builtBinPath  string
	builtBinErr   error
	builtBinDir   string
)

// TestMain builds the real `rex-bots` binary once for all E2E tests and cleans
// up the temporary build directory on exit so zero artifacts remain on disk.
func TestMain(m *testing.M) {
	code := m.Run()
	if builtBinDir != "" {
		_ = os.RemoveAll(builtBinDir)
	}
	os.Exit(code)
}

func buildRexBotsBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "rbe2e-bin-*")
		if err != nil {
			builtBinErr = err
			return
		}
		builtBinDir = dir
		bin := filepath.Join(dir, "rex-bots")
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			builtBinErr = err
			return
		}
		cmd := exec.Command("go", "build", "-mod=readonly", "-o", bin, "./cmd/rex-bots")
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			builtBinErr = fmt.Errorf("go build ./cmd/rex-bots failed: %w\n%s", err, string(out))
			return
		}
		builtBinPath = bin
	})
	if builtBinErr != nil {
		t.Fatalf("build rex-bots binary: %v", builtBinErr)
	}
	return builtBinPath
}

type isolatedEnv struct {
	HomeDir  string
	SockDir  string
	SockPath string
	RepoDir  string
	BinPath  string
}

func newIsolatedEnv(t *testing.T) *isolatedEnv {
	t.Helper()
	bin := buildRexBotsBinary(t)

	root := t.TempDir()
	home := filepath.Join(root, "rex-bots-home")
	repo := filepath.Join(root, "sample-repo")

	// Short socket path under /tmp (< 95 bytes on macOS) with guaranteed cleanup.
	sockDir, err := os.MkdirTemp("/tmp", "rbe2e-*")
	if err != nil {
		t.Fatalf("MkdirTemp sockDir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sockDir)
	})
	sockPath := filepath.Join(sockDir, "d.sock")
	if err := config.ValidateSocketPath(sockPath); err != nil {
		t.Fatalf("ValidateSocketPath(%s): %v", sockPath, err)
	}

	initTempGitRepo(t, repo)

	return &isolatedEnv{
		HomeDir:  home,
		SockDir:  sockDir,
		SockPath: sockPath,
		RepoDir:  repo,
		BinPath:  bin,
	}
}

func initTempGitRepo(t *testing.T, repo string) {
	t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Rex Bots E2E")
	runGit("config", "user.email", "e2e@rex-bots.local")

	files := map[string]string{
		"README.md":  "# E2E Repo\n",
		"alpha.txt":  "alpha-v0\n",
		"beta.txt":   "beta-v0\n",
		".gitignore": "node_modules/\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
}

func (e *isolatedEnv) runCLI(t *testing.T, extraArgs ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return e.runCLIWithContext(ctx, extraArgs...)
}

func (e *isolatedEnv) runCLIWithContext(ctx context.Context, extraArgs ...string) (string, string, error) {
	args := append([]string{"--home", e.HomeDir, "--socket", e.SockPath}, extraArgs...)
	cmd := exec.CommandContext(ctx, e.BinPath, args...)
	cmd.Env = append(os.Environ(), config.EnvHome+"="+e.HomeDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (e *isolatedEnv) mustCLIWithContext(t *testing.T, ctx context.Context, extraArgs ...string) string {
	t.Helper()
	stdout, stderr, err := e.runCLIWithContext(ctx, extraArgs...)
	if err != nil {
		t.Fatalf("rex-bots %v failed: %v\nstdout:\n%s\nstderr:\n%s", extraArgs, err, stdout, stderr)
	}
	return stdout
}

func (e *isolatedEnv) mustCLI(t *testing.T, extraArgs ...string) string {
	t.Helper()
	stdout, stderr, err := e.runCLI(t, extraArgs...)
	if err != nil {
		t.Fatalf("rex-bots %v failed: %v\nstdout:\n%s\nstderr:\n%s", extraArgs, err, stdout, stderr)
	}
	return stdout
}

func (e *isolatedEnv) mustCLIJSON(t *testing.T, dst any, extraArgs ...string) {
	t.Helper()
	raw := e.mustCLI(t, extraArgs...)
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		t.Fatalf("decode JSON from rex-bots %v: %v\nraw:\n%s", extraArgs, err, raw)
	}
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing OSC 7501 sequences
// emitted by the Bubble Tea TUI model.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// driveTUIUntil connects a real Bubble Tea L2 Model to the daemon's Unix socket,
// processes IPC snapshots & events, and pumps messages until pred returns true.
type tuiHarness struct {
	model  tui.Model
	oscBuf *syncBuffer
}

func newTUIHarness(t *testing.T, sockPath string) *tuiHarness {
	t.Helper()
	oscBuf := &syncBuffer{}
	m := tui.NewModel(tui.Config{
		HostLabel:    "Mac mini (e2e)",
		Dial:         tui.DefaultDialer(sockPath),
		StatusWriter: oscBuf,
		RPCTimeout:   5 * time.Second,
	})
	mAny, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})
	m = mAny.(tui.Model)

	initCmd := m.Init()
	if initCmd == nil {
		t.Fatal("tui.Model.Init returned nil cmd")
	}
	msg := initCmd()
	mAny, nextCmd := m.Update(msg)
	m = mAny.(tui.Model)

	h := &tuiHarness{model: m, oscBuf: oscBuf}
	if nextCmd != nil {
		// Drain the initial subscription readiness without blocking forever;
		// waitForEvent calls will pump live events on demand.
		_ = nextCmd
	}
	return h
}

func (h *tuiHarness) refresh(t *testing.T) {
	t.Helper()
	mAny, cmd := h.model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	h.model = mAny.(tui.Model)
	if cmd != nil {
		msg := cmd()
		mAny, _ = h.model.Update(msg)
		h.model = mAny.(tui.Model)
	}
}

func (h *tuiHarness) quit() {
	mAny, _ := h.model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	h.model = mAny.(tui.Model)
}

func waitForCondition(t *testing.T, timeout time.Duration, interval time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(interval)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func measureProcessRSSBytes(pid int) (int64, error) {
	cmd := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid))
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, err
	}
	return kb * 1024, nil
}

func deleteAgyConversation(conversationID string) error {
	addr := strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
	csrf := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN"))
	if addr == "" || csrf == "" {
		return fmt.Errorf("ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN not set; cannot delete conversation %s", conversationID)
	}
	body, err := json.Marshal(map[string]string{"conversationId": conversationID})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("http://%s/product.v1.ConversationService/DeleteConversation", addr)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", csrf)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return fmt.Errorf("DeleteConversation HTTP %d: %s", resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	return nil
}

type inboxJSON struct {
	Items []struct {
		ID               string `json:"id"`
		SpaceID          string `json:"space_id"`
		SpaceSlug        string `json:"space_slug"`
		Title            string `json:"title"`
		Status           string `json:"status"`
		NeedsYouKind     string `json:"needs_you_kind"`
		Summary          string `json:"summary"`
		Question         string `json:"question"`
		ActiveDispatchID string `json:"active_dispatch_id"`
		PermissionID     string `json:"permission_id"`
		ToolName         string `json:"tool_name"`
		ToolTitle        string `json:"tool_title"`
		Options          []struct {
			ID       string `json:"id"`
			OptionID string `json:"optionId"`
			Label    string `json:"label"`
			Kind     string `json:"kind"`
		} `json:"options"`
	} `json:"items"`
	ActiveSlots int `json:"active_slots"`
	MaxSlots    int `json:"max_slots"`
}

func waitDaemonReady(t *testing.T, sockPath string, timeout time.Duration) {
	t.Helper()
	waitForCondition(t, timeout, 40*time.Millisecond, "daemon socket ready at "+sockPath, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		cli, err := ipc.Dial(ctx, sockPath)
		if err != nil {
			return false
		}
		defer cli.Close()
		_, err = cli.SnapshotGet(ctx, ipc.SnapshotParams{})
		return err == nil
	})
}
