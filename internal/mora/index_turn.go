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

const (
	// rebuildWaitLimit ends a rebuild's wait for another one that lives but does
	// not move. A rebuild of a large vault on a slow disk has taken four minutes.
	rebuildWaitLimit = 15 * time.Minute
	// writeWaitLimit is after how long a write starts no new try. An agent waits
	// for that write. With the last try the write ends within a minute, and the
	// note is then in the vault but not yet in search. A rebuild of this version
	// keeps the lock for seconds; an older one that still runs can take longer.
	writeWaitLimit = 40 * time.Second
)

type turnLimitKey struct{}

// withTurnLimit shortens the wait for the rebuild turn for a command that an
// agent waits for, such as mora write.
func withTurnLimit(ctx context.Context, limit time.Duration) context.Context {
	return context.WithValue(ctx, turnLimitKey{}, limit)
}

// takeRebuildTurn waits until no other rebuild of this index runs.
func takeRebuildTurn(ctx context.Context, cfg Config) (release func(), err error) {
	f, err := os.OpenFile(rebuildTurnPath(cfg), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	limit, ok := ctx.Value(turnLimitKey{}).(time.Duration)
	if !ok {
		limit = rebuildWaitLimit
	}
	for deadline := time.Now().Add(limit); ; {
		// The lock call names contention differently on each system, so every
		// error is retried; one that is not contention ends at the limit.
		lockErr := leasefile.TryLock(f)
		if lockErr == nil {
			return func() { _ = leasefile.Unlock(f); _ = f.Close() }, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("another index rebuild did not finish in %s: %w", limit, lockErr)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(time.Duration(20+mrand.IntN(30)) * time.Millisecond):
		}
	}
}

// outwaitRebuilds is retryWhileIndexBusy for a caller that meets a live rebuild:
// it tries again while that rebuild lives, until limit. ownRun is the caller's own
// rebuild, for which it must not wait.
func outwaitRebuilds(ctx context.Context, cfg Config, limit time.Duration, ownRun string, op func() error) error {
	for deadline := time.Now().Add(limit); ; {
		err := retryWhileIndexBusy(ctx, op)
		if !isIndexBusyErr(err) || ctx.Err() != nil || time.Now().After(deadline) || !otherRebuildAlive(cfg, ownRun) {
			return err
		}
	}
}

// otherRebuildAlive reports whether a rebuild other than ownRun runs now, in any
// process and from any Mora version: each one keeps a receipt with its process id
// and a heartbeat.
func otherRebuildAlive(cfg Config, ownRun string) bool {
	for _, a := range operationActivities(cfg, cfg.OperationClock(), operationProcessAlive) {
		if a.Kind == operationKindIndexRebuild && a.State == operationRunning && a.RunID != ownRun {
			return true
		}
	}
	return false
}
