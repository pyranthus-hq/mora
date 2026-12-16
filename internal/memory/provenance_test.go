package memory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeriveProvenanceCallsConnectorRecordsEvidence(t *testing.T) {
	cases := []struct {
		name   string
		record Memory
	}{
		{"mail thread by id", Memory{ID: "gmail_thread/abc", Provider: "gmail", ProviderID: "abc"}},
		{"message chat by id", Memory{ID: "imessage_chat/abc", Provider: "imessage"}},
		{"calendar event by id", Memory{ID: "calendar_event/abc", Provider: "calendar"}},
		{"apple calendar event by id", Memory{ID: "applecal_event/abc", Provider: "applecal"}},
		{"whatsapp conversation by id", Memory{ID: "whatsapp_conversation/abc", Provider: "whatsapp"}},
		{"github issue by id", Memory{ID: "github_issue/abc", Provider: "github"}},
		{"provider with no id prefix", Memory{ID: "hydrated-row", Provider: "gmail"}},
		{"connector record known only by its path", Memory{ID: "att_1", Path: "/home/a/vault/mora/sources/imessage/att_1.md"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DeriveProvenance(c.record); got != ProvenanceEvidence {
				t.Fatalf("got %q, want %q", got, ProvenanceEvidence)
			}
		})
	}
}

// A file the filesystem connector copied from disk is a document. It exists,
// but nothing on the record says who wrote it, and on this vault the ideation
// folders, the planning trees and the Obsidian agent-memory folders are all
// agent prose. So a document is never called evidence, whatever folder it is in.
func TestDeriveProvenanceCallsFilesCopiedFromDiskDocuments(t *testing.T) {
	cases := []struct {
		name   string
		record Memory
	}{
		{"ideation note by path and tag", Memory{ID: "src_1", Path: "/home/a/vault/mora/sources/filesystem/knowledge/src_1.md", Tags: []string{"filesystem", "knowledge"}}},
		{"planning tree by path only", Memory{ID: "src_2", Path: "/home/a/vault/mora/sources/filesystem/pyranthus/src_2.md"}},
		{"obsidian folder by tag only", Memory{ID: "src_3", Tags: []string{"filesystem", "obsidian-memory"}}},
		{"hydrated row with the filesystem provider", Memory{ID: "src_4", Provider: "filesystem"}},
		{"human-written note is still only a document", Memory{ID: "src_5", Path: "/home/a/vault/mora/sources/filesystem/obsidian-memory/src_5.md", Source: "/home/a/Obsidian Vault/6 - Zettelkasten/note.md"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DeriveProvenance(c.record); got != ProvenanceDocument {
				t.Fatalf("got %q, want %q", got, ProvenanceDocument)
			}
		})
	}
}

func TestDeriveProvenanceCallsAgentNotesAuthored(t *testing.T) {
	cases := []struct {
		name   string
		record Memory
	}{
		{"memory written through the server", Memory{ID: "mem_1", Path: "/home/a/vault/mora/memories/global/mem_1.md", Source: "mcp"}},
		{"memory written from the command line", Memory{ID: "mem_2", Path: "/home/a/vault/mora/memories/personal/mem_2.md", Source: "manual"}},
		{"memory with no path at all", Memory{ID: "mem_3", Source: "codex"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DeriveProvenance(c.record); got != ProvenanceAuthored {
				t.Fatalf("got %q, want %q", got, ProvenanceAuthored)
			}
		})
	}
}

// An agent's own notes mirrored onto disk sit in the connector tree, but they
// are still the agent writing about the user. Calling them evidence would let a
// note launder itself into a connector record.
func TestAgentNoteMirrorsStayAuthoredEvenInTheSourcesTree(t *testing.T) {
	for _, name := range []string{"claude-memory", "claude-project-memory", "claude-remember", "codex-memory"} {
		byTag := Memory{ID: "src_1", Path: "/home/a/vault/mora/sources/filesystem/" + name + "/src_1.md", Tags: []string{"filesystem", name}}
		if got := DeriveProvenance(byTag); got != ProvenanceAuthored {
			t.Errorf("%s tagged: got %q, want %q", name, got, ProvenanceAuthored)
		}
		byPath := Memory{ID: "src_2", Path: "/home/a/vault/mora/sources/filesystem/" + name + "/src_2.md"}
		if got := DeriveProvenance(byPath); got != ProvenanceAuthored {
			t.Errorf("%s by path: got %q, want %q", name, got, ProvenanceAuthored)
		}
	}
}

