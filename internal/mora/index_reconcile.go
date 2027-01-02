package mora

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	indexstore "github.com/pyranthus-hq/mora/internal/index"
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

// authoredReconcilesDraining is above zero while this process waits to end. A
// background run then starts no rebuild for other processes' writes, which could
// go on without end and be cut off by the exit.
var authoredReconcilesDraining atomic.Int32

// waitForAuthoredReconciles waits up to limit for in-flight reconciles and
// reports whether they all finished.
func waitForAuthoredReconciles(limit time.Duration) bool {
	authoredReconcilesDraining.Add(1)
	defer authoredReconcilesDraining.Add(-1)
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
		runner = reconcileAuthoredWritesInBackground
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
//
// The note is already in search, so the caller waits at most catchUpWaitLimit for
// the rebuilds of other processes, and starts no further rebuild of its own after
// that. What is left keeps its marker.
func reconcileAuthoredWrites(ctx context.Context, cfg Config) error {
	ctx = withWaitLimit(ctx, catchUpWaitLimit)
	for range authoredReconcileElections {
		elected, before, err := reconcileAuthoredWritesOnce(ctx, cfg, false)
		if err != nil || !elected {
			return err
		}
		// The lease is released. A writer whose own reconcile lost the election
		// to this one relies on this look: its reconcile has already returned and
		// no other run is coming. Go again only for a marker the last rebuild had
		// no chance to cover, so a marker no rebuild can retire never loops.
		ops, err := listPendingOps(cfg)
		if err != nil {
			return err
		}
		if !authoredMarkersMoved(ops, before) {
			return nil
		}
		if waitLimitPassed(ctx) {
			break
		}
	}
	return errAuthoredWritesKeepArriving
}

// authoredReconcileRetry paces a background run that lost the election.
var authoredReconcileRetry = func() <-chan time.Time { return time.After(500 * time.Millisecond) }

// authoredReconcileCovered holds, for each state dir, the marker states from
// before this process's last committed rebuild, so runs that waited together do
// not each rebuild for a marker that no rebuild can retire. It is written while
// the lease is still held, so the next winner in this process always finds it. A
// winner in another process has no record and rebuilds. It is written only after
// the rebuild committed: a failed one leaves no record.
var authoredReconcileCovered sync.Map

// reconcileAuthoredWritesInBackground is reconcileAuthoredWrites for a process
// that stays: no command waits for it, so it has no election limit. Losing is not
// the end either, because the winner may be a command that stops at its limit.
// It looks again until this process's own writes are covered. When the process
// wants to end it stops, and the markers stay as they are.
func reconcileAuthoredWritesInBackground(ctx context.Context, cfg Config) error {
	lost := false
	for {
		elected, before, err := reconcileAuthoredWritesOnce(ctx, cfg, lost)
		if err != nil {
			return err
		}
		if !elected {
			lost = true
			if authoredReconcilesDraining.Load() > 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-authoredReconcileRetry():
			}
			if v, ok := authoredReconcileCovered.Load(cfg.StateDir); ok {
				before = v.(map[string]markerState)
			}
		}
		ops, err := listPendingOps(cfg)
		if err != nil {
			return err
		}
		if !elected {
			ops = ownPendingOps(ops)
		}
		if !authoredMarkersMoved(ops, before) {
			return nil
		}
	}
}

func ownPendingOps(ops []pendingOp) []pendingOp {
	var own []pendingOp
	for _, op := range ops {
		if op.OwnerPID == os.Getpid() {
			own = append(own, op)
		}
	}
	return own
}

// authoredReconcileElections bounds one reconcileAuthoredWrites call. `mora
// write` waits for it, so a steady stream of other writers must not hold it.
const authoredReconcileElections = 3

// errAuthoredWritesKeepArriving means every election ended with a newer write
// still pending. Nothing is lost: the markers stay and health stays honest.
var errAuthoredWritesKeepArriving = errors.New("other writes kept arriving during the index rebuilds; the next write or scheduled rebuild covers the rest")

type markerState struct {
	seen      string
	ownerDead bool
}

