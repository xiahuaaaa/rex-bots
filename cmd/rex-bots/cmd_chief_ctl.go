package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

func (a *app) cmdChiefCtl(args []string) error {
	// Accept --autostart[=true|false] anywhere in chief-ctl arguments before subcommand routing.
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			filtered = append(filtered, args[i:]...)
			break
		}
		if arg == "--autostart" {
			a.autostart = true
			continue
		}
		if strings.HasPrefix(arg, "--autostart=") {
			v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(arg, "--autostart=")))
			a.autostart = (v == "1" || v == "true" || v == "yes")
			continue
		}
		filtered = append(filtered, arg)
	}
	args = filtered

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		a.printChiefCtlUsage(a.stdout)
		if len(args) == 0 {
			return errors.New("missing chief-ctl resource (space, state, item, dispatch)")
		}
		return nil
	}

	resource := args[0]
	rest := args[1:]

	switch resource {
	case "space":
		return a.cmdChiefCtlSpace(rest)
	case "state":
		return a.cmdChiefCtlState(rest)
	case "item":
		return a.cmdChiefCtlItem(rest)
	case "dispatch":
		return a.cmdChiefCtlDispatch(rest)
	default:
		return fmt.Errorf("unknown chief-ctl resource %q (expected space|state|item|dispatch)", resource)
	}
}

func (a *app) printChiefCtlUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: rex-bots chief-ctl <resource> <action> [flags] [--json]