// The id is the one field no writer controls, so it decides first: a connector
// record stays evidence whatever tag it carries, and an agent memory is never
// evidence whatever provider a hand-edited frontmatter line claims.
func TestTheRecordIDDecidesBeforeAnyWriterControlledField(t *testing.T) {
	connector := Memory{ID: "gmail_thread/abc", Provider: "gmail", Tags: []string{"codex-memory"}}
	if got := DeriveProvenance(connector); got != ProvenanceEvidence {
		t.Errorf("connector with a mirror tag: got %q, want %q", got, ProvenanceEvidence)
	}
	forged := Memory{ID: "mem_1", Path: "/home/a/vault/mora/memories/global/mem_1.md", Provider: "gmail", Source: "mcp"}
	if got := DeriveProvenance(forged); got != ProvenanceAuthored {
		t.Errorf("agent memory with an injected provider: got %q, want %q", got, ProvenanceAuthored)
	}
	hydrated := Memory{ID: "mem_2", Provider: "gmail", Source: "mcp"}
	if got := DeriveProvenance(hydrated); got != ProvenanceAuthored {
		t.Errorf("hydrated agent memory with an injected provider: got %q, want %q", got, ProvenanceAuthored)
	}
	relative := Memory{ID: "src_1", Path: "sources/filesystem/codex-memory/src_1.md"}
	if got := DeriveProvenance(relative); got != ProvenanceAuthored {
		t.Errorf("relative mirror path: got %q, want %q", got, ProvenanceAuthored)
	}
}

// Nothing a writer puts on the record can change the derived kind.
func TestDerivationIgnoresAnyProvenanceAlreadyOnTheRecord(t *testing.T) {
	forged := Memory{ID: "mem_1", Source: "mcp", Provenance: "evidence"}
	if got := WithProvenance(forged); got.Provenance != ProvenanceAuthored {
		t.Fatalf("a forged field survived: %q", got.Provenance)
	}
}

func TestWithProvenanceAllMarksEveryRow(t *testing.T) {
	rows := []Memory{
		{ID: "mem_1", Source: "mcp"},
		{ID: "gmail_thread/abc", Provider: "gmail"},
		{ID: "src_1", Path: "/home/a/vault/mora/sources/filesystem/knowledge/src_1.md"},
	}
	got := WithProvenanceAll(rows)
	want := []string{ProvenanceAuthored, ProvenanceEvidence, ProvenanceDocument}
	for i, kind := range want {
		if got[i].Provenance != kind {
			t.Errorf("row %d: got %q, want %q", i, got[i].Provenance, kind)
		}
	}
}

// A source label that claims the user confirmed something does not change the
// kind. Mora has no way to check such a claim, so guessing at it would invent
// the very authority this field exists to withhold. The label is carried to the
// reader verbatim instead.
func TestASourceLabelClaimingConfirmationStaysAuthored(t *testing.T) {
	for _, label := range []string{
		"user-confirmed 2026-08-12",
		"User Correction after review",
		"user confirmation is pending",
		"not a user correction",
		"Sam direct instruction in Codex",
		"mcp",
	} {
		m := Memory{ID: "mem_1", Path: "/home/a/vault/mora/memories/global/mem_1.md", Source: label}
		if got := DeriveProvenance(m); got != ProvenanceAuthored {
			t.Errorf("source %q: got %q, want %q", label, got, ProvenanceAuthored)
		}
	}
}

// A connector record keeps its origin whatever its source label says.
func TestConnectorRecordsKeepTheirOriginWhateverTheLabelSays(t *testing.T) {
	m := Memory{ID: "gmail_thread/abc", Provider: "gmail", Source: "user-confirmed"}
	if got := DeriveProvenance(m); got != ProvenanceEvidence {
		t.Fatalf("got %q, want %q", got, ProvenanceEvidence)
	}
	d := Memory{ID: "src_1", Path: "/home/a/vault/mora/sources/filesystem/knowledge/src_1.md", Source: "user-confirmed"}
	if got := DeriveProvenance(d); got != ProvenanceDocument {
		t.Fatalf("got %q, want %q", got, ProvenanceDocument)
	}
}

