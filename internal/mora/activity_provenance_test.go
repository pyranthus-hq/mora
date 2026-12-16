package mora

import (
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
	for _, id := range []string{"mem_forged", "gmail_thread/real"} {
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
		forged, listed := byID["mem_forged"]
		if listed != optIn {
			t.Errorf("opt-in=%v: forged note listed=%v", optIn, listed)
		}
		if forged.Evidence != nil {
			t.Errorf("opt-in=%v: forged note carries Gmail evidence: %+v", optIn, *forged.Evidence)
		}
		if optIn && forged.EventSource != string(activity.EventSourceAuthoredWrite) {
			t.Errorf("forged note event_source=%q", forged.EventSource)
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
