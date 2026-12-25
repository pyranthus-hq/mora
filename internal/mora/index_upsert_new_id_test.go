package mora

import (
	"database/sql"
	"testing"
)

func ftsRowsFor(t *testing.T, cfg Config, id string) int {
	t.Helper()
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := 0
	if err := db.QueryRow(`SELECT COUNT(*) FROM memories_fts WHERE id=?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A new id skips the full-text deletes; a known id must not, or every edit would
// leave the old text searchable beside the new one.
func TestIndexUpsertKeepsOneFTSRowPerID(t *testing.T) {
	cfg := coreBIdxpopulatedVault(t, "v_upsert_fts", []Memory{
		coreBIdxmem("mem_seed", "global", "insight", "Seed", "seed body"),
	})
	m := coreBIdxmem("mem_new", "global", "insight", "New", "first body")
	for _, step := range []struct {
		name, id, text string
	}{
		{"new id", "mem_new", "first body"},
		{"same id again", "mem_new", "second body"},
		{"id a rebuild wrote", "mem_seed", "third body"},
	} {
		m.ID, m.Text = step.id, step.text
		if err := writeMemory(cfg, m); err != nil {
			t.Fatal(err)
		}
		if err := indexUpsert(testCtx(t), cfg, m); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := ftsRowsFor(t, cfg, step.id); got != 1 {
			t.Errorf("%s: %d full-text rows for %s, want 1", step.name, got, step.id)
		}
	}
}

// The skip is for upserts only. A delete scrubs full-text rows even for an id
// whose memories row is already gone.
func TestIndexDeleteScrubsTextWithoutAMemoriesRow(t *testing.T) {
	cfg := coreBIdxpopulatedVault(t, "v_delete_orphan", []Memory{
		coreBIdxmem("mem_keep", "global", "insight", "Keep", "keep body"),
		coreBIdxmem("mem_gone", "global", "insight", "Gone", "gone body"),
	})
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DELETE FROM memories WHERE id='mem_gone'`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := ftsRowsFor(t, cfg, "mem_gone"); got != 1 {
		t.Fatalf("setup: %d full-text rows, want the orphan", got)
	}
	if _, err := indexDelete(testCtx(t), cfg, "mem_gone"); err != nil {
		t.Fatal(err)
	}
	if got := ftsRowsFor(t, cfg, "mem_gone"); got != 0 {
		t.Errorf("%d full-text rows survive the delete, want 0", got)
	}
}
