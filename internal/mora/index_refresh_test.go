package mora

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// indexContents reads every derived row, in a fixed order. It leaves out the
// row numbers, which nothing reads, and the clocks and generation ids.
func indexContents(t *testing.T, cfg Config) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	out := map[string][]string{}
	read := func(name, query string) {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				t.Fatal(err)
			}
			line := ""
			for _, v := range vals {
				line += fmt.Sprintf("|%v", *(v.(*any)))
			}
			out[name] = append(out[name], line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(out[name])
	}
	for _, table := range []string{"memories", "memories_fts", "entities", "edges", "person_merges", "mem_vectors", "activity_stamps", "gmail_segments", "gmail_segments_fts", "gmail_segment_diagnostics"} {
		read(table, `SELECT * FROM `+table)
	}
	read("commitments", `SELECT row_key, commitment_id, memory_id, payload FROM commitments`)
	for _, table := range []string{"memories_fts", "gmail_segments_fts"} {
		if _, err := db.Exec(`CREATE VIRTUAL TABLE temp.vocab_` + table + ` USING fts5vocab('main', '` + table + `', 'instance')`); err != nil {
			t.Fatal(err)
		}
		// Postings, without the row number that ties each to its document.
		read("vocab_"+table, `SELECT term, col, offset, count(*) FROM vocab_`+table+` GROUP BY 1, 2, 3`)
		if _, err := db.Exec(`INSERT INTO ` + table + `(` + table + `) VALUES('integrity-check')`); err != nil {
			t.Fatalf("%s is damaged: %v", table, err)
		}
	}
	return out
}

func requireSameIndex(t *testing.T, step string, got, want map[string][]string) {
	t.Helper()
	for name := range want {
		if !slices.Equal(got[name], want[name]) {
			t.Fatalf("%s: %s differs after a refresh: %d rows, want %d", step, name, len(got[name]), len(want[name]))
		}
	}
}

