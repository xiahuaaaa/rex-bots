package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"rex-bots/internal/ipc"
	"rex-bots/internal/store"
)

// HistorySearch implements ipc.HistoryService.HistorySearch.
// Before querying FTS5 BM25, it incrementally indexes any newly appended bytes
// from strictly whitelisted transcript.jsonl files under chief-home and managed
// spaces/worktrees (NEVER scanning ~/.gemini/ or arbitrary host paths).
func (o *Orchestrator) HistorySearch(ctx context.Context, p ipc.HistorySearchParams) (*ipc.HistorySearchResult, error) {
	query := strings.TrimSpace(p.Query)
	if query == "" {
		return nil, fmt.Errorf("%w: query is required", store.ErrInvalidInput)
	}
	_, _ = o.IndexWhitelistedTranscripts(ctx)

	hits, err := o.store.SearchTranscript(ctx, query, p.SpaceID, p.Limit)
	if err != nil {
		return nil, err
	}
	return &ipc.HistorySearchResult{
		Query: query,
		Hits:  hits,
	}, nil
}

// whitelistedTranscriptRoots returns the strict root directories allowed for
// episodic transcript indexing: chief-home, spaces, and managed worktrees (plus
// any explicitly injected test roots inside Config.TranscriptRoots).
// Never includes ~/.gemini/ or user home directories.
func (o *Orchestrator) whitelistedTranscriptRoots() []string {
	var roots []string
	if o.paths != nil {
		for _, r := range []string{o.paths.ChiefHome, o.paths.SpacesDir, o.paths.Worktrees} {
			if strings.TrimSpace(r) != "" {
				roots = append(roots, filepath.Clean(r))
			}
		}
	}
	for _, r := range o.transcriptRoots {
		if strings.TrimSpace(r) != "" {
			roots = append(roots, filepath.Clean(r))
		}
	}
	return roots
}

// IndexWhitelistedTranscripts discovers and incrementally indexes transcript.jsonl
// files located strictly within whitelisted chief-home and managed dispatch
// directories. Returns total newly indexed turns.
func (o *Orchestrator) IndexWhitelistedTranscripts(ctx context.Context) (int, error) {
	roots := o.whitelistedTranscriptRoots()
	if len(roots) == 0 {
		return 0, nil
	}

	var sources []store.TranscriptSource
	seen := make(map[string]struct{})
	addSource := func(src store.TranscriptSource) {
		fp := strings.TrimSpace(src.FilePath)
		if fp == "" {
			return
		}
		abs, err := filepath.Abs(fp)
		if err != nil {
			return
		}
		abs = filepath.Clean(abs)
		if _, dup := seen[abs]; dup {
			return
		}
		if !store.IsWhitelistedTranscriptPath(abs, roots) {
			return
		}
		if info, sErr := os.Stat(abs); sErr != nil || info.IsDir() {
			return
		}
		seen[abs] = struct{}{}
		src.FilePath = abs
		sources = append(sources, src)
	}

	// 1. Chief transcript(s) strictly under chief-home.
	if o.paths != nil && strings.TrimSpace(o.paths.ChiefHome) != "" {
		o.collectTranscriptsUnder(o.paths.ChiefHome, 3, func(path string) {
			addSource(store.TranscriptSource{
				FilePath:   path,
				SourceKind: "chief",
			})
		})
	}

	// 2. Managed dispatch transcripts (worktree / space dispatch dirs).
	if disps, err := o.store.ListDispatches(ctx, store.ListDispatchesFilter{}); err == nil {
		spaceSlugByID := make(map[string]string)
		if sps, sErr := o.store.ListSpaces(ctx, store.ListSpacesFilter{}); sErr == nil {
			for _, sp := range sps {
				spaceSlugByID[sp.ID] = sp.Slug
			}
		}
		for _, d := range disps {
			if d.WorktreePath != "" {
				addSource(store.TranscriptSource{
					FilePath:   filepath.Join(d.WorktreePath, "transcript.jsonl"),
					SourceKind: "dispatch",
					SpaceID:    d.SpaceID,
					DispatchID: d.ID,
				})
				addSource(store.TranscriptSource{
					FilePath:   filepath.Join(d.WorktreePath, ".rex-bots", "transcript.jsonl"),
					SourceKind: "dispatch",
					SpaceID:    d.SpaceID,
					DispatchID: d.ID,
				})
			}
			if o.paths != nil {
				if slug := spaceSlugByID[d.SpaceID]; slug != "" {
					if spaceDir, sdErr := o.paths.SpaceDir(slug, d.SpaceID); sdErr == nil {
						addSource(store.TranscriptSource{
							FilePath:   filepath.Join(spaceDir, "dispatches", d.ID, "transcript.jsonl"),
							SourceKind: "dispatch",
							SpaceID:    d.SpaceID,
							DispatchID: d.ID,
						})
					}
				}
			}
		}
	}

	// 3. Space-level transcript.jsonl files strictly under paths.SpacesDir.
	if o.paths != nil && strings.TrimSpace(o.paths.SpacesDir) != "" {
		if sps, sErr := o.store.ListSpaces(ctx, store.ListSpacesFilter{}); sErr == nil {
			for _, sp := range sps {
				if spaceDir, sdErr := o.paths.SpaceDir(sp.Slug, sp.ID); sdErr == nil {
					o.collectTranscriptsUnder(spaceDir, 3, func(path string) {
						addSource(store.TranscriptSource{
							FilePath:   path,
							SourceKind: "dispatch",
							SpaceID:    sp.ID,
						})
					})
				}
			}
		}
	}

	// 4. Optional explicit roots (for tests / custom dispatch archive dirs).
	for _, root := range o.transcriptRoots {
		o.collectTranscriptsUnder(root, 3, func(path string) {
			addSource(store.TranscriptSource{
				FilePath:   path,
				SourceKind: "chief",
			})
		})
	}

	totalAdded := 0
	for _, src := range sources {
		stats, err := o.store.IndexTranscriptFile(ctx, src, roots)
		if err == nil {
			totalAdded += stats.AddedTurns
		}
	}
	return totalAdded, nil
}

func (o *Orchestrator) collectTranscriptsUnder(root string, maxDepth int, visit func(path string)) {
	root = strings.TrimSpace(root)
	if root == "" {
		return
	}
	cleanRoot := filepath.Clean(root)
	info, err := os.Stat(cleanRoot)
	if err != nil || !info.IsDir() {
		return
	}
	baseDepth := strings.Count(cleanRoot, string(filepath.Separator))
	_ = filepath.WalkDir(cleanRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == ".venv" {
				return filepath.SkipDir
			}
			if strings.Count(filepath.Clean(p), string(filepath.Separator))-baseDepth > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "transcript.jsonl" {
			visit(p)
		}
		return nil
	})
}
