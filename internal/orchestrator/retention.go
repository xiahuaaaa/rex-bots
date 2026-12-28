package orchestrator

import (
	"context"
	"time"

	"rex-bots/internal/store"
)

const (
	// DefaultRetentionInterval controls how often the background loop triggers
	// a bounded, yielding storage retention sweep.
	DefaultRetentionInterval = 1 * time.Hour

	// DefaultProgressRetentionAge controls how long completed in-memory
	// progress timelines are retained before pruning.
	DefaultProgressRetentionAge = 24 * time.Hour
)

// RunStorageRetention executes a single-lane, time- and row-bounded storage
// retention sweep on SQLite (yielding to foreground writes, protecting all
// active Item/Dispatch IDs, and running PRAGMA incremental_vacuum) and prunes
// stale completed in-memory progress logs.
func (o *Orchestrator) RunStorageRetention(ctx context.Context) (store.RetentionReport, error) {
	now := time.Now().UTC()
	rep, err := o.store.RunRetentionSweep(ctx, o.retentionConfig, now)
	if err != nil {
		return rep, err
	}
	if !rep.SkippedOverlap && o.progress != nil {
		if protected, pErr := o.store.ListProtectedIDs(ctx); pErr == nil {
			o.progress.PruneStale(protected.Dispatches, DefaultProgressRetentionAge, now)
		}
	}
	return rep, nil
}
