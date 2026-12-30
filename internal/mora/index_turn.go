package mora

import (
	"context"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/pyranthus-hq/mora/internal/leasefile"
)

// Rebuilds in different processes take turns on an operating-system file lock, so
// none of them waits on SQLite's writer lock, whose wait has a limit. The system
// frees the lock when its owner dies.

// rebuildTurnPath sits beside index.db, because the turn protects that file: two
// configs with their own state folders can share one index.
func rebuildTurnPath(cfg Config) string {
	return filepath.Join(cfg.DataDir, "index-rebuild.lock")
}

var ( // variables only so that a test can shorten them
	// rebuildWaitLimit ends a rebuild's wait for another one that lives but does
	// not move. A rebuild of a large vault on a slow disk has taken four minutes.
	rebuildWaitLimit = 15 * time.Minute
	// catchUpWaitLimit is the same for the rebuild that a write command runs after
	// its note is in search. That rebuild only brings the graph, the vectors and the
	// commitments up to date, and a later one can do it too.
	catchUpWaitLimit = 15 * time.Second
	// writeWaitLimit is after how long a write starts no new try. An agent waits
	// for that write. With the last try the write ends within a minute, and the
	// note is then in the vault but not yet in search. A rebuild of this version
	// keeps the lock for seconds; an older one that still runs can take longer.
	writeWaitLimit = 40 * time.Second
)

type waitDeadlineKey struct{}

// withWaitLimit sets one moment after which nothing below ctx starts another wait
// for a rebuild. An earlier moment that is already set stays.
func withWaitLimit(ctx context.Context, limit time.Duration) context.Context {
	at := time.Now().Add(limit)
	if set, ok := waitDeadline(ctx); ok && set.Before(at) {
		return ctx
	}
	return context.WithValue(ctx, waitDeadlineKey{}, at)
}

func waitDeadline(ctx context.Context) (time.Time, bool) {
	at, ok := ctx.Value(waitDeadlineKey{}).(time.Time)
	return at, ok
}

func waitLimitPassed(ctx context.Context) bool {
	at, ok := waitDeadline(ctx)
	return ok && time.Now().After(at)
}

// tryTurnLock is a variable only so that a test can make it fail.
var tryTurnLock = leasefile.TryLock

// takeRebuildTurn waits until no other rebuild of this index runs. On a file system
// without locks it returns at once with alone false: SQLite then still keeps the
// index whole, but two rebuilds can run at the same time.
func takeRebuildTurn(ctx context.Context, cfg Config) (release func(), alone bool, err error) {
	f, err := os.OpenFile(rebuildTurnPath(cfg), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	ctx = withWaitLimit(ctx, rebuildWaitLimit)
	for start := time.Now(); ; {
		lockErr := tryTurnLock(f)
		if lockErr == nil {
			return func() { _ = leasefile.Unlock(f); _ = f.Close() }, true, nil
		}
		if leasefile.IsUnsupported(lockErr) {
			_ = f.Close()
			return func() {}, false, nil
		}
		if !leasefile.IsHeld(lockErr) {
			_ = f.Close()
			return nil, false, fmt.Errorf("locking %s: %w", f.Name(), lockErr)
		}
		if waitLimitPassed(ctx) {
			_ = f.Close()
			return nil, false, fmt.Errorf("another index rebuild did not finish in %s: %w", time.Since(start).Round(time.Second), lockErr)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, false, ctx.Err()
		case <-time.After(time.Duration(20+mrand.IntN(30)) * time.Millisecond):
		}
	}
}

// outwaitRebuilds is retryWhileIndexBusy for a caller that meets a live rebuild:
// it tries again while that rebuild lives, until limit. The same limit holds for a
// rebuild that op itself starts. ownRun is the caller's own rebuild, which has the
// turn and for which it must not wait.
func outwaitRebuilds(ctx context.Context, cfg Config, limit time.Duration, ownRun string, op func(context.Context) error) error {
	ctx = withWaitLimit(ctx, limit)
	for {
		err := retryWhileIndexBusy(ctx, func() error { return op(ctx) })
		if !isIndexBusyErr(err) || ctx.Err() != nil || waitLimitPassed(ctx) || !otherRebuildAlive(cfg, ownRun) {
			return err
		}
	}
}

// otherRebuildAlive reports whether a rebuild other than ownRun runs now, in any
// process. Every Mora version keeps a receipt with its process id and a heartbeat,
// but in its own state folder. A rebuild of this version also has the turn, which
// a process with another state folder sees too.
func otherRebuildAlive(cfg Config, ownRun string) bool {
	if ownRun == "" && rebuildTurnTaken(cfg) {
		return true
	}
	for _, a := range operationActivities(cfg, cfg.OperationClock(), operationProcessAlive) {
		if a.Kind == operationKindIndexRebuild && a.State == operationRunning && a.RunID != ownRun {
			return true
		}
	}
	return false
}

func rebuildTurnTaken(cfg Config) bool {
	f, err := os.Open(rebuildTurnPath(cfg))
	if err != nil {
		return false
	}
	defer f.Close()
	err = tryTurnLock(f)
	if err == nil {
		_ = leasefile.Unlock(f)
	}
	return leasefile.IsHeld(err)
}
