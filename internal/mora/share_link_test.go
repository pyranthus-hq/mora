package mora

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/atomicio"
)

func linkTestEntries(t *testing.T, bodies ...string) []shareBlobEntry {
	t.Helper()
	var out []shareBlobEntry
	for i, body := range bodies {
		raw := []byte(fmt.Sprintf("---\nid: mem_%03d\nscope: global\ntype: fact\ntitle: Note\nsource: cli\ncreated_at: \"2026-01-01T00:00:00Z\"\n---\n\n%s\n", i, body))
		m, err := parseMemoryBytes("x.md", raw)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, shareBlobEntry{mem: m, body: raw})
	}
	return out
}

func sameInode(t *testing.T, a, b string) bool {
	t.Helper()
	x, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(x, y)
}

func TestShareGenerationLinksOnlyNotesThatDidNotChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links are not used on Windows")
	}
	ctx := context.Background()
	cfg := seedLinkConfig(t)
	first := linkTestEntries(t, "alpha", "beta", "gamma", "delta", "epsilon")
	if _, _, err := buildShareGenerationBounded(ctx, cfg, "acme", "gen-one", "", first, nil, nil); err != nil {
		t.Fatal(err)
	}
	old := shareGenCorpusDir(cfg, "acme", "gen-one")
	path := func(gen string, i int) string {
		return filepath.Join(shareGenCorpusDir(cfg, "acme", gen), fmt.Sprintf("mem_%03d.md", i))
	}
	// The published copy of note 2 was damaged at the same size, and note 3 was
	// replaced by a link to a file with the right bytes.
	damaged := bytes.Replace(first[2].body, []byte("gamma"), []byte("gamms"), 1)
	if err := os.WriteFile(path("gen-one", 2), damaged, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, first[3].body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path("gen-one", 3)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path("gen-one", 3)); err != nil {
		t.Fatal(err)
	}

	next := linkTestEntries(t, "alpha", "BETA", "gamma", "delta", "epsilon", "zeta")
	linked, _, err := buildShareGenerationBounded(ctx, cfg, "acme", "gen-two", old, next, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	written, _, err := buildShareGenerationBounded(ctx, cfg, "acme", "gen-three", "", next, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if linked != written {
		t.Fatalf("corpus digest %s with links, %s without", linked, written)
	}
	for i, want := range []bool{true, false, false, false, true} {
		if got := sameInode(t, path("gen-one", i), path("gen-two", i)); got != want {
			t.Errorf("note %d shared with the old generation: %t, want %t", i, got, want)
		}
	}
	for i, e := range next {
		info, err := os.Lstat(path("gen-two", i))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("note %d: %v, %v", i, info, err)
		}
		if got, _ := os.ReadFile(path("gen-two", i)); !bytes.Equal(got, e.body) {
			t.Fatalf("note %d holds %q", i, got)
		}
	}
	// Removing the old generation leaves the new one whole.
	if err := os.RemoveAll(shareGenDir(cfg, "acme", "gen-one")); err != nil {
		t.Fatal(err)
	}
	if again, err := corpusDigestOf(shareGenCorpusDir(cfg, "acme", "gen-two")); err != nil || again != linked {
		t.Fatalf("digest after removing the old generation: %s, %v", again, err)
	}
}

func TestShareGenerationFailsWhenOneNoteCannotBeSynced(t *testing.T) {
	cfg := seedLinkConfig(t)
	orig := atomicio.MarkerSyncFn
	t.Cleanup(func() { atomicio.MarkerSyncFn = orig })
	atomicio.MarkerSyncFn = func(f *os.File) error {
		if bytes.Contains([]byte(filepath.Base(f.Name())), []byte("mem_070")) {
			return errors.New("disk refused the sync")
		}
		return orig(f)
	}
	bodies := make([]string, 90)
	if _, _, err := buildShareGenerationBounded(context.Background(), cfg, "acme", "gen-one", "", linkTestEntries(t, bodies...), nil, nil); err == nil {
		t.Fatal("a failed sync must fail the build")
	}
}

