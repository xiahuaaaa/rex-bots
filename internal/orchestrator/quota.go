package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultQuotaLowThresholdPct pauses background cron & non-urgent auto-review
	// when remaining quota falls strictly below this percentage (Bunny §5).
	DefaultQuotaLowThresholdPct = 20

	// DefaultQuotaCooldown is the default 429 / rate-limit cooldown duration.
	DefaultQuotaCooldown = 5 * time.Minute
)

// QuotaSnapshot is the structured quota reading emitted by QuotaProvider
// implementations (including reset timestamp and staleness indicators).
type QuotaSnapshot struct {
	RemainingPct int
	ResetsAt     time.Time
	Known        bool
	Stale        bool
}

// QuotaStatus summarizes current model quota / rate-limit state.
type QuotaStatus struct {
	// Known indicates RemainingPct came from a successful quota probe.
	// When Known is false and Low/InCooldown are false, checks fail-open so
	// transient parser/CLI errors never falsely pause background automation.
	Known        bool
	Stale        bool
	Low          bool
	RemainingPct int
	ResetsAt     time.Time
	InCooldown   bool
	CooldownEnd  time.Time
	Message      string
}

// Snapshot projects QuotaStatus into a structured QuotaSnapshot.
func (q QuotaStatus) Snapshot() QuotaSnapshot {
	return QuotaSnapshot{
		RemainingPct: q.RemainingPct,
		ResetsAt:     q.ResetsAt,
		Known:        q.Known,
		Stale:        q.Stale,
	}
}

// QuotaProvider supplies cached quota status and accepts 429 rate-limit signals.
// Implementations that also support proactive refresh (e.g. when now >= ResetsAt)
// can additionally implement QuotaForceRefresher.
type QuotaProvider interface {
	CheckQuota(ctx context.Context) QuotaStatus
	RecordRateLimit(cooldown time.Duration)
}

// QuotaForceRefresher is an optional extension of QuotaProvider invoked by the
// reset-aware watchdog once now >= ResetsAt to actively re-probe quota.
type QuotaForceRefresher interface {
	ForceRefresh(ctx context.Context) QuotaStatus
}

// QuotaSnapshotProvider is an optional extension returning QuotaSnapshot directly.
type QuotaSnapshotProvider interface {
	QuotaSnapshot(ctx context.Context) QuotaSnapshot
}

func (o *Orchestrator) checkQuotaStatus(ctx context.Context) QuotaStatus {
	if o.quotaProvider == nil {
		return QuotaStatus{}
	}
	st := o.quotaProvider.CheckQuota(ctx)
	if sp, ok := o.quotaProvider.(QuotaSnapshotProvider); ok && st.ResetsAt.IsZero() && !st.Known {
		snap := sp.QuotaSnapshot(ctx)
		if snap.Known {
			st.Known = snap.Known
			st.Stale = snap.Stale
			st.RemainingPct = snap.RemainingPct
			st.ResetsAt = snap.ResetsAt
		}
	}
	return o.normalizeQuotaStatus(st)
}

func (o *Orchestrator) normalizeQuotaStatus(st QuotaStatus) QuotaStatus {
	if st.InCooldown {
		st.Low = true
		if strings.TrimSpace(st.Message) == "" {
			if !st.CooldownEnd.IsZero() {
				rem := time.Until(st.CooldownEnd).Round(time.Second)
				if rem < 0 {
					rem = 0
				}
				st.Message = fmt.Sprintf("Rate-limit cooldown (%s left): background paused", rem)
			} else {
				st.Message = "Rate-limit cooldown: background paused"
			}
		}
		return st
	}
	if (st.Known && st.RemainingPct < o.quotaLowThresholdPct) ||
		(!st.Known && st.RemainingPct > 0 && st.RemainingPct < o.quotaLowThresholdPct) {
		st.Low = true
		if strings.TrimSpace(st.Message) == "" {
			if !st.ResetsAt.IsZero() {
				st.Message = fmt.Sprintf("Quota %d%% (<%d%%, resets %s): background paused",
					st.RemainingPct, o.quotaLowThresholdPct, st.ResetsAt.UTC().Format(time.RFC3339))
			} else {
				st.Message = fmt.Sprintf("Quota %d%% (<%d%%): background paused", st.RemainingPct, o.quotaLowThresholdPct)
			}
		}
		return st
	}
	if st.Low && strings.TrimSpace(st.Message) == "" {
		st.Message = "Low quota: background paused"
	}
	return st
}

