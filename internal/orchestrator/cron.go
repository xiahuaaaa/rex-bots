package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

// CronDispatchSpec is stored in cron_jobs.dispatch_spec_json.
type CronDispatchSpec struct {
	Title        string             `json:"title"`
	RepoPath     string             `json:"repo_path,omitempty"`
	Role         store.DispatchRole `json:"role,omitempty"`
	Model        string             `json:"model,omitempty"`
	ThoughtLevel store.ThoughtLevel `json:"thought_level,omitempty"`
	Mode         store.DispatchMode `json:"mode,omitempty"`
	NoReview     bool               `json:"no_review,omitempty"`
	Goal         string             `json:"goal"`
	DoneWhen     string             `json:"done_when"`
	DoneChecks   []store.DoneCheck  `json:"done_checks,omitempty"`
}

// --- ipc.CronService implementation on Orchestrator ---

func (o *Orchestrator) CronAdd(ctx context.Context, p ipc.CronAddParams) (*store.CronJob, error) {
	if strings.TrimSpace(p.ActiveHours) != "" {
		if _, _, err := ParseActiveHours(p.ActiveHours); err != nil {
			return nil, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
		}
	}
	if strings.TrimSpace(p.Timezone) != "" {
		if _, err := time.LoadLocation(strings.TrimSpace(p.Timezone)); err != nil {
			return nil, fmt.Errorf("%w: invalid timezone %q: %v", store.ErrInvalidInput, p.Timezone, err)
		}
	}
	next, err := ComputeNextSchedule(p.ScheduleExpr, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidInput, err)
	}
	return o.store.CreateCronJob(ctx, store.CreateCronJobParams{
		SpaceID:          p.SpaceID,
		Name:             p.Name,
		ScheduleExpr:     p.ScheduleExpr,
		PrecheckCmd:      p.PrecheckCmd,
		DispatchSpecJSON: p.DispatchSpecJSON,
		ActiveHours:      p.ActiveHours,
		Timezone:         p.Timezone,
		Enabled:          p.Enabled,
		NextRunAt:        next,
	})
}

func (o *Orchestrator) CronList(ctx context.Context, p ipc.CronListParams) (*ipc.CronListResult, error) {
	jobs, err := o.store.ListCronJobs(ctx, p.SpaceID)
	if err != nil {
		return nil, err
	}
	return &ipc.CronListResult{Jobs: jobs}, nil
}

func (o *Orchestrator) CronToggle(ctx context.Context, p ipc.CronToggleParams) (*store.CronJob, error) {
	return o.store.SetCronJobEnabled(ctx, p.IDOrName, p.Enabled)
}

func (o *Orchestrator) CronRunNow(ctx context.Context, p ipc.CronRunNowParams) (*ipc.CronRunNowResult, error) {
	job, err := o.store.GetCronJob(ctx, p.IDOrName)
	if err != nil {
		return nil, err
	}
	return o.executeCronJob(ctx, *job, time.Now().UTC())
}

// RunDueCronJobs evaluates all enabled due cron jobs.
// It enforces:
//  1. Sleep-drift guard: if now - job.NextRunAt > driftThreshold (e.g. after Mac
//     sleep wake), skip the stale backlog burst and advance next_run_at cleanly.
//  2. Active-hours window: if configured (e.g. "09:00-22:00" or midnight-crossing
//     "22:00-06:00" in an IANA timezone), skip outside active hours.
//  3. Low-quota circuit breaker & local precheck_cmd gating (0 LLM calls).
func (o *Orchestrator) RunDueCronJobs(ctx context.Context) int {
	return o.runDueCronJobsAt(ctx, time.Now().UTC())
}

func (o *Orchestrator) runDueCronJobsAt(ctx context.Context, now time.Time) int {
	now = now.UTC()
	due, err := o.store.ListDueCronJobs(ctx, now)
	if err != nil || len(due) == 0 {
		return 0
	}
	if qs := o.checkQuotaStatus(ctx); qs.Low {
		for _, job := range due {
			nextRun, nErr := ComputeNextSchedule(job.ScheduleExpr, now)
			if nErr != nil {
				nextRun = now.Add(time.Hour)
			}
			_, _ = o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "paused_low_quota")
		}
		return 0
	}
	driftThreshold := o.cronDriftThreshold
	if driftThreshold <= 0 {
		driftThreshold = DefaultCronDriftThreshold
	}
	triggered := 0
	for _, job := range due {
		nextRun, nErr := ComputeNextSchedule(job.ScheduleExpr, now)
		if nErr != nil {
			nextRun = now.Add(time.Hour)
		}
		if !job.NextRunAt.IsZero() && now.Sub(job.NextRunAt) > driftThreshold {
			_, _ = o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "skipped_sleep_drift")
			continue
		}
		if strings.TrimSpace(job.ActiveHours) != "" {
			inWindow, wErr := IsWithinActiveHours(now, job.ActiveHours, job.Timezone)
			if wErr != nil {
				_, _ = o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "error_invalid_active_hours")
				continue
			}
			if !inWindow {
				_, _ = o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "skipped_inactive_hours")
				continue
			}
		}
		res, err := o.executeCronJob(ctx, job, now)
		if err == nil && res != nil && res.Triggered {
			triggered++
		}
	}
	return triggered
}