// "memories" is an ordinary word: a filesystem source may be named that, and a
// vault may sit under a folder named that. Neither makes a copied file an
// agent's note (#567). Only the vault's own memories tree does.
func TestAFolderNamedMemoriesDoesNotMakeASourceFileAuthored(t *testing.T) {
	cases := []struct {
		name   string
		record Memory
		want   string
	}{
		{"source named memories", Memory{ID: "src_1", Path: "/home/a/vault/sources/filesystem/memories/src_1.md", Tags: []string{"filesystem", "memories"}}, ProvenanceDocument},
		{"source named memories by path only", Memory{ID: "src_2", Path: "/home/a/vault/sources/filesystem/memories/src_2.md"}, ProvenanceDocument},
		{"source named memories by relative path", Memory{ID: "src_3", Path: "sources/filesystem/memories/src_3.md"}, ProvenanceDocument},
		{"vault under a memories folder", Memory{ID: "src_4", Path: "/tmp/memories/vault/sources/filesystem/docs/src_4.md"}, ProvenanceDocument},
		{"vault folder itself named memories", Memory{ID: "src_5", Path: "/tmp/memories/sources/filesystem/docs/src_5.md"}, ProvenanceDocument},
		{"filesystem provider", Memory{ID: "src_6", Provider: "filesystem", Path: "/tmp/memories/src_6.md"}, ProvenanceDocument},
		{"connector file under a memories folder", Memory{ID: "att_1", Path: "/tmp/memories/vault/sources/imessage/att_1.md"}, ProvenanceEvidence},

		{"slash in a source name", Memory{ID: "src_8", Path: "/home/a/vault/sources/filesystem/team/memories/src_8.md"}, ProvenanceDocument},
		{"legacy note in a vault under sources/filesystem", Memory{ID: "old", Path: "/tmp/sources/filesystem/vault/memories/global/old.md"}, ProvenanceAuthored},
		{"legacy unscoped note in a vault under sources/filesystem", Memory{ID: "old", Path: "/tmp/sources/filesystem/vault/memories/old.md"}, ProvenanceAuthored},
		{"document in a vault under a mirror-named source folder", Memory{ID: "src_9", Path: "/tmp/sources/filesystem/codex-memory/vault/sources/filesystem/docs/src_9.md"}, ProvenanceDocument},

		{"source name ending like a mirror's path", Memory{ID: "src_10", Path: "/home/a/vault/sources/filesystem/team/sources/filesystem/codex-memory/src_10.md"}, ProvenanceDocument},
		{"the same with the vault known", Memory{ID: "src_10", VaultDir: "/home/a/vault", Path: "/home/a/vault/sources/filesystem/team/sources/filesystem/codex-memory/src_10.md"}, ProvenanceDocument},
		{"scope that looks like a connector folder", Memory{ID: "old", Scope: "project:sources/gmail", Provider: "gmail", Path: "/home/a/vault/memories/project/sources/gmail/old.md"}, ProvenanceAuthored},
		{"scope that looks like a filesystem source", Memory{ID: "old", Scope: "project:sources/filesystem/docs", Path: "/home/a/vault/memories/project/sources/filesystem/docs/old.md"}, ProvenanceAuthored},
		{"edited scope, vault known", Memory{ID: "old", Scope: "global", Provider: "gmail", VaultDir: "/home/a/vault", Path: "/home/a/vault/memories/project/sources/gmail/old.md"}, ProvenanceAuthored},
		{"edited scope, path already relative to the vault", Memory{ID: "old", Scope: "global", Provider: "gmail", VaultDir: "/home/a/vault", Path: "memories/project/sources/gmail/old.md"}, ProvenanceAuthored},
		{"forged filesystem provider, vault known", Memory{ID: "old", Provider: "filesystem", VaultDir: "/home/a/vault/", Path: "/home/a/vault/memories/global/old.md"}, ProvenanceAuthored},
		{"mirror in a vault under sources/filesystem, vault known", Memory{ID: "src_11", VaultDir: "/tmp/sources/filesystem/team", Path: "/tmp/sources/filesystem/team/sources/filesystem/codex-memory/src_11.md"}, ProvenanceAuthored},
		{"connector file in a vault that looks like a scope, vault known", Memory{ID: "att_2", VaultDir: "/tmp/memories/project", Path: "/tmp/memories/project/sources/gmail/att_2.md"}, ProvenanceEvidence},
		{"file outside the known vault is inferred", Memory{ID: "src_12", VaultDir: "/home/a/vault", Path: "/home/a/vault-2/sources/filesystem/memories/src_12.md"}, ProvenanceDocument},

		{"mirror under a memories folder", Memory{ID: "src_7", Path: "/tmp/memories/vault/sources/filesystem/claude-memory/src_7.md", Tags: []string{"filesystem", "claude-memory"}}, ProvenanceAuthored},
		{"mem_ id in the sources tree", Memory{ID: "mem_1", Provider: "filesystem", Path: "/home/a/vault/sources/filesystem/memories/mem_1.md"}, ProvenanceAuthored},
		{"legacy note", Memory{ID: "old-note", Path: "/home/a/vault/memories/global/old-note.md"}, ProvenanceAuthored},
		{"legacy note with a forged provider", Memory{ID: "old-note", Provider: "gmail", Path: "/home/a/vault/memories/global/old-note.md"}, ProvenanceAuthored},
		{"legacy note tagged filesystem", Memory{ID: "old-note", Tags: []string{"filesystem"}, Path: "/home/a/vault/memories/global/old-note.md"}, ProvenanceAuthored},
		{"legacy note in a vault under a sources folder", Memory{ID: "old-note", Path: "/home/a/sources/vault/memories/global/old-note.md"}, ProvenanceAuthored},
		{"legacy unscoped note in a vault named sources", Memory{ID: "old-note", Path: "/home/a/sources/memories/old-note.md"}, ProvenanceAuthored},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DeriveProvenance(c.record); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

// One vault can be opened by two names when a symlink points at it, and an
// index row keeps the name it was built with. The record's scope was edited, so
// only the vault root can tell that this file is in the memories tree.
func TestVaultRootIsRecognisedThroughASymlink(t *testing.T) {
	base := t.TempDir()
	real, link := filepath.Join(base, "real"), filepath.Join(base, "link")
	folder := filepath.Join("memories", "project", "sources", "gmail")
	if err := os.MkdirAll(filepath.Join(real, folder), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, folder, "old-note.md"), []byte("note"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks are not available: %v", err)
	}
	// Links inside the vault: a note that links to a connector file, the
	// reverse, and a folder that leads back to the vault.
	mail := filepath.Join(real, "sources", "gmail")
	if err := os.MkdirAll(mail, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mail, "thread.md"), []byte("mail"), 0o600); err != nil {
		t.Fatal(err)
	}
	for target, at := range map[string]string{
		filepath.Join(mail, "thread.md"):           filepath.Join(real, "memories", "linked.md"),
		filepath.Join(real, folder, "old-note.md"): filepath.Join(mail, "linked.md"),
		mail: filepath.Join(real, "memories", "mail"),
		real: filepath.Join(real, "memories", "loop"),
	} {
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, dirs := range []struct{ name, vault, path string }{
		{"vault by symlink, path resolved", link, real},
		{"vault resolved, path by symlink", real, link},
		{"same name", link, link},
	} {
		for _, file := range []struct{ name, rel, want string }{
			{"note", filepath.Join(folder, "old-note.md"), ProvenanceAuthored},
			{"deleted note", filepath.Join(folder, "gone.md"), ProvenanceAuthored},
			{"note in a deleted folder", filepath.Join("memories", "work", "sources", "gmail", "gone.md"), ProvenanceAuthored},
			{"note that links into sources", filepath.Join("memories", "linked.md"), ProvenanceAuthored},
			{"note in a folder that links into sources", filepath.Join("memories", "mail", "thread.md"), ProvenanceAuthored},
			{"note below a link back to the vault", filepath.Join("memories", "loop", "sources", "gmail", "thread.md"), ProvenanceAuthored},
			{"connector file that links into memories", filepath.Join("sources", "gmail", "linked.md"), ProvenanceEvidence},
			{"connector file", filepath.Join("sources", "gmail", "att_1.md"), ProvenanceEvidence},
		} {
			t.Run(dirs.name+"/"+file.name, func(t *testing.T) {
				m := Memory{ID: "old-note", Scope: "global", Provider: "gmail", VaultDir: dirs.vault, Path: filepath.Join(dirs.path, file.rel)}
				if got := DeriveProvenance(m); got != file.want {
					t.Fatalf("got %q, want %q", got, file.want)
				}
			})
		}
	}
}