Resources & Actions:
  space create | list | context-write
  state add | supersede | done | list
  item create | set-needs-you | close | list
  dispatch start | review | claim-verdict | rework | status | wait`)
}

// --- 1. space ---

func (a *app) cmdChiefCtlSpace(args []string) error {
	if len(args) == 0 {
		return errors.New("space action required: create|list|context-write")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "create":
		fs := newFlagSet("chief-ctl space create", a.stderr)
		slug := fs.String("slug", "", "Unique space slug")
		name := fs.String("name", "", "Human-readable space name")
		objective := fs.String("objective", "", "Space objective")
		var repos stringSliceFlag
		fs.Var(&repos, "repo", "Bound local git repository path (repeatable)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*slug) == "" || strings.TrimSpace(*name) == "" {
			return errors.New("--slug and --name are required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		sp, err := c.SpaceCreate(ctx, ipc.SpaceCreateParams{
			Slug:      strings.TrimSpace(*slug),
			Name:      strings.TrimSpace(*name),
			Objective: *objective,
			RepoPaths: repos,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(sp)
		}
		fmt.Fprintf(a.stdout, "Created space %s (%s) id=%s\n", sp.Slug, sp.Name, sp.ID)
		return nil

	case "list":
		fs := newFlagSet("chief-ctl space list", a.stderr)
		status := fs.String("status", "", "Filter status: active|archived")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.SpaceList(ctx, ipc.SpaceListParams{
			Status: store.SpaceStatus(strings.TrimSpace(*status)),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, sp := range res.Spaces {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\trev=%d\t%s\n", sp.ID, sp.Slug, sp.Status, sp.ContextRevision, sp.Name)
		}
		return nil

	case "context-write":
		fs := newFlagSet("chief-ctl space context-write", a.stderr)
		spaceID := fs.String("space", "", "Space ID")
		expectedRev := fs.Int64("expected-revision", 0, "Expected context_revision optimistic lock")
		filePath := fs.String("file", "", "Read context markdown from file path (or '-' for stdin)")
		content := fs.String("content", "", "Inline context markdown content")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*spaceID) == "" {
			return errors.New("--space is required")
		}
		if *expectedRev <= 0 {
			return errors.New("--expected-revision must be > 0")
		}

		sawContent := false
		sawFile := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "content" {
				sawContent = true
			}
			if f.Name == "file" {
				sawFile = true
			}
		})
		if !sawContent && !sawFile {
			return errors.New("either --file or --content is required")
		}
		if sawContent && sawFile {
			return errors.New("specify either --file or --content, not both")
		}

		body := *content
		if strings.TrimSpace(*filePath) != "" {
			var raw []byte
			var rErr error
			if *filePath == "-" {
				raw, rErr = io.ReadAll(a.stdin)
			} else {
				raw, rErr = os.ReadFile(*filePath)
			}
			if rErr != nil {
				return fmt.Errorf("read context file: %w", rErr)
			}
			body = string(raw)
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.SpaceContextWrite(ctx, ipc.SpaceContextWriteParams{
			SpaceID:          strings.TrimSpace(*spaceID),
			ExpectedRevision: *expectedRev,
			Content:          body,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		if res.Space != nil {
			fmt.Fprintf(a.stdout, "Updated space %s context (revision=%d)\n", res.Space.ID, res.Space.ContextRevision)
		}
		return nil

	default:
		return fmt.Errorf("unknown space action %q (expected create|list|context-write)", action)
	}
}

// --- 2. working_state ---

func (a *app) cmdChiefCtlState(args []string) error {
	if len(args) == 0 {
		return errors.New("state action required: add|supersede|done|list")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "add":
		fs := newFlagSet("chief-ctl state add", a.stderr)
		scope := fs.String("scope", store.GlobalScope, "Scope: global or space:<space_id>")
		kind := fs.String("kind", "", "Kind: correction|constraint|open_question|context_gap")
		content := fs.String("content", "", "Ledger entry content")
		author := fs.String("author", string(store.WorkingStateAuthorChief), "Author: chief|user|system")
		expires := fs.String("expires", "", "Optional expiration duration (e.g. 24h) or RFC3339 timestamp")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*kind) == "" || strings.TrimSpace(*content) == "" {
			return errors.New("--kind and --content are required")
		}
		expTime, err := parseOptionalTimeOrDuration(*expires, a.currentTime())
		if err != nil {
			return fmt.Errorf("invalid --expires: %w", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		entry, err := c.StateAdd(ctx, ipc.StateAddParams{
			Scope:     strings.TrimSpace(*scope),
			Kind:      store.WorkingStateKind(strings.TrimSpace(*kind)),
			Content:   *content,
			Author:    store.WorkingStateAuthor(strings.TrimSpace(*author)),
			ExpiresAt: expTime,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(entry)
		}
		fmt.Fprintf(a.stdout, "Added working_state %s (%s/%s)\n", entry.ID, entry.Scope, entry.Kind)
		return nil

	case "supersede":
		fs := newFlagSet("chief-ctl state supersede", a.stderr)
		oldID := fs.String("id", "", "Existing working_state ID to supersede")
		scope := fs.String("scope", "", "Optional replacement scope (defaults to old entry scope)")
		kind := fs.String("kind", "", "Replacement kind: correction|constraint|open_question|context_gap")
		content := fs.String("content", "", "Replacement content")
		author := fs.String("author", string(store.WorkingStateAuthorChief), "Author: chief|user|system")
		expires := fs.String("expires", "", "Optional expiration duration or RFC3339 timestamp")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*oldID) == "" || strings.TrimSpace(*kind) == "" || strings.TrimSpace(*content) == "" {
			return errors.New("--id, --kind, and --content are required")
		}
		expTime, err := parseOptionalTimeOrDuration(*expires, a.currentTime())
		if err != nil {
			return fmt.Errorf("invalid --expires: %w", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		entry, err := c.StateSupersede(ctx, ipc.StateSupersedeParams{
			OldID: strings.TrimSpace(*oldID),
			Replacement: ipc.StateAddParams{
				Scope:     strings.TrimSpace(*scope),
				Kind:      store.WorkingStateKind(strings.TrimSpace(*kind)),
				Content:   *content,
				Author:    store.WorkingStateAuthor(strings.TrimSpace(*author)),
				ExpiresAt: expTime,
			},
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(entry)
		}
		fmt.Fprintf(a.stdout, "Superseded %s with %s\n", *oldID, entry.ID)
		return nil

	case "done":
		fs := newFlagSet("chief-ctl state done", a.stderr)
		id := fs.String("id", "", "working_state ID to mark done")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		targetID := strings.TrimSpace(*id)
		if targetID == "" && fs.NArg() > 0 {
			targetID = strings.TrimSpace(fs.Arg(0))
		}
		if targetID == "" {
			return errors.New("--id is required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		if err := c.StateDone(ctx, targetID); err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(ipc.OKResult{OK: true})
		}
		fmt.Fprintf(a.stdout, "Marked working_state %s done\n", targetID)
		return nil

	case "list":
		fs := newFlagSet("chief-ctl state list", a.stderr)
		var scopes stringSliceFlag
		var statuses stringSliceFlag
		fs.Var(&scopes, "scope", "Filter scope (repeatable)")
		fs.Var(&statuses, "status", "Filter status: active|superseded|done (repeatable)")
		includeExpired := fs.Bool("include-expired", false, "Include expired entries")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}

		var stVals []store.WorkingStateStatus
		for _, s := range statuses {
			stVals = append(stVals, store.WorkingStateStatus(s))
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.StateList(ctx, ipc.StateListParams{
			Scopes:         scopes,
			Statuses:       stVals,
			IncludeExpired: *includeExpired,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, e := range res.Entries {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%s\n", e.ID, e.Scope, e.Kind, e.Status, e.Content)
		}
		return nil

	default:
		return fmt.Errorf("unknown state action %q (expected add|supersede|done|list)", action)
	}
}

// --- 3. item ---

func (a *app) cmdChiefCtlItem(args []string) error {
	if len(args) == 0 {
		return errors.New("item action required: create|set-needs-you|close|list")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "create":
		fs := newFlagSet("chief-ctl item create", a.stderr)
		spaceID := fs.String("space", "", "Space ID")
		title := fs.String("title", "", "Item title")
		summary := fs.String("summary", "", "Optional summary (<= 300 chars)")
		detailPath := fs.String("detail-path", "", "Optional full detail/plan file path")
		optionsJSON := fs.String("options-json", "", "Optional JSON array of {id,label,kind} options")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*spaceID) == "" || strings.TrimSpace(*title) == "" {
			return errors.New("--space and --title are required")
		}
		opts, err := parseItemOptionsJSON(*optionsJSON)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		it, err := c.ItemCreate(ctx, ipc.ItemCreateParams{
			SpaceID:    strings.TrimSpace(*spaceID),
			Title:      strings.TrimSpace(*title),
			Summary:    *summary,
			DetailPath: strings.TrimSpace(*detailPath),
			Options:    opts,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(it)
		}
		fmt.Fprintf(a.stdout, "Created item %s (%s) version=%d\n", it.ID, it.Title, it.Version)
		return nil

	case "set-needs-you":
		fs := newFlagSet("chief-ctl item set-needs-you", a.stderr)
		itemID := fs.String("item", "", "Item ID")
		expectedVer := fs.Int64("expected-version", 0, "Expected optimistic lock version")
		kind := fs.String("kind", "", "NeedsYou kind: permission|question|plan_review|code_review|triage_timeout")
		summary := fs.String("summary", "", "Concise summary (<= 300 chars)")
		question := fs.String("question", "", "Specific question or decision prompt")
		detailPath := fs.String("detail-path", "", "Optional detail/plan file path")
		optionsJSON := fs.String("options-json", "", "Optional JSON array of {id,label,kind} options")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*itemID) == "" {
			return errors.New("--item is required")
		}
		if *expectedVer <= 0 {
			return errors.New("--expected-version must be > 0")
		}
		if strings.TrimSpace(*kind) == "" {
			return errors.New("--kind is required")
		}
		opts, err := parseItemOptionsJSON(*optionsJSON)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		it, err := c.ItemSetNeedsYou(ctx, ipc.ItemSetNeedsYouParams{
			ItemID:          strings.TrimSpace(*itemID),
			ExpectedVersion: *expectedVer,
			Kind:            store.NeedsYouKind(strings.TrimSpace(*kind)),
			Summary:         *summary,
			Question:        *question,
			Options:         opts,
			DetailPath:      strings.TrimSpace(*detailPath),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(it)
		}
		fmt.Fprintf(a.stdout, "Item %s marked needs_you (%s) version=%d\n", it.ID, it.NeedsYouKind, it.Version)
		return nil

	case "close":
		fs := newFlagSet("chief-ctl item close", a.stderr)
		itemID := fs.String("item", "", "Item ID")
		expectedVer := fs.Int64("expected-version", 0, "Expected optimistic lock version")
		note := fs.String("note", "", "Optional close note")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*itemID) == "" {
			return errors.New("--item is required")
		}
		if *expectedVer <= 0 {
			return errors.New("--expected-version must be > 0")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		it, err := c.ItemClose(ctx, ipc.ItemCloseParams{
			ItemID:          strings.TrimSpace(*itemID),
			ExpectedVersion: *expectedVer,
			Note:            *note,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(it)
		}
		fmt.Fprintf(a.stdout, "Closed item %s (status=%s)\n", it.ID, it.Status)
		return nil

	case "list":
		fs := newFlagSet("chief-ctl item list", a.stderr)
		spaceID := fs.String("space", "", "Filter space ID")
		var statuses stringSliceFlag
		fs.Var(&statuses, "status", "Filter status (repeatable)")
		onlyUnacted := fs.Bool("only-unacted", false, "Only items with seen_acted=0")
		excludeSnoozed := fs.Bool("exclude-snoozed", false, "Exclude snoozed items")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}

		var stVals []store.ItemStatus
		for _, s := range statuses {
			stVals = append(stVals, store.ItemStatus(s))
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.ItemList(ctx, ipc.ItemListParams{
			SpaceID:        strings.TrimSpace(*spaceID),
			Statuses:       stVals,
			OnlyUnacted:    *onlyUnacted,
			ExcludeSnoozed: *excludeSnoozed,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, it := range res.Items {
			fmt.Fprintf(a.stdout, "%s\t%s\tv=%d\tlocked=%v\t%s\n", it.ID, it.Status, it.Version, it.ReviewLocked, it.Title)
		}
		return nil

	default:
		return fmt.Errorf("unknown item action %q (expected create|set-needs-you|close|list)", action)
	}
}

// --- 4-8. dispatch ---

func (a *app) cmdChiefCtlDispatch(args []string) error {
	if len(args) == 0 {
		return errors.New("dispatch action required: start|review|claim-verdict|rework|status|wait")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "start":
		fs := newFlagSet("chief-ctl dispatch start", a.stderr)
		itemID := fs.String("item", "", "Item ID")
		repo := fs.String("repo", "", "Local git repository path")
		role := fs.String("role", string(store.DispatchRoleWorker), "Role: worker|readonly")
		model := fs.String("model", "", "Base model ID (without thought suffix)")
		thought := fs.String("thought", "", "Thought level: low|medium|high|xhigh")
		mode := fs.String("mode", "", "Session mode: auto|accept-edits|default|plan")
		goal := fs.String("goal", "", "Task goal")
		doneWhen := fs.String("done-when", "", "Verifiable completion criteria")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*itemID) == "" || strings.TrimSpace(*goal) == "" || strings.TrimSpace(*doneWhen) == "" {
			return errors.New("--item, --goal, and --done-when are required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		d, err := c.DispatchStart(ctx, ipc.DispatchStartParams{
			ItemID:       strings.TrimSpace(*itemID),
			RepoPath:     strings.TrimSpace(*repo),
			Role:         store.DispatchRole(strings.TrimSpace(*role)),
			Model:        strings.TrimSpace(*model),
			ThoughtLevel: store.ThoughtLevel(strings.TrimSpace(*thought)),
			Mode:         store.DispatchMode(strings.TrimSpace(*mode)),
			Goal:         *goal,
			DoneWhen:     *doneWhen,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(d)
		}
		fmt.Fprintf(a.stdout, "Started dispatch %s (role=%s state=%s)\n", d.ID, d.Role, d.State)
		return nil

	case "review":
		fs := newFlagSet("chief-ctl dispatch review", a.stderr)
		ofID := fs.String("of", "", "Worker dispatch ID to independently review")
		model := fs.String("model", "", "Optional reviewer base model ID")
		thought := fs.String("thought", "", "Optional reviewer thought level")
		goal := fs.String("goal", "", "Optional review goal override")
		doneWhen := fs.String("done-when", "", "Optional review criteria override")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*ofID) == "" {
			return errors.New("--of <dispatch_id> is required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.DispatchReview(ctx, ipc.DispatchReviewParams{
			OfDispatchID: strings.TrimSpace(*ofID),
			Model:        strings.TrimSpace(*model),
			ThoughtLevel: store.ThoughtLevel(strings.TrimSpace(*thought)),
			Goal:         *goal,
			DoneWhen:     *doneWhen,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		if res.Dispatch != nil {
			fmt.Fprintf(a.stdout, "Started review dispatch %s of %s (review_locked=true)\n", res.Dispatch.ID, *ofID)
		}
		return nil

	case "claim-verdict":
		fs := newFlagSet("chief-ctl dispatch claim-verdict", a.stderr)
		reviewID := fs.String("review", "", "Reviewer dispatch ID")
		verdict := fs.String("verdict", "", "Optional verdict override: pass|rework|blocked")
		summary := fs.String("summary", "", "Optional final summary")
		reportPath := fs.String("report-path", "", "Optional final report path")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*reviewID) == "" {
			return errors.New("--review <dispatch_id> is required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.DispatchClaimVerdict(ctx, ipc.DispatchClaimVerdictParams{
			ReviewDispatchID: strings.TrimSpace(*reviewID),
			Verdict:          store.DispatchVerdict(strings.TrimSpace(*verdict)),
			FinalSummary:     *summary,
			FinalReportPath:  strings.TrimSpace(*reportPath),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		if res.Dispatch != nil {
			fmt.Fprintf(a.stdout, "Claimed verdict %q for review %s\n", res.Dispatch.Verdict, res.Dispatch.ID)
		}
		return nil

	case "rework":
		fs := newFlagSet("chief-ctl dispatch rework", a.stderr)
		dispatchID := fs.String("id", "", "Dispatch ID to send back for rework")
		feedback := fs.String("feedback", "", "Actionable rework feedback")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*dispatchID) == "" || strings.TrimSpace(*feedback) == "" {
			return errors.New("--id and --feedback are required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		d, err := c.DispatchRework(ctx, ipc.DispatchReworkParams{
			DispatchID: strings.TrimSpace(*dispatchID),
			Feedback:   *feedback,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(d)
		}
		fmt.Fprintf(a.stdout, "Requeued rework on dispatch %s (state=%s)\n", d.ID, d.State)
		return nil

	case "status":
		fs := newFlagSet("chief-ctl dispatch status", a.stderr)
		dispatchID := fs.String("id", "", "Optional dispatch ID")
		itemID := fs.String("item", "", "Optional item ID")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.DispatchStatus(ctx, ipc.DispatchStatusParams{
			DispatchID: strings.TrimSpace(*dispatchID),
			ItemID:     strings.TrimSpace(*itemID),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, d := range res.Dispatches {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%s\n", d.ID, d.ItemID, d.Role, d.State, d.FinalSummary)
		}
		return nil

	case "wait":
		fs := newFlagSet("chief-ctl dispatch wait", a.stderr)
		dispatchID := fs.String("id", "", "Optional dispatch ID")
		itemID := fs.String("item", "", "Optional item ID")
		timeoutStr := fs.String("timeout", "60s", "Maximum time to wait (e.g. 60s, 5m)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}

		waitDur, err := time.ParseDuration(strings.TrimSpace(*timeoutStr))
		if err != nil || waitDur <= 0 {
			return fmt.Errorf("invalid --timeout %q", *timeoutStr)
		}

		// Give RPC context a small buffer beyond the server-side wait timeout.
		ctx, cancel := context.WithTimeout(context.Background(), waitDur+5*time.Second)
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.DispatchWait(ctx, ipc.DispatchWaitParams{
			DispatchID: strings.TrimSpace(*dispatchID),
			ItemID:     strings.TrimSpace(*itemID),
			TimeoutMS:  waitDur.Milliseconds(),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, d := range res.Dispatches {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\n", d.ID, d.ItemID, d.Role, d.State)
		}
		return nil

	default:
		return fmt.Errorf("unknown dispatch action %q (expected start|review|claim-verdict|rework|status|wait)", action)
	}
}

func parseOptionalTimeOrDuration(raw string, now time.Time) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return nil, errors.New("duration must be positive")
		}
		t := now.UTC().Add(d)
		return &t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, err
	}
	u := t.UTC()
	return &u, nil
}

func parseItemOptionsJSON(raw string) ([]store.ItemOption, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	var opts []store.ItemOption
	if err := json.Unmarshal([]byte(s), &opts); err != nil {
		return nil, fmt.Errorf("invalid --options-json: %w", err)
	}
	return opts, nil
}