func (o *Orchestrator) executeCronJob(ctx context.Context, job store.CronJob, now time.Time) (*ipc.CronRunNowResult, error) {
	nextRun, err := ComputeNextSchedule(job.ScheduleExpr, now)
	if err != nil {
		nextRun = now.Add(time.Hour)
	}

	// Gate: run precheck_cmd when configured. Non-zero exit skips dispatch with 0 LLM cost.
	var precheckOut string
	if strings.TrimSpace(job.PrecheckCmd) != "" {
		cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, "/bin/sh", "-c", job.PrecheckCmd)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if runErr := cmd.Run(); runErr != nil {
			updated, _ := o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "skipped_precheck")
			if updated == nil {
				updated = &job
			}
			return &ipc.CronRunNowResult{
				Job:         updated,
				Triggered:   false,
				PrecheckOut: strings.TrimSpace(out.String()),
				Reason:      "precheck exited non-zero; skipped with 0 LLM tokens",
			}, nil
		}
		precheckOut = strings.TrimSpace(out.String())
	}

	var spec CronDispatchSpec
	if err := json.Unmarshal([]byte(job.DispatchSpecJSON), &spec); err != nil {
		updated, _ := o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "invalid_spec")
		return &ipc.CronRunNowResult{Job: updated, Triggered: false, Reason: err.Error()}, err
	}
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = "cron: " + job.Name
	}
	goal := strings.TrimSpace(spec.Goal)
	if goal == "" {
		goal = "Execute scheduled job " + job.Name
	}
	if precheckOut != "" {
		goal += "\n\nPrecheck output:\n" + precheckOut
	}
	doneWhen := strings.TrimSpace(spec.DoneWhen)
	if doneWhen == "" {
		doneWhen = "Scheduled check complete"
	}
	role := spec.Role
	if role == "" {
		role = store.DispatchRoleReadonly
	}

	item, err := o.ItemCreate(ctx, ipc.ItemCreateParams{
		SpaceID: job.SpaceID,
		Title:   title,
		Summary: "Triggered by cron job " + job.Name,
	})
	if err != nil {
		updated, _ := o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "error_create_item")
		return &ipc.CronRunNowResult{Job: updated, Triggered: false, Reason: err.Error()}, err
	}

	disp, err := o.DispatchStart(ctx, ipc.DispatchStartParams{
		ItemID:       item.ID,
		RepoPath:     spec.RepoPath,
		Role:         role,
		Model:        spec.Model,
		ThoughtLevel: spec.ThoughtLevel,
		Mode:         spec.Mode,
		NoReview:     spec.NoReview,
		Goal:         goal,
		DoneWhen:     doneWhen,
		DoneChecks:   spec.DoneChecks,
	})
	if err != nil {
		updated, _ := o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "error_dispatch")
		return &ipc.CronRunNowResult{Job: updated, Triggered: false, Reason: err.Error()}, err
	}

	updated, _ := o.store.RecordCronJobRun(ctx, job.ID, now, nextRun, "dispatched:"+disp.ID)
	if updated == nil {
		updated = &job
	}
	return &ipc.CronRunNowResult{
		Job:         updated,
		Triggered:   true,
		PrecheckOut: precheckOut,
		DispatchID:  disp.ID,
		Reason:      "dispatched",
	}, nil
}

// ParseActiveHours parses an "HH:MM-HH:MM" active window (e.g. "09:00-22:00"
// or midnight-crossing "22:00-06:00") into start/end minutes since midnight.
func ParseActiveHours(spec string) (startMin, endMin int, err error) {
	spec = strings.TrimSpace(spec)
	parts := strings.Split(spec, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid active_hours %q (expected HH:MM-HH:MM)", spec)
	}
	startMin, err = parseHHMM(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid active_hours start %q: %w", parts[0], err)
	}
	endMin, err = parseHHMM(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid active_hours end %q: %w", parts[1], err)
	}
	return startMin, endMin, nil
}