func refreshFixtureFile(t *testing.T, cfg Config, name, id string, words string, deleted bool) {
	t.Helper()
	path := filepath.Join(cfg.VaultDir, "sources", "gmail", name+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	thread := strings.TrimPrefix(id, "gmail_thread/")
	text := fmt.Sprintf("---\nid: %s\nscope: personal\ntype: email\ntitle: Plan %s\ntags: [gmail]\nsource: gmail\ncreated_at: \"2026-01-02T03:04:05Z\"\nprovider: gmail\nprovider_id: %s\n", id, thread, thread)
	if deleted {
		text += "deleted_at: \"2026-02-01T00:00:00Z\"\n"
	}
	text += fmt.Sprintf("meta: {\"messages\":[{\"at\":\"2026-01-02T03:04:05Z\",\"message_ref\":\"%s#one\",\"sender\":\"ann@example.test\",\"to\":[\"bob@example.test\"]}]}\n---\n\nFrom: Ann <ann@example.test>\n\n%s\n", id, words)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A chain of refreshes must hold exactly what one full rebuild of the same
// vault holds: any drift would add up from save to save.
func TestRefreshIndexEqualsAFullRebuild(t *testing.T) {
	ctx := context.Background()
	cfg := seedRefreshVault(t)
	rng := rand.New(rand.NewPCG(3, 4))
	words := []string{"budget", "I will send the draft", "meeting", "garden", "please review by Friday", "lunch"}
	for i := range 30 {
		refreshFixtureFile(t, cfg, fmt.Sprintf("f%02d", i), fmt.Sprintf("gmail_thread/%02d", i), words[i%len(words)], false)
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for step := range 25 {
		for range rng.IntN(4) {
			i := rng.IntN(34)
			name := fmt.Sprintf("f%02d", i)
			switch rng.IntN(6) {
			case 0:
				_ = os.Remove(filepath.Join(cfg.VaultDir, "sources", "gmail", name+".md"))
			case 1:
				refreshFixtureFile(t, cfg, name, fmt.Sprintf("gmail_thread/%02d", i), "gone", true)
			case 2: // two files with one id
				refreshFixtureFile(t, cfg, name+"_copy", fmt.Sprintf("gmail_thread/%02d", i), words[rng.IntN(len(words))], false)
			case 3:
				_ = os.Remove(filepath.Join(cfg.VaultDir, "sources", "gmail", name+"_copy.md"))
			default:
				refreshFixtureFile(t, cfg, name, fmt.Sprintf("gmail_thread/%02d", i), words[rng.IntN(len(words))]+fmt.Sprint(" ", step), false)
			}
		}
		if _, err := refreshIndex(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		got := indexContents(t, cfg)
		full := cfg
		full.DataDir, full.StateDir = t.TempDir(), t.TempDir()
		if _, err := rebuildIndexWithPolicy(ctx, full, policyAllow); err != nil {
			t.Fatal(err)
		}
		requireSameIndex(t, fmt.Sprint("step ", step), got, indexContents(t, full))
	}
}

// Rows that another program damaged or added are put right, not kept.
func TestRefreshIndexRepairsStrayRows(t *testing.T) {
	ctx := context.Background()
	cfg := seedRefreshVault(t)
	for i := range 6 {
		refreshFixtureFile(t, cfg, fmt.Sprintf("f%d", i), fmt.Sprintf("gmail_thread/%d", i), "budget", false)
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	want := indexContents(t, cfg)
	for _, stray := range []string{
		`UPDATE memories SET text='other' WHERE id='gmail_thread/1'`,
		`DELETE FROM memories WHERE id='gmail_thread/2'`,
		`DELETE FROM memories_fts WHERE id='gmail_thread/3'`,
		`INSERT INTO memories_fts SELECT * FROM memories_fts WHERE id='gmail_thread/4'`,
		`UPDATE gmail_segments SET text='other' WHERE memory_id='gmail_thread/1'`,
		`DELETE FROM gmail_segments WHERE memory_id='gmail_thread/2'`,
		`DELETE FROM gmail_segments_fts WHERE evidence_ref='gmail_thread/3#one'`,
		`INSERT INTO gmail_segments_fts(evidence_ref, text) VALUES('gmail_thread/4#one', 'budget')`,
		`UPDATE mem_vectors SET vec=x'00' WHERE memory_id='gmail_thread/1'`,
		`DELETE FROM mem_vectors WHERE memory_id='gmail_thread/2'`,
		`INSERT INTO mem_vectors VALUES('ghost', 1, 'm', x'00')`,
		`DROP TABLE mem_vectors`,
		`PRAGMA user_version = 1`,
	} {
		db, err := sql.Open("sqlite", rwIndexDSN(cfg))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(stray); err != nil {
			t.Fatalf("%s: %v", stray, err)
		}
		db.Close()
		if _, err := refreshIndex(ctx, cfg); err != nil {
			t.Fatalf("after %s: %v", stray, err)
		}
		requireSameIndex(t, stray, indexContents(t, cfg), want)
	}
}

// An unchanged row keeps its place; that is the whole saving.
func TestRefreshIndexLeavesUnchangedRowsInPlace(t *testing.T) {
	ctx := context.Background()
	cfg := seedRefreshVault(t)
	for i := range 6 {
		refreshFixtureFile(t, cfg, fmt.Sprintf("f%d", i), fmt.Sprintf("gmail_thread/%d", i), "budget", false)
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	refreshFixtureFile(t, cfg, "f0", "gmail_thread/0", "garden", false)
	if _, err := refreshIndex(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"memories", "memories_fts"} {
		var ids string
		if err := db.QueryRow(`SELECT group_concat(id, ' ') FROM (SELECT id FROM ` + table + ` WHERE rowid <= 6 ORDER BY rowid)`).Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if want := "gmail_thread/1 gmail_thread/2 gmail_thread/3 gmail_thread/4 gmail_thread/5"; !strings.Contains(ids, want) {
			t.Fatalf("%s rows moved: %s", table, ids)
		}
	}
}

func seedRefreshVault(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	return Config{VaultDir: filepath.Join(root, "vault"), DataDir: filepath.Join(root, "data"), StateDir: filepath.Join(root, "state")}
}
