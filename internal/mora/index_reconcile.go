package mora

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pyranthus-hq/mora/internal/leasefile"
	"github.com/pyranthus-hq/mora/internal/operation"
)

// authoredReconcileLockPath is a short-lived, cross-process election for the
// expensive whole-projection catch-up following an authored write. The vault and
// pending-op ledger remain authoritative: losing the election is deliberately a
// success-with-pending, never a claim that the index is fresh.
func authoredReconcileLockPath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "index", "authored-reconcile.lock")
}

// authoredReconcileTTL must outlast a live owner's whole run (up to three full
// rebuilds, each 30-75s on a ~12k-file vault); a dead owner is reaped at once by
// PID instead of waiting this out.
const authoredReconcileTTL = 10 * time.Minute

// authoredReconcilesInFlight lets a short-lived process (an MCP server whose
// session just closed stdin) wait for its background reconcile instead of
// exiting mid-rebuild and leaving a stalled receipt behind.
var authoredReconcilesInFlight sync.WaitGroup

// waitForAuthoredReconciles waits up to limit for in-flight reconciles and
// reports whether they all finished.
func waitForAuthoredReconciles(limit time.Duration) bool {
	done := make(chan struct{})
	go func() { authoredReconcilesInFlight.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

// defaultAuthoredReconcileScheduler resolves the reconciler from the config:
// configs resolved under a context that pinned an override (tests keeping the
// async worker inert) use it; everything else uses the production launcher.
// The runner rides the Config instead of a package global so concurrent tests
// never share — or race each other's cleanup of — this seam.
func defaultAuthoredReconcileScheduler(cfg Config) {
	// Resolve before the goroutine boundary: a short-lived caller or a hermetic
	// test may release its seam immediately after scheduling, but that must
	// never change the work this invocation already elected to perform.
	runner := cfg.AuthoredReconciler()
	if runner == nil {
		runner = reconcileAuthoredWrites
	}
	authoredReconcilesInFlight.Add(1)
	go func(run func(context.Context, Config) error) {
		defer authoredReconcilesInFlight.Done()
		if err := run(context.Background(), cfg); err != nil {
			// stderr is outside the MCP stdio transport. Do not clear or alter a
			// marker here: a logged failure must remain visible to health and the
			// next explicit/scheduled recovery path.
			fmt.Fprintf(os.Stderr, "warn: authored projection reconciliation pending: %v\n", err)
		}
	}(runner)
}

// scheduleAuthoredReconciliation schedules (but does not await) the coalescing
// worker before mcpWriteMemory returns. The worker itself waits through its 75 ms
// burst window before any rebuild work, keeping the whole-vault rebuild off the
// request path. Failures leave the pending ledger and health dirty.
func scheduleAuthoredReconciliation(cfg Config) {
	defaultAuthoredReconcileScheduler(cfg)
}

// reconcileAuthoredWrites elects at most one concurrent background worker to
// rebuild every derived projection after a small coalescing window. Other writers
// keep their durable pending markers; the elected rebuild covers and retires them.
// This avoids N full rebuilds during a multi-agent write storm while retaining the
// ordinary rebuild's WAL transaction, snapshot, activity, and crash recovery
// semantics.
//
// A held live lease is not an error. Its owner is already responsible for the
// catch-up, so callers must leave their pending op in place and health remains
// honestly dirty until that committed rebuild covers it.
func reconcileAuthoredWrites(ctx context.Context, cfg Config) error {
	for {
		elected, inScope, err := reconcileAuthoredWritesOnce(ctx, cfg)
		if err != nil || !elected {
			return err
		}
		// The lease is released. A writer whose own reconcile lost the election
		// to this one, after this run's last rebuild had started, relies on this
		// look: its marker is durable, its reconcile has already returned, and no
		// other run is coming. Go again only for a marker the last rebuild could
		// not have covered (one absent when it started), so a marker no rebuild
		// can retire never makes this loop.
		ops, err := listPendingOps(cfg)
		if err != nil {
			return err
		}
		if !hasAuthoredMarkerOutside(ops, inScope) {
			return nil
		}
	}
}

// authoredMarkerIDs returns the authored-write and pending-delete markers in ops:
// the kinds whose rows a rebuild that raced them may have missed.
func authoredMarkerIDs(ops []pendingOp) map[string]bool {
	ids := map[string]bool{}
	for _, op := range ops {
		if op.Kind == opKindWrite || op.Kind == opKindDelete {
			ids[op.OpID] = true
		}
	}
	return ids
}

func hasAuthoredMarkerOutside(ops []pendingOp, seen map[string]bool) bool {
	for id := range authoredMarkerIDs(ops) {
		if !seen[id] {
			return true
		}
	}
	return false
}

// reconcileAuthoredWritesOnce runs one election. It reports whether it won and,
// if so, the authored markers present before its last rebuild started: the ones
// that rebuild had the chance to cover.
func reconcileAuthoredWritesOnce(ctx context.Context, cfg Config) (elected bool, inScope map[string]bool, err error) {
	if err := os.MkdirAll(filepath.Dir(authoredReconcileLockPath(cfg)), 0o700); err != nil {
		return false, nil, err
	}
	path := authoredReconcileLockPath(cfg)
	now := time.Now()
	body, err := json.Marshal(loopLockBody{PID: os.Getpid(), AcquiredAt: now.UTC().Format(time.RFC3339)})
	if err != nil {
		return false, nil, err
	}
	published, err := publishLockFile(path, body)
	if err != nil {
		return false, nil, err
	}
	if !published {
		var reaped bool
		var rerr error
		held, readErr := os.ReadFile(path)
		var owner loopLockBody
		if readErr == nil && json.Unmarshal(held, &owner) == nil && owner.PID > 0 && !operation.ProcessAlive(owner.PID) {
			// The owner is gone. Break only the exact bytes inspected, so a live
			// replacement lease published meanwhile is never removed.
			reaped, rerr = leasefile.Break(path, held, leaseRemovalOptions())
		} else {
			reaped, rerr = reapStaleLockTTL(path, now, authoredReconcileTTL)
		}
		if rerr != nil {
			return false, nil, rerr
		}
		if reaped {
			published, err = publishLockFile(path, body)
			if err != nil {
				return false, nil, err
			}
		}
	}
	if !published {
		return false, nil, nil
	}
	defer loopLockReleaser(path, body)()

	// Let simultaneously-started writers finish their tiny FTS transactions so a
	// single rebuild usually covers the whole burst. This is intentionally far
	// shorter than the writer busy timeout and never runs while holding index.db.
	select {
	case <-ctx.Done():
		return true, nil, ctx.Err()
	case <-time.After(75 * time.Millisecond):
	}

	// A write can land while a rebuild is listing. Repeat a bounded number of
	// times while there are still authored-write markers. Each pass is a normal
	// atomic rebuild; on any failure markers remain and health stays dirty.
	for pass := 0; pass < 3; pass++ {
		before, err := listPendingOps(cfg)
		if err != nil {
			return true, nil, err
		}
		inScope = authoredMarkerIDs(before)
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			return true, nil, fmt.Errorf("reconciling authored write projections: %w", err)
		}
		ops, err := listPendingOps(cfg)
		if err != nil {
			return true, nil, err
		}
		// Authored writes and pending deletes mean a rebuild that raced them may
		// have missed rows: go again.
		if len(authoredMarkerIDs(ops)) == 0 {
			return true, inScope, nil
		}
	}
	// A writer raced the final snapshot. Its durable marker remains;
	// reconcileAuthoredWrites looks again once this lease is released.
	return true, inScope, nil
}