// authoredMarkerStates maps each authored-write and pending-delete marker to
// what a rebuild would see of it now: the marker's form and the bytes at its
// path. A writer marks before it publishes, so the marker alone does not prove
// that a rebuild which saw it could also see the file. ownerDead is there because
// some markers can be retired only after their owner died.
func authoredMarkerStates(ops []pendingOp) map[string]markerState {
	states := map[string]markerState{}
	for _, op := range ops {
		if op.Kind != opKindWrite && op.Kind != opKindDelete {
			continue
		}
		// Read the owner before the disk, as the rebuild does: a dead owner changes
		// nothing after the read below.
		dead := op.OwnerPID > 0 && !processAlive(op.OwnerPID)
		disk := "unreadable"
		if b, err := os.ReadFile(op.Path); err == nil {
			disk = indexstore.ContentSHA256(b)
		} else if errors.Is(err, os.ErrNotExist) {
			disk = "absent"
		}
		states[op.OpID] = markerState{fmt.Sprintf("%t %t %s", op.FTSCommitted, op.Unlinked, disk), dead}
	}
	return states
}

// authoredMarkersMoved reports whether a marker in ops is new, or changed state,
// since before was taken. Such a marker deserves another rebuild. While the
// process waits to end, only its own markers count: it writes no more, so they
// need at most one more rebuild.
func authoredMarkersMoved(ops []pendingOp, before map[string]markerState) bool {
	if authoredReconcilesDraining.Load() > 0 {
		ops = ownPendingOps(ops)
	}
	return anyMarkerMoved(ops, before)
}

// anyMarkerMoved counts the death of an owner as a move, but not the way back: a
// dead owner looks alive again when the system gives its process id to another
// process, and a rebuild for that could retire nothing.
func anyMarkerMoved(ops []pendingOp, before map[string]markerState) bool {
	for id, state := range authoredMarkerStates(ops) {
		if was, known := before[id]; !known || was.seen != state.seen || (state.ownerDead && !was.ownerDead) {
			return true
		}
	}
	return false
}

// reconcileAuthoredWritesOnce runs one election. It reports whether it won and,
// if so, the authored marker states from just before its last rebuild started:
// the ones that rebuild had the chance to cover. lost says that this run lost an
// election before: the winner may have finished between this run's last look and
// this election, so it looks once more before it rebuilds.
func reconcileAuthoredWritesOnce(ctx context.Context, cfg Config, lost bool) (elected bool, before map[string]markerState, err error) {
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
	defer func() {
		// A lease left behind names this live process, so every reconcile would
		// lose to it until the TTL. That must not look like success.
		if _, rerr := leasefile.Break(path, body, leaseRemovalOptions()); rerr != nil {
			err = errors.Join(err, fmt.Errorf("releasing the reconcile lease (it can block index catch-up for up to %s): %w", authoredReconcileTTL, rerr))
		}
	}()

	if v, ok := authoredReconcileCovered.Load(cfg.StateDir); lost && ok {
		ops, err := listPendingOps(cfg)
		if err != nil {
			return true, nil, err
		}
		// Every process's markers count here, also while this one waits to end: their
		// writers lost to this lease and may have returned already.
		if covered := v.(map[string]markerState); !anyMarkerMoved(ops, covered) {
			return true, covered, nil
		}
	}

	// Let simultaneously-started writers finish their tiny FTS transactions so a
	// single rebuild usually covers the whole burst. This is intentionally far
	// shorter than the writer busy timeout and never runs while holding index.db.
	select {
	case <-ctx.Done():
		return true, nil, ctx.Err()
	case <-time.After(75 * time.Millisecond):
	}

	// A write can land while a rebuild is listing. Repeat a bounded number of
	// times while a marker is new or changed since the pass began. Each pass is a normal
	// atomic rebuild; on any failure markers remain and health stays dirty.
	for pass := 0; pass < 3; pass++ {
		ops, err := listPendingOps(cfg)
		if err != nil {
			return true, nil, err
		}
		before = authoredMarkerStates(ops)
		if _, err := refreshIndex(ctx, cfg); err != nil {
			return true, nil, fmt.Errorf("reconciling authored write projections: %w", err)
		}
		authoredReconcileCovered.Store(cfg.StateDir, before)
		if ops, err = listPendingOps(cfg); err != nil {
			return true, nil, err
		}
		// A marker that did not move had its chance: another pass cannot retire it.
		if !authoredMarkersMoved(ops, before) {
			return true, before, nil
		}
		if waitLimitPassed(ctx) {
			break
		}
	}
	// A writer raced the final snapshot. Its durable marker remains;
	// reconcileAuthoredWrites looks again once this lease is released.
	return true, before, nil
}
