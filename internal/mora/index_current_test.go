package mora

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// syncSkipFixture is a synced file source whose next sync has nothing to write.
type syncSkipFixture struct {
	cfg  Config
	docs string
}

func newSyncSkipFixture(t *testing.T) syncSkipFixture {
	t.Helper()
	withTempHome(t)
	run(t, "init")
	f := syncSkipFixture{cfg: mustConfig(t), docs: t.TempDir()}
	for name, body := range map[string]string{"a.md": "# A\nfirst synthetic file\n", "b.md": "# B\nsecond synthetic file\n"} {
		if err := os.WriteFile(filepath.Join(f.docs, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := saveSources(f.cfg, []Source{{Name: "docs", Type: "filesystem", Path: f.docs, Scope: "personal", Enabled: genericutil.Ptr(true)}}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	return f
}

func (f syncSkipFixture) sync(t *testing.T) {
	t.Helper()
	if _, err := backfillEnabledFilesystem(testCtx(t), f.cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// rebuilds counts the index rebuilds that fn starts.
func (f syncSkipFixture) rebuilds(t *testing.T, fn func()) int {
	t.Helper()
	count := func() int {
		files, err := filepath.Glob(filepath.Join(f.cfg.StateDir, "operations", string(operationKindIndexRebuild), "op_*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	before := count()
	fn()
	return count() - before
}

func (f syncSkipFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", rwIndexDSN(f.cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestSyncWithNothingNewSkipsRebuild(t *testing.T) {
	f := newSyncSkipFixture(t)
	generation := gate2ReadMeta(t, f.cfg)["commitments_generation"]
	for range 2 {
		if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
			t.Fatalf("an unchanged sync started %d rebuilds, want 0", n)
		}
	}
	if got := gate2ReadMeta(t, f.cfg)["commitments_generation"]; got != generation {
		t.Fatal("an unchanged sync rewrote the index")
	}
	if got := indexHealthOf(f.cfg, indexClock()).State; got != idxFresh {
		t.Fatalf("index state after a skipped rebuild = %q, want fresh", got)
	}
}

// Every case leaves the sync itself with nothing to write, except where a file
// changed. The sync must rebuild all the same and end with a current index.
func TestSyncRebuildsWhenIndexIsNotProvablyCurrent(t *testing.T) {
	edit := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	vaultFiles := func(t *testing.T, f syncSkipFixture) []string {
		t.Helper()
		files, err := allMemoryFiles(f.cfg)
		if err != nil || len(files) != 2 {
			t.Fatalf("vault files = %v, %v; want 2", files, err)
		}
		return files
	}
	cases := map[string]func(t *testing.T, f *syncSkipFixture){
		"pending write": func(t *testing.T, f *syncSkipFixture) {
			if _, err := markIndexDirty(testCtx(t), f.cfg, pendingOp{Kind: opKindWrite, Path: vaultFiles(t, *f)[0]}); err != nil {
				t.Fatal(err)
			}
		},
		"index missing": func(t *testing.T, f *syncSkipFixture) {
			if err := os.Remove(dbPath(f.cfg)); err != nil {
				t.Fatal(err)
			}
		},
		"index from an older schema": func(t *testing.T, f *syncSkipFixture) {
			f.exec(t, `PRAGMA user_version = 1`)
		},
		"index from an older binary": func(t *testing.T, f *syncSkipFixture) {
			// It rewrites the generation and does not know the inputs row.
			f.exec(t, `UPDATE index_meta SET value='another generation' WHERE key='commitments_generation'`)
		},
		"index without the inputs row": func(t *testing.T, f *syncSkipFixture) {
			f.exec(t, `DELETE FROM index_meta WHERE key=?`, metaRebuildInputs)
		},
		"source file deleted": func(t *testing.T, f *syncSkipFixture) {
			if err := os.Remove(filepath.Join(f.docs, "b.md")); err != nil {
				t.Fatal(err)
			}
		},
		"vault file deleted by hand": func(t *testing.T, f *syncSkipFixture) {
			if err := os.Remove(vaultFiles(t, *f)[0]); err != nil {
				t.Fatal(err)
			}
		},
		"vault file edited by hand": func(t *testing.T, f *syncSkipFixture) {
			p := vaultFiles(t, *f)[0]
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			edit(t, p, string(b)+"\nhand edit\n")
		},
		"earlier sync wrote records but its rebuild failed": func(t *testing.T, f *syncSkipFixture) {
			edit(t, filepath.Join(f.docs, "c.md"), "# C\nthird synthetic file\n")
			canceled, cancel := context.WithCancel(testCtx(t))
			defer cancel()
			orig := ingestSourceFn
			defer func() { ingestSourceFn = orig }()
			ingestSourceFn = func(ctx context.Context, cfg Config, s Source, out io.Writer) (sourceIngestResult, error) {
				r, err := orig(ctx, cfg, s, out)
				cancel() // the records are written; the rebuild now fails
				return r, err
			}
			if _, err := backfillEnabledFilesystem(canceled, f.cfg, io.Discard); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted sync error = %v, want canceled", err)
			}
		},
		"governance ledger changed": func(t *testing.T, f *syncSkipFixture) {
			edit(t, governanceStore(f.cfg).Path(), `{"version":1,"entries":[]}`)
		},
		"config changed": func(t *testing.T, f *syncSkipFixture) {
			f.cfg.SelfEmails = append(f.cfg.SelfEmails, "owner@example.test")
		},
		"source went stale": func(t *testing.T, f *syncSkipFixture) {
			sources, err := loadSources(f.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := saveSources(f.cfg, append(sources, Source{Name: "gmail", Type: "gmail", Scope: "personal", Enabled: genericutil.Ptr(true)})); err != nil {
				t.Fatal(err)
			}
			synced := func(at time.Time) {
				stamp := at.UTC().Format(time.RFC3339)
				if err := memory.SaveStatus(googleStatusPath(f.cfg, "gmail"), &memory.SyncStatus{Source: "gmail", LastSynced: stamp, LastSuccessAt: stamp, LastAttemptAt: stamp}); err != nil {
					t.Fatal(err)
				}
			}
			synced(time.Now())
			f.sync(t)
			if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
				t.Fatalf("setup: with every source healthy the sync started %d rebuilds, want 0", n)
			}
			synced(time.Now().AddDate(-1, 0, 0))
		},
		"decision review date passed": func(t *testing.T, f *syncSkipFixture) {
			f.exec(t, `UPDATE index_meta SET value=? WHERE key=?`, indexClock().Add(-time.Second).UTC().Format(time.RFC3339Nano), metaRebuildValidUntil)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSyncSkipFixture(t)
			change(t, &f)
			if n := f.rebuilds(t, func() { f.sync(t) }); n != 1 {
				t.Fatalf("the sync started %d rebuilds, want 1", n)
			}
			if ok, critical := indexMatchesVault(f.cfg); !ok || critical {
				t.Fatal("the index does not match the vault after the sync")
			}
			if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
				t.Fatalf("the sync after that started %d rebuilds, want 0", n)
			}
		})
	}
}

// A page overwritten in place still lets the metadata reads succeed.
func TestSyncDoesNotTrustDamagedIndex(t *testing.T) {
	for _, table := range []string{"edges", "memories", "memories_fts_data", "memories_fts_content"} {
		t.Run(table, func(t *testing.T) { damagedIndexIsNotCurrent(t, table) })
	}
}

func damagedIndexIsNotCurrent(t *testing.T, table string) {
	f := newSyncSkipFixture(t)
	db, err := sql.Open("sqlite", rwIndexDSN(f.cfg))
	if err != nil {
		t.Fatal(err)
	}
	var page, size int64
	if err := db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE name=?`, table).Scan(&page); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	file, err := os.OpenFile(dbPath(f.cfg), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	junk := make([]byte, size)
	for i := range junk {
		junk[i] = 0xA5
	}
	if _, err := file.WriteAt(junk, (page-1)*size); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if got := indexHealthOf(f.cfg, indexClock()).State; got != idxFresh {
		t.Fatalf("setup: health reads %q; the damage must be one that health misses", got)
	}
	if indexIsCurrent(testCtx(t), f.cfg) {
		t.Fatal("a damaged index counts as current")
	}
}

// Damage inside a full-text index can pass every check, so a full rebuild must
// run at least once a day and heal it.
func TestSyncRebuildsOnceADayToHealFullText(t *testing.T) {
	stamp := func(age time.Duration) string { return indexClock().Add(-age).UTC().Format(time.RFC3339Nano) }
	const set = `UPDATE index_meta SET value=? WHERE key=?`
	for name, tc := range map[string]struct {
		query string
		args  []any
		want  int
	}{
		"under a day old": {set, []any{stamp(23 * time.Hour), metaFullRebuildAt}, 0},
		"over a day old":  {set, []any{stamp(25 * time.Hour), metaFullRebuildAt}, 1},
		"in the future":   {set, []any{stamp(-time.Hour), metaFullRebuildAt}, 1},
		"unreadable":      {set, []any{"yesterday", metaFullRebuildAt}, 1},
		"missing":         {`DELETE FROM index_meta WHERE key=?`, []any{metaFullRebuildAt}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSyncSkipFixture(t)
			found := func() int {
				res, err := searchMemories(testCtx(t), f.cfg, "synthetic", "", 8)
				if err != nil {
					t.Fatal(err)
				}
				return len(res)
			}
			if n := found(); n != 2 {
				t.Fatalf("setup: search finds %d notes, want 2", n)
			}
			f.breakFullTextTerm(t, "ynthet", "ynthez")
			if n := found(); n != 0 {
				t.Fatalf("setup: search still finds %d notes", n)
			}
			f.exec(t, tc.query, tc.args...)
			if n := f.rebuilds(t, func() { f.sync(t) }); n != tc.want {
				t.Fatalf("the sync started %d rebuilds, want %d", n, tc.want)
			}
			if tc.want == 0 {
				return
			}
			if n := found(); n != 2 {
				t.Fatalf("after the daily rebuild search finds %d notes, want 2", n)
			}
			if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
				t.Fatalf("the sync after that started %d rebuilds, want 0", n)
			}
		})
	}
}

// breakFullTextTerm renames a term inside the stored full-text index. The pages
// stay well formed, so only a comparison of index and text can tell.
func (f syncSkipFixture) breakFullTextTerm(t *testing.T, from, to string) {
	t.Helper()
	db, err := sql.Open("sqlite", rwIndexDSN(f.cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, block FROM memories_fts_data`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	broken := map[int64][]byte{}
	for rows.Next() {
		var id int64
		var block []byte
		if err := rows.Scan(&id, &block); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(block, []byte(from)) {
			broken[id] = bytes.ReplaceAll(block, []byte(from), []byte(to))
		}
	}
	if err := rows.Err(); err != nil || len(broken) == 0 {
		t.Fatalf("no stored block holds %q (%v)", from, err)
	}
	rows.Close()
	for id, block := range broken {
		if _, err := db.Exec(`UPDATE memories_fts_data SET block=? WHERE id=?`, block, id); err != nil {
			t.Fatal(err)
		}
	}
}

// A journal that cannot be opened may be the trace of an interrupted sync.
func TestUnreadableIngestJournalIsNotCurrent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not deny reads on Windows")
	}
	f := newSyncSkipFixture(t)
	journal := ingestpkg.JournalPath(f.cfg, "filesystem@docs")
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if !indexIsCurrent(testCtx(t), f.cfg) {
		t.Fatal("setup: a source folder without a journal must not matter")
	}
	if err := os.WriteFile(journal, []byte("run op_synthetic 2026-01-01T00:00:00Z\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(journal, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(journal, 0o600) })
	if _, err := os.ReadFile(journal); err == nil {
		t.Skip("this user can read a file with mode 0")
	}
	if got := indexHealthOf(f.cfg, indexClock()).State; got != idxFresh {
		t.Fatalf("setup: health reads %q; the journal must be one that health misses", got)
	}
	if indexIsCurrent(testCtx(t), f.cfg) {
		t.Fatal("an index beside an unreadable journal counts as current")
	}
	if _, err := backfillEnabledFilesystem(testCtx(t), f.cfg, io.Discard); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("sync error = %v, want the unreadable journal to surface", err)
	}
}

// Two builds of one commit with different local edits share version and commit.
func TestSyncRebuildsForAnotherBuildOfTheSameCommit(t *testing.T) {
	version, commit, binary := BuildVersion, BuildCommit, runningBinary
	t.Cleanup(func() { BuildVersion, BuildCommit, runningBinary = version, commit, binary })
	BuildVersion, BuildCommit = "v1.2.3-dirty", "0123abcd"

	f := newSyncSkipFixture(t)
	if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
		t.Fatalf("the same build started %d rebuilds, want 0", n)
	}
	runningBinary = "1 1"
	if n := f.rebuilds(t, func() { f.sync(t) }); n != 1 {
		t.Fatalf("another build started %d rebuilds, want 1", n)
	}
	if n := f.rebuilds(t, func() { f.sync(t) }); n != 0 {
		t.Fatalf("the second sync of that build started %d rebuilds, want 0", n)
	}

	// An unknown binary signs nothing, so every sync rebuilds.
	runningBinary = ""
	for range 2 {
		if n := f.rebuilds(t, func() { f.sync(t) }); n != 1 {
			t.Fatalf("an unknown build started %d rebuilds, want 1", n)
		}
		if got := gate2ReadMeta(t, f.cfg)[metaRebuildInputs]; got != "" {
			t.Fatalf("an unknown build stamped %q, want nothing", got)
		}
	}
}

// An install can replace the file while an old server still runs. The child
// process here is a copy of this test binary that replaces its own file.
func TestProcessKeepsBinaryFingerprintFromItsStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not replace the file of a running program")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const wantEnv = "MORA_TEST_START_FINGERPRINT"
	if want := os.Getenv(wantEnv); want != "" {
		// Replace the file before anything asks for the inputs.
		install := func(body string) {
			next := self + ".new"
			if err := os.WriteFile(next, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, self); err != nil {
				t.Fatal(err)
			}
		}
		install("one")
		if runningBinary != want {
			t.Fatalf("fingerprint after an install = %q, want %q from the start", runningBinary, want)
		}
		cfg := Config{StateDir: t.TempDir(), VaultDir: t.TempDir()}
		before, err := rebuildInputs(cfg, defaultEmbedder(), indexClock())
		if err != nil {
			t.Fatal(err)
		}
		install("another")
		after, err := rebuildInputs(cfg, defaultEmbedder(), indexClock())
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatal("an install changed the inputs of a process that already ran")
		}
		return
	}

	copied := filepath.Join(t.TempDir(), "mora.test")
	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copied, body, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(copied)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(testCtx(t), copied, "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=60s")
	cmd.Dir = filepath.Dir(copied)
	cmd.Env = preToolSubprocessEnv(t.TempDir(), fmt.Sprintf("%s=%d %d", wantEnv, info.Size(), info.ModTime().UnixNano()))
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func TestNextDecisionReview(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	decision := func(reviewBy string) Memory {
		return Memory{Type: "decision", Decision: &DecisionValidity{AsOf: "2025-01-01T00:00:00Z", Durability: decisionWorking, FlipConditions: []string{"x"}, ReviewBy: reviewBy}}
	}
	mems := []Memory{{Type: "fact"}, decision(""), decision("2025-06-01T00:00:00Z"), decision("2026-03-01T00:00:00Z"), decision("2026-02-01T00:00:00Z")}
	if got := nextDecisionReview(mems, now); got != "2026-02-01T00:00:00Z" {
		t.Fatalf("next review = %q", got)
	}
	if got := nextDecisionReview(mems[:3], now); got != "" {
		t.Fatalf("with no future review = %q, want empty", got)
	}
}
