package mora

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/memory"
	searchpkg "github.com/pyranthus-hq/mora/internal/search"
	"pgregory.net/rapid"
)

// Property tests for three rules: a repeated sync changes nothing, insert order
// does not change search order, and a scoped search never leaves its scope.
//
// The seed is fixed, so CI repeats the same cases. To explore more:
//
//	RAPID_SEED=7 RAPID_CHECKS=500 go test ./internal/mora -run 'TestProp(Resync|Search)'
//
// A failure prints the seed and the smallest input that rapid found.

// pinRapid sets this package's seed and case count for one test. A value that
// differs from rapid's own default (random seed, 100 checks) wins. rapid's
// flags are process-wide, so a test that calls this must not be parallel.
func pinRapid(t *testing.T, checks int) {
	t.Helper()
	for _, f := range [][3]string{
		{"rapid.seed", "0", "1"},
		{"rapid.checks", "100", fmt.Sprint(checks)},
		{"rapid.nofailfile", "false", "true"},
	} {
		name, def, want := f[0], f[1], f[2]
		if flag.Lookup(name).Value.String() != def {
			continue
		}
		if err := flag.Set(name, want); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = flag.Set(name, def) })
	}
}

func must(rt *rapid.T, err error) {
	if err != nil {
		rt.Fatal(err)
	}
}

// propConfig is a sandboxed config with its own empty vault and index.
func propConfig(t *testing.T) Config {
	t.Helper()
	withTempHome(t)
	run(t, "init")
	return mustConfig(t)
}

// freshDirs points cfg at a new vault, state and data directory for one case.
func freshDirs(rt *rapid.T, cfg Config, root string) Config {
	dir, err := os.MkdirTemp(root, "case")
	must(rt, err)
	cfg.VaultDir = filepath.Join(dir, "vault")
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.DataDir = filepath.Join(dir, "data")
	return cfg
}

func vaultBytes(rt *rapid.T, cfg Config) map[string]string {
	files, err := allMemoryFiles(cfg)
	must(rt, err)
	out := map[string]string{}
	for _, path := range files {
		body, err := os.ReadFile(path)
		must(rt, err)
		out[path] = string(body)
	}
	return out
}

// Rule: after any run of syncs, the same data a second time (in any order, at a
// later time, with its read/star labels changed) writes nothing, and the vault
// holds exactly one file for each provider object ever seen. It tests the write
// step that every connector sync ends in, not fetching or indexing.
func TestPropResyncOfSameDataChangesNothing(t *testing.T) {
	pinRapid(t, 50)
	base := propConfig(t)
	// A connected default account is what keeps its unsuffixed files.
	var sources []Source
	for _, typ := range []string{"gmail", "calendar"} {
		for _, account := range []string{"", "home", "work"} {
			sources = append(sources, Source{Name: typ + "-" + account, Type: typ, Account: account})
		}
	}
	if err := saveSources(base, sources); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	type fetched struct {
		item    memory.Item
		account string
	}
	item := rapid.Custom(func(rt *rapid.T) fetched {
		id := rapid.SampledFrom([]string{"a", "A1", "a_1", "b/2"}).Draw(rt, "id")
		account := rapid.SampledFrom([]string{"", "home", "work"}).Draw(rt, "account")
		return fetched{account: account, item: memory.Item{
			Kind:       rapid.SampledFrom([]memory.ItemKind{"gmail_thread", "calendar_event"}).Draw(rt, "kind"),
			ProviderID: id,
			Title:      rapid.SampledFrom([]string{"plan", " plan ", "café ☕", ""}).Draw(rt, "title"),
			Body:       rapid.StringMatching(`[a-z é\n]{0,40}`).Draw(rt, "body"),
			OccurredAt: time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC),
		}}
	})
	key := func(f fetched) string { return string(f.item.Kind) + "|" + f.account + "|" + f.item.ProviderID }
	batch := rapid.SliceOfNDistinct(item, 1, 5, key)

	rapid.Check(t, func(rt *rapid.T) {
		cfg := freshDirs(rt, base, root)
		write := func(f fetched, label, at string) bool {
			it := f.item
			it.Meta = map[string]any{"labels": []string{label}}
			m := memory.MapItem(it, "personal", 24) // a small budget, so some bodies are cut
			if m.Account, m.LastSynced = f.account, at; f.account != "" {
				m.StableID += "@" + f.account // as the ingest loop does
			}
			wrote, err := writeMappedMemoryDetailed(cfg, m)
			must(rt, err)
			return wrote
		}
		seen := map[string]bool{}
		for round, items := range rapid.SliceOfN(batch, 1, 3).Draw(rt, "syncs") {
			for _, f := range items {
				write(f, "UNREAD", fmt.Sprintf("2026-07-01T00:%02d:00Z", round))
				seen[key(f)] = true
			}
			before := vaultBytes(rt, cfg)
			for _, f := range rapid.Permutation(items).Draw(rt, "replay order") {
				if write(f, "STARRED", "2026-08-01T00:00:00Z") {
					rt.Errorf("replay of sync %d rewrote %s", round, key(f))
				}
			}
			after := vaultBytes(rt, cfg)
			if !maps.Equal(before, after) {
				rt.Fatalf("replay of sync %d changed the vault: %d files before, %d after", round, len(before), len(after))
			}
			if len(after) != len(seen) {
				rt.Fatalf("vault holds %d files for %d provider objects %v", len(after), len(seen), slices.Sorted(maps.Keys(seen)))
			}
		}
	})
}

