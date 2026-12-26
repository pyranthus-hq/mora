package mora

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/disposition"
)

func scanNote(t *testing.T, cfg Config, name, id, scope, typ, meta, body string) string {
	t.Helper()
	path := filepath.Join(cfg.VaultDir, "memories", name+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("---\nid: %s\nscope: %q\ntype: %s\ntitle: t\nsource: manual\ncreated_at: \"2026-01-02T03:04:05Z\"\n", id, scope, typ)
	if meta != "" {
		text += "meta: " + meta + "\n"
	}
	if err := os.WriteFile(path, []byte(text+"---\n\n"+body+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// settle moves a file's stamp out of the window in which it is not trusted.
func settle(t *testing.T) {
	t.Helper()
	time.Sleep(fileStampSettle + 50*time.Millisecond)
}

func scanIDs(t *testing.T, cfg Config) string {
	t.Helper()
	records, err := correctionRecords(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range records {
		ids = append(ids, m.ID+"="+m.Text)
	}
	return strings.Join(ids, ",")
}

// The projection over the few records that matter must equal the projection
// over the whole vault, for duplicate ids, wrong scopes, missing targets,
// corrections of corrections, tombstones and broken files.
func TestCorrectionRecordsProjectLikeTheWholeVault(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for round := range 30 {
		cfg := seedScanVault(t)
		scopes := []string{"personal", "global"}
		verdicts := []string{"done", "outdated", "keep", "not-context", "bogus", ""}
		for i := range 40 {
			id := fmt.Sprintf("m%d", rng.IntN(25))
			typ, meta := "note", ""
			if rng.IntN(3) == 0 {
				typ = "correction"
				meta = fmt.Sprintf(`{"target":"m%d","disposition":%q}`, rng.IntN(30), verdicts[rng.IntN(len(verdicts))])
			}
			path := scanNote(t, cfg, fmt.Sprintf("n%02d", i), id, scopes[rng.IntN(2)], typ, meta, "body")
			if rng.IntN(12) == 0 {
				if err := os.WriteFile(path, []byte("broken"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		files, err := allMemoryFiles(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var whole []Memory
		for _, path := range files {
			if m, err := parseVaultMemory(cfg, path); err == nil && m.DeletedAt == "" {
				whole = append(whole, m)
			}
		}
		few, err := correctionRecords(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := disposition.Project(few, now), disposition.Project(whole, now); !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: got %v want %v", round, got, want)
		}
	}
}

func TestCorrectionRecordsSeeEveryKindOfEdit(t *testing.T) {
	cfg := seedScanVault(t)
	scanNote(t, cfg, "target", "a", "personal", "note", "", "one")
	scanNote(t, cfg, "other", "b", "personal", "note", "", "other")
	fix := scanNote(t, cfg, "fix", "c", "personal", "correction", `{"target":"a","disposition":"done"}`, "fix")
	settle(t)
	if got := scanIDs(t, cfg); got != "c=fix,a=one" {
		t.Fatalf("first scan: %s", got)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if !(*correctionHeads.Load())[fix].stamp.valid {
			t.Fatal("a settled file must keep its stamp")
		}
	}

	// Same size and the old modification time: only the change time differs. The
	// note becomes a correction, because a file that was one already is read in
	// full on every call.
	hidden := scanNote(t, cfg, "hidden", "e", "personal", "commitment", `{"target":"b"}`, "hidden")
	settle(t)
	if got := scanIDs(t, cfg); got != "c=fix,a=one" {
		t.Fatalf("before the hidden edit: %s", got)
	}
	info, err := os.Stat(hidden)
	if err != nil {
		t.Fatal(err)
	}
	scanNote(t, cfg, "hidden", "e", "personal", "correction", `{"target":"b"}`, "hidden")
	if err := os.Chtimes(hidden, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	settle(t) // or the read would come from the young stamp and not from the change time
	if got := scanIDs(t, cfg); got != "c=fix,e=hidden,b=other,a=one" {
		t.Fatalf("after an edit that hides itself: %s", got)
	}
	if err := os.Remove(hidden); err != nil {
		t.Fatal(err)
	}
	scanNote(t, cfg, "fix", "c", "personal", "correction", `{"target":"b","disposition":"done"}`, "fix")
	if got := scanIDs(t, cfg); got != "c=fix,b=other" {
		t.Fatalf("after an edit: %s", got)
	}

	// Two edits in quick succession, inside the settle window.
	scanNote(t, cfg, "fix", "c", "personal", "correction", `{"target":"a","disposition":"done"}`, "fix")
	if got := scanIDs(t, cfg); got != "c=fix,a=one" {
		t.Fatalf("after a quick edit: %s", got)
	}

	if err := os.Remove(fix); err != nil {
		t.Fatal(err)
	}
	if got := scanIDs(t, cfg); got != "" {
		t.Fatalf("after delete: %s", got)
	}
	scanNote(t, cfg, "new", "d", "personal", "correction", `{"target":"b","disposition":"done"}`, "new")
	if got := scanIDs(t, cfg); got != "d=new,b=other" {
		t.Fatalf("after create: %s", got)
	}
}

// A correction that moves to another note between the scan and the read must
// bring that other note with it.
func TestCorrectionRecordsUseOneVersionOfACorrection(t *testing.T) {
	cfg := seedScanVault(t)
	scanNote(t, cfg, "one", "a", "personal", "note", "", "one")
	scanNote(t, cfg, "two", "b", "personal", "note", "", "two")
	scanNote(t, cfg, "fix", "c", "personal", "correction", `{"target":"a","disposition":"not-context"}`, "fix")
	scanNote(t, cfg, "zed", "d", "personal", "note", "", "zed")
	settle(t)
	scanIDs(t, cfg) // now the heads are known, and the next call loads every record after its scan
	t.Cleanup(func() { testHookCorrectionScan = nil })
	testHookCorrectionScan = func() {
		scanNote(t, cfg, "fix", "c", "personal", "correction", `{"target":"b","disposition":"not-context"}`, "fix")
		// The new target became a correction itself, so its target counts too.
		scanNote(t, cfg, "two", "b", "personal", "correction", `{"target":"d","disposition":"done"}`, "two")
	}
	want := "c=fix,b=two,d=zed"
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		want = "c=fix,a=one" // no heads there: the scan itself read the correction, once
	}
	if got := scanIDs(t, cfg); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Parsed notes wait for their turn only up to a total size, whatever their number.
func TestEachVaultMemoryHoldsLittleText(t *testing.T) {
	cfg := seedScanVault(t)
	const n = 4
	for i := range n {
		scanNote(t, cfg, fmt.Sprintf("n%d", i), fmt.Sprintf("id%d", i), "personal", "note", "", strings.Repeat("x", vaultScanBytes*2/3))
	}
	files, err := allMemoryFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	eachVaultMemory(cfg, files, func(m Memory, err error) {
		if err != nil {
			t.Fatal(err)
		}
		if len(got) == 0 { // a note that was read already would keep its long text
			for i := 1; i < n; i++ {
				scanNote(t, cfg, fmt.Sprintf("n%d", i), fmt.Sprintf("id%d", i), "personal", "note", "", "short")
			}
		}
		got = append(got, fmt.Sprintf("%s:%t", m.ID, m.Text == "short"))
	})
	if want := "id0:false id1:true id2:true id3:true"; strings.Join(got, " ") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}

// The size limit cuts a window of large files after a few of them. The files
// after the cut must not be asked for their size again and again.
func TestEachVaultMemoryStatsEachFileOnce(t *testing.T) {
	cfg := seedScanVault(t)
	const n = 24
	for i := range n {
		path := scanNote(t, cfg, fmt.Sprintf("n%02d", i), fmt.Sprintf("id%02d", i), "personal", "note", "", "x")
		if err := os.Truncate(path, vaultScanBytes/2); err != nil {
			t.Fatal(err)
		}
	}
	files, err := allMemoryFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var stats atomic.Int32
	t.Cleanup(func() { vaultLstat = os.Lstat })
	vaultLstat = func(path string) (os.FileInfo, error) {
		stats.Add(1)
		return os.Lstat(path)
	}
	eachVaultMemory(cfg, files, func(Memory, error) {})
	if got := stats.Load(); got != n {
		t.Fatalf("%d stats for %d files", got, n)
	}
}

// Main warns about a damaged meta line each time it reads the vault. A
// long-running process must go on doing so, not only on its first call.
func TestCorrectionRecordsWarnAboutCorruptMetaOnEveryCall(t *testing.T) {
	cfg := seedScanVault(t)
	scanNote(t, cfg, "note", "a", "personal", "note", `{"x":`, "note")
	scanNote(t, cfg, "fix", "b", "personal", "correction", `{"target":`, "fix")
	settle(t)
	for call := range 3 {
		out := captureStderr(t, func() { scanIDs(t, cfg) })
		for _, name := range []string{"note.md", "fix.md"} {
			if got := strings.Count(out, name+": meta frontmatter is corrupt"); got != 1 {
				t.Fatalf("call %d: %d warnings about %s: %q", call, got, name, out)
			}
		}
	}
}

func TestCorrectionHeadForgetsAFailedRead(t *testing.T) {
	_, err := parseVaultMemory(Config{}, filepath.Join(t.TempDir(), "absent.md"))
	if err == nil {
		t.Fatal("want a read error")
	}
	if h := newCorrectionHead(Memory{}, err, fileStamp{valid: true}); h.stamp.valid {
		t.Fatal("a read error must not be remembered")
	}
}

func TestEachVaultMemoryKeepsFileOrder(t *testing.T) {
	cfg := seedScanVault(t)
	n := vaultScanChunk + 40
	for i := range n {
		scanNote(t, cfg, fmt.Sprintf("n%04d", i), fmt.Sprintf("id%04d", i), "personal", "note", "", "x")
	}
	files, err := allMemoryFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	i := 0
	eachVaultMemory(cfg, files, func(m Memory, err error) {
		if err != nil || m.Path != files[i] {
			t.Fatalf("position %d: %q, %v", i, m.Path, err)
		}
		i++
	})
	if i != n {
		t.Fatalf("got %d of %d", i, n)
	}
}

func seedScanVault(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{VaultDir: filepath.Join(root, "vault"), DataDir: filepath.Join(root, "data"), StateDir: filepath.Join(root, "state")}
}
