package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"rex-bots/internal/orchestrator"
)

const defaultForceRefreshMinGap = 5 * time.Second

type usageRunnerFunc func(ctx context.Context) (string, error)

// QuotaDetail extends orchestrator.QuotaStatus with parsed ResetAt timestamp
// and staleness metadata so reset-aware watchdogs can trigger an active refresh
// as soon as a model quota window resets.
type QuotaDetail struct {
	RemainingPct int
	ResetsAt     time.Time
	Known        bool
	Stale        bool
	Low          bool
	InCooldown   bool
	CooldownEnd  time.Time
	Message      string
}

// agyUsageQuotaProvider queries `agy usage` asynchronously on a bounded cache
// interval and tracks 429 rate-limit cooldowns plus parsed quota reset times.
//
// CheckQuota is strictly non-blocking (<1ms): it returns the cached quota /
// cooldown state immediately and triggers at most one background refresh
// goroutine (singleflight) when the cache is cold or stale. Parse or CLI
// failures fail-open (Known=false, Low=false) so transient glitches never
// falsely freeze background automation.
type agyUsageQuotaProvider struct {
	agyBin          string
	lowThresholdPct int
	checkInterval   time.Duration
	defaultCooldown time.Duration
	forceMinGap     time.Duration
	runner          usageRunnerFunc
	now             func() time.Time

	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu               sync.Mutex
	closed           bool
	refreshing       bool
	cached           orchestrator.QuotaStatus
	cachedResetsAt   time.Time
	lastChecked      time.Time
	lastForceRefresh time.Time
	cooldownEnd      time.Time
}

type agyUsageQuotaConfig struct {
	ParentContext   context.Context
	AgyBin          string
	LowThresholdPct int
	CheckInterval   time.Duration
	DefaultCooldown time.Duration
	ForceMinGap     time.Duration
	Runner          usageRunnerFunc
	Now             func() time.Time
}

func newAgyUsageQuotaProvider(cfg agyUsageQuotaConfig) *agyUsageQuotaProvider {
	bin := strings.TrimSpace(cfg.AgyBin)
	if bin == "" {
		bin = "agy"
	}
	thresh := cfg.LowThresholdPct
	if thresh <= 0 {
		thresh = orchestrator.DefaultQuotaLowThresholdPct
	}
	interval := cfg.CheckInterval
	if interval <= 0 {
		interval = 120 * time.Second
	}
	cooldown := cfg.DefaultCooldown
	if cooldown <= 0 {
		cooldown = orchestrator.DefaultQuotaCooldown
	}
	forceGap := cfg.ForceMinGap
	if forceGap <= 0 {
		forceGap = defaultForceRefreshMinGap
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	parent := cfg.ParentContext
	if parent == nil {
		parent = context.Background()
	}
	baseCtx, cancel := context.WithCancel(parent)
	p := &agyUsageQuotaProvider{
		agyBin:          bin,
		lowThresholdPct: thresh,
		checkInterval:   interval,
		defaultCooldown: cooldown,
		forceMinGap:     forceGap,
		runner:          cfg.Runner,
		now:             nowFn,
		baseCtx:         baseCtx,
		cancel:          cancel,
	}
	if p.runner == nil {
		p.runner = p.runAgyUsage
	}
	return p
}

// Close cancels any in-flight background `agy usage` probe and waits for the
// goroutine to exit cleanly so zero goroutines or child processes leak.
func (p *agyUsageQuotaProvider) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}

func (p *agyUsageQuotaProvider) runAgyUsage(ctx context.Context) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, p.agyBin, "usage")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), err
	}
	return out.String(), nil
}

// RecordRateLimit enters or extends a 429 rate-limit cooldown window.
func (p *agyUsageQuotaProvider) RecordRateLimit(cooldown time.Duration) {
	if cooldown <= 0 {
		cooldown = p.defaultCooldown
	}
	now := p.now().UTC()
	end := now.Add(cooldown)
	p.mu.Lock()
	if end.After(p.cooldownEnd) {
		p.cooldownEnd = end
	}
	p.mu.Unlock()
}