// Rule: a file left from before an account had a label goes on that account's
// first sync, whatever read/star labels either side has, and a second sync
// changes nothing.
func TestPropResyncRetiresLeftovers(t *testing.T) {
	pinRapid(t, 12)
	base := propConfig(t)
	if err := saveSources(base, []Source{{Name: "gmail-work", Type: "gmail", Account: "work"}, {Name: "calendar-work", Type: "calendar", Account: "work"}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		cfg := freshDirs(rt, base, root)
		it := memory.Item{
			Kind:       rapid.SampledFrom([]memory.ItemKind{"gmail_thread", "calendar_event"}).Draw(rt, "kind"),
			ProviderID: rapid.SampledFrom([]string{"a", "a_1", "b/2"}).Draw(rt, "id"),
			Title:      rapid.SampledFrom([]string{"plan", " plan ", "café ☕", ""}).Draw(rt, "title"),
			Body:       rapid.StringMatching(`[a-z é\n]{0,40}`).Draw(rt, "body"),
			OccurredAt: time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC),
		}
		mapped := func(at string) memory.MappedMemory {
			it.Meta = map[string]any{"labels": []string{rapid.SampledFrom([]string{"UNREAD", "STARRED"}).Draw(rt, "label")}}
			m := memory.MapItem(it, "personal", 24)
			m.LastSynced = at
			return m
		}
		must(rt, writeMappedMemory(cfg, mapped("2026-07-01T00:00:00Z"))) // unsuffixed, as before the label
		write, _ := accountWriter(cfg, Source{Name: "work", Type: "gmail", Account: "work"})
		_, err := write(mapped("2026-07-02T00:00:00Z"))
		must(rt, err)
		after := vaultBytes(rt, cfg)
		wrote, err := write(mapped("2026-07-03T00:00:00Z"))
		must(rt, err)
		if wrote || len(after) != 1 || !maps.Equal(after, vaultBytes(rt, cfg)) {
			rt.Fatalf("want one named file that a second sync leaves alone: %d files, rewrote=%v", len(after), wrote)
		}
	})
}

// propCorpus draws memories that all match "quartz neil patel" and that differ
// only by a same-length filler word, so most of their scores tie.
func propCorpus(rt *rapid.T, scopes []string) []Memory {
	n := rapid.IntRange(2, 8).Draw(rt, "memories")
	var out []Memory
	for i := range n {
		sender := "neil@example.com"
		body := fmt.Sprintf("Neil Patel quartz u%02d", i)
		m := Memory{
			ID:   fmt.Sprintf("gmail_thread/%c%02d", rapid.SampledFrom([]rune("azm")).Draw(rt, "prefix"), i),
			Type: "email", Source: "gmail", Provider: "gmail", Title: "note",
			Scope:     rapid.SampledFrom(scopes).Draw(rt, "scope"),
			CreatedAt: rapid.SampledFrom([]string{"2026-06-15T09:00:00Z", "2026-06-16T09:00:00Z"}).Draw(rt, "created"),
			Text:      body,
		}
		m.ProviderID = strings.TrimPrefix(m.ID, "gmail_thread/")
		if rapid.Bool().Draw(rt, "has people") {
			m.Text = gmailSegJoinBody([2]string{sender, body})
			m.Meta = map[string]any{
				"from": []string{sender}, "names": map[string]string{sender: "Neil Patel"},
				"messages": gmailSegMessages(commitmentMessageEvidence{
					MessageRef: m.ID + "#msg-000", Sender: sender, At: m.CreatedAt, BlockRefs: []string{"body"},
				}),
			}
		}
		out = append(out, m)
	}
	return out
}

const propQuery = "quartz Neil Patel"

// rowOrder lists a table's record IDs in the order its rows entered.
func rowOrder(rt *rapid.T, db *sql.DB, query string) []string {
	rows, err := db.Query(query)
	must(rt, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		must(rt, rows.Scan(&id))
		out = append(out, id)
	}
	must(rt, rows.Err())
	return out
}

