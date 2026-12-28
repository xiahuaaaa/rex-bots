package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"rex-bots/internal/harness"
	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

const (
	progressMaxEventsPerDispatch = 200
	progressMaxRetainedDispatches = 32
	progressDefaultQueryLimit    = 100
	progressAgentDetailMaxRunes  = 400
	progressAgentPublishInterval = 250 * time.Millisecond
)

type dispatchProgressLog struct {
	dispatchID      string
	nextSeq         int64
	stepCount       int
	seenToolCallIDs map[string]struct{}
	events          []ipc.DispatchProgressEvent
	lastAgentPub    time.Time
	lastTouched     time.Time
}

// progressTracker stores bounded per-dispatch progress timelines in memory,
// isolated under its own mutex so high-frequency ACP updates never contend
// with Orchestrator.mu.
type progressTracker struct {
	mu      sync.Mutex
	logs    map[string]*dispatchProgressLog
	order   []string // LRU order (oldest at index 0, newest at tail)
	maxLogs int
	maxEvs  int
}

func newProgressTracker(maxLogs, maxEvents int) *progressTracker {
	if maxLogs <= 0 {
		maxLogs = progressMaxRetainedDispatches
	}
	if maxEvents <= 0 {
		maxEvents = progressMaxEventsPerDispatch
	}
	return &progressTracker{
		logs:    make(map[string]*dispatchProgressLog),
		maxLogs: maxLogs,
		maxEvs:  maxEvents,
	}
}

func (pt *progressTracker) getOrCreateLocked(dispatchID string, now time.Time) *dispatchProgressLog {
	l, ok := pt.logs[dispatchID]
	if ok {
		l.lastTouched = now
		pt.touchOrderLocked(dispatchID)
		return l
	}
	l = &dispatchProgressLog{
		dispatchID:      dispatchID,
		seenToolCallIDs: make(map[string]struct{}),
		lastTouched:     now,
	}
	pt.logs[dispatchID] = l
	pt.order = append(pt.order, dispatchID)
	for len(pt.order) > pt.maxLogs {
		evictID := pt.order[0]
		pt.order = pt.order[1:]
		delete(pt.logs, evictID)
	}
	return l
}

func (pt *progressTracker) touchOrderLocked(dispatchID string) {
	n := len(pt.order)
	if n > 0 && pt.order[n-1] == dispatchID {
		return
	}
	for i, id := range pt.order {
		if id == dispatchID {
			copy(pt.order[i:], pt.order[i+1:])
			pt.order[n-1] = dispatchID
			return
		}
	}
	pt.order = append(pt.order, dispatchID)
}

func (pt *progressTracker) appendLocked(l *dispatchProgressLog, ev ipc.DispatchProgressEvent) ipc.DispatchProgressEvent {
	l.nextSeq++
	ev.Seq = l.nextSeq
	ev.DispatchID = l.dispatchID
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	l.events = append(l.events, ev)
	if len(l.events) > pt.maxEvs {
		excess := len(l.events) - pt.maxEvs
		copy(l.events, l.events[excess:])
		l.events = l.events[:pt.maxEvs]
	}
	return ev
}

// RecordState appends a lifecycle state transition event to the dispatch's ring buffer.
func (pt *progressTracker) RecordState(dispatchID, title, status, detail string) (ipc.DispatchProgressEvent, int) {
	if pt == nil || strings.TrimSpace(dispatchID) == "" {
		return ipc.DispatchProgressEvent{}, 0
	}
	now := time.Now().UTC()
	pt.mu.Lock()
	defer pt.mu.Unlock()
	l := pt.getOrCreateLocked(dispatchID, now)
	ev := pt.appendLocked(l, ipc.DispatchProgressEvent{
		Timestamp: now,
		Kind:      "state",
		Title:     strings.TrimSpace(title),
		Status:    normalizeProgressStatus(status),
		Detail:    store.TruncateRunes(strings.TrimSpace(detail), progressAgentDetailMaxRunes),
	})
	return ev, l.stepCount
}

