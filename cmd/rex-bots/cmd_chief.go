package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"rex-bots/internal/config"
	"rex-bots/internal/harness/agyacp"
)

const (
	defaultChiefModel    = "gemini-4-neon"
	defaultChiefEffort   = "low"
	defaultChiefSettings = `{"showFeedbackSurvey":false}`
	chiefConvIDFileName  = ".conversation-id"
)

func defaultExec(argv0 string, argv []string, envv []string) error {
	return syscall.Exec(argv0, argv, envv)
}

func (a *app) cmdChief(args []string) error {
	fs := newFlagSet("chief", a.stderr)
	model := fs.String("model", defaultChiefModel, "Chief model ID")
	effort := fs.String("effort", defaultChiefEffort, "Chief reasoning effort (none|low|medium|high|xhigh|max)")
	convID := fs.String("conversation", "", "Resume or pin a specific Chief agy conversation UUID")
	continueLast := fs.Bool("continue", false, "Pass --continue when no pinned conversation UUID exists yet")
	agyBin := fs.String("agy", "agy", "Path to agy CLI executable")
	dryRun := fs.Bool("dry-run", false, "Prepare chief-home and print the resolved agy exec command without launching")
	autostart := a.registerAutostartFlag(fs)
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}

	if err := a.ensureRuntimeInitialized(context.Background(), paths); err != nil {
		return err
	}

	// Read or persist the pinned Chief conversation ID inside chief-home/.conversation-id.
	convFile := filepath.Join(paths.ChiefHome, chiefConvIDFileName)
	activeConvID := strings.TrimSpace(*convID)
	if activeConvID != "" {
		if err := config.WriteFileAtomic(convFile, []byte(activeConvID+"\n"), config.FilePerm); err != nil {
			return fmt.Errorf("persist chief conversation id: %w", err)
		}
	} else if raw, rErr := os.ReadFile(convFile); rErr == nil {
		activeConvID = strings.TrimSpace(string(raw))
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