// CheckQuotaWatchdog evaluates whether quota has reached ResetsAt (triggering
// ForceRefresh when supported) or recovered >= threshold, and automatically
// resumes all paused_low_quota auto-reviews and cron jobs.
// Returns the number of resumed tasks (auto-reviews + cron dispatches).
func (o *Orchestrator) CheckQuotaWatchdog(ctx context.Context) int {
	if o.quotaProvider == nil {
		return 0
	}
	now := time.Now().UTC()
	st := o.checkQuotaStatus(ctx)

	// Track latest known resets_at & low state so we detect reset boundary crossings.
	o.mu.Lock()
	if !st.ResetsAt.IsZero() {
		o.lastQuotaResetsAt = st.ResetsAt
	}
	trackedReset := o.lastQuotaResetsAt
	alreadyRefreshedForReset := !trackedReset.IsZero() && o.lastForcedResetAt.Equal(trackedReset)
	o.mu.Unlock()

	if !trackedReset.IsZero() && !now.Before(trackedReset) && !alreadyRefreshedForReset {
		o.mu.Lock()
		o.lastForcedResetAt = trackedReset
		o.mu.Unlock()
		if refresher, ok := o.quotaProvider.(QuotaForceRefresher); ok {
			st = o.normalizeQuotaStatus(refresher.ForceRefresh(ctx))
		} else {
			st = o.checkQuotaStatus(ctx)
		}
	}

	if st.Low {
		return 0
	}
	// Quota is healthy (>= threshold and not in cooldown): resume any paused background work!
	return o.resumePausedLowQuotaWork(ctx)
}

func (o *Orchestrator) resumePausedLowQuotaWork(ctx context.Context) int {
	resumed := 0

	// 1. Resume auto-reviews paused under low quota.
	o.mu.Lock()
	var pausedIDs []string
	for dispID := range o.pausedAutoReviews {
		pausedIDs = append(pausedIDs, dispID)
	}
	o.mu.Unlock()

	for _, dispID := range pausedIDs {
		disp, err := o.store.GetDispatch(ctx, dispID)
		if err != nil {
			o.clearPausedAutoReview(dispID)
			continue
		}
		// Skip if item already closed/canceled or a reviewer already exists.
		it, iErr := o.store.GetItem(ctx, disp.ItemID)
		if iErr != nil || it.Status.IsTerminal() || it.ReviewLocked {
			o.clearPausedAutoReview(dispID)
			continue
		}
		if o.spawnAutoReviewer(ctx, disp) {
			o.clearPausedAutoReview(dispID)
			resumed++
		}
	}

	// 2. Resume cron jobs whose last_status == "paused_low_quota".
	jobs, err := o.store.ListCronJobs(ctx, "")
	if err == nil {
		now := time.Now().UTC()
		for _, job := range jobs {
			if !job.Enabled || job.LastStatus != "paused_low_quota" {
				continue
			}
			res, rErr := o.executeCronJob(ctx, job, now)
			if rErr == nil && res != nil && res.Triggered {
				resumed++
			}
		}
	}
	return resumed
}

func (o *Orchestrator) markPausedAutoReview(dispatchID string) {
	if strings.TrimSpace(dispatchID) == "" {
		return
	}
	o.mu.Lock()
	o.pausedAutoReviews[dispatchID] = struct{}{}
	o.mu.Unlock()
}

func (o *Orchestrator) clearPausedAutoReview(dispatchID string) {
	o.mu.Lock()
	delete(o.pausedAutoReviews, dispatchID)
	o.mu.Unlock()
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"429",
		"rate limit",
		"rate_limit",
		"too many requests",
		"resource_exhausted",
		"resource exhausted",
		"quota exceeded",
		"quota exhausted",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