// RecordToolUpdate records a normalized tool_call or tool_call_update event and
// returns the persisted progress event along with the updated step count.
func (pt *progressTracker) RecordToolUpdate(dispatchID, worktreeRoot, updateType string, tc *harness.ToolCallInfo) (ipc.DispatchProgressEvent, int) {
	if pt == nil || strings.TrimSpace(dispatchID) == "" {
		return ipc.DispatchProgressEvent{}, 0
	}
	now := time.Now().UTC()
	kind := "tool_call"
	if updateType == "tool_call_update" {
		kind = "tool_call_update"
	}

	var toolCallID, name, rawTitle, rawStatus string
	if tc != nil {
		toolCallID = strings.TrimSpace(tc.ToolCallID)
		name = strings.TrimSpace(tc.Name)
		rawTitle = strings.TrimSpace(tc.Title)
		rawStatus = strings.TrimSpace(tc.Status)
	}

	title := formatToolProgressTitle(name, rawTitle, worktreeRoot)
	status := normalizeProgressStatus(rawStatus)
	if status == "" && kind == "tool_call" {
		status = "in_progress"
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()
	l := pt.getOrCreateLocked(dispatchID, now)

	// Increment StepCount on every new distinct tool call (or on tool_call when no ID is given).
	if toolCallID != "" {
		if _, seen := l.seenToolCallIDs[toolCallID]; !seen {
			l.seenToolCallIDs[toolCallID] = struct{}{}
			l.stepCount++
		}
	} else if kind == "tool_call" {
		l.stepCount++
	}

	ev := pt.appendLocked(l, ipc.DispatchProgressEvent{
		Timestamp: now,
		Kind:      kind,
		Title:     title,
		Status:    status,
	})
	return ev, l.stepCount
}

// RecordAgentMessage coalesces consecutive streaming agent_message / agent_message_chunk
// deltas into the tail agent_message event (capped at ~400 runes) and indicates
// whether callers should publish a throttled IPC update now.
func (pt *progressTracker) RecordAgentMessage(dispatchID, delta string, now time.Time) (ev ipc.DispatchProgressEvent, stepCount int, shouldPublish bool) {
	if pt == nil || strings.TrimSpace(dispatchID) == "" || delta == "" {
		return ipc.DispatchProgressEvent{}, 0, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()
	l := pt.getOrCreateLocked(dispatchID, now)

	if n := len(l.events); n > 0 && l.events[n-1].Kind == "agent_message" {
		tail := &l.events[n-1]
		combined := tail.Detail + delta
		tail.Detail = capTailRunes(combined, progressAgentDetailMaxRunes)
		tail.Title = firstLineSummary(tail.Detail, 80)
		tail.Timestamp = now
		ev = *tail
	} else {
		detail := capTailRunes(delta, progressAgentDetailMaxRunes)
		ev = pt.appendLocked(l, ipc.DispatchProgressEvent{
			Timestamp: now,
			Kind:      "agent_message",
			Title:     firstLineSummary(detail, 80),
			Status:    "in_progress",
			Detail:    detail,
		})
	}

	if l.lastAgentPub.IsZero() || now.Sub(l.lastAgentPub) >= progressAgentPublishInterval || strings.Contains(delta, "\n") {
		l.lastAgentPub = now
		shouldPublish = true
	}
	return ev, l.stepCount, shouldPublish
}

// Snapshot returns up to limit most recent progress events for dispatchID plus StepCount.
func (pt *progressTracker) Snapshot(dispatchID string, limit int) ([]ipc.DispatchProgressEvent, int) {
	if pt == nil || strings.TrimSpace(dispatchID) == "" {
		return []ipc.DispatchProgressEvent{}, 0
	}
	if limit <= 0 {
		limit = progressDefaultQueryLimit
	}
	if limit > progressMaxEventsPerDispatch {
		limit = progressMaxEventsPerDispatch
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()
	l, ok := pt.logs[dispatchID]
	if !ok {
		return []ipc.DispatchProgressEvent{}, 0
	}
	total := len(l.events)
	start := 0
	if total > limit {
		start = total - limit
	}
	out := make([]ipc.DispatchProgressEvent, total-start)
	copy(out, l.events[start:])
	return out, l.stepCount
}

// PruneStale removes in-memory progress logs older than maxAge unless their
// dispatch ID is present in protectedDispatchIDs.
func (pt *progressTracker) PruneStale(protectedDispatchIDs map[string]struct{}, maxAge time.Duration, now time.Time) int {
	if pt == nil || maxAge <= 0 {
		return 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-maxAge)

	pt.mu.Lock()
	defer pt.mu.Unlock()

	pruned := 0
	kept := pt.order[:0]
	for _, id := range pt.order {
		l, ok := pt.logs[id]
		if !ok {
			continue
		}
		if _, protected := protectedDispatchIDs[id]; !protected && l.lastTouched.Before(cutoff) {
			delete(pt.logs, id)
			pruned++
			continue
		}
		kept = append(kept, id)
	}
	pt.order = kept
	return pruned
}

// DispatchProgress implements ipc.DashboardService.DispatchProgress.
func (o *Orchestrator) DispatchProgress(ctx context.Context, p ipc.DispatchProgressParams) (*ipc.DispatchProgressResult, error) {
	dispatchID := strings.TrimSpace(p.DispatchID)
	if dispatchID == "" {
		return nil, fmt.Errorf("%w: dispatch_id is required", store.ErrInvalidInput)
	}
	disp, err := o.store.GetDispatch(ctx, dispatchID)
	if err != nil {
		return nil, err
	}

	events, stepCount := o.progress.Snapshot(disp.ID, p.Limit)
	diffStat := worktreeDiffShortStat(ctx, effectiveWorkspaceRoot(disp))
	if diffStat == "" {
		diffStat = disp.DiffStat
	}

	return &ipc.DispatchProgressResult{
		Dispatch:  disp,
		StepCount: stepCount,
		DiffStat:  diffStat,
		Events:    events,
	}, nil
}

func worktreeDiffShortStat(ctx context.Context, wtPath string) string {
	wtPath = strings.TrimSpace(wtPath)
	if wtPath == "" {
		return ""
	}
	info, err := os.Stat(wtPath)
	if err != nil || !info.IsDir() {
		return ""
	}
	cmdCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", "-C", wtPath, "diff", "--shortstat")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// SanitizeToolTitle cleans verbose relative or worktree-prefixed paths inside a
// tool call title (for example, `../../../../../.gemini/antigravity-cli/mcp/slxp/loop_pull_diff.json`
// -> `loop_pull_diff.json`, or `<worktreeRoot>/internal/ipc/server.go` -> `internal/ipc/server.go`).
func SanitizeToolTitle(title, worktreeRoot string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	wtClean := ""
	if strings.TrimSpace(worktreeRoot) != "" {
		wtClean = filepath.ToSlash(filepath.Clean(worktreeRoot))
		if !strings.HasSuffix(wtClean, "/") {
			wtClean += "/"
		}
	}

	tokens := strings.Fields(title)
	if len(tokens) == 0 {
		return ""
	}
	for i, tok := range tokens {
		tokens[i] = cleanPathToken(tok, wtClean)
	}
	return strings.Join(tokens, " ")
}

func cleanPathToken(tok, wtPrefix string) string {
	// Peel surrounding quotes/punctuation that commonly wrap paths in tool titles.
	lead := ""
	trail := ""
	core := tok
	for len(core) > 0 && strings.ContainsRune("\"'`([", rune(core[0])) {
		lead += core[:1]
		core = core[1:]
	}
	for len(core) > 0 && strings.ContainsRune("\"'`),;:", rune(core[len(core)-1])) {
		trail = core[len(core)-1:] + trail
		core = core[:len(core)-1]
	}
	if core == "" {
		return tok
	}

	// Preserve URLs intact.
	if strings.Contains(core, "://") {
		return tok
	}

	// Strip optional leading key= prefix (e.g. path=../../../foo/bar.go).
	keyPrefix := ""
	if eq := strings.IndexByte(core, '='); eq > 0 && !strings.ContainsRune(core[:eq], '/') {
		keyPrefix = core[:eq+1]
		core = core[eq+1:]
	}

	norm := strings.ReplaceAll(core, "\\", "/")
	if !strings.ContainsRune(norm, '/') {
		return tok
	}

	// 1. Strip worktree absolute prefix -> worktree-relative path.
	if wtPrefix != "" && strings.HasPrefix(norm, wtPrefix) {
		rel := strings.TrimPrefix(norm, wtPrefix)
		if rel != "" {
			return lead + keyPrefix + rel + trail
		}
	}

	// 2. Strip repeated `../` parent-traversal prefixes; if deep or hidden-dir path, reduce to basename.
	if strings.HasPrefix(norm, "../") {
		stripped := norm
		upCount := 0
		for strings.HasPrefix(stripped, "../") {
			stripped = strings.TrimPrefix(stripped, "../")
			upCount++
		}
		stripped = strings.TrimLeft(stripped, "/")
		if stripped == "" {
			return tok
		}
		base := filepath.Base(stripped)
		if upCount >= 2 || strings.HasPrefix(stripped, ".") || strings.Count(stripped, "/") >= 3 {
			if base != "" && base != "." && base != "/" {
				return lead + keyPrefix + base + trail
			}
		}
		return lead + keyPrefix + stripped + trail
	}

	// 3. Long absolute paths outside worktree -> keep concise basename (preserving last two segments if helpful).
	if strings.HasPrefix(norm, "/") && strings.Count(norm, "/") >= 4 {
		base := filepath.Base(norm)
		if base != "" && base != "." && base != "/" {
			return lead + keyPrefix + base + trail
		}
	}

	return tok
}

func formatToolProgressTitle(name, rawTitle, worktreeRoot string) string {
	cleanTitle := SanitizeToolTitle(rawTitle, worktreeRoot)
	if cleanTitle == "" {
		return name
	}
	if name == "" {
		return cleanTitle
	}
	// Avoid redundant "read_file: read_file ..." when title already starts with tool name.
	if strings.HasPrefix(strings.ToLower(cleanTitle), strings.ToLower(name)) {
		return cleanTitle
	}
	return name + ": " + cleanTitle
}

func normalizeProgressStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pending", "in_progress", "running", "started", "working":
		return "in_progress"
	case "completed", "complete", "done", "ok", "success", "succeeded":
		return "completed"
	case "failed", "error", "errored", "canceled", "cancelled", "denied":
		return "failed"
	default:
		return ""
	}
}

func capTailRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes == 1 {
		return "…"
	}
	return "…" + string(runes[len(runes)-(maxRunes-1):])
}

func firstLineSummary(s string, maxRunes int) string {
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return store.TruncateRunes(trimmed, maxRunes)
		}
	}
	return ""
}
