package mora

import (
	"os"
	"path/filepath"
	"testing"

	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// A default account and a named account can hold the same provider object. Both
// files are live, and a sync of one account never touches the other's file.

// twinRecord is one provider object as the given account's sync maps it.
func twinRecord(provider, account, syncedAt string) memory.MappedMemory {
	id := provider + "_item/x1"
	if account != "" {
		id += "@" + account
	}
	return memory.MappedMemory{
		StableID: id, Account: account, Provider: provider, ProviderID: "x1",
		Scope: "personal", Type: "note", Title: "Sync up", Body: "Agenda: quartz.",
		Source: provider, CreatedAt: "2026-07-01T09:00:00Z", ContentHash: "h1", LastSynced: syncedAt,
	}
}

func syncTwin(t *testing.T, cfg Config, mm memory.MappedMemory) bool {
	t.Helper()
	wrote, err := writeMappedMemoryDetailed(cfg, mm)
	if err != nil {
		t.Fatal(err)
	}
	return wrote
}

func readTwin(t *testing.T, cfg Config, provider, account string) string {
	t.Helper()
	body, err := os.ReadFile(ingestpkg.MappedTargetPath(cfg, twinRecord(provider, account, "")))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// connected returns a fresh vault with a source for each account.
func connected(t *testing.T, provider string, accounts ...string) Config {
	t.Helper()
	cfg := coreBIngestInitCfg(t)
	var sources []Source
	for _, a := range accounts {
		name := provider
		if a != "" {
			name += "-" + a
		}
		sources = append(sources, Source{Name: name, Type: provider, Account: a})
	}
	if err := saveSources(cfg, sources); err != nil {
		t.Fatal(err)
	}
	return cfg
}

var twinProviders = []string{"gmail", "calendar"}

func TestDefaultAndNamedAccountCopiesBothStay(t *testing.T) {
	for _, provider := range twinProviders {
		for _, order := range [][]string{{"", "work"}, {"work", ""}} {
			t.Run(provider+" first="+order[0], func(t *testing.T) {
				cfg := connected(t, provider, "", "work")
				for _, a := range order {
					syncTwin(t, cfg, twinRecord(provider, a, "2026-07-01T00:00:00Z"))
				}
				want := map[string]string{"": readTwin(t, cfg, provider, ""), "work": readTwin(t, cfg, provider, "work")}
				// A write that publishes opens a journal, which is what makes the
				// sync rebuild or upsert the index.
				if err := os.RemoveAll(ingestpkg.JournalRoot(cfg)); err != nil {
					t.Fatal(err)
				}
				for _, at := range []string{"2026-07-02T00:00:00Z", "2026-07-03T00:00:00Z"} {
					for _, a := range order {
						if syncTwin(t, cfg, twinRecord(provider, a, at)) {
							t.Errorf("unchanged sync of account %q wrote", a)
						}
						for account, body := range want {
							if body == "" || readTwin(t, cfg, provider, account) != body {
								t.Errorf("after sync of %q the file of %q is gone or changed", a, account)
							}
						}
					}
				}
				if _, err := os.Stat(ingestpkg.JournalRoot(cfg)); !os.IsNotExist(err) {
					t.Errorf("an unchanged sync opened an ingest journal: %v", err)
				}
			})
		}
	}
}

// With no default account connected, nothing writes the unsuffixed file again.
// It is a leftover, and it goes only when the named copy holds all it says.
func TestLeftoverWithoutDefaultAccount(t *testing.T) {
	edits := map[string]func(*Memory){
		"none":  nil,
		"date":  func(m *Memory) { m.CreatedAt = "2020-01-01T00:00:00Z" },
		"mark":  func(m *Memory) { m.DeletedAt = "2026-07-01T00:00:00Z" },
		"extra": func(m *Memory) { m.Meta = map[string]any{"mine": "kept"} },
		"text":  func(m *Memory) { m.Text += "\n\nMy own line." },
		"title": func(m *Memory) { m.Title = "My title" },
		"tags":  func(m *Memory) { m.Tags = append(m.Tags, "mine") },
		"scope": func(m *Memory) { m.Scope = "project:mine" },
	}
	for _, provider := range twinProviders {
		for name, edit := range edits {
			t.Run(provider+" owner edit="+name, func(t *testing.T) {
				cfg := connected(t, provider, "work")
				old, _ := ingestpkg.PrepareMapped(twinRecord(provider, "", "2026-07-01T00:00:00Z"), nil)
				if edit != nil {
					edit(&old)
				}
				path := seedSourceFile(t, cfg, old)
				before := readTwin(t, cfg, provider, "")
				syncTwin(t, cfg, twinRecord(provider, "work", "2026-07-02T00:00:00Z"))
				named := readTwin(t, cfg, provider, "work")
				if named == "" {
					t.Fatal("no named copy")
				}
				if edit != nil {
					if readTwin(t, cfg, provider, "") != before {
						t.Fatalf("the edited file %s was removed or changed", path)
					}
					return
				}
				if readTwin(t, cfg, provider, "") != "" {
					t.Fatal("the leftover is still there")
				}
				if syncTwin(t, cfg, twinRecord(provider, "work", "2026-07-03T00:00:00Z")) || readTwin(t, cfg, provider, "work") != named {
					t.Fatal("the second sync changed the named copy")
				}
			})
		}
	}
}

func TestItemLeavingOneAccountKeepsTheOther(t *testing.T) {
	for _, provider := range twinProviders {
		for _, gone := range []string{"", "work"} {
			t.Run(provider+" gone="+gone, func(t *testing.T) {
				cfg := connected(t, provider, "", "work")
				other := "work"
				if gone == "work" {
					other = ""
				}
				syncTwin(t, cfg, twinRecord(provider, "", "2026-07-01T00:00:00Z"))
				syncTwin(t, cfg, twinRecord(provider, "work", "2026-07-01T00:00:00Z"))
				kept := readTwin(t, cfg, provider, other)
				tombstone := twinRecord(provider, gone, "2026-07-02T00:00:00Z")
				tombstone.DeletedAt, tombstone.ContentHash = "2026-07-02T00:00:00Z", "h2"
				syncTwin(t, cfg, tombstone)
				if kept == "" || readTwin(t, cfg, provider, other) != kept {
					t.Fatal("the copy of the other account is gone or changed")
				}
				got, err := parseVaultMemory(cfg, ingestpkg.MappedTargetPath(cfg, tombstone))
				if err != nil || got.DeletedAt == "" {
					t.Fatalf("the copy of account %q is not marked deleted: %v", gone, err)
				}
			})
		}
	}
}

// A source list that is missing or cannot be read decides nothing, so the file
// stays.
func TestDoubtfulSourceListKeepsLeftover(t *testing.T) {
	for name, spoil := range map[string]func(path string) error{
		"missing":    os.Remove,
		"unreadable": func(path string) error { return os.WriteFile(path, []byte("{"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := connected(t, "calendar", "work")
			old, _ := ingestpkg.PrepareMapped(twinRecord("calendar", "", "2026-07-01T00:00:00Z"), nil)
			seedSourceFile(t, cfg, old)
			if err := spoil(filepath.Join(cfg.ConfigDir, "sources.json")); err != nil {
				t.Fatal(err)
			}
			syncTwin(t, cfg, twinRecord("calendar", "work", "2026-07-02T00:00:00Z"))
			if readTwin(t, cfg, "calendar", "") == "" {
				t.Fatal("the file was removed on a doubtful source list")
			}
		})
	}
}
