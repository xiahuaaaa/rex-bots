package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"rex-bots/internal/config"
	"rex-bots/internal/guard"
	"rex-bots/internal/harness/agyacp"

	_ "modernc.org/sqlite"
)

const (
	defaultChiefModel    = "gemini-4-neon"
	defaultChiefEffort   = "low"
	defaultChiefSettings = `{"showFeedbackSurvey":false}`
	chiefConvIDFileName  = guard.ChiefConversationIDFileName
)

func defaultExec(argv0 string, argv []string, envv []string) error {
	return syscall.Exec(argv0, argv, envv)
}

func (a *app) cmdChief(args []string) error {
	fs := newFlagSet("chief", a.stderr)
	model := fs.String("model", defaultChiefModel, "Chief model ID")
	effort := fs.String("effort", defaultChiefEffort, "Chief reasoning effort (none|low|medium|high|xhigh|max)")
	convID := fs.String("conversation", "", "Resume or pin a specific Chief agy conversation UUID")
	newSession := fs.Bool("new", false, "Reset pinned Chief conversation and start a fresh agy session")
	continueLast := fs.Bool("continue", false, "Pass --continue when no pinned conversation UUID exists yet")
	agyBin := fs.String("agy", "agy", "Path to agy CLI executable")
	dryRun := fs.Bool("dry-run", false, "Print the resolved agy exec command without modifying disk or launching")
	autostart := a.registerAutostartFlag(fs)
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	explicitConvID := strings.TrimSpace(*convID)
	if *newSession && explicitConvID != "" {
		return errors.New("--new and --conversation cannot be combined")
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}

	if !*dryRun {
		if err := a.ensureRuntimeInitialized(context.Background(), paths); err != nil {
			return err
		}
	}

	// Resolve or persist the pinned Chief conversation UUID inside chief-home/.conversation-id.
	convFile := filepath.Join(paths.ChiefHome, chiefConvIDFileName)
	var activeConvID string
	discovered := false

	switch {
	case *newSession:
		if !*dryRun {
			if err := os.Remove(convFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("reset chief conversation id: %w", err)
			}
		}
		activeConvID = ""

	case explicitConvID != "":
		if !guard.IsValidUUID(explicitConvID) {
			return fmt.Errorf("invalid --conversation UUID %q", explicitConvID)
		}
		activeConvID = strings.ToLower(explicitConvID)
		if !*dryRun {
			if err := config.WriteFileAtomic(convFile, []byte(activeConvID+"\n"), config.FilePerm); err != nil {
				return fmt.Errorf("persist chief conversation id: %w", err)
			}
		}

	default:
		if raw, rErr := os.ReadFile(convFile); rErr == nil {
			if candidate := strings.ToLower(strings.TrimSpace(string(raw))); guard.IsValidUUID(candidate) {
				activeConvID = candidate
			}
		}
		if activeConvID == "" {
			discCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			found := discoverChiefConversationID(discCtx, paths.ChiefHome, a.resolveAgySummariesDBPath())
			cancel()
			if found != "" {
				activeConvID = found
				discovered = true
				if !*dryRun {
					_ = config.WriteFileAtomic(convFile, []byte(activeConvID+"\n"), config.FilePerm)
				}
			}
		}
	}

	argv := []string{
		*agyBin,
		"--model", strings.TrimSpace(*model),
		"--effort", strings.TrimSpace(*effort),
		"--settings", defaultChiefSettings,
	}
	if activeConvID != "" {
		argv = append(argv, "--conversation", activeConvID)
	} else if *continueLast {
		argv = append(argv, "--continue")
	}

	env := mergeEnv(os.Environ(), map[string]string{
		agyacp.IdleNudgeEnvKey: agyacp.IdleNudgeEnvValue,
		config.EnvHome:         paths.Home,
	})

	if *dryRun {
		return a.writeJSON(map[string]any{
			"cwd":             paths.ChiefHome,
			"argv":            argv,
			"conversation_id": activeConvID,
			"discovered":      discovered,
			"idle_nudge_env":  agyacp.IdleNudgeEnvKey + "=" + agyacp.IdleNudgeEnvValue,
		})
	}

	if *autostart {
		startCtx, cancel := context.WithTimeout(context.Background(), a.timeout())
		_, err := a.ensureDaemonRunning(startCtx)
		cancel()
		if err != nil {
			return err
		}
	}

	resolvedBin, err := exec.LookPath(*agyBin)
	if err != nil {
		return fmt.Errorf("resolve agy binary %q: %w", *agyBin, err)
	}
	argv[0] = resolvedBin

	if err := os.Chdir(paths.ChiefHome); err != nil {
		return fmt.Errorf("chdir to chief-home %s: %w", paths.ChiefHome, err)
	}

	fn := a.execFn
	if fn == nil {
		fn = defaultExec
	}
	return fn(resolvedBin, argv, env)
}