// Rule: the same data and the same query give the same order, whatever order the
// rows entered the index, through FTS, the graph and message arms, and hybrid
// (RRF) search. Each record is indexed by its own refresh, which keeps the rows
// already there, so memory and message rows keep the drawn order. Graph rows are
// rebuilt from the files each time, so the drawn order reaches that arm only
// through the memory rows.
func TestPropSearchOrderIgnoresInsertOrder(t *testing.T) {
	pinRapid(t, 6)
	base := propConfig(t)
	root := t.TempDir()
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		corpus := propCorpus(rt, []string{"global"})
		limit := rapid.IntRange(1, 9).Draw(rt, "limit")
		var want []string
		for attempt, order := range [][]Memory{corpus, rapid.Permutation(corpus).Draw(rt, "insert order")} {
			cfg := freshDirs(rt, base, root)
			var ids, mail []string
			for _, m := range order {
				must(rt, writeMemory(cfg, m))
				_, err := refreshIndex(ctx, cfg)
				must(rt, err)
				ids = append(ids, m.ID)
				if m.Meta != nil {
					mail = append(mail, m.ID)
				}
			}
			db, err := openIndexRO(ctx, cfg)
			must(rt, err)
			defer db.Close()
			// If a refresh ever rewrites every row, this test stops testing order.
			if got := rowOrder(rt, db, `SELECT id FROM memories ORDER BY rowid`); !slices.Equal(got, ids) {
				rt.Fatalf("memory rows are in order %q, inserted %q", got, ids)
			}
			if got := rowOrder(rt, db, `SELECT memory_id FROM gmail_segments ORDER BY rowid`); !slices.Equal(got, mail) {
				rt.Fatalf("message rows are in order %q, inserted %q", got, mail)
			}

			fts, err := searchMemories(ctx, cfg, propQuery, "", limit)
			must(rt, err)
			hybrid, err := hybridSearch(ctx, cfg, propQuery, "", limit)
			must(rt, err)
			if len(fts) == 0 || len(hybrid) == 0 {
				rt.Fatalf("a search returned nothing, so the case checks nothing")
			}
			graph, err := graphExpandIDs(ctx, db, propQuery, "", 50)
			must(rt, err)
			segment, _, err := gmailSegmentQueryArmBounded(ctx, db, propQuery, "", 50)
			must(rt, err)
			var got []string
			for _, m := range fts {
				got = append(got, "fts "+m.ID)
			}
			for _, m := range hybrid {
				got = append(got, "hybrid "+m.ID)
			}
			for _, id := range graph {
				got = append(got, "graph "+id)
			}
			for _, id := range segment {
				got = append(got, "segment "+id)
			}
			if attempt == 1 && !slices.Equal(want, got) {
				rt.Fatalf("insert order changed the result:\n first:  %q\n second: %q", want, got)
			}
			want = got
		}
	})
}

// Rule, at the fusion step: equal scores come out in ID order, and two
// equal-weight arms give the same result in either order.
func TestPropSearchRankFusionBreaksTiesByID(t *testing.T) {
	pinRapid(t, 100)
	arm := rapid.SliceOfDistinct(rapid.SampledFrom([]string{"a", "b", "c", "d", "e"}), rapid.ID)
	rapid.Check(t, func(rt *rapid.T) {
		a, b := arm.Draw(rt, "first arm"), arm.Draw(rt, "second arm")
		ids, scores := searchpkg.FuseRanked([][]string{a, b}, nil, searchpkg.StandardRRFK)
		swapped, _ := searchpkg.FuseRanked([][]string{b, a}, nil, searchpkg.StandardRRFK)
		if !slices.Equal(ids, swapped) {
			rt.Fatalf("arm order changed the result: %q, then %q", ids, swapped)
		}
		for i := 1; i < len(ids); i++ {
			if prev, next := ids[i-1], ids[i]; scores[prev] == scores[next] && prev > next {
				rt.Fatalf("tie between %q and %q is not in ID order: %q", next, prev, ids)
			}
		}
	})
}