// Refresh synchronously runs one quota probe, updates the cache, and returns
// the resulting QuotaStatus (respecting any active 429 cooldown). Intended for
// deterministic unit tests or explicit synchronous refresh callers.
func (p *agyUsageQuotaProvider) Refresh(ctx context.Context) orchestrator.QuotaStatus {
	raw, err := p.runner(ctx)
	fresh, resetsAt := p.decodeUsage(raw, err)

	p.mu.Lock()
	defer p.mu.Unlock()
	nowAfter := p.now().UTC()
	p.lastChecked = nowAfter
	p.cached = fresh
	p.cachedResetsAt = resetsAt
	return p.statusLocked(nowAfter)
}

// ForceRefresh actively refreshes quota with minimum-interval debounce protection
// (preventing thundering-herd probes around ResetsAt) and clears expired cooldowns
// when fresh quota recovers above threshold.
func (p *agyUsageQuotaProvider) ForceRefresh(ctx context.Context) orchestrator.QuotaStatus {
	now := p.now().UTC()

	p.mu.Lock()
	if p.closed {
		st := p.statusLocked(now)
		p.mu.Unlock()
		return st
	}
	if !p.lastForceRefresh.IsZero() && now.Sub(p.lastForceRefresh) < p.forceMinGap {
		st := p.statusLocked(now)
		p.mu.Unlock()
		return st
	}
	p.lastForceRefresh = now
	p.mu.Unlock()

	if ctx == nil {
		ctx = p.baseCtx
	}
	raw, err := p.runner(ctx)
	fresh, resetsAt := p.decodeUsage(raw, err)

	p.mu.Lock()
	defer p.mu.Unlock()
	nowAfter := p.now().UTC()
	if !p.closed {
		p.lastChecked = nowAfter
		p.cached = fresh
		p.cachedResetsAt = resetsAt
	}
	return p.statusLocked(nowAfter)
}

// Compile-time assertions that agyUsageQuotaProvider satisfies all orchestrator
// quota interfaces (non-blocking probe, force-refresh, and structured snapshot).
var (
	_ orchestrator.QuotaProvider         = (*agyUsageQuotaProvider)(nil)
	_ orchestrator.QuotaForceRefresher   = (*agyUsageQuotaProvider)(nil)
	_ orchestrator.QuotaSnapshotProvider = (*agyUsageQuotaProvider)(nil)
)

// CheckQuota is strictly non-blocking: it immediately returns the current
// cooldown or cached quota state (including ResetsAt and Stale) and, when the
// cache is cold or expired, spawns at most one background refresh goroutine.
func (p *agyUsageQuotaProvider) CheckQuota(_ context.Context) orchestrator.QuotaStatus {
	now := p.now().UTC()

	p.mu.Lock()
	st := p.statusLocked(now)
	stale := p.lastChecked.IsZero() || now.Sub(p.lastChecked) >= p.checkInterval
	st.Stale = stale
	if !p.closed && !p.refreshing && !st.InCooldown && stale {
		p.refreshing = true
		p.wg.Add(1)
		go p.refreshAsync()
	}
	p.mu.Unlock()
	return st
}

// QuotaSnapshot implements orchestrator.QuotaSnapshotProvider non-blockingly.
func (p *agyUsageQuotaProvider) QuotaSnapshot(ctx context.Context) orchestrator.QuotaSnapshot {
	return p.CheckQuota(ctx).Snapshot()
}

