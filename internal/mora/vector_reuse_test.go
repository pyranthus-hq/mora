package mora

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// textOllama answers with a vector that depends on the text, and counts how
// many texts it was asked for.
type textOllama struct {
	digest string
	asked  int
	probes int // questions for the model's digest
}

func (o *textOllama) start(t *testing.T) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, _ *http.Request) {
		o.probes++
		fmt.Fprintf(w, `{"models":[{"name":"nomic-embed-text:latest","digest":%q}]}`, o.digest)
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Prompt string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		o.asked++
		vec := make([]float64, 0, 32)
		for _, b := range sha256.Sum256([]byte(o.digest + in.Prompt)) {
			vec = append(vec, float64(b)+1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": vec})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
}

func execIndex(t *testing.T, cfg Config, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshKeepsSemanticVectorsOnlyWhileTheirTextIsKnown(t *testing.T) {
	ctx := context.Background()
	o := &textOllama{digest: "one"}
	o.start(t)
	cfg := seedRefreshVault(t)
	const n = 6
	id := func(i int) string { return fmt.Sprintf("gmail_thread/%02d", i) }
	name := func(i int) string { return fmt.Sprintf("f%02d", i) }
	for i := range n {
		refreshFixtureFile(t, cfg, name(i), id(i), fmt.Sprint("first text ", i), false)
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	// upsert writes the file and reflects its new text, as an authored write does.
	upsert := func(i int, words string) {
		t.Helper()
		refreshFixtureFile(t, cfg, name(i), id(i), words, false)
		m, err := parseVaultMemory(cfg, cfg.VaultDir+"/sources/gmail/"+name(i)+".md")
		if err != nil {
			t.Fatal(err)
		}
		if err := indexUpsert(ctx, cfg, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		name  string
		do    func()
		asked int
	}{
		{"nothing changed", func() {}, 0},
		{"a file changed outside Mora", func() { refreshFixtureFile(t, cfg, name(1), id(1), "other text", false) }, 1},
		{"a new file", func() { refreshFixtureFile(t, cfg, name(n), id(n), "new", false) }, 1},
		{"a tombstone", func() { refreshFixtureFile(t, cfg, name(n), id(n), "new", true) }, 0},
		{"an upsert changed the text", func() { upsert(2, "upserted text") }, 1},
		{"an upsert that no refresh followed, then the old text again", func() {
			upsert(3, "short lived")
			upsert(3, "first text 3")
		}, 1},
		{"an older binary changed the text", func() {
			upsert(4, "by an older binary")
			execIndex(t, cfg, `DELETE FROM index_meta WHERE key LIKE 'vault_manifest_%'`)
		}, n},
		{"a vector is missing", func() { execIndex(t, cfg, `DELETE FROM mem_vectors WHERE memory_id='`+id(5)+`'`) }, 1},
		{"a vector is cut short", func() {
			execIndex(t, cfg, `UPDATE mem_vectors SET vec=substr(vec, 1, 8) WHERE memory_id='`+id(5)+`'`)
		}, 1},
		{"a vector is empty", func() { execIndex(t, cfg, `UPDATE mem_vectors SET vec=NULL WHERE memory_id='`+id(5)+`'`) }, 1},
		{"other embed input", func() {
			execIndex(t, cfg, `UPDATE index_meta SET value='title v0' WHERE key='`+vectorTextsKey+`'`)
		}, n},
		{"new weights behind the same name", func() { o.digest = "two" }, n},
		{"two files with one id", func() { refreshFixtureFile(t, cfg, "copy", id(0), "copy", false) }, n + 1},
		{"the copy, which did not win, is gone", func() { _ = os.Remove(cfg.VaultDir + "/sources/gmail/copy.md") }, 0},
		{"a model without a digest", func() { o.digest = "" }, n},
		{"still without a digest", func() {}, n},
	} {
		step.do()
		o.asked = 0
		if _, err := refreshIndex(ctx, cfg); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if o.asked != step.asked {
			t.Errorf("%s: embedded %d texts, want %d", step.name, o.asked, step.asked)
		}
		got := indexContents(t, cfg)
		full := cfg
		full.DataDir, full.StateDir = t.TempDir(), t.TempDir()
		if _, err := rebuildIndexWithPolicy(ctx, full, policyAllow); err != nil {
			t.Fatal(err)
		}
		requireSameIndex(t, step.name, got, indexContents(t, full))
	}
}

// Many saves without a refresh must not make the row, and so each save, grow
// without end. Over the limit the promise goes, and the next refresh embeds all.
func TestVectorPromiseHoldsALimitedNumberOfChangedNotes(t *testing.T) {
	ctx := context.Background()
	o := &textOllama{digest: "one"}
	o.start(t)
	cfg := seedRefreshVault(t)
	const n = 3
	for i := range n {
		refreshFixtureFile(t, cfg, fmt.Sprint("f", i), fmt.Sprint("gmail_thread/", i), fmt.Sprint("text ", i), false)
	}
	for _, step := range []struct{ changed, asked int }{{vectorTextsMaxChanged, 0}, {vectorTextsMaxChanged + 1, n}} {
		if _, err := rebuildIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		withIndexTx(t, cfg, func(tx *sql.Tx) {
			for i := range step.changed {
				if err := markVectorTextChanged(ctx, tx, fmt.Sprint("other/", i)); err != nil {
					t.Fatal(err)
				}
			}
		})
		o.asked = 0
		if _, err := refreshIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if o.asked != step.asked {
			t.Fatalf("%d changed notes: embedded %d texts, want %d", step.changed, o.asked, step.asked)
		}
	}
}

// A model without a digest must not hide that the index cannot be read.
func TestVectorsStillValidReportsAnUnreadableIndex(t *testing.T) {
	ctx := context.Background()
	cfg := seedRefreshVault(t)
	refreshFixtureFile(t, cfg, "f0", "gmail_thread/0", "text", false)
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	execIndex(t, cfg, `DROP TABLE index_meta`)
	withIndexTx(t, cfg, func(tx *sql.Tx) {
		if _, err := vectorsStillValid(ctx, tx, defaultEmbedder(), nil); err == nil {
			t.Fatal("no error for an index without index_meta")
		}
	})
}

func withIndexTx(t *testing.T, cfg Config, fn func(tx *sql.Tx)) {
	t.Helper()
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	fn(tx)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// An id may hold a line break. Its changed text must still be recorded as one id.
func TestRefreshEmbedsAChangedNoteWhoseIDHoldsALineBreak(t *testing.T) {
	ctx := context.Background()
	o := &textOllama{digest: "one"}
	o.start(t)
	cfg := seedRefreshVault(t)
	path := filepath.Join(cfg.VaultDir, "sources", "gmail", "odd.md")
	note := func(words string) Memory {
		t.Helper()
		refreshFixtureFile(t, cfg, "odd", "ID", words, false)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Replace(b, []byte("id: ID\n"), []byte("id: \"odd\\nid\"\n"), 1), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := parseVaultMemory(cfg, path)
		if err != nil || m.ID != "odd\nid" {
			t.Fatalf("id %q, %v", m.ID, err)
		}
		return m
	}
	note("before")
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := indexUpsert(ctx, cfg, note("after")); err != nil {
		t.Fatal(err)
	}
	o.asked = 0
	if _, err := refreshIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if o.asked != 1 {
		t.Fatalf("embedded %d texts, want the changed one", o.asked)
	}
}

// The model changes while a refresh runs that has nothing to embed, so nothing
// asks for the model again. The refresh must record the model it started with,
// and the next one must notice.
func TestRefreshAfterTheModelChangedDuringAnEmptyOne(t *testing.T) {
	ctx := context.Background()
	o := &textOllama{digest: "one"}
	o.start(t)
	cfg := seedRefreshVault(t)
	refreshFixtureFile(t, cfg, "f0", "gmail_thread/0", "budget", false)
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	clock := indexClock
	t.Cleanup(func() { indexClock = clock })
	o.probes = 0
	indexClock = func() time.Time {
		if o.probes > 0 { // the first refresh has looked at the model
			o.digest = "two"
		}
		return clock()
	}
	for i, want := range []int{0, 1, 0} {
		o.asked = 0
		if _, err := refreshIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if o.asked != want {
			t.Fatalf("refresh %d embedded %d texts, want %d", i, o.asked, want)
		}
	}
}
