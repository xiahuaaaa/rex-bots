package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

// inboxOption matches both store.ItemOption (`id`, `label`, `kind`) and
// agy permission option (`optionId`, `name`, `kind`) so rex-bots.lua can pick
// options cleanly regardless of source.
type inboxOption struct {
	ID       string `json:"id"`
	OptionID string `json:"optionId,omitempty"`
	Label    string `json:"label"`
	Kind     string `json:"kind,omitempty"`
}

// inboxItem is the snake_case JSON representation expected by `rex-bots.lua`
// (`rex.ui.pick` inbox) and human CLI callers.
type inboxItem struct {
	ID               string          `json:"id"`
	SpaceID          string          `json:"space_id"`
	SpaceSlug        string          `json:"space_slug,omitempty"`
	Title            string          `json:"title"`
	Status           string          `json:"status"`
	NeedsYouKind     string          `json:"needs_you_kind,omitempty"`
	Summary          string          `json:"summary"`
	Question         string          `json:"question,omitempty"`
	Options          []inboxOption   `json:"options,omitempty"`
	DetailPath       string          `json:"detail_path,omitempty"`
	ActiveDispatchID string          `json:"active_dispatch_id,omitempty"`
	PermissionID     string          `json:"permission_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	ToolTitle        string          `json:"tool_title,omitempty"`
	ReviewLocked     bool            `json:"review_locked"`
	SeenActed        bool            `json:"seen_acted"`
	SnoozedUntil     *time.Time      `json:"snoozed_until,omitempty"`
	Version          int64           `json:"version"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

type inboxOutput struct {
	Items        []inboxItem                `json:"items"`
	ActiveSlots  int                        `json:"active_slots"`
	MaxSlots     int                        `json:"max_slots"`
	TodayMetrics *store.DailyMetricsSummary `json:"today_metrics,omitempty"`
	GeneratedAt  time.Time                  `json:"generated_at"`
}

func (a *app) cmdInbox(args []string) error {
	fs := newFlagSet("inbox", a.stderr)
	spaceID := fs.String("space", "", "Filter by space ID")
	includeSnoozed := fs.Bool("include-snoozed", false, "Include items currently snoozed into the future")
	includeActed := fs.Bool("include-acted", false, "Include Needs You items already acted on (seen_acted=true)")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output compatible with rex.ui.pick")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	client, err := a.dialClientWithAutostart(ctx, *autostart)
	if err != nil {
		return err
	}
	defer client.Close()

	snap, err := client.SnapshotGet(ctx, ipc.SnapshotParams{SpaceID: strings.TrimSpace(*spaceID)})
	if err != nil {
		return err
	}

	spaceSlugByID := make(map[string]string, len(snap.Spaces))
	for _, sp := range snap.Spaces {
		spaceSlugByID[sp.ID] = sp.Slug
	}

	permByItem := make(map[string]store.PendingPermission)
	for _, perm := range snap.PendingPermissions {
		if perm.Status == store.PermissionStatusPending {
			if _, exists := permByItem[perm.ItemID]; !exists {
				permByItem[perm.ItemID] = perm
			}
		}
	}

	now := a.currentTime()
	items := make([]inboxItem, 0)
	for _, it := range snap.Items {
		if it.Status != store.ItemStatusNeedsYou {
			continue
		}
		if !*includeActed && it.SeenActed {
			continue
		}
		if !*includeSnoozed && it.SnoozedUntil != nil && it.SnoozedUntil.After(now) {
			continue
		}

		entry := inboxItem{
			ID:               it.ID,
			SpaceID:          it.SpaceID,
			SpaceSlug:        spaceSlugByID[it.SpaceID],
			Title:            it.Title,
			Status:           string(it.Status),
			NeedsYouKind:     string(it.NeedsYouKind),
			Summary:          it.Summary,
			Question:         it.Question,
			DetailPath:       it.DetailPath,
			ActiveDispatchID: it.ActiveDispatchID,
			ReviewLocked:     it.ReviewLocked,
			SeenActed:        it.SeenActed,
			SnoozedUntil:     it.SnoozedUntil,
			Version:          it.Version,
			UpdatedAt:        it.UpdatedAt,
		}

		for _, opt := range it.Options {
			entry.Options = append(entry.Options, inboxOption{
				ID:       opt.ID,
				OptionID: opt.ID,
				Label:    opt.Label,
				Kind:     opt.Kind,
			})
		}

		if perm, ok := permByItem[it.ID]; ok {
			entry.PermissionID = perm.ID
			entry.ToolName = perm.ToolName
			entry.ToolTitle = perm.ToolTitle
			if perm.DispatchID != "" && (entry.ActiveDispatchID == "" || it.NeedsYouKind == store.NeedsYouPermission) {
				entry.ActiveDispatchID = perm.DispatchID
			}
			if len(entry.Options) == 0 && strings.TrimSpace(perm.OptionsJSON) != "" {
				var pOpts []store.PermissionOption
				if json.Unmarshal([]byte(perm.OptionsJSON), &pOpts) == nil {
					for _, po := range pOpts {
						label := po.Name
						if label == "" {
							label = po.OptionID
						}
						entry.Options = append(entry.Options, inboxOption{
							ID:       po.OptionID,
							OptionID: po.OptionID,
							Label:    label,
							Kind:     po.Kind,
						})
					}
				}
			}
		}

		items = append(items, entry)
	}

	out := inboxOutput{
		Items:        items,
		ActiveSlots:  snap.ActiveSlots,
		MaxSlots:     snap.MaxSlots,
		TodayMetrics: snap.TodayMetrics,
		GeneratedAt:  snap.GeneratedAt,
	}

	if *asJSON {
		return a.writeJSON(out)
	}

	if len(items) == 0 {
		fmt.Fprintf(a.stdout, "Needs You queue is empty (Workers %d/%d).\n", out.ActiveSlots, out.MaxSlots)
		return nil
	}

	fmt.Fprintf(a.stdout, "NEEDS YOU (%d)  [Workers %d/%d]\n", len(items), out.ActiveSlots, out.MaxSlots)
	for _, it := range items {
		spaceLabel := it.SpaceSlug
		if spaceLabel == "" {
			spaceLabel = it.SpaceID
		}
		fmt.Fprintf(a.stdout, "- [%s] %s (%s)  id=%s", it.NeedsYouKind, it.Title, spaceLabel, it.ID)
		if it.ActiveDispatchID != "" {
			fmt.Fprintf(a.stdout, " dispatch=%s", it.ActiveDispatchID)
		}
		fmt.Fprintln(a.stdout)
		if it.ToolName != "" {
			fmt.Fprintf(a.stdout, "    tool: %s %s\n", it.ToolName, it.ToolTitle)
		}
		if it.Summary != "" {
			fmt.Fprintf(a.stdout, "    summary: %s\n", it.Summary)
		}
		if it.Question != "" {
			fmt.Fprintf(a.stdout, "    question: %s\n", it.Question)
		}
	}
	return nil
}

func (a *app) cmdDecide(args []string) error {
	fs := newFlagSet("decide", a.stderr)
	itemIDFlag := fs.String("item", "", "Item ID (can also be passed as positional arg)")
	permID := fs.String("permission", "", "Pending permission ID (optional)")
	actionFlag := fs.String("action", "", "Explicit action: approve|deny|select|reply|snooze|dismiss")
	optionID := fs.String("option", "", "Select a specific permission/decision optionId")
	approve := fs.Bool("approve", false, "Approve the pending item/permission")
	deny := fs.Bool("deny", false, "Deny/reject the pending item/permission")
	reply := fs.String("reply", "", "Reply text for question/review items")
	snooze := fs.String("snooze", "", "Snooze duration (e.g. 30m, 2h)")
	dismiss := fs.Bool("dismiss", false, "Dismiss the Needs You item")
	rememberRule := fs.Bool("remember-rule", false, "Persist normalized allow-similar rule when approving")
	ruleScope := fs.String("rule-scope", "space", "Scope for --remember-rule: space|dispatch")
	expectedVer := fs.Int64("expected-version", 0, "Optional optimistic lock version")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	itemID := strings.TrimSpace(*itemIDFlag)
	if itemID == "" && fs.NArg() > 0 {
		itemID = strings.TrimSpace(fs.Arg(0))
	}
	if itemID == "" {
		return errors.New("item ID is required (usage: rex-bots decide <item-id> --approve|--deny|--option <id>|--reply <text>|--snooze <dur>|--dismiss)")
	}

	action := strings.ToLower(strings.TrimSpace(*actionFlag))
	chosenOpt := strings.TrimSpace(*optionID)
	replyText := *reply
	snoozeRaw := strings.TrimSpace(*snooze)

	shorthandAction := ""
	actionCount := 0
	setShorthand := func(name string) {
		actionCount++
		shorthandAction = name
	}
	if *approve {
		setShorthand("approve")
	}
	if *deny {
		setShorthand("deny")
	}
	if chosenOpt != "" {
		setShorthand("select")
	}
	if strings.TrimSpace(replyText) != "" {
		setShorthand("reply")
	}
	if snoozeRaw != "" {
		setShorthand("snooze")
	}
	if *dismiss {
		setShorthand("dismiss")
	}
	if actionCount > 1 {
		return errors.New("specify only one decision mode (--approve, --deny, --option, --reply, --snooze, or --dismiss)")
	}
	if action != "" && shorthandAction != "" && action != shorthandAction {
		return fmt.Errorf("conflicting --action %q and --%s flag", action, shorthandAction)
	}
	if action == "" {
		action = shorthandAction
	}
	if action == "" {
		return errors.New("a decision action is required (--approve, --deny, --option, --reply, --snooze, --dismiss, or --action)")
	}

	var snoozeUntil *time.Time
	if action == "snooze" {
		if snoozeRaw == "" {
			snoozeRaw = "30m"
		}
		dur, err := time.ParseDuration(snoozeRaw)
		if err != nil || dur <= 0 {
			return fmt.Errorf("invalid --snooze duration %q", snoozeRaw)
		}
		t := a.currentTime().UTC().Add(dur)
		snoozeUntil = &t
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	client, err := a.dialClientWithAutostart(ctx, *autostart)
	if err != nil {
		return err
	}
	defer client.Close()

	res, err := client.ItemDecide(ctx, ipc.ItemDecideParams{
		ItemID:          itemID,
		PermissionID:    strings.TrimSpace(*permID),
		Action:          action,
		OptionID:        chosenOpt,
		ReplyText:       replyText,
		SnoozeUntil:     snoozeUntil,
		ExpectedVersion: *expectedVer,
		RememberRule:    *rememberRule,
		RuleScope:       strings.TrimSpace(*ruleScope),
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return a.writeJSON(res)
	}
	fmt.Fprintf(a.stdout, "Decided item %s (action=%s)\n", itemID, action)
	return nil
}

func (a *app) cmdStepIn(args []string) error {
	fs := newFlagSet("step-in", a.stderr)
	dispatchFlag := fs.String("dispatch", "", "Dispatch ID (can also be passed as positional arg)")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	dispatchID := strings.TrimSpace(*dispatchFlag)
	if dispatchID == "" && fs.NArg() > 0 {
		dispatchID = strings.TrimSpace(fs.Arg(0))
	}
	if dispatchID == "" {
		return errors.New("dispatch ID is required (usage: rex-bots step-in <dispatch-id>)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	client, err := a.dialClientWithAutostart(ctx, *autostart)
	if err != nil {
		return err
	}
	defer client.Close()

	res, err := client.DispatchStepIn(ctx, dispatchID)
	if err != nil {
		return err
	}

	if *asJSON {
		return a.writeJSON(res)
	}
	fmt.Fprintf(a.stdout, "Stepped in dispatch %s (conversation=%s, state=%s, worktree=%s)\n",
		res.DispatchID, res.ConversationID, res.State, res.WorktreePath)
	return nil
}

func (a *app) cmdHandBack(args []string) error {
	fs := newFlagSet("hand-back", a.stderr)
	dispatchFlag := fs.String("dispatch", "", "Dispatch ID (can also be passed as positional arg)")
	summary := fs.String("summary", "", "Optional hand-back note or summary")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	dispatchID := strings.TrimSpace(*dispatchFlag)
	if dispatchID == "" && fs.NArg() > 0 {
		dispatchID = strings.TrimSpace(fs.Arg(0))
	}
	if dispatchID == "" {
		return errors.New("dispatch ID is required (usage: rex-bots hand-back <dispatch-id>)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
	defer cancel()

	client, err := a.dialClientWithAutostart(ctx, *autostart)
	if err != nil {
		return err
	}
	defer client.Close()

	res, err := client.DispatchHandBack(ctx, ipc.DispatchHandBackParams{
		DispatchID: dispatchID,
		Summary:    *summary,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return a.writeJSON(res)
	}
	fmt.Fprintf(a.stdout, "Handed back dispatch %s\n", dispatchID)
	if res.DiffSummary != "" {
		fmt.Fprintf(a.stdout, "Diff summary: %s\n", res.DiffSummary)
	}
	return nil
}

func (a *app) cmdReview(args []string) error {
	fs := newFlagSet("review", a.stderr)
	dispatchFlag := fs.String("dispatch", "", "Dispatch ID (can also be passed as positional arg)")
	itemID := fs.String("item", "", "Item ID")
	mode := fs.String("mode", "", "Leaf mode: review or plan (defaults to plan if --path is set, else review)")
	planPath := fs.String("path", "", "Plan file path for leaf plan mode")
	baseRef := fs.String("base", "", "Base git ref for leaf review")
	autostart := a.registerAutostartFlag(fs)
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}

	dispatchID := strings.TrimSpace(*dispatchFlag)
	if dispatchID == "" && fs.NArg() > 0 {
		dispatchID = strings.TrimSpace(fs.Arg(0))
	}
	item := strings.TrimSpace(*itemID)
	if dispatchID == "" && item == "" && strings.TrimSpace(*planPath) == "" {
		return errors.New("dispatch ID, --item, or --path is required (usage: rex-bots review <dispatch-id>)")
	}

	m := strings.ToLower(strings.TrimSpace(*mode))
	if m == "" {
		if strings.TrimSpace(*planPath) != "" {
			m = "plan"
		} else {
			m = "review"
		}
	}

	// Leaf interactive review can wait on the user; allow generous timeout.
	timeout := a.timeout()
	if timeout < 5*time.Minute {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	client, err := a.dialClientWithAutostart(ctx, *autostart)
	if err != nil {
		return err
	}
	defer client.Close()

	res, err := client.DispatchOpenLeaf(ctx, ipc.DispatchOpenLeafParams{
		DispatchID: dispatchID,
		ItemID:     item,
		Mode:       m,
		Path:       strings.TrimSpace(*planPath),
		BaseRef:    strings.TrimSpace(*baseRef),
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return a.writeJSON(res)
	}
	fmt.Fprintf(a.stdout, "Leaf %s completed (verdict=%s, target=%s)\n", res.Mode, res.Verdict, res.TargetPath)
	if res.Comments != "" {
		fmt.Fprintf(a.stdout, "%s\n", res.Comments)
	}
	return nil
}
