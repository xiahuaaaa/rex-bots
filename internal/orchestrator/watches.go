package orchestrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

const DefaultStitchLoopBaseURL = "http://127.0.0.1:18791"

// WatchSnapshot is the normalized read-only observation returned by a WatchAdapter.
type WatchSnapshot struct {
	Title         string
	ExternalState string // running | needs_you | done | failed
	Summary       string
	Fingerprint   string
	Terminal      bool
}

// WatchAdapter observes one external read-only source (github_pr, stitch_loop, etc.).
type WatchAdapter interface {
	Kind() store.WatchKind
	Poll(ctx context.Context, w store.ExternalWatch) (WatchSnapshot, error)
}

// StitchLoopAdapter polls the local slxp HTTP daemon's read-only endpoints
// (/api/outbound/tasks & /api/approvals). Never hardcodes private domains;
// connection failure degrades gracefully without stalling the daemon.
type StitchLoopAdapter struct {
	BaseURL    string
	HTTPClient *http.Client
}

func (a *StitchLoopAdapter) Kind() store.WatchKind { return store.WatchKindStitchLoop }

func (a *StitchLoopAdapter) Poll(ctx context.Context, w store.ExternalWatch) (WatchSnapshot, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultStitchLoopBaseURL
	}
	client := a.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/outbound/tasks", nil)
	if err != nil {
		return WatchSnapshot{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return WatchSnapshot{}, fmt.Errorf("stitch_loop unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return WatchSnapshot{}, fmt.Errorf("stitch_loop /api/outbound/tasks returned HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Tasks []struct {
			LocalID        string `json:"localId"`
			RemoteTaskName string `json:"remoteTaskName"`
			Title          string `json:"title"`
			State          string `json:"state"`
			Mode           string `json:"mode"`
			PullRequests   []struct {
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"pullRequests"`
			UpdatedAt string `json:"updatedAt"`
		} `json:"tasks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return WatchSnapshot{}, fmt.Errorf("stitch_loop decode tasks: %w", err)
	}

	ref := strings.TrimSpace(w.ExternalRef)
	for _, t := range payload.Tasks {
		if t.LocalID != ref && t.RemoteTaskName != ref && !strings.HasSuffix(t.RemoteTaskName, "/"+ref) {
			continue
		}
		extState, terminal := mapStitchLoopState(t.State)
		summary := fmt.Sprintf("Loop %s (%s)", t.State, t.Mode)
		prURL := ""
		if len(t.PullRequests) > 0 && t.PullRequests[0].URL != "" {
			prURL = t.PullRequests[0].URL
			summary += " · PR: " + prURL
		}

		// Optional read-only check of /api/approvals to detect pending cloud approval gate.
		if extState == "running" {
			if pendingAppr := a.countPendingApprovals(ctx, client, baseURL); pendingAppr > 0 {
				extState = "needs_you"
				summary = fmt.Sprintf("Loop awaiting approval (%d pending)", pendingAppr)
			}
		}

		fp := fingerprintParts(t.State, extState, prURL, t.UpdatedAt)
		return WatchSnapshot{
			Title:         t.Title,
			ExternalState: extState,
			Summary:       summary,
			Fingerprint:   fp,
			Terminal:      terminal,
		}, nil
	}
	return WatchSnapshot{}, fmt.Errorf("%w: stitch_loop task %s not found", store.ErrNotFound, ref)
}

func (a *StitchLoopAdapter) countPendingApprovals(ctx context.Context, client *http.Client, baseURL string) int {
	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/approvals", nil)
	if err != nil {
		return 0
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var ap struct {
		PendingCount int `json:"pendingCount"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ap); err != nil {
		return 0
	}
	return ap.PendingCount
}

func mapStitchLoopState(raw string) (extState string, terminal bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "COMPLETED", "SUCCEEDED", "DONE":
		return "done", true
	case "FAILED", "ERROR", "CANCELED", "CANCELLED":
		return "failed", true
	case "AWAITING_USER_INPUT", "WAITING_FOR_INPUT", "NEEDS_INPUT", "BLOCKED":
		return "needs_you", false
	default:
		return "running", false
	}
}

// GitHubPRAdapter observes a GitHub PR via read-only `gh pr view --json`.
type GitHubPRAdapter struct {
	RunGH func(ctx context.Context, args []string) ([]byte, error)
}

func (a *GitHubPRAdapter) Kind() store.WatchKind { return store.WatchKindGitHubPR }

func (a *GitHubPRAdapter) Poll(ctx context.Context, w store.ExternalWatch) (WatchSnapshot, error) {
	ref := strings.TrimSpace(w.ExternalRef)
	if ref == "" {
		return WatchSnapshot{}, fmt.Errorf("%w: empty github_pr external_ref", store.ErrInvalidInput)
	}
	args := []string{"pr", "view", ref, "--json", "number,title,url,state,isDraft,mergeable,mergeStateStatus,reviewDecision,statusCheckRollup,updatedAt"}
	var cfg struct {
		Repo string `json:"repo"`
	}
	if w.ConfigJSON != "" {
		_ = json.Unmarshal([]byte(w.ConfigJSON), &cfg)
	}
	if strings.TrimSpace(cfg.Repo) != "" && !strings.HasPrefix(ref, "http") {
		args = append(args, "--repo", strings.TrimSpace(cfg.Repo))
	}

	var (
		out []byte
		err error
	)
	if a.RunGH != nil {
		out, err = a.RunGH(ctx, args)
	} else {
		cmdCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cmdCtx, "gh", args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			err = fmt.Errorf("gh pr view failed: %w (%s)", runErr, strings.TrimSpace(stderr.String()))
		} else {
			out = stdout.Bytes()
		}
	}
	if err != nil {
		return WatchSnapshot{}, err
	}

	var pr struct {
		Number            int    `json:"number"`
		Title             string `json:"title"`
		URL               string `json:"url"`
		State             string `json:"state"`
		IsDraft           bool   `json:"isDraft"`
		Mergeable         string `json:"mergeable"`
		MergeStateStatus  string `json:"mergeStateStatus"`
		ReviewDecision    string `json:"reviewDecision"`
		UpdatedAt         string `json:"updatedAt"`
		StatusCheckRollup []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return WatchSnapshot{}, fmt.Errorf("gh pr view decode: %w", err)
	}

	failedChecks := 0
	pendingChecks := 0
	for _, c := range pr.StatusCheckRollup {
		conc := strings.ToUpper(c.Conclusion)
		st := strings.ToUpper(c.Status)
		if conc == "FAILURE" || conc == "TIMED_OUT" || conc == "ACTION_REQUIRED" {
			failedChecks++
		} else if st != "COMPLETED" && conc == "" {
			pendingChecks++
		}
	}

	extState := "running"
	terminal := false
	stateUpper := strings.ToUpper(pr.State)
	reviewUpper := strings.ToUpper(pr.ReviewDecision)
	summary := fmt.Sprintf("PR #%d %s", pr.Number, stateUpper)

	switch {
	case stateUpper == "MERGED" || stateUpper == "CLOSED":
		extState = "done"
		terminal = true
	case failedChecks > 0:
		extState = "needs_you"
		summary += fmt.Sprintf(" · %d check(s) failed", failedChecks)
	case reviewUpper == "CHANGES_REQUESTED":
		extState = "needs_you"
		summary += " · changes requested"
	case reviewUpper == "APPROVED" && pendingChecks == 0 && !pr.IsDraft:
		extState = "needs_you"
		summary += " · approved & ready to merge"
	case pendingChecks > 0:
		summary += fmt.Sprintf(" · %d check(s) running", pendingChecks)
	}
	if pr.URL != "" {
		summary += " · " + pr.URL
	}

	fp := fingerprintParts(stateUpper, extState, reviewUpper, fmt.Sprintf("%d:%d", failedChecks, pendingChecks), pr.UpdatedAt)
	return WatchSnapshot{
		Title:         pr.Title,
		ExternalState: extState,
		Summary:       summary,
		Fingerprint:   fp,
		Terminal:      terminal,
	}, nil
}

func fingerprintParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// --- ipc.WatchService implementation on Orchestrator ---

func (o *Orchestrator) WatchAdd(ctx context.Context, p ipc.WatchAddParams) (*store.ExternalWatch, error) {
	w, err := o.store.CreateWatch(ctx, store.CreateWatchParams{
		SpaceID:         p.SpaceID,
		ItemID:          p.ItemID,
		Kind:            p.Kind,
		ExternalRef:     p.ExternalRef,
		Title:           p.Title,
		ConfigJSON:      p.ConfigJSON,
		PollIntervalSec: p.PollIntervalSec,
	})
	if err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventWatchUpdated, w)
	return w, nil
}

func (o *Orchestrator) WatchList(ctx context.Context, p ipc.WatchListParams) (*ipc.WatchListResult, error) {
	list, err := o.store.ListWatches(ctx, store.ListWatchesFilter{
		SpaceID: p.SpaceID,
		Kind:    p.Kind,
		Status:  p.Status,
	})
	if err != nil {
		return nil, err
	}
	return &ipc.WatchListResult{Watches: list}, nil
}

func (o *Orchestrator) WatchRemove(ctx context.Context, p ipc.WatchRemoveParams) (*ipc.OKResult, error) {
	if err := o.store.RemoveWatch(ctx, p.ID); err != nil {
		return nil, err
	}
	o.publishEvent(ipc.EventWatchUpdated, map[string]any{"removed_id": p.ID})
	return &ipc.OKResult{OK: true}, nil
}

func (o *Orchestrator) WatchPoll(ctx context.Context, p ipc.WatchPollParams) (*ipc.WatchPollResult, error) {
	var targets []store.ExternalWatch
	if strings.TrimSpace(p.ID) != "" {
		w, err := o.store.GetWatch(ctx, strings.TrimSpace(p.ID))
		if err != nil {
			return nil, err
		}
		targets = []store.ExternalWatch{*w}
	} else {
		list, err := o.store.ListWatches(ctx, store.ListWatchesFilter{Status: store.WatchStatusActive})
		if err != nil {
			return nil, err
		}
		targets = list
	}
	return o.pollWatchList(ctx, targets), nil
}

// PollDueWatches polls all active watches whose next_poll_at <= now.
func (o *Orchestrator) PollDueWatches(ctx context.Context) *ipc.WatchPollResult {
	due, err := o.store.ListDueWatches(ctx, time.Now().UTC())
	if err != nil || len(due) == 0 {
		return &ipc.WatchPollResult{}
	}
	return o.pollWatchList(ctx, due)
}

func (o *Orchestrator) pollWatchList(ctx context.Context, watches []store.ExternalWatch) *ipc.WatchPollResult {
	res := &ipc.WatchPollResult{}
	now := time.Now().UTC()

	for _, w := range watches {
		adapter := o.watchAdapters[w.Kind]
		if adapter == nil {
			continue
		}
		res.Polled++
		snap, err := adapter.Poll(ctx, w)
		nextPoll := now.Add(time.Duration(w.PollIntervalSec) * time.Second)
		if err != nil {
			// Graceful degradation: push next_poll_at forward without failing daemon or emitting noise.
			_, _ = o.store.UpdateWatchPoll(ctx, store.UpdateWatchPollParams{
				ID:              w.ID,
				LastSummary:     w.LastSummary,
				LastFingerprint: w.LastFingerprint,
				NextPollAt:      nextPoll,
				PolledAt:        now,
			})
			continue
		}

		changed := snap.Fingerprint != w.LastFingerprint || snap.ExternalState != w.ExternalState
		nextStatus := w.Status
		if snap.Terminal {
			nextStatus = store.WatchStatusDone
		}

		updated, uErr := o.store.UpdateWatchPoll(ctx, store.UpdateWatchPollParams{
			ID:              w.ID,
			Title:           snap.Title,
			Status:          nextStatus,
			ExternalState:   snap.ExternalState,
			LastSummary:     snap.Summary,
			LastFingerprint: snap.Fingerprint,
			NextPollAt:      nextPoll,
			PolledAt:        now,
		})
		if uErr != nil {
			continue
		}
		res.Watches = append(res.Watches, *updated)

		if changed {
			res.Changed++
			o.publishEvent(ipc.EventWatchUpdated, updated)
			// Only enqueue Chief inbox & attention on meaningful transitions (needs_you / done / failed).
			if snap.ExternalState == "needs_you" || snap.ExternalState == "done" || snap.ExternalState == "failed" {
				o.enqueueChiefInbox(ctx, store.EnqueueChiefInboxParams{
					DedupeKey: fmt.Sprintf("watch:%s:%s", updated.ID, updated.LastFingerprint),
					Kind:      "watch_" + snap.ExternalState,
					SpaceID:   updated.SpaceID,
					ItemID:    updated.ItemID,
					WatchID:   updated.ID,
					Summary:   fmt.Sprintf("[%s] %s: %s", updated.Kind, updated.Title, updated.LastSummary),
				})
			}
		}
	}
	return res
}
