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
			return errors.New("missing chief-ctl resource (space, state, item, dispatch, watch, policy, cron, inbox, history)")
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
	case "watch":
		return a.cmdChiefCtlWatch(rest)
	case "policy":
		return a.cmdChiefCtlPolicy(rest)
	case "cron":
		return a.cmdChiefCtlCron(rest)
	case "inbox":
		return a.cmdChiefCtlInbox(rest)
	case "history":
		return a.cmdChiefCtlHistory(rest)
	default:
		return fmt.Errorf("unknown chief-ctl resource %q (expected space|state|item|dispatch|watch|policy|cron|inbox|history)", resource)
	}
}

func (a *app) printChiefCtlUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: rex-bots chief-ctl <resource> <action> [flags] [--json]

Resources & Actions:
  space    create | list | context-write
  state    add | supersede | done | list
  item     create | set-needs-you | close | list | merge | pr
  dispatch start | review | claim-verdict | rework | status | wait
  watch    add | list | remove | poll
  policy   list | revoke | set-space
  cron     add | list | toggle | run
  inbox    list | ack | watermark | dead-letters | requeue
  history  search`)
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
		return errors.New("item action required: create|set-needs-you|close|list|merge|pr")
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

	case "merge":
		fs := newFlagSet("chief-ctl item merge", a.stderr)
		itemID := fs.String("item", "", "Item ID (or positional arg)")
		dispatchID := fs.String("dispatch", "", "Optional worker dispatch ID")
		strategy := fs.String("strategy", "ff_only", "Merge strategy (default: ff_only)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		targetItem := strings.TrimSpace(*itemID)
		if targetItem == "" && fs.NArg() > 0 {
			targetItem = strings.TrimSpace(fs.Arg(0))
		}
		if targetItem == "" {
			return errors.New("--item is required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.ItemMerge(ctx, ipc.ItemMergeParams{
			ItemID:     targetItem,
			DispatchID: strings.TrimSpace(*dispatchID),
			Strategy:   strings.TrimSpace(*strategy),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Merged item %s (%s -> %s, commit=%s, cleaned=%v)\n",
			targetItem, res.SourceBranch, res.TargetBranch, res.MergeCommit, res.CleanedUp)
		return nil

	case "pr":
		fs := newFlagSet("chief-ctl item pr", a.stderr)
		itemID := fs.String("item", "", "Item ID (or positional arg)")
		dispatchID := fs.String("dispatch", "", "Optional worker dispatch ID")
		title := fs.String("title", "", "Optional PR title")
		body := fs.String("body", "", "Optional PR body")
		base := fs.String("base", "", "Optional target base branch")
		draft := fs.Bool("draft", false, "Create PR as draft")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		targetItem := strings.TrimSpace(*itemID)
		if targetItem == "" && fs.NArg() > 0 {
			targetItem = strings.TrimSpace(fs.Arg(0))
		}
		if targetItem == "" {
			return errors.New("--item is required")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.ItemCreatePR(ctx, ipc.ItemCreatePRParams{
			ItemID:     targetItem,
			DispatchID: strings.TrimSpace(*dispatchID),
			Title:      *title,
			Body:       *body,
			Base:       strings.TrimSpace(*base),
			Draft:      *draft,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Created PR for item %s (branch=%s): %s\n", targetItem, res.Branch, res.PRURL)
		return nil

	default:
		return fmt.Errorf("unknown item action %q (expected create|set-needs-you|close|list|merge|pr)", action)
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
		harnessName := fs.String("harness", "", "Agent CLI harness: agy|claude|codex|gemini|opencode")
		model := fs.String("model", "", "Base model ID (without thought suffix)")
		thought := fs.String("thought", "", "Thought level: low|medium|high|xhigh")
		mode := fs.String("mode", "", "Session mode: auto|accept-edits|default|plan")
		workspace := fs.String("workspace", "", "Workspace strategy: auto|direct|worktree")
		directFlag := fs.Bool("direct", false, "Shorthand for --workspace direct (mutually exclusive with --worktree/--workspace)")
		worktreeFlag := fs.Bool("worktree", false, "Shorthand for --workspace worktree (mutually exclusive with --direct/--workspace)")
		userRequest := fs.String("user-request", "", "Original verbatim user request to fence into worker/reviewer prompts")
		noReview := fs.Bool("no-review", false, "Skip automatic independent code review after completion")
		goal := fs.String("goal", "", "Task goal")
		doneWhen := fs.String("done-when", "", "Verifiable completion criteria")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*itemID) == "" || strings.TrimSpace(*goal) == "" || strings.TrimSpace(*doneWhen) == "" {
			return errors.New("--item, --goal, and --done-when are required")
		}

		wsExplicit := strings.ToLower(strings.TrimSpace(*workspace))
		wsSources := 0
		if wsExplicit != "" {
			wsSources++
		}
		if *directFlag {
			wsSources++
		}
		if *worktreeFlag {
			wsSources++
		}
		if wsSources > 1 {
			return errors.New("--workspace, --direct, and --worktree are mutually exclusive")
		}
		wsMode := wsExplicit
		if *directFlag {
			wsMode = store.WorkspaceModeDirect
		} else if *worktreeFlag {
			wsMode = store.WorkspaceModeWorktree
		}
		if wsMode != "" && !store.ValidWorkspaceMode(wsMode) {
			return fmt.Errorf("invalid --workspace %q (expected auto|direct|worktree)", wsMode)
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		d, err := c.DispatchStart(ctx, ipc.DispatchStartParams{
			ItemID:          strings.TrimSpace(*itemID),
			RepoPath:        strings.TrimSpace(*repo),
			Role:            store.DispatchRole(strings.TrimSpace(*role)),
			Harness:         strings.TrimSpace(*harnessName),
			Model:           strings.TrimSpace(*model),
			ThoughtLevel:    store.ThoughtLevel(strings.TrimSpace(*thought)),
			Mode:            store.DispatchMode(strings.TrimSpace(*mode)),
			WorkspaceMode:   wsMode,
			VerbatimRequest: strings.TrimSpace(*userRequest),
			NoReview:        *noReview,
			Goal:            *goal,
			DoneWhen:        *doneWhen,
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

// --- 9. watch (P1 External Watches) ---

func (a *app) cmdChiefCtlWatch(args []string) error {
	if len(args) == 0 {
		return errors.New("watch action required: add|list|remove|poll")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "add":
		fs := newFlagSet("chief-ctl watch add", a.stderr)
		spaceID := fs.String("space", "", "Space ID")
		itemID := fs.String("item", "", "Optional linked Item ID")
		kind := fs.String("kind", "", "Watch kind: github_pr|stitch_loop")
		ref := fs.String("ref", "", "External reference (PR URL/owner/repo#num or loop task ID)")
		title := fs.String("title", "", "Optional display title")
		cfgJSON := fs.String("config-json", "", "Optional JSON adapter config")
		interval := fs.Int("interval", 0, "Optional poll interval in seconds")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*spaceID) == "" || strings.TrimSpace(*kind) == "" || strings.TrimSpace(*ref) == "" {
			return errors.New("--space, --kind, and --ref are required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		w, err := c.WatchAdd(ctx, ipc.WatchAddParams{
			SpaceID:         strings.TrimSpace(*spaceID),
			ItemID:          strings.TrimSpace(*itemID),
			Kind:            store.WatchKind(strings.TrimSpace(*kind)),
			ExternalRef:     strings.TrimSpace(*ref),
			Title:           strings.TrimSpace(*title),
			ConfigJSON:      strings.TrimSpace(*cfgJSON),
			PollIntervalSec: *interval,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(w)
		}
		fmt.Fprintf(a.stdout, "Added watch %s (%s %s)\n", w.ID, w.Kind, w.ExternalRef)
		return nil

	case "list":
		fs := newFlagSet("chief-ctl watch list", a.stderr)
		spaceID := fs.String("space", "", "Filter by space ID")
		kind := fs.String("kind", "", "Filter by kind: github_pr|stitch_loop")
		status := fs.String("status", "", "Filter by status: active|paused|done")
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

		res, err := c.WatchList(ctx, ipc.WatchListParams{
			SpaceID: strings.TrimSpace(*spaceID),
			Kind:    store.WatchKind(strings.TrimSpace(*kind)),
			Status:  store.WatchStatus(strings.TrimSpace(*status)),
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, w := range res.Watches {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%s\n", w.ID, w.Kind, w.Status, w.ExternalState, w.ExternalRef)
		}
		return nil

	case "remove":
		fs := newFlagSet("chief-ctl watch remove", a.stderr)
		id := fs.String("id", "", "Watch ID (or positional arg)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*id)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("--id is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		if err := c.WatchRemove(ctx, target); err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(ipc.OKResult{OK: true})
		}
		fmt.Fprintf(a.stdout, "Removed watch %s\n", target)
		return nil

	case "poll":
		fs := newFlagSet("chief-ctl watch poll", a.stderr)
		id := fs.String("id", "", "Optional watch ID (empty polls all active watches)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*id)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.WatchPoll(ctx, ipc.WatchPollParams{ID: target})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Polled %d watch(es) (%d changed)\n", res.Polled, res.Changed)
		return nil

	default:
		return fmt.Errorf("unknown watch action %q (expected add|list|remove|poll)", action)
	}
}

// --- 10. policy (P2 Space Policies & Permission Rules) ---

func (a *app) cmdChiefCtlPolicy(args []string) error {
	if len(args) == 0 {
		return errors.New("policy action required: list|revoke|set-space")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "list":
		fs := newFlagSet("chief-ctl policy list", a.stderr)
		scope := fs.String("scope", "", "Filter scope: space|dispatch|global")
		spaceID := fs.String("space", "", "Filter space ID")
		dispatchID := fs.String("dispatch", "", "Filter dispatch ID")
		includeRevoked := fs.Bool("include-revoked", false, "Include revoked rules")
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

		res, err := c.PolicyRuleList(ctx, ipc.PolicyRuleListParams{
			Scope:          store.RuleScope(strings.TrimSpace(*scope)),
			SpaceID:        strings.TrimSpace(*spaceID),
			DispatchID:     strings.TrimSpace(*dispatchID),
			IncludeRevoked: *includeRevoked,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, r := range res.Rules {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Scope, r.ToolClass, r.MatchKind, r.Pattern)
		}
		return nil

	case "revoke":
		fs := newFlagSet("chief-ctl policy revoke", a.stderr)
		id := fs.String("id", "", "Permission rule ID (or positional arg)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*id)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("--id is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		if err := c.PolicyRuleRevoke(ctx, target); err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(ipc.OKResult{OK: true})
		}
		fmt.Fprintf(a.stdout, "Revoked permission rule %s\n", target)
		return nil

	case "set-space":
		fs := newFlagSet("chief-ctl policy set-space", a.stderr)
		spaceID := fs.String("space", "", "Space ID (or positional arg)")
		policy := fs.String("policy", "", "Space permission policy: strict|standard|trusted")
		autoReview := fs.String("auto-review", "", "Optional default auto-review toggle: true|false")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		targetSpace := strings.TrimSpace(*spaceID)
		if targetSpace == "" && fs.NArg() > 0 {
			targetSpace = strings.TrimSpace(fs.Arg(0))
		}
		if targetSpace == "" {
			return errors.New("--space is required")
		}
		var autoReviewPtr *bool
		if ar := strings.ToLower(strings.TrimSpace(*autoReview)); ar != "" {
			switch ar {
			case "true", "1", "yes":
				v := true
				autoReviewPtr = &v
			case "false", "0", "no":
				v := false
				autoReviewPtr = &v
			default:
				return fmt.Errorf("invalid --auto-review %q (expected true|false)", *autoReview)
			}
		}
		if strings.TrimSpace(*policy) == "" && autoReviewPtr == nil {
			return errors.New("specify at least one of --policy or --auto-review")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		sp, err := c.SpaceSetPolicy(ctx, ipc.SpaceSetPolicyParams{
			SpaceID:           targetSpace,
			PermissionPolicy:  store.SpacePermissionPolicy(strings.TrimSpace(*policy)),
			AutoReviewDefault: autoReviewPtr,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(sp)
		}
		fmt.Fprintf(a.stdout, "Updated space %s policy=%s auto_review=%v\n", sp.ID, sp.PermissionPolicy, sp.AutoReviewDefault)
		return nil

	default:
		return fmt.Errorf("unknown policy action %q (expected list|revoke|set-space)", action)
	}
}

// --- 11. cron (P2/P3 Local Precheck-Gated Cron Jobs) ---

func (a *app) cmdChiefCtlCron(args []string) error {
	if len(args) == 0 {
		return errors.New("cron action required: add|list|toggle|run")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "add":
		fs := newFlagSet("chief-ctl cron add", a.stderr)
		spaceID := fs.String("space", "", "Space ID")
		name := fs.String("name", "", "Unique cron job name")
		schedule := fs.String("schedule", "", "Schedule expression (e.g. '@every 10m' or 5-field cron)")
		precheck := fs.String("precheck", "", "Optional local precheck shell command (non-zero skips LLM)")
		specJSON := fs.String("spec-json", "", "Dispatch spec JSON payload")
		disabled := fs.Bool("disabled", false, "Create job initially disabled")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		if strings.TrimSpace(*spaceID) == "" || strings.TrimSpace(*name) == "" || strings.TrimSpace(*schedule) == "" || strings.TrimSpace(*specJSON) == "" {
			return errors.New("--space, --name, --schedule, and --spec-json are required")
		}
		if !json.Valid([]byte(*specJSON)) {
			return errors.New("--spec-json must be valid JSON")
		}
		enabled := !*disabled
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		job, err := c.CronAdd(ctx, ipc.CronAddParams{
			SpaceID:          strings.TrimSpace(*spaceID),
			Name:             strings.TrimSpace(*name),
			ScheduleExpr:     strings.TrimSpace(*schedule),
			PrecheckCmd:      strings.TrimSpace(*precheck),
			DispatchSpecJSON: strings.TrimSpace(*specJSON),
			Enabled:          &enabled,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(job)
		}
		fmt.Fprintf(a.stdout, "Created cron job %s (%s) schedule=%q enabled=%v\n", job.ID, job.Name, job.ScheduleExpr, job.Enabled)
		return nil

	case "list":
		fs := newFlagSet("chief-ctl cron list", a.stderr)
		spaceID := fs.String("space", "", "Optional filter by space ID")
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

		res, err := c.CronList(ctx, ipc.CronListParams{SpaceID: strings.TrimSpace(*spaceID)})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, j := range res.Jobs {
			fmt.Fprintf(a.stdout, "%s\t%s\tenabled=%v\t%s\tlast=%s\n", j.ID, j.Name, j.Enabled, j.ScheduleExpr, j.LastStatus)
		}
		return nil

	case "toggle":
		fs := newFlagSet("chief-ctl cron toggle", a.stderr)
		idOrName := fs.String("id", "", "Cron job ID or name (or positional arg)")
		enable := fs.Bool("enable", false, "Enable cron job")
		disable := fs.Bool("disable", false, "Disable cron job")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*idOrName)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("--id (or positional ID/name) is required")
		}
		if *enable == *disable {
			return errors.New("specify exactly one of --enable or --disable")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		job, err := c.CronToggle(ctx, ipc.CronToggleParams{
			IDOrName: target,
			Enabled:  *enable,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(job)
		}
		fmt.Fprintf(a.stdout, "Cron job %s enabled=%v\n", job.Name, job.Enabled)
		return nil

	case "run":
		fs := newFlagSet("chief-ctl cron run", a.stderr)
		idOrName := fs.String("id", "", "Cron job ID or name (or positional arg)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*idOrName)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("--id (or positional ID/name) is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.CronRunNow(ctx, target)
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Cron %s triggered=%v dispatch=%s reason=%s\n", target, res.Triggered, res.DispatchID, res.Reason)
		return nil

	default:
		return fmt.Errorf("unknown cron action %q (expected add|list|toggle|run)", action)
	}
}

// --- 12. inbox (P0/Wave1 Lease-based Chief Event Stream) ---

func (a *app) cmdChiefCtlInbox(args []string) error {
	if len(args) == 0 {
		return errors.New("inbox action required: list|ack|watermark|dead-letters|requeue")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "list":
		fs := newFlagSet("chief-ctl inbox list", a.stderr)
		status := fs.String("status", "", "Filter status: pending|claimed|delivered|done|acked|expired|dead_letter")
		limit := fs.Int("limit", 50, "Maximum entries to return")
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

		res, err := c.ChiefInboxList(ctx, ipc.ChiefInboxListParams{
			Status: store.ChiefInboxStatus(strings.TrimSpace(*status)),
			Limit:  *limit,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		for _, e := range res.Entries {
			fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s\n", e.ID, e.Status, e.Kind, e.Summary)
		}
		return nil

	case "ack":
		fs := newFlagSet("chief-ctl inbox ack", a.stderr)
		id := fs.String("id", "", "Chief inbox entry ID (or positional arg)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*id)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("--id is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		if err := c.ChiefInboxAck(ctx, target); err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(ipc.OKResult{OK: true})
		}
		fmt.Fprintf(a.stdout, "Acked chief inbox entry %s\n", target)
		return nil

	case "watermark":
		fs := newFlagSet("chief-ctl inbox watermark", a.stderr)
		scope := fs.String("scope", "global", "Inbox scope to advance watermark (default: global)")
		upTo := fs.Int64("up-to", 0, "Advance stop_watermark_seq up to this seq (0 = current head)")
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

		res, err := c.ChiefInboxWatermark(ctx, ipc.ChiefInboxWatermarkParams{
			Scope:   strings.TrimSpace(*scope),
			UpToSeq: *upTo,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		fmt.Fprintf(a.stdout, "Advanced inbox watermark scope=%s seq=%d (expired=%d)\n",
			res.Scope, res.StopWatermarkSeq, res.ExpiredCount)
		return nil

	case "dead-letters":
		fs := newFlagSet("chief-ctl inbox dead-letters", a.stderr)
		limit := fs.Int("limit", 50, "Maximum dead-letter entries to return")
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

		res, err := c.ChiefInboxDeadLetters(ctx, ipc.ChiefInboxDeadLettersParams{
			Limit: *limit,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		if len(res.Entries) == 0 {
			fmt.Fprintln(a.stdout, "No dead-letter chief inbox entries.")
			return nil
		}
		for _, e := range res.Entries {
			fmt.Fprintf(a.stdout, "%s\tattempts=%d/%d\t%s\t%s\terr=%s\n",
				e.ID, e.Attempts, e.MaxAttempts, e.Kind, e.Summary, e.LastError)
		}
		return nil

	case "requeue":
		fs := newFlagSet("chief-ctl inbox requeue", a.stderr)
		id := fs.String("id", "", "Dead-letter or expired inbox entry ID (or positional arg)")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		target := strings.TrimSpace(*id)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("inbox entry ID is required (usage: rex-bots chief-ctl inbox requeue <id>)")
		}
		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		entry, err := c.ChiefInboxRequeue(ctx, target)
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(entry)
		}
		fmt.Fprintf(a.stdout, "Requeued inbox entry %s (status=%s attempts=%d)\n", entry.ID, entry.Status, entry.Attempts)
		return nil

	default:
		return fmt.Errorf("unknown inbox action %q (expected list|ack|watermark|dead-letters|requeue)", action)
	}
}

// --- 13. history (Episodic Transcript Archive Search) ---

func (a *app) cmdChiefCtlHistory(args []string) error {
	if len(args) == 0 {
		return errors.New("history action required: search")
	}
	action, rest := args[0], args[1:]
	switch action {
	case "search":
		fs := newFlagSet("chief-ctl history search", a.stderr)
		queryFlag := fs.String("query", "", "Search query (or positional argument)")
		spaceID := fs.String("space", "", "Optional filter by space ID")
		limit := fs.Int("limit", 10, "Maximum hits to return")
		asJSON := fs.Bool("json", false, "Emit JSON output")
		if err := parseFlagsInterspersed(fs, rest); err != nil {
			return err
		}
		query := strings.TrimSpace(*queryFlag)
		if query == "" && fs.NArg() > 0 {
			query = strings.TrimSpace(strings.Join(fs.Args(), " "))
		}
		if query == "" {
			return errors.New("search query is required (usage: rex-bots chief-ctl history search \"<query>\" [--space <id>] [--limit N] [--json])")
		}

		ctx, cancel := context.WithTimeout(context.Background(), a.timeout())
		defer cancel()
		c, err := a.dialClient(ctx)
		if err != nil {
			return err
		}
		defer c.Close()

		res, err := c.HistorySearch(ctx, ipc.HistorySearchParams{
			Query:   query,
			SpaceID: strings.TrimSpace(*spaceID),
			Limit:   *limit,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return a.writeJSON(res)
		}
		if len(res.Hits) == 0 {
			fmt.Fprintf(a.stdout, "No transcript matches for %q.\n", res.Query)
			return nil
		}
		for i, hit := range res.Hits {
			src := hit.Match.SourceKind
			if hit.Match.DispatchID != "" {
				src += " dispatch=" + hit.Match.DispatchID
			}
			if hit.Match.SpaceID != "" {
				src += " space=" + hit.Match.SpaceID
			}
			fmt.Fprintf(a.stdout, "[%d] score=%.4f (%s, turn=%d, file=%s)\n",
				i+1, hit.Score, src, hit.Match.TurnIndex, hit.Match.FilePath)
			turns := hit.Context
			if len(turns) == 0 {
				turns = []store.TranscriptTurn{hit.Match}
			}
			for _, t := range turns {
				marker := "  "
				if t.TurnIndex == hit.Match.TurnIndex {
					marker = ">>"
				}
				fmt.Fprintf(a.stdout, "  %s [t%d %s] %s\n", marker, t.TurnIndex, t.Role, strings.TrimSpace(t.Content))
			}
		}
		return nil

	default:
		return fmt.Errorf("unknown history action %q (expected search)", action)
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