// CachedDetail returns the structured non-blocking QuotaDetail snapshot
// including parsed ResetsAt and Stale indicator.
func (p *agyUsageQuotaProvider) CachedDetail() QuotaDetail {
	now := p.now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.statusLocked(now)
	stale := p.lastChecked.IsZero() || now.Sub(p.lastChecked) >= p.checkInterval
	return QuotaDetail{
		RemainingPct: st.RemainingPct,
		ResetsAt:     p.cachedResetsAt,
		Known:        st.Known,
		Stale:        stale,
		Low:          st.Low,
		InCooldown:   st.InCooldown,
		CooldownEnd:  st.CooldownEnd,
		Message:      st.Message,
	}
}

// ResetsAt returns the parsed earliest reset timestamp for the limiting quota row
// (or zero time if unknown).
func (p *agyUsageQuotaProvider) ResetsAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cachedResetsAt
}

func (p *agyUsageQuotaProvider) refreshAsync() {
	defer p.wg.Done()
	defer func() {
		p.mu.Lock()
		p.refreshing = false
		p.mu.Unlock()
	}()

	if p.baseCtx.Err() != nil {
		return
	}
	raw, err := p.runner(p.baseCtx)
	if p.baseCtx.Err() != nil {
		return
	}
	fresh, resetsAt := p.decodeUsage(raw, err)

	p.mu.Lock()
	if !p.closed {
		p.lastChecked = p.now().UTC()
		p.cached = fresh
		p.cachedResetsAt = resetsAt
	}
	p.mu.Unlock()
}

func (p *agyUsageQuotaProvider) decodeUsage(raw string, err error) (orchestrator.QuotaStatus, time.Time) {
	if err != nil {
		// Fail-open on CLI / subprocess error.
		return orchestrator.QuotaStatus{}, time.Time{}
	}
	parsed, ok := parseAgyUsage(raw, p.now())
	if !ok {
		// Fail-open on unparseable output.
		return orchestrator.QuotaStatus{}, time.Time{}
	}
	st := orchestrator.QuotaStatus{
		Known:        true,
		Stale:        false,
		RemainingPct: parsed.RemainingPct,
		ResetsAt:     parsed.ResetsAt,
		Low:          parsed.RemainingPct < p.lowThresholdPct,
	}
	if st.Low {
		if !parsed.ResetsAt.IsZero() {
			st.Message = fmt.Sprintf("Quota %d%% (<%d%%, resets %s): background paused",
				parsed.RemainingPct, p.lowThresholdPct, parsed.ResetsAt.UTC().Format(time.RFC3339))
		} else {
			st.Message = fmt.Sprintf("Quota %d%% (<%d%%): background paused", parsed.RemainingPct, p.lowThresholdPct)
		}
	}
	return st, parsed.ResetsAt
}

func (p *agyUsageQuotaProvider) statusLocked(now time.Time) orchestrator.QuotaStatus {
	stale := p.lastChecked.IsZero() || now.Sub(p.lastChecked) >= p.checkInterval
	if now.Before(p.cooldownEnd) {
		rem := p.cooldownEnd.Sub(now).Round(time.Second)
		return orchestrator.QuotaStatus{
			Known:        p.cached.Known,
			Stale:        stale,
			Low:          true,
			RemainingPct: p.cached.RemainingPct,
			ResetsAt:     p.cachedResetsAt,
			InCooldown:   true,
			CooldownEnd:  p.cooldownEnd,
			Message:      fmt.Sprintf("Rate-limit cooldown (%s left): background paused", rem),
		}
	}
	st := p.cached
	st.Stale = stale
	st.ResetsAt = p.cachedResetsAt
	return st
}

var (
	ansiEscapeRe     = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	usageRemainingRe = regexp.MustCompile(`(?i)remaining\s+(\d{1,3})\s*%(.*)$`)
	usagePercentRe   = regexp.MustCompile(`(\d{1,3})\s*%(.*)$`)
	isoTimestampRe   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?\s*(?:Z|[+-]\d{2}:?\d{2})`)
	dateTimeZoneRe   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}\s+\d{2}:\d{2}(?::\d{2})?(?:\s+[A-Za-z]{2,5})?`)
	relativeResetRe  = regexp.MustCompile(`(?i)(?:in\s+|resets?\s+in\s+)((?:\d+\s*[dhms]\s*)+)`)
	relComponentRe   = regexp.MustCompile(`(?i)(\d+)\s*([dhms])`)
)

