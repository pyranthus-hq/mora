package mora

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		if step%3 != 0 {
			afterDraft(t, func(Config) { change(step + 100) })
		}
		stageMinimum = 0
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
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
	stagedNames := func() []string {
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
	leave := func() {
		db, err := sql.Open("sqlite", rwIndexDSN(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := stageTextTables(ctx, cfg, db, "", []Memory{coreBIdxmem("mem_x", "global", "insight", "Half", "halfbody")}); err != nil {
			t.Fatal(err)
		}
		if names := stagedNames(); !slices.Contains(names, "rebuild_memories_fts") {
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
		if names := stagedNames(); len(names) != 0 {
			t.Fatalf("%s left staged tables: %v", name, names)
		}
	}
}

// A rebuild waits for its turn, and stops waiting when its caller gives up.
func TestRebuildTurnHonoursCancellation(t *testing.T) {
	cfg := gate2Vault(t)
	release, err := takeRebuildTurn(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := rebuildIndex(ctx, cfg); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a rebuild without its turn returned %v", err)
	}
	if _, err := rebuildIndex(withTurnLimit(context.Background(), time.Millisecond), cfg); err == nil || isIndexBusyErr(err) {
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
	if err := os.MkdirAll(filepath.Join(project, "Experiments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, "experiments")); err != nil {
		t.Skip("this file system tells the two folders apart")
	}
	m, op, err := createMemory(ctx, cfg, coreBIdxmem("", "project:experiments", "insight", "Case", "casebody"))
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
