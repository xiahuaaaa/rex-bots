package rexbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// LeafKind distinguishes `leaf review` vs `leaf plan`.
type LeafKind string

const (
	LeafKindReview LeafKind = "review"
	LeafKindPlan   LeafKind = "plan"
)

// LeafOutcome normalizes the verdict produced by `leaf review --wait` / `leaf plan --wait`.
type LeafOutcome string

const (
	LeafOutcomeApproved         LeafOutcome = "approved"
	LeafOutcomeChangesRequested LeafOutcome = "changes_requested"
	LeafOutcomeCommented        LeafOutcome = "commented"
	LeafOutcomeCanceled         LeafOutcome = "canceled"
)

// LeafVerdict holds the structured result returned from a blocking Leaf review/plan session.
type LeafVerdict struct {
	Kind      LeafKind
	Outcome   LeafOutcome
	Summary   string
	RawOutput string
	Comments  []string
	Target    string
	BaseRef   string
	ExitCode  int
	DryRun    bool
}

// LeafOptions optionally binds a Leaf invocation to a specific Rex block in the bots session.
type LeafOptions struct {
	ReplyToBlockID string
}

// OpenLeafReview runs `leaf review --wait` for worktreePath against baseRef
// (or `--branch` when baseRef is empty) and returns the parsed verdict.
func (b *Bridge) OpenLeafReview(ctx context.Context, worktreePath, baseRef string) (LeafVerdict, error) {
	return b.OpenLeafReviewWithOptions(ctx, worktreePath, baseRef, LeafOptions{})
}

// OpenLeafReviewWithOptions runs `leaf review --wait` with optional Rex block binding.
func (b *Bridge) OpenLeafReviewWithOptions(ctx context.Context, worktreePath, baseRef string, opts LeafOptions) (LeafVerdict, error) {
	wt := strings.TrimSpace(worktreePath)
	if wt == "" || containsControlRune(wt) {
		return LeafVerdict{}, errors.New("rexbridge: worktreePath is required for leaf review")
	}
	ref := strings.TrimSpace(baseRef)
	if ref != "" {
		if err := validateSafeArg("baseRef", ref); err != nil {
			return LeafVerdict{}, err
		}
	}

	args := []string{"review", "--wait"}
	if opts.ReplyToBlockID != "" {
		if err := validateSafeArg("replyToBlockID", opts.ReplyToBlockID); err != nil {
			return LeafVerdict{}, err
		}
		args = append(args, "--reply-to", opts.ReplyToBlockID)
	}
	if ref != "" {
		args = append(args, "--base", ref)
	} else {
		args = append(args, "--branch")
	}

	if b.cfg.DryRun {
		return LeafVerdict{
			Kind:    LeafKindReview,
			Outcome: LeafOutcomeApproved,
			Summary: "dry-run leaf review",
			Target:  wt,
			BaseRef: ref,
			DryRun:  true,
		}, nil
	}

	var env []string
	if opts.ReplyToBlockID != "" {
		env = append(env, "REX_BLOCK="+opts.ReplyToBlockID)
	}
	res, err := b.cfg.Runner.Run(ctx, CommandSpec{
		Name: b.cfg.LeafBinary,
		Args: args,
		Dir:  wt,
		Env:  env,
	})
	return ParseLeafVerdict(LeafKindReview, wt, ref, res, err)
}

// OpenLeafPlan runs `leaf plan --wait <planPath>` and returns the parsed verdict.
func (b *Bridge) OpenLeafPlan(ctx context.Context, planPath string) (LeafVerdict, error) {
	return b.OpenLeafPlanWithOptions(ctx, planPath, LeafOptions{})
}

