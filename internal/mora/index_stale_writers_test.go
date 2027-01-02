package mora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/atomicio"
	"github.com/pyranthus-hq/mora/internal/operation"
)

// These tests pin the four defects behind "index rebuild STALLED" and "a fresh
// write is not searchable until some later rebuild" on a vault with many
// concurrent agent sessions (each one a `mora mcp serve` process).

// liveReconciler swaps the test's inert reconciler for the real one and counts
// how many runs are in flight, so a test can wait for every scheduled
// background reconcile to finish before it asserts.
func liveReconciler(t *testing.T) (wait func(), calls *atomic.Int64) {
	t.Helper()
	env := lookupTestEnv(t)
	if env == nil {
		t.Fatal("liveReconciler needs a bound test env")
	}
	var wg sync.WaitGroup
	calls = new(atomic.Int64)
	env.reconciler = func(ctx context.Context, cfg Config) error {
		wg.Add(1)
		defer wg.Done()
		calls.Add(1)
		return reconcileAuthoredWrites(ctx, cfg)
	}
	return wg.Wait, calls
}

// waitForReconciles polls until no reconcile is running and none has started
// for a short quiet window. Scheduling is asynchronous, so a WaitGroup alone
// can return before the last scheduled goroutine has called Add.
func waitForReconciles(t *testing.T, wait func(), calls *atomic.Int64) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		before := calls.Load()
		time.Sleep(300 * time.Millisecond)
		wait()
		if calls.Load() == before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background reconciles never went quiet")
		}
	}
}

