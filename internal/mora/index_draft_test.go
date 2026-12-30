package mora

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stageAlways makes a small test vault take the path of a large one.
func stageAlways(t *testing.T) {
	t.Helper()
	old := stageMinimum
	stageMinimum = 0
	t.Cleanup(func() { stageMinimum = old })
}

// afterDraft runs hook once, after a rebuild read the vault and before it takes
// the writer lock.
func afterDraft(t *testing.T, hook func(Config)) *bool {
	t.Helper()
	ran := false
	testHookRebuildDrafted = func(c Config) {
		testHookRebuildDrafted = nil
		ran = true
		hook(c)
	}
	t.Cleanup(func() { testHookRebuildDrafted = nil })
	return &ran
}

func stagedTableNames(t *testing.T, cfg Config) []string {
	t.Helper()
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE name LIKE 'rebuild\_%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	return names
}

func searchIDs(t *testing.T, cfg Config, word string) []string {
	t.Helper()
	got, err := searchMemories(testCtx(t), cfg, word, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	return ids
}

// A write, an edit and a delete that land after the rebuild read the notes and
// before it switches over must all survive, and must not have to wait: nobody
// holds the writer lock while the draft is made.
func TestChangesAfterTheDraftAreKept(t *testing.T) {
	rebuilds := map[string]func(context.Context, Config) (int, error){
		"full":    func(ctx context.Context, c Config) (int, error) { return rebuildIndex(ctx, c) },
		"refresh": refreshIndex,
	}
	for name, rebuild := range rebuilds {
		t.Run(name, func(t *testing.T) {
			stageAlways(t)
			cfg := gate2Vault(t)
			ctx := testCtx(t)
			edited := gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Edited", "beforeedit"))
			deleted := gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Deleted", "deletedbody"))
			if _, err := rebuildIndex(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			ran := afterDraft(t, func(c Config) {
				start := time.Now()
				run(t, "write", "--title", "Late", "latebody")
				if got := searchIDs(t, c, "latebody"); len(got) != 1 {
					t.Errorf("the new note was not found while the rebuild ran: %v", got)
				}
				raw, err := os.ReadFile(edited.Path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(edited.Path, []byte(strings.Replace(string(raw), "beforeedit", "afteredit", 1)), 0o644); err != nil {
					t.Fatal(err)
				}
				run(t, "delete", "--yes", deleted.ID)
				if d := time.Since(start); d > 5*time.Second {
					t.Errorf("the changes waited %s for the rebuild", d)
				}
			})
			// The commands above end with their own rebuild, which would wait for this
			// one. A held lease keeps them to the index transaction, as in an MCP write.
			lease := authoredReconcileLockPath(cfg)
			if err := os.MkdirAll(filepath.Dir(lease), 0o700); err != nil {
				t.Fatal(err)
			}
			if ok, err := publishLockFile(lease, []byte(fmt.Sprintf(`{"pid":%d,"acquired_at":%q}`, os.Getpid(), time.Now().UTC().Format(time.RFC3339)))); err != nil || !ok {
				t.Fatalf("lease: %v %v", ok, err)
			}
			if _, err := rebuild(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			if !*ran {
				t.Fatal("the rebuild made no draft")
			}
			for word, want := range map[string]int{"latebody": 1, "afteredit": 1, "beforeedit": 0, "deletedbody": 0} {
				if got := searchIDs(t, cfg, word); len(got) != want {
					t.Errorf("search %q after the rebuild: %v, want %d", word, got, want)
				}
			}
			got := indexContents(t, cfg)
			if _, err := rebuildIndex(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			requireSameIndex(t, name, got, indexContents(t, cfg))
			if left := pendingIDs(t, cfg); len(left) != 0 {
				t.Errorf("markers left: %v", left)
			}
		})
	}
}

// An index filled through the staged tables must hold what one filled inside the
// transaction holds, whatever changes between the draft and the switch.
func TestStagedRebuildEqualsAPlainOne(t *testing.T) {
	ctx := context.Background()
	cfg := seedRefreshVault(t)
	rng := rand.New(rand.NewPCG(5, 6))
	change := func(step int) {
		for range rng.IntN(5) {
			i := rng.IntN(20)
			name, id := fmt.Sprintf("s%02d", i), fmt.Sprintf("gmail_thread/%02d", i)
			switch rng.IntN(5) {
			case 0:
				_ = os.Remove(filepath.Join(cfg.VaultDir, "sources", "gmail", name+".md"))
			case 1:
				refreshFixtureFile(t, cfg, name, id, "gone", true)
			case 2: // two files with one id
				refreshFixtureFile(t, cfg, name+"_copy", id, fmt.Sprint("copy ", step), false)
			default:
				refreshFixtureFile(t, cfg, name, id, fmt.Sprint("please review by Friday ", step), false)
			}
		}
	}
	old := stageMinimum
	t.Cleanup(func() { stageMinimum = old })
	for step := range 20 {
		change(step)
		staging := false
		afterDraft(t, func(Config) {
			staging = step > 0 && slices.Contains(stagedTableNames(t, cfg), "rebuild_memories_fts")
			if step%3 != 0 {
				change(step + 100)
			}
		})
		stageMinimum = 0
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if !staging && step > 0 { // the first one builds the schema and stages nothing
			t.Fatalf("step %d staged no tables", step)
		}
		staged := indexContents(t, cfg)
		stageMinimum = 1 << 30
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		requireSameIndex(t, fmt.Sprint("step ", step), staged, indexContents(t, cfg))
	}
}

// A rebuild that dies between the draft and the switch leaves the old index in
// use, and the next rebuild of any kind removes the staged tables.
func TestDeadRebuildLeavesTheIndexUsable(t *testing.T) {
	stageAlways(t)
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Kept", "keptbody"))
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	leave := func() {
		db, err := sql.Open("sqlite", rwIndexDSN(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := stageTextTables(ctx, cfg, db, "", []Memory{coreBIdxmem("mem_x", "global", "insight", "Half", "halfbody")}); err != nil {
			t.Fatal(err)
		}
		if names := stagedTableNames(t, cfg); !slices.Contains(names, "rebuild_memories_fts") {
			t.Fatalf("precondition: staged tables = %v", names)
		}
	}
	for name, rebuild := range map[string]func() (int, error){
		"full":    func() (int, error) { return rebuildIndex(ctx, cfg) },
		"refresh": func() (int, error) { return refreshIndex(ctx, cfg) },
	} {
		leave()
		if got := searchIDs(t, cfg, "keptbody"); len(got) != 1 {
			t.Fatalf("%s: search on the old index: %v", name, got)
		}
		if got := searchIDs(t, cfg, "halfbody"); len(got) != 0 {
			t.Fatalf("%s: search reads the staged tables: %v", name, got)
		}
		if _, err := rebuild(); err != nil {
			t.Fatal(err)
		}
		if names := stagedTableNames(t, cfg); len(names) != 0 {
			t.Fatalf("%s left staged tables: %v", name, names)
		}
	}
}

// A rebuild waits for its turn, and stops waiting when its caller gives up.
func TestRebuildTurnHonoursCancellation(t *testing.T) {
	cfg := gate2Vault(t)
	release, _, err := takeRebuildTurn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := rebuildIndex(ctx, cfg); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a rebuild without its turn returned %v", err)
	}
	if _, err := rebuildIndex(withWaitLimit(context.Background(), time.Millisecond), cfg); err == nil || isIndexBusyErr(err) {
		t.Fatalf("a rebuild past its limit returned %v", err)
	}
	release()
	if _, err := rebuildIndex(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

// The marker of a write names the folder after the scope. When that folder is on
// disk in another case, the rebuild lists the note under the disk's spelling and
// must still retire the marker. Seen live: one such marker made a job rebuild the
// index about 2,200 times.
func TestRebuildRetiresAMarkerWithAnotherCase(t *testing.T) {
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	project := filepath.Join(memoriesRoot(cfg), "project")
	if err := os.MkdirAll(filepath.Join(project, "Sample"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, "sample")); err != nil {
		t.Skip("this file system tells the two folders apart")
	}
	m, op, err := createMemory(ctx, cfg, coreBIdxmem("", "project:sample", "insight", "Case", "casebody"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasOp(t, cfg, op.OpID) {
		t.Fatal("precondition: the write left no marker")
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if hasOp(t, cfg, op.OpID) {
		t.Fatalf("the marker of %s survived the rebuild that indexed it", filepath.Base(m.Path))
	}
	if got := searchIDs(t, cfg, "casebody"); len(got) != 1 {
		t.Fatalf("search: %v", got)
	}
}

// Notes that another process publishes after the draft must not send the slow model
// to work while the rebuild keeps every writer out.
func TestRebuildEmbedsLateNotesWithoutTheWriterLock(t *testing.T) {
	var cfg Config
	watch, underLock := false, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"name":"nomic-embed-text","digest":"d"}]}`))
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, _ *http.Request) {
		if watch {
			db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath(cfg))+"?_txlock=immediate&_pragma=busy_timeout(0)")
			if err != nil {
				t.Error(err)
				return
			}
			defer db.Close()
			if tx, err := db.Begin(); err != nil {
				underLock++
			} else {
				_ = tx.Rollback()
			}
		}
		_, _ = w.Write([]byte(`{"embedding":[1,0,0,0]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg = gate2Vault(t)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	add := func(name string, n int) {
		for i := range n {
			if err := writeMemory(cfg, Memory{ID: fmt.Sprint(name, i), Scope: "global", Type: "note", Title: name, Text: fmt.Sprint(name, " body ", i), CreatedAt: "2026-10-01T00:00:00Z"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("early", 3)
	for name, rebuild := range map[string]func() (int, error){
		"full":    func() (int, error) { return rebuildIndex(testCtx(t), cfg) },
		"refresh": func() (int, error) { return refreshIndex(testCtx(t), cfg) },
	} {
		if _, err := rebuildIndex(testCtx(t), cfg); err != nil {
			t.Fatal(err)
		}
		afterDraft(t, func(Config) { add("late"+name, 4*lateEmbeds); watch = true })
		n, err := rebuild()
		if err != nil {
			t.Fatal(err)
		}
		watch = false
		if underLock > 0 {
			t.Errorf("%s: %d of %d late notes were embedded under the writer lock", name, underLock, 4*lateEmbeds)
		}
		db, err := sql.Open("sqlite", roIndexDSN(cfg))
		if err != nil {
			t.Fatal(err)
		}
		var vectors int
		if err := db.QueryRow(`SELECT COUNT(*) FROM mem_vectors`).Scan(&vectors); err != nil || vectors != n {
			t.Errorf("%s: %d vectors for %d notes, %v", name, vectors, n, err)
		}
		_ = db.Close()
	}
}

// Without a usable index a write runs a rebuild itself. Its wait for the rebuild of
// another process must keep the limit of a write.
func TestWriteOnAColdIndexKeepsItsLimit(t *testing.T) {
	old := writeWaitLimit
	writeWaitLimit = 200 * time.Millisecond
	t.Cleanup(func() { writeWaitLimit = old })
	cfg := gate2Vault(t)
	m := gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Cold", "coldbody"))
	if err := os.Remove(dbPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	release, _, err := takeRebuildTurn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := indexUpsert(ctx, cfg, m); err == nil || ctx.Err() != nil {
		t.Fatalf("the write did not stop at its limit: %v", err)
	}
	if _, err := indexDelete(ctx, cfg, m.ID); err == nil || ctx.Err() != nil {
		t.Fatalf("the delete did not stop at its limit: %v", err)
	}
}

// Two processes can share an index and keep their state apart.
func TestRebuildIsSeenFromAnotherStateFolder(t *testing.T) {
	cfg := gate2Vault(t)
	other := cfg
	other.StateDir = t.TempDir()
	release, _, err := takeRebuildTurn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !otherRebuildAlive(other, "") {
		t.Error("a live rebuild was not seen")
	}
	release()
	if otherRebuildAlive(other, "") {
		t.Error("a rebuild was seen after its end")
	}
}

// Commitments say whether a source was stale. A draft from before a source went
// stale must not be stored after it.
func TestDraftCommitmentsNeedTheSameSourceState(t *testing.T) {
	cfg := gate2Vault(t)
	now := indexClock().UTC()
	sure := commitmentSnapshotUncertain(cfg, now)
	d := &rebuildDraft{key: "k", at: now, uncertain: sure, commitments: []Commitment{{Summary: "from the draft"}}}
	if got := d.commitmentsFor("k", governance{}, corpus{}, cfg, now); len(got) != 1 {
		t.Fatalf("an unchanged draft was not used: %v", got)
	}
	d.uncertain = !sure
	if got := d.commitmentsFor("k", governance{}, corpus{}, cfg, now); len(got) != 0 {
		t.Fatalf("a draft with another source state was used: %v", got)
	}
}

// A note that lands after the draft makes the rebuild of a large vault derive the
// graph and the commitments again. It must let the writers in for that, and it must
// still end while notes keep coming.
func TestLateNoteIsDerivedWithoutTheWriterLock(t *testing.T) {
	stageAlways(t)
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Early", "earlybody"))
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for _, late := range []int{1, 100} {
		drafts := 0
		testHookRebuildDrafted = func(c Config) {
			db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath(c))+"?_txlock=immediate&_pragma=busy_timeout(0)")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tx, err := db.Begin()
			if err != nil {
				t.Fatalf("draft %d was made under the writer lock: %v", drafts, err)
			}
			_ = tx.Rollback()
			if drafts++; drafts <= late {
				gate2Write(t, c, coreBIdxmem("", "global", "insight", fmt.Sprint("Late ", late, drafts), fmt.Sprint("latebody", late, "x", drafts)))
			}
		}
		_, err := rebuildIndex(ctx, cfg)
		testHookRebuildDrafted = nil
		if err != nil {
			t.Fatal(err)
		}
		if want := 1 + min(late, derivePasses); drafts != want {
			t.Errorf("%d late notes: %d drafts, want %d", late, drafts, want)
		}
		got := indexContents(t, cfg)
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		requireSameIndex(t, fmt.Sprint(late, " late notes"), got, indexContents(t, cfg))
	}
}

// failTurnLock makes every try for the turn end with err.
func failTurnLock(t *testing.T, err error) *int {
	t.Helper()
	tries, old := 0, tryTurnLock
	tryTurnLock = func(*os.File) error { tries++; return err }
	t.Cleanup(func() { tryTurnLock = old })
	return &tries
}

// A folder without file locks, such as some network folders, must not stop a
// rebuild or hold up a write: SQLite still protects the data.
func TestRebuildGoesOnWhereFilesHaveNoLocks(t *testing.T) {
	stageAlways(t)
	cfg := gate2Vault(t)
	ctx := testCtx(t)
	gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Plain", "plainbody"))
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	unsupported := []error{errors.ErrUnsupported, syscall.ENOTSUP}
	if runtime.GOOS != "windows" {
		unsupported = append(unsupported, syscall.ENOLCK)
	}
	for _, lockErr := range unsupported {
		tries := failTurnLock(t, lockErr)
		ran := afterDraft(t, func(c Config) {
			if names := stagedTableNames(t, c); len(names) != 0 {
				t.Errorf("%v: a rebuild without the turn staged %v", lockErr, names)
			}
		})
		if _, err := rebuildIndex(ctx, cfg); err != nil || *tries != 1 || !*ran {
			t.Errorf("%v: rebuild returned %v after %d tries", lockErr, err, *tries)
		}
		if rebuildTurnTaken(cfg) {
			t.Errorf("%v: a writer would wait for a rebuild that does not run", lockErr)
		}
		if got := searchIDs(t, cfg, "plainbody"); len(got) != 1 {
			t.Errorf("%v: search: %v", lockErr, got)
		}
	}
}

// Only a lock that somebody has is worth a wait.
func TestRebuildReportsABrokenLockAtOnce(t *testing.T) {
	cfg := gate2Vault(t)
	broken := errors.New("broken lock")
	tries := failTurnLock(t, broken)
	if _, err := rebuildIndex(testCtx(t), cfg); !errors.Is(err, broken) || *tries != 1 {
		t.Errorf("rebuild returned %v after %d tries", err, *tries)
	}
	if rebuildTurnTaken(cfg) {
		t.Error("a broken lock counts as a live rebuild")
	}
}

func TestRebuildWaitsForAHeldTurn(t *testing.T) {
	cfg := gate2Vault(t)
	release, _, err := takeRebuildTurn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tries, real := 0, tryTurnLock
	t.Cleanup(func() { tryTurnLock = real })
	tryTurnLock = func(f *os.File) error { // the system's own answer to a held lock
		if tries++; tries == 3 {
			release()
		}
		return real(f)
	}
	if _, err := rebuildIndex(testCtx(t), cfg); err != nil || tries < 3 {
		t.Fatalf("rebuild returned %v after %d tries", err, tries)
	}
}

// The draft only guesses what the locked part will need. An index that goes away
// in between costs time, not the rebuild.
func TestRefreshSurvivesAnIndexThatGoesAwayDuringItsDraft(t *testing.T) {
	for _, minimum := range []int{0, 1 << 30} {
		old := stageMinimum
		stageMinimum = minimum
		t.Cleanup(func() { stageMinimum = old })
		cfg := gate2Vault(t)
		ctx := testCtx(t)
		gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Again", "againbody"))
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		ran := false
		testHookDraftGuess = func(c Config) {
			testHookDraftGuess, ran = nil, true
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Remove(dbPath(c) + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
		}
		t.Cleanup(func() { testHookDraftGuess = nil })
		if _, err := refreshIndex(ctx, cfg); err != nil || !ran {
			t.Fatalf("minimum %d: refresh returned %v, index removed: %v", minimum, err, ran)
		}
		if got := searchIDs(t, cfg, "againbody"); len(got) != 1 {
			t.Fatalf("minimum %d: search: %v", minimum, got)
		}
	}
}

// A batch holds the writer lock until all of its text is in, so long notes must
// make it shorter.
func TestStageBatchesAreLimitedByText(t *testing.T) {
	notes := func(n, size int) []Memory {
		mems := make([]Memory, n)
		for i := range mems {
			mems[i].Text = strings.Repeat("x", size)
		}
		return mems
	}
	for _, c := range []struct{ n, size, want int }{
		{0, 0, 0}, {3, 10, 3}, {stageBatch, 10, stageBatch}, {stageBatch + 1, 10, stageBatch},
		{100, stageBatchText / 4, 4}, {3, stageBatchText + 1, 1},
	} {
		if got := stageBatchLen(notes(c.n, c.size)); got != c.want {
			t.Errorf("%d notes of %d bytes: a batch of %d, want %d", c.n, c.size, got, c.want)
		}
	}
}