// OpenLeafPlanWithOptions runs `leaf plan --wait` with optional Rex block binding.
func (b *Bridge) OpenLeafPlanWithOptions(ctx context.Context, planPath string, opts LeafOptions) (LeafVerdict, error) {
	pp := strings.TrimSpace(planPath)
	if pp == "" || containsControlRune(pp) {
		return LeafVerdict{}, errors.New("rexbridge: planPath is required for leaf plan")
	}
	if strings.HasPrefix(pp, "-") {
		return LeafVerdict{}, fmt.Errorf("rexbridge: planPath must not start with '-': %q", pp)
	}

	args := []string{"plan", "--wait"}
	if opts.ReplyToBlockID != "" {
		if err := validateSafeArg("replyToBlockID", opts.ReplyToBlockID); err != nil {
			return LeafVerdict{}, err
		}
		args = append(args, "--reply-to", opts.ReplyToBlockID)
	}
	args = append(args, pp)

	if b.cfg.DryRun {
		return LeafVerdict{
			Kind:    LeafKindPlan,
			Outcome: LeafOutcomeApproved,
			Summary: "dry-run leaf plan",
			Target:  pp,
			DryRun:  true,
		}, nil
	}

	var env []string
	if opts.ReplyToBlockID != "" {
		env = append(env, "REX_BLOCK="+opts.ReplyToBlockID)
	}
	res, err := b.cfg.Runner.Run(ctx, CommandSpec{
		Name: b.cfg.LeafBinary,
		Args: args,
		Dir:  filepath.Dir(pp),
		Env:  env,
	})
	return ParseLeafVerdict(LeafKindPlan, pp, "", res, err)
}

// ParseLeafVerdict normalizes stdout/stderr/exit status from `leaf review --wait`
// or `leaf plan --wait` into a structured LeafVerdict.
func ParseLeafVerdict(kind LeafKind, target, baseRef string, res CommandResult, runErr error) (LeafVerdict, error) {
	v := LeafVerdict{
		Kind:      kind,
		RawOutput: res.Stdout,
		Target:    target,
		BaseRef:   baseRef,
		ExitCode:  res.ExitCode,
	}

	trimmed := strings.TrimSpace(res.Stdout)
	if runErr != nil {
		// Distinguish context cancellation / launch failure from explicit user cancel.
		if res.ExitCode < 0 {
			return v, fmt.Errorf("rexbridge: leaf %s execution failed: %w", kind, runErr)
		}
		lowerErr := strings.ToLower(trimmed + "\n" + res.Stderr)
		if strings.Contains(lowerErr, "cancel") || strings.Contains(lowerErr, "abort") || trimmed == "" {
			v.Outcome = LeafOutcomeCanceled
			v.Summary = strings.TrimSpace(res.Stderr)
			return v, nil
		}
		return v, fmt.Errorf("rexbridge: leaf %s exited %d: %w (%s)", kind, res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	if trimmed == "" {
		v.Outcome = LeafOutcomeCanceled
		return v, nil
	}

	// Support structured JSON verdict output if returned by leaf or a test double.
	if strings.HasPrefix(trimmed, "{") {
		var js struct {
			Verdict  string   `json:"verdict"`
			Outcome  string   `json:"outcome"`
			Summary  string   `json:"summary"`
			Comments []string `json:"comments"`
		}
		if err := json.Unmarshal([]byte(trimmed), &js); err == nil {
			v.Outcome = classifyVerdictText(js.Verdict + " " + js.Outcome)
			v.Summary = strings.TrimSpace(js.Summary)
			v.Comments = js.Comments
			if v.Summary == "" {
				v.Summary = firstLineSummary(trimmed)
			}
			return v, nil
		}
	}

	v.Outcome = classifyVerdictText(trimmed)
	v.Summary = firstLineSummary(trimmed)
	v.Comments = extractBulletComments(trimmed)
	return v, nil
}

func classifyVerdictText(text string) LeafOutcome {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "changes_requested"),
		strings.Contains(lower, "changes requested"),
		strings.Contains(lower, "request changes"),
		strings.Contains(lower, "request_changes"),
		strings.Contains(lower, "rework"),
		strings.Contains(lower, "reject"):
		return LeafOutcomeChangesRequested
	case strings.Contains(lower, "approved"),
		strings.Contains(lower, "approve"),
		strings.Contains(lower, "lgtm"),
		strings.Contains(lower, "looks good"),
		strings.Contains(lower, "accept"):
		return LeafOutcomeApproved
	case strings.Contains(lower, "cancel"),
		strings.Contains(lower, "aborted"):
		return LeafOutcomeCanceled
	default:
		return LeafOutcomeCommented
	}
}

func firstLineSummary(s string) string {
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 240 {
				return truncateUTF8Bytes(line, 240)
			}
			return line
		}
	}
	return ""
}

func extractBulletComments(s string) []string {
	var comments []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			c := strings.TrimSpace(trimmed[2:])
			if c != "" {
				comments = append(comments, c)
			}
		}
	}
	return comments
}