// seedForeignWriteMarker publishes a write marker whose path lies outside the
// vault, the shape found in the live vault on 2026-10-28: a process run with
// MORA_VAULT pointed at a temp vault while state_dir still named the real one.
func seedForeignWriteMarker(t *testing.T, cfg Config) string {
	t.Helper()
	foreign := filepath.Join(t.TempDir(), "v", "memories", "personal", "mem_foreign.md")
	op := pendingOp{OpID: "mem_foreign_marker", Kind: opKindWrite, Path: foreign, MarkedAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
	body, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.StateDir, "pending"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := atomicio.WriteDurable(filepath.Join(cfg.StateDir, "pending", op.OpID+".json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	return op.OpID
}

func pendingIDs(t *testing.T, cfg Config) []string {
	t.Helper()
	ops, err := listPendingOps(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, op := range ops {
		ids = append(ids, op.OpID+"("+op.Kind+")")
	}
	return ids
}

// TestConcurrentWritersStayFreshWithoutManualRebuild runs many MCP writers and
// searchers at once against a vault that carries a foreign pending marker, and
// checks that (1) each write is searchable the moment write_memory returns and
// (2) once the background reconciles finish, nothing is left pending — no
// manual `mora index rebuild` needed. Before the fix the foreign marker could
// never be covered by any rebuild, so the index read dirty forever and every
// reconcile ran its full three passes.
func TestConcurrentWritersStayFreshWithoutManualRebuild(t *testing.T) {
	withTempHome(t)
	t.Setenv("MORA_EMBEDDER", "")
	run(t, "init")
	cfg := mustConfig(t)
	seedForeignWriteMarker(t, cfg)
	wait, calls := liveReconciler(t)
	ctx := testCtx(t)

	const writers, perWriter = 8, 3
	errs := make(chan error, writers*perWriter*2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				token := fmt.Sprintf("freshtok%dx%d", w, i)
				id, err := mcpWrite(ctx, "global", "fresh "+token, token+" body")
				if err != nil {
					errs <- fmt.Errorf("writer %d/%d: %w", w, i, err)
					continue
				}
				var out bytes.Buffer
				if err := Run(ctx, []string{"search", token, "--json"}, &out, &out, strings.NewReader("")); err != nil {
					errs <- fmt.Errorf("search %s: %w", token, err)
					continue
				}
				if !strings.Contains(out.String(), id) {
					errs <- fmt.Errorf("write %s (%s) not searchable right after write_memory returned: %s", id, token, out.String())
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	waitForReconciles(t, wait, calls)
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("index still dirty after every background reconcile finished; pending markers: %v", left)
	}
}

// TestMCPWriteSchedulesReconcileWhenUpsertFails: when the FTS upsert cannot
// commit (for example it waited out a long full rebuild), the write is saved
// but not searchable. The write must still schedule the background reconcile;
// before the fix only a successful upsert did, so the memory stayed invisible
// until an unrelated rebuild happened to run.
func TestMCPWriteSchedulesReconcileWhenUpsertFails(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	cfg := mustConfig(t)
	env := lookupTestEnv(t)
	scheduled := make(chan struct{}, 4)
	env.reconciler = func(context.Context, Config) error {
		scheduled <- struct{}{}
		return nil
	}
	poisonInserts(t, cfg)

	res, err := callMCPTool(testCtx(t), "write_memory", map[string]any{"title": "Blocked", "text": "upsert fails"})
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := res.(map[string]any); m == nil || m["index_stale"] != true {
		t.Fatalf("precondition: want a degraded index_stale write, got %+v", res)
	}
	select {
	case <-scheduled:
	case <-time.After(5 * time.Second):
		t.Fatal("a write whose index update failed scheduled no reconcile; it stays unsearchable until some unrelated rebuild")
	}
}

// TestMCPServeWaitsForInFlightReconcile: a session that writes and then exits
// closes stdin at once. The server used to return immediately, so the process
// died in the middle of the background rebuild, leaving a running receipt with
// a dead owner (the "index rebuild operation STALLED" banner) and the write's
// projections uncovered.
func TestMCPServeWaitsForInFlightReconcile(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	env := lookupTestEnv(t)
	release := make(chan struct{})
	var finished atomic.Bool
	env.reconciler = func(context.Context, Config) error {
		<-release
		finished.Store(true)
		return nil
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write_memory","arguments":{"title":"exit soon","text":"session ends right after this write"}}}`,
	}, "\n") + "\n"
	done := make(chan error, 1)
	go func() { done <- serveMCP(testCtx(t), &bytes.Buffer{}, strings.NewReader(in)) }()
	select {
	case err := <-done:
		t.Fatalf("serve returned (err=%v) while its reconcile was still running; the process would exit and kill the rebuild", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not return after its reconcile finished")
	}
	if !finished.Load() {
		t.Fatal("serve returned before the reconcile finished")
	}
}

// TestReconcileReapsDeadOwnerLease: the reconcile election lease left by a
// killed process must not block catch-up for its whole TTL. Before the fix
// reaping looked only at age, so a fresh lease from a dead process made every
// new write skip the reconcile.
func TestReconcileReapsDeadOwnerLease(t *testing.T) {
	withTempHome(t)
	t.Setenv("MORA_EMBEDDER", "")
	run(t, "init")
	cfg := mustConfig(t)
	ctx := testCtx(t)

	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := cmd.Process.Pid
	body, err := json.Marshal(loopLockBody{PID: deadPID, AcquiredAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(authoredReconcileLockPath(cfg)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authoredReconcileLockPath(cfg), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mcpWrite(ctx, "global", "after a crash", "deadlease body"); err != nil {
		t.Fatal(err)
	}
	if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("a dead process's lease blocked the reconcile; pending markers: %v", left)
	}
}

// TestAuthoredReconcileCoversAWriteWhoseOwnReconcileLostTheElection: a writer's
// own reconcile returns at once when another holds the election, on the
// promise that the holder covers the write. The holder used to stop after its
// last pass without looking again, so a write that landed after that pass had
// listed, and whose reconcile had lost to the holder, stayed pending until some
// unrelated later write: the index read dirty with nothing left to clear it.
// Here a write races every one of the holder's three passes; the last one is
// the write nothing used to cover.
func TestAuthoredReconcileCoversAWriteWhoseOwnReconcileLostTheElection(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)

	raced := 0
	orig := listRebuildFiles
	t.Cleanup(func() { listRebuildFiles = orig })
	listRebuildFiles = func(c Config) ([]string, error) {
		files, err := allMemoryFiles(c)
		if err != nil {
			return nil, err
		}
		if raced < 3 {
			raced++
			// A write lands after this pass listed: its file and marker take no
			// DB lock. Its own reconcile then runs and loses the election.
			if _, _, err := createMemory(ctx, c, coreBIdxmem("", "global", "insight", fmt.Sprintf("Raced %d", raced), "racedbody")); err != nil {
				t.Errorf("raced write %d: %v", raced, err)
			}
			if err := reconcileAuthoredWrites(ctx, c); err != nil {
				t.Errorf("raced write %d's own reconcile: %v", raced, err)
			}
		}
		return files, nil
	}

	if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	listRebuildFiles = orig
	if raced != 3 {
		t.Fatalf("precondition: want a write raced into each of 3 passes, got %d", raced)
	}
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("a write whose own reconcile lost the election was never covered; pending markers: %v", left)
	}
}

// raceListings runs hook right after each rebuild has listed the vault, so what
// the hook publishes is invisible to that pass. n counts the listings from 1.
func raceListings(t *testing.T, hook func(c Config, n int)) *int {
	t.Helper()
	orig, n := listRebuildFiles, 0
	t.Cleanup(func() { listRebuildFiles = orig })
	listRebuildFiles = func(c Config) ([]string, error) {
		files, err := allMemoryFiles(c)
		if err == nil {
			n++
			hook(c, n)
		}
		return files, err
	}
	return &n
}

// TestAuthoredReconcileCoversAKnownMarkerWhoseFileMovedAfterTheLastListing: a
// writer marks before it touches the vault. The last pass can know the marker and
// still list before the file appears (or goes). The look after the release must
// not take the known marker for one that pass had its chance to cover.
func TestAuthoredReconcileCoversAKnownMarkerWhoseFileMovedAfterTheLastListing(t *testing.T) {
	loses := func(t *testing.T, c Config) {
		t.Helper()
		if err := reconcileAuthoredWrites(testCtx(t), c); err != nil {
			t.Errorf("the racing writer's own reconcile: %v", err)
		}
	}
	// Another write in each earlier pass is what makes the holder go on to the third.
	other := func(t *testing.T, c Config, n int) {
		t.Helper()
		if _, _, err := createMemory(testCtx(t), c, coreBIdxmem("", "global", "insight", fmt.Sprintf("Other %d", n), "otherbody")); err != nil {
			t.Error(err)
		}
	}
	// No marker rename here: the file alone must be enough, because that rename
	// can fail and a failed text index update never gets to it.
	subRun(t, "write published", func(t *testing.T) {
		cfg := gate2Vault(t)
		m := coreBIdxmem("mem_paused", "global", "insight", "Paused", "pausedwriterbody")
		body, err := renderMemory(m)
		if err != nil {
			t.Fatal(err)
		}
		path, err := memoryPath(cfg, m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := markIndexDirty(testCtx(t), cfg, pendingOp{Kind: opKindWrite, Path: path, ContentSHA256: hashOf(body)}); err != nil {
			t.Fatal(err)
		}
		listings := raceListings(t, func(c Config, n int) {
			if n < 3 {
				other(t, c, n)
			}
			if n != 3 {
				return
			}
			if err := os.WriteFile(path, body, 0o644); err != nil {
				t.Error(err)
			}
			loses(t, c)
		})
		if err := reconcileAuthoredWrites(testCtx(t), cfg); err != nil {
			t.Fatal(err)
		}
		if *listings < 3 {
			t.Fatalf("precondition: the write must race the third pass, got %d listings", *listings)
		}
		if left := pendingIDs(t, cfg); len(left) != 0 {
			t.Fatalf("a write published after the last listing was never covered; pending markers: %v", left)
		}
		if out := run(t, "search", "pausedwriterbody"); !strings.Contains(out, m.ID) {
			t.Fatalf("the note is not searchable: %s", out)
		}
	})
	subRun(t, "delete unlinked", func(t *testing.T) {
		cfg := gate2Vault(t)
		m := gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Doomed", "doomedbody"))
		op, err := markIndexDirty(testCtx(t), cfg, deleteOp(m))
		if err != nil {
			t.Fatal(err)
		}
		listings := raceListings(t, func(c Config, n int) {
			if n < 3 {
				other(t, c, n)
			}
			if n != 3 {
				return
			}
			if err := os.Remove(m.Path); err != nil {
				t.Error(err)
			}
			markDeleteUnlinked(c, op)
			loses(t, c)
		})
		if err := reconcileAuthoredWrites(testCtx(t), cfg); err != nil {
			t.Fatal(err)
		}
		if *listings < 3 {
			t.Fatalf("precondition: the delete must race the third pass, got %d listings", *listings)
		}
		if left := pendingIDs(t, cfg); len(left) != 0 {
			t.Fatalf("a delete finished after the last listing was never covered; pending markers: %v", left)
		}
	})
}

// TestAuthoredReconcileReportsALeaseItCannotRelease: a Windows sharing violation
// can outlast the removal retries. The lease then names a live process, so later
// reconciles lose to it; the run that left it must not report success.
func TestAuthoredReconcileReportsALeaseItCannotRelease(t *testing.T) {
	cfg := gate2Vault(t)
	held := errors.New("lease file is held open")
	orig := leaseRemoveFn
	t.Cleanup(func() { leaseRemoveFn = orig })
	leaseRemoveFn = func(string) error { return held }

	if err := reconcileAuthoredWrites(testCtx(t), cfg); !errors.Is(err, held) {
		t.Fatalf("reconcile left its lease behind and returned %v, want the removal error", err)
	}
	if _, err := os.Stat(authoredReconcileLockPath(cfg)); err != nil {
		t.Fatalf("precondition: the lease must still be on disk: %v", err)
	}
}

// TestWriteStopsWaitingWhenOtherWritesKeepArriving: another writer lands after
// every listing, without end. `mora write` must still return, say that catch-up
// is pending, and leave the marker that keeps health honest.
func TestWriteStopsWaitingWhenOtherWritesKeepArriving(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	const endless = 30 // far past the bound; it only stops a build without one
	listings := raceListings(t, func(c Config, n int) {
		if n >= endless {
			return
		}
		if _, _, err := createMemory(ctx, c, coreBIdxmem("", "global", "insight", fmt.Sprintf("Storm %d", n), "stormbody")); err != nil {
			t.Errorf("storm write %d: %v", n, err)
		}
	})
	var stdout, stderr bytes.Buffer
	if err := Run(ctx, []string{"write", "--scope", "global", "--type", "insight", "--title", "Mine", "--text", "minebody", "--json"}, &stdout, &stderr, strings.NewReader("")); err != nil {
		t.Fatalf("write: %v\n%s", err, stderr.String())
	}
	if *listings >= endless {
		t.Fatalf("mora write waited for %d rebuilds; it has no bound of its own", *listings)
	}
	if !strings.Contains(stderr.String(), errAuthoredWritesKeepArriving.Error()) {
		t.Fatalf("write did not say that catch-up is pending:\n%s", stderr.String())
	}
	if left := pendingIDs(t, cfg); len(left) == 0 {
		t.Fatal("the uncovered write lost its marker")
	}
	if h := indexHealthOf(cfg, time.Now()); h.State == idxFresh {
		t.Fatal("health reads fresh while a write is pending")
	}
}

// foreignWrite publishes a note the way another live process would.
func foreignWrite(t *testing.T, c Config, n int) {
	t.Helper()
	m := coreBIdxmem(fmt.Sprintf("mem_foreign%d", n), "global", "insight", fmt.Sprintf("Foreign %d", n), "foreignbody")
	body, err := renderMemory(m)
	if err != nil {
		t.Error(err)
		return
	}
	path, err := memoryPath(c, m)
	if err != nil {
		t.Error(err)
		return
	}
	if _, err := markIndexDirty(testCtx(t), c, pendingOp{Kind: opKindWrite, Path: path, ContentSHA256: hashOf(body), OwnerPID: os.Getppid()}); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Error(err)
	}
}

// TestBackgroundReconcileOutlastsAStreamOfWrites: no command waits for the
// background run, so the bound that frees a foreground write must not end it.
func TestBackgroundReconcileOutlastsAStreamOfWrites(t *testing.T) {
	cfg := gate2Vault(t)
	const stream = 12 // past the nine passes a foreground run can make
	listings := raceListings(t, func(c Config, n int) {
		if n <= stream {
			foreignWrite(t, c, n)
		}
	})
	// Through the production scheduler, not the inert one the test config pins.
	cfg.SetAuthoredReconciler(nil)
	scheduleAuthoredReconciliation(cfg)
	authoredReconcilesInFlight.Wait()
	if *listings <= stream {
		t.Fatalf("the background run stopped after %d rebuilds, while writes still arrived", *listings)
	}
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("pending markers after the stream ended: %v", left)
	}
}

// losingBackgroundRun returns a function that starts a background run while the
// caller holds the election. It comes back only after that run has lost: the run
// either waits for its next look or has returned.
func losingBackgroundRun(t *testing.T) func(Config) chan error {
	t.Helper()
	orig := authoredReconcileRetry
	t.Cleanup(func() { authoredReconcileRetry = orig })
	waits := make(chan struct{}, 1)
	authoredReconcileRetry = func() <-chan time.Time {
		select {
		case waits <- struct{}{}:
		default:
		}
		return orig()
	}
	return func(c Config) chan error {
		ran := make(chan error, 1)
		go func() { ran <- reconcileAuthoredWritesInBackground(testCtx(t), c) }()
		select {
		case <-waits:
		case err := <-ran:
			ran <- err
		}
		return ran
	}
}

// TestBackgroundLoserLooksAgainAfterAForegroundRunGivesUp: a command wins the
// election and stops at its limit. The server write that lost to it in the last
// pass has no other run, so its own background run must still be there.
func TestBackgroundLoserLooksAgainAfterAForegroundRunGivesUp(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	const last = 3 * authoredReconcileElections
	lose := losingBackgroundRun(t)
	var ran chan error
	raceListings(t, func(c Config, n int) {
		switch {
		case n < last:
			foreignWrite(t, c, n)
		case n == last:
			if _, _, err := createMemory(ctx, c, coreBIdxmem("", "global", "insight", "Server write", "serverbody")); err != nil {
				t.Error(err)
			}
			ran = lose(c)
		}
	})
	if err := reconcileAuthoredWrites(ctx, cfg); !errors.Is(err, errAuthoredWritesKeepArriving) {
		t.Fatalf("precondition: the command must stop at its limit, got %v", err)
	}
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the background run never finished")
	}
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("the server's write has no run left to cover it; pending markers: %v", left)
	}
}

// TestBackgroundReconcileStopsWhenTheProcessWantsToEnd: another process writes
// without end while this one drains. No rebuild may start for those writes, and
// their markers must stay. This process's own late write still gets its rebuild.
func TestBackgroundReconcileStopsWhenTheProcessWantsToEnd(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	const endless = 30
	var own string
	listings := raceListings(t, func(c Config, n int) {
		if n >= endless {
			return
		}
		foreignWrite(t, c, n)
		if n == 2 {
			// The drain starts in the middle of this pass, right after an own write.
			_, op, err := createMemory(ctx, c, coreBIdxmem("", "global", "insight", "Own", "ownbody"))
			if err != nil {
				t.Error(err)
			}
			own = op.OpID
			authoredReconcilesDraining.Add(1)
		}
	})
	t.Cleanup(func() { authoredReconcilesDraining.Store(0) })
	if err := reconcileAuthoredWritesInBackground(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if *listings != 3 {
		t.Fatalf("%d rebuilds, want 3: two before the drain and one for the own write", *listings)
	}
	if hasOp(t, cfg, own) {
		t.Fatal("this process ended without covering its own write")
	}
	if left := pendingIDs(t, cfg); len(left) != 1 {
		t.Fatalf("want the last foreign marker left as it was, got %v", left)
	}
}

// TestWaitForAuthoredReconcilesAsksThemToStop: the wait at the end of a process
// is what tells the runs to stop.
func TestWaitForAuthoredReconcilesAsksThemToStop(t *testing.T) {
	gate2Vault(t)
	setAuthoredReconcileRunnerForTest(t, func(context.Context, Config) error {
		for deadline := time.Now().Add(30 * time.Second); authoredReconcilesDraining.Load() == 0; {
			if time.Now().After(deadline) {
				t.Error("nothing told the background run that the process wants to end")
				break
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	})
	cfg := mustConfig(t)
	scheduleAuthoredReconciliation(cfg)
	if !waitForAuthoredReconciles(60 * time.Second) {
		t.Fatal("the run did not end")
	}
	if n := authoredReconcilesDraining.Load(); n != 0 {
		t.Fatalf("draining count = %d after the wait", n)
	}
}

// TestReconcileRebuildsOnceForAMarkerNoRebuildCanRetire: a second pass over the
// same bytes cannot change the answer, in either kind of run.
func TestReconcileRebuildsOnceForAMarkerNoRebuildCanRetire(t *testing.T) {
	for name, reconcile := range map[string]func(context.Context, Config) error{
		"command": reconcileAuthoredWrites, "background": reconcileAuthoredWritesInBackground,
	} {
		subRun(t, name, func(t *testing.T) {
			cfg := gate2Vault(t)
			broken := filepath.Join(memoriesRoot(cfg), "global", "broken.md")
			if err := os.WriteFile(broken, []byte("not a memory\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			op, err := markIndexDirty(testCtx(t), cfg, pendingOp{Kind: opKindWrite, Path: broken, ContentSHA256: hashOf([]byte("not a memory\n"))})
			if err != nil {
				t.Fatal(err)
			}
			listings := raceListings(t, func(Config, int) {})
			if err := reconcile(testCtx(t), cfg); err != nil {
				t.Fatal(err)
			}
			if *listings != 1 || !hasOp(t, cfg, op.OpID) {
				t.Fatalf("%d rebuilds (want 1), marker kept: %v (want true)", *listings, hasOp(t, cfg, op.OpID))
			}
		})
	}
}

// TestConfirmFreesTheNoteBeforeItsRebuild: another command on the same note must
// not wait for the rebuilds that confirm starts.
func TestConfirmFreesTheNoteBeforeItsRebuild(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	m, op, err := createMemory(ctx, cfg, coreBIdxmem("", "project:x", "insight", "Tentative", "tentativebody"), withTentative())
	if err != nil {
		t.Fatal(err)
	}
	if err := unmarkIndexDirty(cfg, op.OpID); err != nil {
		t.Fatal(err)
	}
	listings := raceListings(t, func(c Config, n int) {
		got := make(chan error, 1)
		go func() { got <- withMemoryMutationGuard(c, m.ID, func() error { return nil }) }()
		select {
		case err := <-got:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(20 * time.Second):
			t.Error("confirm holds the note's lock while it rebuilds the index")
		}
	})
	if _, _, err := confirmMemory(ctx, cfg, m.ID, "", "", testStderr); err != nil {
		t.Fatal(err)
	}
	if *listings == 0 {
		t.Fatal("precondition: confirm must rebuild")
	}
	if left := pendingIDs(t, cfg); len(left) != 0 {
		t.Fatalf("pending markers after confirm: %v", left)
	}
}

// TestBackgroundLoserSkipsAMarkerItsProcessAlreadyRebuiltFor: many server writes
// wait together. One marker no rebuild can retire must not cost each a rebuild.
func TestBackgroundLoserSkipsAMarkerItsProcessAlreadyRebuiltFor(t *testing.T) {
	cfg := gate2Vault(t)
	unretirableMarker(t, cfg)
	lose := losingBackgroundRun(t)
	var ran chan error
	listings := raceListings(t, func(c Config, n int) {
		if n == 1 {
			ran = lose(c)
		}
	})
	if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err != nil {
		t.Fatal(err)
	}
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if *listings != 1 {
		t.Fatalf("%d rebuilds for one marker that no rebuild can retire, want 1", *listings)
	}
}

// unretirableMarker leaves a marker that no rebuild can retire: its file is not a
// memory.
func unretirableMarker(t *testing.T, cfg Config) {
	t.Helper()
	broken := filepath.Join(memoriesRoot(cfg), "global", "broken.md")
	if err := os.WriteFile(broken, []byte("not a memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := markIndexDirty(testCtx(t), cfg, pendingOp{Kind: opKindWrite, Path: broken, ContentSHA256: hashOf([]byte("not a memory\n"))}); err != nil {
		t.Fatal(err)
	}
}

// TestBackgroundLoserThatLooksDuringTheReleaseFindsTheRebuild: the winner must
// record its rebuild before it gives the lease away. A loser that looks in that
// moment would else take the marker for a new one and rebuild again.
func TestBackgroundLoserThatLooksDuringTheReleaseFindsTheRebuild(t *testing.T) {
	cfg := gate2Vault(t)
	unretirableMarker(t, cfg)

	origRetry, origRemove := authoredReconcileRetry, leaseRemoveFn
	t.Cleanup(func() { authoredReconcileRetry, leaseRemoveFn = origRetry, origRemove })
	waits, look := make(chan struct{}, 1), make(chan time.Time)
	authoredReconcileRetry = func() <-chan time.Time {
		select {
		case waits <- struct{}{}:
		default:
		}
		return look
	}
	ended := make(chan error, 1)
	listings := raceListings(t, func(c Config, n int) {
		if n == 1 {
			go func() { ended <- reconcileAuthoredWritesInBackground(testCtx(t), c) }()
			select {
			case <-waits:
			case err := <-ended:
				ended <- err
			}
		}
	})
	var release sync.Once
	leaseRemoveFn = func(path string) error {
		if path == authoredReconcileLockPath(cfg) {
			release.Do(func() {
				close(look)
				// The loser must end here. Without the record it goes on to the
				// election, which waits for this removal.
				select {
				case err := <-ended:
					ended <- err
				case <-time.After(20 * time.Second):
					t.Error("the lease goes away before the rebuild is on record")
				}
			})
		}
		return origRemove(path)
	}
	if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if *listings != 1 {
		t.Fatalf("%d rebuilds for one marker that no rebuild can retire, want 1", *listings)
	}
}

// TestBackgroundLoserLooksAgainAfterItWins: the winner can finish between a
// loser's look and the loser's next election. That election then succeeds, but
// there is nothing left to rebuild for. A new or a changed marker still gets its
// own rebuild.
func TestBackgroundLoserLooksAgainAfterItWins(t *testing.T) {
	cfg := gate2Vault(t)
	unretirableMarker(t, cfg)
	listings := raceListings(t, func(Config, int) {})
	if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err != nil {
		t.Fatal(err)
	}
	again := func(want int) {
		t.Helper()
		elected, _, err := reconcileAuthoredWritesOnce(testCtx(t), cfg, true)
		if err != nil || !elected {
			t.Fatalf("precondition: the loser must win now: elected %v, err %v", elected, err)
		}
		if *listings != want {
			t.Fatalf("%d rebuilds, want %d", *listings, want)
		}
	}
	again(1)
	foreignWrite(t, cfg, 1)
	again(2)
	if err := os.WriteFile(filepath.Join(memoriesRoot(cfg), "global", "broken.md"), []byte("still not a memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	again(3)
	// A process that waits to end still owes this to a writer that lost to it.
	authoredReconcilesDraining.Add(1)
	t.Cleanup(func() { authoredReconcilesDraining.Store(0) })
	again(3)
	foreignWrite(t, cfg, 2)
	again(4)
}

// TestFailedRebuildLeavesNoRecord: a run that lost to a rebuild that failed must
// do the rebuild itself.
func TestFailedRebuildLeavesNoRecord(t *testing.T) {
	cfg := gate2Vault(t)
	unretirableMarker(t, cfg)
	orig := listRebuildFiles
	t.Cleanup(func() { listRebuildFiles = orig })
	listRebuildFiles = func(Config) ([]string, error) { return nil, errors.New("injected listing failure") }
	if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err == nil {
		t.Fatal("precondition: the first rebuild must fail")
	}
	listRebuildFiles = orig
	if v, ok := authoredReconcileCovered.Load(cfg.StateDir); ok {
		t.Fatalf("a failed rebuild left a record: %v", v)
	}
	listings := raceListings(t, func(Config, int) {})
	if elected, _, err := reconcileAuthoredWritesOnce(testCtx(t), cfg, true); err != nil || !elected || *listings != 1 {
		t.Fatalf("elected %v, err %v, %d rebuilds, want 1", elected, err, *listings)
	}
}

// TestBackgroundLoserRebuildsAfterAnOwnerDied: some markers can be retired only
// after their owner died, and the death changes neither the marker nor the file.
// A run that wins after the death must not skip the rebuild that retires them.
func TestBackgroundLoserRebuildsAfterAnOwnerDied(t *testing.T) {
	const owner = 1 << 30 // no real process has this id
	ownerAlive := func(t *testing.T) *atomic.Bool {
		alive, orig := &atomic.Bool{}, operation.ProcessAlive
		alive.Store(true)
		t.Cleanup(func() { operation.ProcessAlive = orig })
		operation.ProcessAlive = func(pid int) bool {
			if pid == owner {
				return alive.Load()
			}
			return orig(pid)
		}
		return alive
	}
	mark := func(t *testing.T, cfg Config, op pendingOp) string {
		t.Helper()
		op.OwnerPID = owner
		marked, err := markIndexDirty(testCtx(t), cfg, op)
		if err != nil {
			t.Fatal(err)
		}
		return marked.OpID
	}
	// again runs one election of a run that lost before.
	again := func(t *testing.T, cfg Config, listings *int, want int) {
		t.Helper()
		elected, _, err := reconcileAuthoredWritesOnce(testCtx(t), cfg, true)
		if err != nil || !elected {
			t.Fatalf("precondition: the loser must win now: elected %v, err %v", elected, err)
		}
		if *listings != want {
			t.Fatalf("%d rebuilds, want %d", *listings, want)
		}
	}
	for name, op := range map[string]func(*testing.T, Config) pendingOp{
		"write that never landed": func(_ *testing.T, cfg Config) pendingOp {
			return pendingOp{Kind: opKindWrite, Path: filepath.Join(memoriesRoot(cfg), "global", "absent.md"), ContentSHA256: hashOf([]byte("never written"))}
		},
		"delete that never happened": func(t *testing.T, cfg Config) pendingOp {
			m, made, err := createMemory(testCtx(t), cfg, coreBIdxmem("", "global", "insight", "Kept", "keptbody"))
			if err != nil {
				t.Fatal(err)
			}
			if err := unmarkIndexDirty(cfg, made.OpID); err != nil {
				t.Fatal(err)
			}
			return deleteOp(m)
		},
	} {
		subRun(t, name, func(t *testing.T) {
			cfg := gate2Vault(t)
			alive := ownerAlive(t)
			id := mark(t, cfg, op(t, cfg))
			listings := raceListings(t, func(Config, int) {})
			if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err != nil {
				t.Fatal(err)
			}
			again(t, cfg, listings, 1)
			if !hasOp(t, cfg, id) {
				t.Fatal("precondition: a live owner keeps its marker")
			}
			alive.Store(false)
			again(t, cfg, listings, 2)
			if hasOp(t, cfg, id) {
				t.Fatal("the marker of a dead owner is still there")
			}
		})
	}
	subRun(t, "one rebuild for a death, none for a process id used again", func(t *testing.T) {
		cfg := gate2Vault(t)
		alive := ownerAlive(t)
		broken := filepath.Join(memoriesRoot(cfg), "global", "broken.md")
		if err := os.WriteFile(broken, []byte("not a memory\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		id := mark(t, cfg, pendingOp{Kind: opKindWrite, Path: broken, ContentSHA256: hashOf([]byte("not a memory\n"))})
		listings := raceListings(t, func(Config, int) {})
		if err := reconcileAuthoredWritesInBackground(testCtx(t), cfg); err != nil {
			t.Fatal(err)
		}
		again(t, cfg, listings, 1)
		for _, now := range []bool{false, false, true, false, true} {
			alive.Store(now)
			again(t, cfg, listings, 2)
		}
		if !hasOp(t, cfg, id) {
			t.Fatal("precondition: no rebuild can retire this marker")
		}
	})
}