func parseHHMM(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	hm := strings.Split(raw, ":")
	if len(hm) != 2 {
		return 0, fmt.Errorf("expected HH:MM")
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(hm[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(hm[1]))
	if err1 != nil || err2 != nil || m < 0 || m > 59 || h < 0 || h > 24 || (h == 24 && m != 0) {
		return 0, fmt.Errorf("out of range %q", raw)
	}
	return h*60 + m, nil
}

// IsWithinActiveHours reports whether now falls inside activeHours ("HH:MM-HH:MM")
// evaluated in the given IANA timezone (defaulting to UTC when empty).
// Midnight-crossing windows (e.g. "22:00-06:00") are supported natively.
func IsWithinActiveHours(now time.Time, activeHours, tzName string) (bool, error) {
	activeHours = strings.TrimSpace(activeHours)
	if activeHours == "" {
		return true, nil
	}
	startMin, endMin, err := ParseActiveHours(activeHours)
	if err != nil {
		return false, err
	}
	loc := time.UTC
	if tz := strings.TrimSpace(tzName); tz != "" {
		loaded, lErr := time.LoadLocation(tz)
		if lErr != nil {
			return false, fmt.Errorf("invalid timezone %q: %w", tz, lErr)
		}
		loc = loaded
	}
	local := now.In(loc)
	curMin := local.Hour()*60 + local.Minute()
	if startMin == endMin {
		// Full 24h window.
		return true, nil
	}
	if startMin < endMin {
		return curMin >= startMin && curMin < endMin, nil
	}
	// Midnight-crossing window, e.g. 22:00-06:00.
	return curMin >= startMin || curMin < endMin, nil
}

// ComputeNextSchedule calculates the next UTC run time for `@every <dur>`,
// `@hourly`, `@daily`, or a standard 5-field cron expression (`min hour dom mon dow`).
func ComputeNextSchedule(expr string, from time.Time) (time.Time, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return time.Time{}, fmt.Errorf("empty schedule expression")
	}
	base := from.UTC()
	lower := strings.ToLower(expr)

	switch {
	case strings.HasPrefix(lower, "@every "):
		durStr := strings.TrimSpace(expr[len("@every "):])
		d, err := time.ParseDuration(durStr)
		if err != nil || d <= 0 {
			return time.Time{}, fmt.Errorf("invalid @every duration %q", durStr)
		}
		return base.Add(d), nil
	case lower == "@hourly":
		return base.Truncate(time.Hour).Add(time.Hour), nil
	case lower == "@daily":
		next := time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		return next, nil
	}

	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return time.Time{}, fmt.Errorf("unsupported cron expression %q (expected @every <dur> or 5 fields)", expr)
	}
	minSet, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return time.Time{}, err
	}
	hourSet, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return time.Time{}, err
	}
	domSet, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return time.Time{}, err
	}
	monSet, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return time.Time{}, err
	}
	dowSet, err := parseCronField(fields[4], 0, 6)
	if err != nil {
		return time.Time{}, err
	}

	cand := base.Truncate(time.Minute).Add(time.Minute)
	limit := cand.AddDate(1, 0, 0)
	for cand.Before(limit) {
		if monSet[int(cand.Month())] && domSet[cand.Day()] && dowSet[int(cand.Weekday())] && hourSet[cand.Hour()] && minSet[cand.Minute()] {
			return cand, nil
		}
		cand = cand.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("cron expression %q has no trigger within 1 year", expr)
}

func parseCronField(field string, minVal, maxVal int) (map[int]bool, error) {
	out := make(map[int]bool)
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty cron token in %q", field)
		}
		step := 1
		if slash := strings.IndexByte(part, '/'); slash >= 0 {
			s, err := strconv.Atoi(part[slash+1:])
			if err != nil || s <= 0 {
				return nil, fmt.Errorf("invalid step in %q", part)
			}
			step = s
			part = part[:slash]
		}
		start, end := minVal, maxVal
		if part != "*" {
			if dash := strings.IndexByte(part, '-'); dash >= 0 {
				a, err1 := strconv.Atoi(part[:dash])
				b, err2 := strconv.Atoi(part[dash+1:])
				if err1 != nil || err2 != nil || a < minVal || b > maxVal || a > b {
					return nil, fmt.Errorf("invalid range %q", part)
				}
				start, end = a, b
			} else {
				v, err := strconv.Atoi(part)
				if err != nil || v < minVal || v > maxVal {
					return nil, fmt.Errorf("invalid value %q", part)
				}
				start, end = v, v
			}
		}
		for v := start; v <= end; v += step {
			out[v] = true
		}
	}
	return out, nil
}
