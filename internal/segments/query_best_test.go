package segments

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pyranthus-hq/mora/internal/memory"
	searchpkg "github.com/pyranthus-hq/mora/internal/search"
)

// best stops early. It must return what a read of every matching message returns.
func TestBestWinnersEqualAllWinners(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "index.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE memories (id TEXT PRIMARY KEY, scope TEXT, type TEXT, title TEXT, tags TEXT, source TEXT, created_at TEXT, path TEXT, text TEXT, provider TEXT, account TEXT, created_at_unix INTEGER)`)
	for _, q := range SchemaStatements {
		exec(q)
	}
	rnd := rand.New(rand.NewSource(5))
	exec("BEGIN")
	for chat := range 40 {
		id := fmt.Sprintf("imessage_chat/c%d", chat)
		for part := range 1 + chat%9 {
			record := memory.ConversationPartID(id, part)
			exec(`INSERT INTO memories (id, scope, type, provider, path) VALUES (?, ?, 'imessage', 'imessage', ?)`, record, []string{"personal", "global"}[chat%2], "/v/sources/imessage/"+record+".md")
			for i := range 25 {
				// Few words, so that many messages share one score.
				text := strings.Repeat("river ", 1+rnd.Intn(3)) + strings.Repeat("stone ", rnd.Intn(3))
				ref := fmt.Sprintf("%s#%d-%d", id, part, i)
				exec(`INSERT INTO gmail_segments VALUES (?, ?, 'Me', '[]', '2026-08-01T09:00:00Z', '["from_me:true"]', ?)`, ref, record, text)
				exec(`INSERT INTO gmail_segments_fts (evidence_ref, text) VALUES (?, ?)`, ref, text)
			}
		}
	}
	exec("COMMIT")
	for _, where := range []string{"", " AND m.scope = 'global'", " AND m.scope = 'none'"} {
		for _, pool := range []int{1, 7, 50, 500} {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			s := winnerSearch{db: tx, match: `"river" OR "stone"`, where: where, vaultDir: "/v"}
			got, err := s.best(context.Background(), pool)
			if err != nil {
				t.Fatal(err)
			}
			all, err := s.all(context.Background(), 1000)
			if err != nil {
				t.Fatal(err)
			}
			_ = tx.Rollback()
			want := searchpkg.CapConversations(all, func(w winner) string { return w.id }, pool)
			if len(got) != len(want) || len(got) > 0 && !reflect.DeepEqual(got, want) {
				t.Fatalf("pool %d%s: best has %d winners, all has %d", pool, where, len(got), len(want))
			}
		}
	}
}