type parsedAgyUsage struct {
	RemainingPct int
	ResetsAt     time.Time
}

// parseAgyUsageMinRemainingPct preserves compatibility for callers that only need
// the minimum remaining percentage.
func parseAgyUsageMinRemainingPct(raw string) (int, bool) {
	parsed, ok := parseAgyUsage(raw, time.Now())
	if !ok {
		return 0, false
	}
	return parsed.RemainingPct, true
}

// parseAgyUsage parses `agy usage` output, returning the lowest remaining
// percentage across all reported quota rows and the corresponding reset time
// (preferring the earliest valid reset time among rows tied at the minimum).
//
// Example output:
//
//	Quota:
//	Gemini Models          Weekly Limit Remaining     40%   2026-12-29 11:24 CST
//	Gemini Models          Five Hour Limit Remaining  35%   2026-12-24 19:06 CST
//	Claude and GPT models  Weekly Limit Remaining     93%   2026-12-28 16:50 CST
//	Claude and GPT models  Five Hour Limit Remaining  100%
func parseAgyUsage(raw string, refNow time.Time) (parsedAgyUsage, bool) {
	cleaned := ansiEscapeRe.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")
	if refNow.IsZero() {
		refNow = time.Now()
	}

	minPct := 101
	var minReset time.Time
	found := false

	consider := func(pct int, tail string) {
		if pct < 0 || pct > 100 {
			return
		}
		rt := parseResetTimestamp(tail, refNow)
		if !found || pct < minPct {
			minPct = pct
			minReset = rt
			found = true
			return
		}
		if pct == minPct && !rt.IsZero() && (minReset.IsZero() || rt.Before(minReset)) {
			minReset = rt
		}
	}

	// Prefer lines explicitly mentioning "Remaining <N>%" so spinner/misc output
	// never pollutes quota parsing.
	for _, line := range strings.Split(cleaned, "\n") {
		if m := usageRemainingRe.FindStringSubmatch(line); len(m) == 3 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				consider(n, m[2])
			}
		}
	}
	if found {
		return parsedAgyUsage{RemainingPct: minPct, ResetsAt: minReset}, true
	}

	// Secondary fallback: if a "Quota:" section exists with generic "<N>%" lines.
	inQuotaSection := false
	for _, line := range strings.Split(cleaned, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trim), "quota:") {
			inQuotaSection = true
			continue
		}
		if !inQuotaSection || trim == "" {
			continue
		}
		if m := usagePercentRe.FindStringSubmatch(trim); len(m) == 3 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				consider(n, m[2])
			}
		}
	}
	if !found {
		return parsedAgyUsage{}, false
	}
	return parsedAgyUsage{RemainingPct: minPct, ResetsAt: minReset}, true
}

// knownTZOffsets maps common timezone abbreviations emitted by CLI quota output
// to fixed UTC offsets. Note: in Asia/Shanghai / China (or when local zone matches
// the abbreviation), we prefer the system local location if its abbreviation matches
// to avoid CST ambiguity (China +0800 vs US Central -0600).
var knownTZOffsets = map[string]int{
	"UTC":  0,
	"GMT":  0,
	"CST":  8 * 3600,
	"HKT":  8 * 3600,
	"SGT":  8 * 3600,
	"JST":  9 * 3600,
	"KST":  9 * 3600,
	"PST":  -8 * 3600,
	"PDT":  -7 * 3600,
	"MST":  -7 * 3600,
	"MDT":  -6 * 3600,
	"CDT":  -5 * 3600,
	"EST":  -5 * 3600,
	"EDT":  -4 * 3600,
	"CET":  1 * 3600,
	"CEST": 2 * 3600,
	"BST":  1 * 3600,
	"IST":  5*3600 + 1800,
}

