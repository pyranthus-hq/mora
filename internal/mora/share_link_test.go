package mora

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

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

func seedLinkConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{ConfigDir: root, VaultDir: filepath.Join(root, "vault"), DataDir: filepath.Join(root, "data"), StateDir: filepath.Join(root, "state")}
}
