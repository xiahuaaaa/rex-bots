package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"rex-bots/internal/guard"
)

func (a *app) cmdGuardHook(args []string) int {
	fs := newFlagSet("guard-hook", a.stderr)
	role := fs.String("role", "", "Guard role: chief or worker")
	worktreeRoot := fs.String("worktree", "", "Worker worktree root directory")
	readOnly := fs.Bool("readonly", false, "Enforce read-only worker policy")
	chiefHome := fs.String("chief-home", "", "Chief isolated home directory")
	spacesDir := fs.String("spaces-dir", "", "Rex-bots spaces directory")
	rexHome := fs.String("home", "", "Rex-bots runtime home directory")
	var allowedHosts stringSliceFlag
	fs.Var(&allowedHosts, "allow-host", "Allowed external host for HTTP writes (repeatable)")

	emitFallback := func(decision guard.Decision, reason string) int {
		b, _ := json.Marshal(guard.HookOutput{Decision: decision, Reason: reason})
		_, _ = fmt.Fprintln(a.stdout, string(b))
		return 0
	}

	if err := parseFlagsInterspersed(fs, args); err != nil {
		return emitFallback(guard.DecisionForceAsk, "invalid guard-hook flags: "+err.Error())
	}

	// Best-effort resolve defaults from REX_BOTS_HOME when optional path flags are omitted.
	resolvedHome := strings.TrimSpace(*rexHome)
	resolvedChiefHome := strings.TrimSpace(*chiefHome)
	resolvedSpacesDir := strings.TrimSpace(*spacesDir)
	if resolvedHome == "" || resolvedChiefHome == "" || resolvedSpacesDir == "" {
		if paths, err := a.resolvePaths(); err == nil {
			if resolvedHome == "" {
				resolvedHome = paths.Home
			}
			if resolvedChiefHome == "" {
				resolvedChiefHome = paths.ChiefHome
			}
			if resolvedSpacesDir == "" {
				resolvedSpacesDir = paths.SpacesDir
			}
		}
	}

	r := strings.ToLower(strings.TrimSpace(*role))
	var eval func(guard.PreToolUseInput) guard.Verdict
	switch r {
	case "worker":
		cfg := guard.WorkerPolicyConfig{
			WorktreeRoot:         strings.TrimSpace(*worktreeRoot),
			ReadOnly:             *readOnly,
			RexBotsHome:          resolvedHome,
			AllowedExternalHosts: allowedHosts,
		}
		eval = func(in guard.PreToolUseInput) guard.Verdict {
			return guard.EvaluateWorker(in, cfg)
		}
	case "chief":
		cfg := guard.ChiefPolicyConfig{
			ChiefHome:   resolvedChiefHome,
			SpacesDir:   resolvedSpacesDir,
			RexBotsHome: resolvedHome,
		}
		eval = func(in guard.PreToolUseInput) guard.Verdict {
			return guard.EvaluateChief(in, cfg)
		}
	default:
		return emitFallback(guard.DecisionForceAsk, fmt.Sprintf("unknown guard-hook role %q", *role))
	}

	// RunPreToolUseHook always writes valid {"decision":...,"reason":...} JSON even on decode error.
	_ = guard.RunPreToolUseHook(a.stdin, a.stdout, eval)
	return 0
}