func (a *app) resolveAgySummariesDBPath() string {
	if p := strings.TrimSpace(a.agySummariesDB); p != "" {
		return p
	}
	if appDataDir := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); appDataDir != "" {
		if filepath.IsAbs(appDataDir) {
			return filepath.Join(appDataDir, "conversation_summaries.db")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".gemini", appDataDir, "conversation_summaries.db")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
}

// discoverChiefConversationID opens agy's conversation_summaries.db strictly
// read-only (file:<db>?mode=ro) and returns the most recent non-subagent
// conversation UUID whose workspace_uris matches chiefHome. Any missing DB or
// query error degrades silently to "".
func discoverChiefConversationID(ctx context.Context, chiefHome, dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	chiefHome = strings.TrimSpace(chiefHome)
	if dbPath == "" || chiefHome == "" {
		return ""
	}
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return ""
	}

	targetPaths := normalizedPathSet(chiefHome)
	if len(targetPaths) == 0 {
		return ""
	}

	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(dbPath),
	}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_pragma", "busy_timeout(1000)")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()

	baseName := filepath.Base(filepath.Clean(chiefHome))
	likeRaw := "%" + baseName + "%"
	likeEsc := "%" + url.PathEscape(baseName) + "%"

	rows, err := db.QueryContext(ctx, `
		SELECT conversation_id, workspace_uris
		FROM conversation_summaries
		WHERE parent_conversation_id = ''
		  AND (workspace_uris LIKE ? OR workspace_uris LIKE ?)
		ORDER BY CASE WHEN step_count > 0 THEN 0 ELSE 1 END,
		         last_modified_time DESC,
		         last_user_input_time DESC`,
		likeRaw, likeEsc)
	if err != nil {
		return ""
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var cid, urisJSON string
		if err := rows.Scan(&cid, &urisJSON); err != nil {
			continue
		}
		cid = strings.ToLower(strings.TrimSpace(cid))
		if !guard.IsValidUUID(cid) {
			continue
		}
		if workspaceURIsMatch(urisJSON, targetPaths) {
			return cid
		}
	}
	return ""
}

func normalizedPathSet(p string) map[string]struct{} {
	res := make(map[string]struct{}, 2)
	if abs, err := filepath.Abs(p); err == nil {
		clean := filepath.Clean(abs)
		res[clean] = struct{}{}
		if eval, eErr := filepath.EvalSymlinks(clean); eErr == nil {
			res[filepath.Clean(eval)] = struct{}{}
		}
	}
	return res
}

func workspaceURIsMatch(urisJSON string, targetPaths map[string]struct{}) bool {
	var uris []string
	if err := json.Unmarshal([]byte(urisJSON), &uris); err != nil {
		return false
	}
	for _, raw := range uris {
		p := uriToLocalPath(raw)
		if p == "" {
			continue
		}
		for cand := range normalizedPathSet(p) {
			if _, ok := targetPaths[cand]; ok {
				return true
			}
		}
	}
	return false
}

func uriToLocalPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "file://") {
		u, err := url.Parse(s)
		if err != nil || u.Path == "" {
			return ""
		}
		return filepath.Clean(u.Path)
	}
	if filepath.IsAbs(s) {
		return filepath.Clean(s)
	}
	return ""
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	idx := make(map[string]int, len(base)+len(overrides))
	put := func(k, v string) {
		kv := k + "=" + v
		if pos, ok := idx[k]; ok {
			out[pos] = kv
			return
		}
		idx[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			put(k, v)
		}
	}
	for k, v := range overrides {
		put(k, v)
	}
	return out
}
