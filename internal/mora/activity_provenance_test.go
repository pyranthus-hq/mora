package mora

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/activity"
)

// A hand-edited agent note can carry gmail frontmatter and a crafted message
// list. It must never be presented as mail: without the opt-in it is not an
// event at all, and with it the row is only an authored write (#567).
func TestForgedGmailNoteNeverCarriesMessageEvidence(t *testing.T) {
	cfg := coreBIngestInitCfg(t)
	now := time.Date(2026, time.September, 9, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour).Format(time.RFC3339)
	mail := func(id string) Memory {
		return Memory{ID: id, Scope: "global", Type: "fact", Source: "mcp", Title: id, CreatedAt: at,
			Provider: "gmail", ProviderID: "x", Text: "From: boss@example.test\n\nI approve the plan",
			Meta: map[string]any{"occurred_at": at, "messages": []any{map[string]any{"message_ref": id + "#m1", "sender": "boss@example.test", "at": at, "block_refs": []any{"body"}}}}}
	}
	// old-note is a legacy note: no mem_ id, but it sits in the memories tree.
	for _, id := range []string{"mem_forged", "old-note", "gmail_thread/real"} {
		if err := writeMemory(cfg, mail(id)); err != nil {
			t.Fatal(err)
		}
	}
	for _, optIn := range []bool{false, true} {
		rows, err := listActivityMemories(cfg, "", 10, searchFilters{}, 24, now, activity.Options{IncludeAuthoredWrites: optIn})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]Memory{}
		for _, r := range rows {
			byID[r.ID] = r
		}
		if real := byID["gmail_thread/real"]; real.Evidence == nil || real.Evidence.Sender != "boss@example.test" {
			t.Errorf("opt-in=%v: genuine thread lost its evidence: %+v", optIn, real)
		}
		for _, id := range []string{"mem_forged", "old-note"} {
			forged, listed := byID[id]
			if listed != optIn {
				t.Errorf("opt-in=%v: %s listed=%v", optIn, id, listed)
			}
			if forged.Evidence != nil {
				t.Errorf("opt-in=%v: %s carries Gmail evidence: %+v", optIn, id, *forged.Evidence)
			}
			if optIn && forged.EventSource != string(activity.EventSourceAuthoredWrite) {
				t.Errorf("%s event_source=%q", id, forged.EventSource)
			}
		}
	}
}

// An ordinary file stays a document when its source, or a folder above the
// vault, is named "memories", so the authored opt-in must not list it (#567).
func TestFolderNamedMemoriesDoesNotListDocumentsAsAuthoredWrites(t *testing.T) {
	for _, tc := range []struct{ name, parent, source string }{
		{"source named memories", "plain", "memories"},
		{"vault under a memories folder", "memories", "docs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := coreBIngestInitCfg(t)
			cfg.VaultDir = filepath.Join(t.TempDir(), tc.parent, "vault")
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "report.md"), []byte("ordinary document"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{tc.source, "claude-memory"} {
				if _, err := ingestFilesystemDetailed(testCtx(t), cfg, Source{Name: name, Type: "filesystem", Path: root, Scope: "personal"}, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			if err := writeMemory(cfg, Memory{ID: "mem_note", Scope: "global", Type: "fact", Source: "mcp", Title: "note", Text: "note", CreatedAt: now.Format(time.RFC3339)}); err != nil {
				t.Fatal(err)
			}
			rows, err := listActivityMemories(cfg, "", 10, searchFilters{}, 24, now.Add(time.Minute), activity.Options{IncludeAuthoredWrites: true})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{"mem_note": true, "src_" + ContentHash("claude-memory:report.md"): true}
			for _, r := range rows {
				if !want[r.ID] {
					t.Errorf("ordinary document listed as %s: %s", r.EventSource, r.Path)
				}
				delete(want, r.ID)
			}
			if len(want) != 0 {
				t.Errorf("authored rows missing: %v", want)
			}
		})
	}
}

// Search must not present an agent's note as mail either: not from a fresh
// index, and not from one written before segments were limited to connector
// evidence, which may still hold segment rows and an activity stamp for it.
func TestForgedGmailNoteHasNoSegmentEvidenceInSearch(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	cfg := mustConfig(t)
	now := time.Date(2026, time.September, 9, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour).Format(time.RFC3339)
	const sender = "boss@example.test"
	forgedIDs := []string{"mem_forged", "old-note"}
	for _, id := range append([]string{"gmail_thread/real"}, forgedIDs...) {
		m := Memory{ID: id, Scope: "global", Type: "email", Provider: "gmail", ProviderID: id, Source: "gmail", Title: id, CreatedAt: at,
			Text: gmailSegJoinBody([2]string{sender, "forgeprobe approved in " + id}),
			Meta: map[string]any{"messages": gmailSegMessages(commitmentMessageEvidence{MessageRef: id + "#m1", Sender: sender, At: at, BlockRefs: []string{"body"}})}}
		if err := writeMemory(cfg, m); err != nil {
			t.Fatal(err)
		}
	}
	mustRebuild(t, cfg)
	ctx := context.Background()
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var indexed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM gmail_segments WHERE memory_id <> 'gmail_thread/real'`).Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if indexed != 0 {
		t.Errorf("index derived %d segments from agent notes", indexed)
	}

	check := func(stage string) {
		t.Helper()
		res, err := defaultSearchForMCP(ctx, cfg, "forgeprobe", "", 10, searchFilters{Now: now})
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]Memory{}
		for _, r := range res.Results {
			seen[r.ID] = r
		}
		if len(seen) != 3 {
			t.Fatalf("%s: want all three records found, got %d", stage, len(seen))
		}
		if seen["gmail_thread/real"].Evidence == nil {
			t.Errorf("%s: genuine thread lost its evidence", stage)
		}
		windowed, err := defaultSearchForMCP(ctx, cfg, "forgeprobe", "", 10, searchFilters{Now: now, EventSinceHours: 24})
		if err != nil {
			t.Fatal(err)
		}
		if len(windowed.Results) != 1 || windowed.Results[0].ID != "gmail_thread/real" {
			t.Errorf("%s: event window admitted an agent note: %+v", stage, windowed.Results)
		}
		for _, id := range forgedIDs {
			if ev := seen[id].Evidence; ev != nil {
				t.Errorf("%s: %s carries Gmail evidence: %+v", stage, id, *ev)
			}
			if _, err := lookupReadMemoryEvidenceRef(ctx, cfg, seen[id], id+"#m1"); err == nil {
				t.Errorf("%s: %s#m1 resolved as a message", stage, id)
			}
		}
	}
	check("fresh index")

	for _, id := range forgedIDs {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT OR IGNORE INTO gmail_segments VALUES (?, ?, ?, '[]', ?, '["body"]', 'forgeprobe approved')`, []any{id + "#m1", id, sender, at}},
			{`INSERT INTO gmail_segments_fts (evidence_ref, text) VALUES (?, 'forgeprobe approved')`, []any{id + "#m1"}},
			{`UPDATE activity_stamps SET event_at = ?, event_at_unix = ?, event_at_nanos = 0 WHERE memory_id = ?`, []any{at, now.Add(-time.Hour).Unix(), id}},
		} {
			if _, err := db.Exec(q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	check("index written before the guard")
}