// The names of the corpus files become durable by one sync of their directory.
// It must come after the last file and before the index, and its failure must
// stop the build.
func TestShareGenerationSyncsTheCorpusDirectory(t *testing.T) {
	cfg := seedLinkConfig(t)
	corpus := shareGenCorpusDir(cfg, "acme", "gen-one")
	origSync, origIndex := atomicio.SyncDirFn, rebuildShareIndexFn
	t.Cleanup(func() { atomicio.SyncDirFn, rebuildShareIndexFn = origSync, origIndex })
	refuse, indexed, files := true, false, 0
	atomicio.SyncDirFn = func(dir string) error {
		if dir != corpus {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		files = len(entries)
		if refuse {
			return errors.New("disk refused the sync")
		}
		return nil
	}
	rebuildShareIndexFn = func(ctx context.Context, path string, mems []Memory) error {
		indexed = true
		if files != len(mems) {
			t.Errorf("the directory was synced with %d of %d files", files, len(mems))
		}
		return origIndex(ctx, path, mems)
	}
	build := func() error {
		_, _, err := buildShareGenerationBounded(context.Background(), cfg, "acme", "gen-one", "", linkTestEntries(t, make([]string, 70)...), nil, nil)
		return err
	}
	if err := build(); err == nil || indexed {
		t.Fatalf("a failed directory sync must stop the build: %v, indexed %t", err, indexed)
	}
	refuse, files = false, 0
	if err := build(); err != nil {
		t.Fatal(err)
	}
}

// Windows never links: its files fail the permission check, and a refused link
// may not be removable.
func TestShareGenerationDoesNotTryLinksWhereTheyCannotWork(t *testing.T) {
	orig := shareLinksWork
	t.Cleanup(func() { shareLinksWork = orig })
	if want := runtime.GOOS != "windows"; shareLinksWork != want {
		t.Fatalf("links on %s: %t", runtime.GOOS, shareLinksWork)
	}
	shareLinksWork = false
	cfg := seedLinkConfig(t)
	entries := linkTestEntries(t, "alpha")
	parent := ""
	for _, gen := range []string{"gen-one", "gen-two"} {
		if _, _, err := buildShareGenerationBounded(context.Background(), cfg, "acme", gen, parent, entries, nil, nil); err != nil {
			t.Fatal(err)
		}
		parent = shareGenCorpusDir(cfg, "acme", gen)
	}
	file := entries[0].mem.ID + ".md"
	if sameInode(t, filepath.Join(shareGenCorpusDir(cfg, "acme", "gen-one"), file), filepath.Join(parent, file)) {
		t.Fatal("the note was linked")
	}
}

// A commit record that cannot be read stops the import before it builds
// anything, and the error names the record.
func TestShareImportReportsAnUnreadableCommitRecord(t *testing.T) {
	note := fixtureMemory("mem_20260601_000000_aaaaaaaa", "Keep", "kept")
	cfg, _, _ := subscribeGitShare(t, []Memory{note})
	head := mustHead(t, cfg, "neil")
	if err := os.WriteFile(shareCommitPath(cfg, "neil", head.Seq), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := buildAndCommitGeneration(context.Background(), cfg, shareSubscription{Name: "neil"}, "run-two", "", linkTestEntries(t, "alpha"), shareCommitParams{})
	if err == nil || !strings.Contains(err.Error(), "is corrupt") {
		t.Fatalf("import over a damaged record: %v", err)
	}
	if _, err := os.Stat(shareGenDir(cfg, "neil", "gen-run-two")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a generation was built: %v", err)
	}
}

// A folder that is a link leads out of the share. Nothing may be linked from
// there, even when the files hold the right bytes.
func TestShareGenerationLinksNothingFromALinkedFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links are not used on Windows")
	}
	for name, folder := range map[string]func(cfg Config) string{
		"corpus":     func(cfg Config) string { return shareGenCorpusDir(cfg, "acme", "gen-one") },
		"generation": func(cfg Config) string { return shareGenDir(cfg, "acme", "gen-one") },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := seedLinkConfig(t)
			entries := linkTestEntries(t, "alpha", "beta")
			if _, _, err := buildShareGenerationBounded(ctx, cfg, "acme", "gen-one", "", entries, nil, nil); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "outside")
			if err := os.Rename(folder(cfg), outside); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, folder(cfg)); err != nil {
				t.Fatal(err)
			}
			old := shareGenCorpusDir(cfg, "acme", "gen-one")
			if _, _, err := buildShareGenerationBounded(ctx, cfg, "acme", "gen-two", old, entries, nil, nil); err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				file := e.mem.ID + ".md"
				if sameInode(t, filepath.Join(old, file), filepath.Join(shareGenCorpusDir(cfg, "acme", "gen-two"), file)) {
					t.Fatalf("%s is shared with a folder outside the share", file)
				}
			}
		})
	}
}

// Two generations can share a note's file, so an edit by hand in the old one
// reaches the new one. Reads must refuse the changed corpus, and the next pull
// must write that note again, also when the publisher sent nothing new.
func TestSharePullRepairsANoteEditedInTheOldGeneration(t *testing.T) {
	kept := fixtureMemory("mem_20260601_000000_aaaaaaaa", "Keep", "kept")
	other := fixtureMemory("mem_20260601_000001_bbbbbbbb", "Edit", "before")
	for name, publish := range map[string]bool{"nothing new": false, "a new version": true} {
		t.Run(name, func(t *testing.T) {
			cfg, id, remote := subscribeGitShare(t, []Memory{kept, other})
			old := mustHead(t, cfg, "neil")
			second := other
			second.Text = "after"
			commitShareRemote(t, remote, id.Recipient(), []Memory{kept, second})
			pullNeil(t, cfg)
			head := mustHead(t, cfg, "neil")
			path := func(gen string) string { return filepath.Join(shareGenCorpusDir(cfg, "neil", gen), kept.ID+".md") }
			if runtime.GOOS != "windows" && !sameInode(t, path(old.Gen), path(head.Gen)) {
				t.Fatal("the fixture needs a shared file")
			}
			want, err := os.ReadFile(path(head.Gen))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path(old.Gen), bytes.Replace(want, []byte("kept"), []byte("evil"), 1), 0o644); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if h := shareHealthOne(cfg, "neil", time.Now()); h.State == healthFresh {
					t.Fatalf("health must see the edit: %+v", h)
				}
				if m, ok := findSharedMemory(cfg, kept.ID); ok {
					t.Fatalf("a changed corpus is still served: %q", m.Text)
				}
			}
			if publish {
				second.Text = "later"
				commitShareRemote(t, remote, id.Recipient(), []Memory{kept, second})
			}
			pullNeil(t, cfg)
			if h := shareHealthOne(cfg, "neil", time.Now()); h.State != healthFresh {
				t.Fatalf("health after the next pull: %+v", h)
			}
			if got, err := os.ReadFile(path(mustHead(t, cfg, "neil").Gen)); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("the note was not repaired: %q, %v", got, err)
			}
			if m, ok := findSharedMemory(cfg, second.ID); !ok || m.Text != second.Text {
				t.Fatalf("other note: %q, %t", m.Text, ok)
			}
		})
	}
}

func seedLinkConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{ConfigDir: root, VaultDir: filepath.Join(root, "vault"), DataDir: filepath.Join(root, "data"), StateDir: filepath.Join(root, "state")}
}