// parseResetTimestamp extracts a reset timestamp from the trailing text after
// "<N>%" on a quota line. Supports RFC3339 / ISO8601, "YYYY-MM-DD HH:MM[:SS] [TZ]",
// and relative durations ("in 2h 30m"). Returns zero time if unknown/unparseable.
func parseResetTimestamp(tail string, refNow time.Time) time.Time {
	s := strings.TrimSpace(tail)
	if s == "" {
		return time.Time{}
	}

	// 1. ISO8601 / RFC3339 with explicit offset or Z (with or without space before offset).
	if iso := isoTimestampRe.FindString(s); iso != "" {
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05Z07:00",
			"2006-01-02 15:04Z07:00",
			"2006-01-02 15:04:05 -07:00",
			"2006-01-02 15:04 -07:00",
			"2006-01-02 15:04:05 -0700",
			"2006-01-02 15:04 -0700",
			"2006-01-02 15:04:05-0700",
			"2006-01-02 15:04-0700",
			"2006-01-02T15:04:05-0700",
			"2006-01-02T15:04-0700",
		}
		for _, layout := range layouts {
			if t, err := time.Parse(layout, iso); err == nil {
				return t.UTC()
			}
		}
	}

	// 2. "YYYY-MM-DD HH:MM[:SS] [TZ]" (e.g. "2026-12-24 19:06 CST" or "2026-12-24 19:06 UTC").
	if dt := dateTimeZoneRe.FindString(s); dt != "" {
		fields := strings.Fields(dt)
		if len(fields) == 2 {
			base := fields[0] + " " + fields[1]
			loc := refNow.Location()
			if loc == nil {
				loc = time.Local
			}
			for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
				if t, err := time.ParseInLocation(layout, base, loc); err == nil {
					return t.UTC()
				}
			}
		} else if len(fields) == 3 {
			base := fields[0] + " " + fields[1]
			tz := strings.ToUpper(fields[2])
			loc := resolveTimezoneLocation(tz, refNow)
			if loc != nil {
				for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
					if t, err := time.ParseInLocation(layout, base, loc); err == nil {
						return t.UTC()
					}
				}
			}
			// Fallback to Go's built-in MST parsing.
			for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04 MST"} {
				if t, err := time.Parse(layout, fields[0]+" "+fields[1]+" "+tz); err == nil {
					return t.UTC()
				}
			}
		}
	}

	// 3. Relative duration ("in 2h 15m", "resets in 45m").
	if m := relativeResetRe.FindStringSubmatch(s); len(m) == 2 {
		parts := relComponentRe.FindAllStringSubmatch(m[1], -1)
		var dur time.Duration
		for _, p := range parts {
			n, err := strconv.Atoi(p[1])
			if err != nil || n < 0 {
				continue
			}
			switch strings.ToLower(p[2]) {
			case "d":
				dur += time.Duration(n) * 24 * time.Hour
			case "h":
				dur += time.Duration(n) * time.Hour
			case "m":
				dur += time.Duration(n) * time.Minute
			case "s":
				dur += time.Duration(n) * time.Second
			}
		}
		if dur > 0 {
			return refNow.UTC().Add(dur)
		}
	}

	return time.Time{}
}

func resolveTimezoneLocation(tz string, refNow time.Time) *time.Location {
	// If local timezone matches the abbreviation (e.g., CST on a US Central vs China machine),
	// honor the machine's actual local zone offset first.
	localRef := refNow
	if localRef.IsZero() {
		localRef = time.Now()
	}
	localName, localOffset := localRef.In(time.Local).Zone()
	if strings.EqualFold(localName, tz) {
		return time.FixedZone(tz, localOffset)
	}
	if off, ok := knownTZOffsets[tz]; ok {
		return time.FixedZone(tz, off)
	}
	if loaded, err := time.LoadLocation(tz); err == nil {
		return loaded
	}
	return nil
}
