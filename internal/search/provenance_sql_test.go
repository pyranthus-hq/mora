package search

import (
	"strings"
	"testing"

	"github.com/pyranthus-hq/mora/internal/memory"
)

// The SQL filter and the Go derivation must give one answer for every record,
// whatever folders sit above the vault and whatever an id or path looks like.
func TestProvenanceSQLMatchesGoDerivation(t *testing.T) {
	const a, d, e = memory.ProvenanceAuthored, memory.ProvenanceDocument, memory.ProvenanceEvidence
	cases := []struct {
		id, path, tags, provider string
		kind                     string
		authoredOnly             bool
	}{
		{"mem_1", "/home/a/vault/memories/global/mem_1.md", "", "", a, true},
		{"mem_1", "", "", "", a, true},
		{"mem_1", "/home/a/vault/memories/global/mem_1.md", "", "gmail", a, false},
		{"mem_1", "/home/a/vault/sources/filesystem/memories/mem_1.md", "", "", a, true},
		{"old", "/home/a/vault/memories/global/old.md", "", "", a, true},
		{"old", "/home/a/vault/memories/global/old.md", "filesystem", "", a, true},
		{"old", "/home/a/vault/memories/global/old.md", "", "gmail", a, false},
		{"old", "/tmp/sources/filesystem/vault/memories/global/old.md", "", "", a, true},
		{"old", "/tmp/sources/filesystem/vault/memories/old.md", "", "", a, true},
		{"old", "/tmp/sources/vault/memories/global/old.md", "", "", a, true},
		{"old", "/tmp/sources/memories/old.md", "", "", a, true},
		{"old", "memories/global/old.md", "", "", a, true},

		// mem_ is an exact prefix: neither case nor the LIKE wildcard may widen it.
		{"MEM_1", "/home/a/vault/sources/filesystem/docs/MEM_1.md", "", "", d, false},
		{"MEM_1", "/home/a/vault/sources/imessage/MEM_1.md", "", "", e, false},
		{"memx1", "/home/a/vault/sources/imessage/memx1.md", "", "", e, false},
		{"GMAIL_THREAD/1", "/home/a/vault/memories/global/x.md", "", "", a, true},

		{"src_1", "/home/a/vault/sources/filesystem/memories/src_1.md", "filesystem,memories", "", d, false},
		{"src_1", "sources/filesystem/memories/src_1.md", "", "", d, false},
		{"src_1", "/home/a/vault/sources/filesystem/team/memories/src_1.md", "", "", d, false},
		{"src_1", "/tmp/memories/vault/sources/filesystem/docs/src_1.md", "filesystem,docs", "", d, false},
		{"src_1", "/tmp/memories/sources/filesystem/docs/src_1.md", "", "", d, false},
		{"src_1", "", "Filesystem", "", d, false},
		{"src_1", "/tmp/memories/src_1.md", "", "filesystem", d, false},

		{"src_1", "/home/a/vault/sources/filesystem/codex-memory/src_1.md", "", "", a, true},
		{"src_1", "/tmp/memories/vault/sources/filesystem/claude-memory/src_1.md", "filesystem,claude-memory", "", a, true},
		{"src_1", "", "filesystem, Claude-Remember", "", a, true},
		{"src_1", "/home/a/vault/sources/filesystem/claude-project-memory/src_1.md", "", "filesystem", a, true},
		{"src_1", "/tmp/sources/filesystem/codex-memory/vault/sources/filesystem/docs/src_1.md", "", "", d, false},

		{"att_1", "/home/a/vault/sources/imessage/att_1.md", "", "", e, false},
		{"att_1", "/tmp/memories/vault/sources/imessage/att_1.md", "", "", e, false},
		{"att_1", "/tmp/memories/vault/sources/imessage/att_1.md", "", "imessage", e, false},
		{"gmail_thread/1", "/tmp/memories/vault/sources/gmail/gmail_thread_1.md", "codex-memory", "", e, false},
		{"github:a/b#1", "/home/a/vault/memories/global/x.md", "", "", e, false},
		{"old", `C:\vault\memories\global\old.md`, "", "", "", false},
		{"src_1", `C:\memories\vault\sources\filesystem\docs\src_1.md`, "", "", "", false},
	}
	type located struct {
		id, path, tags, provider string
		kind                     string
		authoredOnly             bool
		scope, vault             string
	}
	var all []located
	for _, c := range cases {
		all = append(all, located{c.id, c.path, c.tags, c.provider, c.kind, c.authoredOnly, "", ""})
	}
	const nested = "/home/a/vault/sources/filesystem/team/sources/filesystem/codex-memory/src_1.md"
	const scoped = "/home/a/vault/memories/project/sources/gmail/old-note.md"
	all = append(all,
		located{"src_1", nested, "", "", d, false, "personal", ""},
		located{"src_1", nested, "filesystem,team/sources/filesystem/codex-memory", "", d, false, "personal", "/home/a/vault"},
		located{"old-note", scoped, "", "", a, true, "project:sources/gmail", ""},
		located{"old-note", scoped, "", "gmail", a, false, "project:sources/gmail", ""},
		located{"old-note", scoped, "", "", a, true, "project:sources/gmail", "/home/a/vault"},
		located{"old-note", scoped, "", "", a, true, "global", "/home/a/vault"},
		located{"old-note", scoped, "", "gmail", a, false, "global", "/home/a/vault"},
		located{"src_1", "/tmp/sources/filesystem/team/sources/filesystem/codex-memory/src_1.md", "", "", a, true, "personal", "/tmp/sources/filesystem/team"},
		located{"att_1", "/tmp/memories/project/sources/gmail/att_1.md", "", "", e, false, "project:sources/gmail", "/tmp/memories/project"},
	)
	db := ftsDB(t)
	for _, c := range all {
		t.Run(strings.Join([]string{c.id, c.path, c.tags, c.provider, c.scope, c.vault}, "|"), func(t *testing.T) {
			row := memory.Memory{ID: c.id, Path: c.path, Provider: c.provider, Scope: c.scope, VaultDir: c.vault}
			if c.tags != "" {
				row.Tags = strings.Split(c.tags, ",")
				for i := range row.Tags {
					row.Tags[i] = strings.TrimSpace(row.Tags[i])
				}
			}
			goKind, goAllowed := memory.DeriveProvenance(row), AuthoredOnlyAllows(row)
			// Backslash paths mean different things per OS; only parity is fixed.
			if c.kind != "" && (goKind != c.kind || goAllowed != c.authoredOnly) {
				t.Errorf("Go: kind=%q authoredOnly=%v, want %q %v", goKind, goAllowed, c.kind, c.authoredOnly)
			}
			if _, err := db.Exec(`DELETE FROM memories`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO memories (id, path, tags, provider, scope) VALUES (?, ?, ?, NULLIF(?, ''), ?)`, c.id, c.path, c.tags, c.provider, c.scope); err != nil {
				t.Fatal(err)
			}
			var sqlKind string
			var sqlAllowed bool
			clause, args := Filter{AuthoredOnly: true, VaultDir: c.vault}.SQLPredicate()
			if err := db.QueryRow(`SELECT `+ProvenanceSQL+`, EXISTS(SELECT 1 FROM memories m WHERE 1=1`+clause+`) FROM memories m`, append([]any{c.vault}, args...)...).Scan(&sqlKind, &sqlAllowed); err != nil {
				t.Fatal(err)
			}
			if sqlKind != goKind || sqlAllowed != goAllowed {
				t.Errorf("SQL: kind=%q authoredOnly=%v, Go: %q %v", sqlKind, sqlAllowed, goKind, goAllowed)
			}
		})
	}
}