// Rule: a search limited to some scopes never returns a record of another scope,
// through each retrieval arm, each public search path and a subscribed share.
func TestPropSearchNeverLeavesScope(t *testing.T) {
	pinRapid(t, 12)
	base := propConfig(t)
	// "project:a" and "project:acme" catch a prefix match. A share carries the
	// one scope of its manifest, project:acme, and is built once.
	scopes := []string{"global", "personal", "project:a", "project:acme"}
	shared := fixtureMemory("mem_20260601_000000_aaaaaaaa", "shared note", "Neil Patel quartz s00")
	setupSubscription(t, base, "neil", []Memory{shared})
	root := t.TempDir()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		cfg := freshDirs(rt, base, root)
		cfg.StateDir, cfg.DataDir = base.StateDir, base.DataDir // the subscription lives here
		for _, suffix := range []string{"", "-wal", "-shm"} {
			must(rt, os.RemoveAll(dbPath(cfg)+suffix))
		}
		corpus := propCorpus(rt, scopes)
		for _, m := range corpus {
			must(rt, writeMemory(cfg, m))
		}
		_, err := rebuildIndex(ctx, cfg)
		must(rt, err)
		db, err := openIndexRO(ctx, cfg)
		must(rt, err)
		defer db.Close()

		// A caller narrows by one scope, by a set of scopes, or to no project.
		var scope string
		var f searchFilters
		switch rapid.IntRange(0, 2).Draw(rt, "filter kind") {
		case 0:
			scope = rapid.SampledFrom(scopes).Draw(rt, "scope")
		case 1:
			f.Scopes = rapid.SliceOfNDistinct(rapid.SampledFrom(scopes), 1, 3, rapid.ID).Draw(rt, "scopes")
		default:
			f.NoProjectScopes = true
		}
		allowed := func(s string) bool {
			if scope != "" {
				return s == scope
			}
			if f.NoProjectScopes {
				return !strings.HasPrefix(s, "project:")
			}
			return slices.Contains(f.Scopes, s)
		}
		limit := rapid.IntRange(1, 9).Draw(rt, "limit")
		check := func(path string, rows []Memory, err error) {
			if err != nil {
				rt.Fatalf("%s: %v", path, err)
			}
			for _, m := range rows {
				if !allowed(m.Scope) {
					rt.Errorf("%s returned %s from scope %q (scope=%q scopes=%q noProject=%v)", path, m.ID, m.Scope, scope, f.Scopes, f.NoProjectScopes)
				}
			}
		}
		// At pool 50 an arm returns every record it can match in scope, so an
		// arm that returns nothing cannot pass by accident.
		checkIDs := func(path string, ids []string, err error, matches func(Memory) bool) {
			var rows []Memory
			for _, id := range ids {
				i := slices.IndexFunc(corpus, func(m Memory) bool { return m.ID == id })
				if i < 0 {
					rt.Fatalf("%s returned unknown id %q", path, id)
				}
				rows = append(rows, corpus[i])
			}
			check(path, rows, err)
			want := 0
			for _, m := range corpus {
				if allowed(m.Scope) && matches(m) {
					want++
				}
			}
			if len(ids) != want {
				rt.Fatalf("%s returned %d records, %d are in scope: %q", path, len(ids), want, ids)
			}
		}

		// The segment arm reads only mail with messages. The graph arm matches a
		// name in any text, once some record has made that person known.
		every := func(Memory) bool { return true }
		people := func(m Memory) bool { return m.Meta != nil }
		known := func(Memory) bool { return slices.ContainsFunc(corpus, people) }
		ids, err := ftsSearchIDs(ctx, db, propQuery, scope, 50, f)
		checkIDs("fts arm", ids, err, every)
		ids, err = vectorSearchIDs(ctx, db, defaultEmbedder(), propQuery, scope, 50, f)
		checkIDs("vector arm", ids, err, every)
		ids, err = graphExpandIDs(ctx, db, propQuery, scope, 50, f)
		checkIDs("graph arm", ids, err, known)
		ids, _, err = gmailSegmentQueryArmBounded(ctx, db, propQuery, scope, 50, f)
		checkIDs("segment arm", ids, err, people)

		rows, err := searchMemories(ctx, cfg, propQuery, scope, limit, f)
		check("search", rows, err)
		inScope := slices.ContainsFunc(corpus, func(m Memory) bool { return allowed(m.Scope) })
		kept := func(path string, rows []Memory) {
			if inScope && !slices.ContainsFunc(rows, func(m Memory) bool { return m.ID != shared.ID }) {
				rt.Fatalf("%s lost every in-scope record", path)
			}
		}
		kept("search", rows)
		rows, err = hybridSearch(ctx, cfg, propQuery, scope, limit, f)
		check("hybrid", rows, err)
		kept("hybrid", rows)
		// A limit above the corpus size, so the share row cannot be crowded out.
		rows, err = contextSearchWithShares(ctx, cfg, propQuery, scope, 20, f)
		check("shared", rows, err)
		kept("shared", rows)
		if got := slices.ContainsFunc(rows, func(m Memory) bool { return m.ID == shared.ID }); got != allowed(shared.Scope) {
			rt.Fatalf("shared record returned=%v, in scope=%v", got, allowed(shared.Scope))
		}
		rows, err = listMemories(cfg, scope, limit, f)
		check("list", rows, err)
		kept("list", rows)
	})
}
