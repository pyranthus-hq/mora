package mora

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/pyranthus-hq/mora/internal/genericutil"
)

// indexRowsReusable reports whether the stored text and vector rows have the
// shape this binary writes, so that they can be compared instead of replaced.
func indexRowsReusable(ctx context.Context, tx *sql.Tx) bool {
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil || version != indexSchemaVersion {
		return false
	}
	for _, name := range []string{"memories_fts", "gmail_segments_fts"} {
		var ddl string
		if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&ddl); err != nil ||
			!strings.Contains(strings.ToLower(ddl), "porter") {
			return false
		}
	}
	for _, q := range []string{
		`SELECT id, scope, type, title, tags, source, created_at, path, text, provider, account, created_at_unix FROM memories LIMIT 0`,
		`SELECT evidence_ref, memory_id, sender, recipients, at, block_refs, text FROM gmail_segments LIMIT 0`,
		`SELECT memory_id, dim, model, vec FROM mem_vectors LIMIT 0`,
	} {
		rows, err := tx.QueryContext(ctx, q)
		if err != nil {
			return false
		}
		rows.Close()
	}
	return true
}

// fullRebuildDueIn asks fullRebuildDue about the time stored in the index. A
// value that cannot be read counts as missing.
func fullRebuildDueIn(ctx context.Context, tx *sql.Tx, now time.Time) bool {
	var at string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM index_meta WHERE key=?`, metaFullRebuildAt).Scan(&at); err != nil {
		return true
	}
	return fullRebuildDue(map[string]string{metaFullRebuildAt: at}, now)
}

type textRow struct {
	id, scope, typ, title, tags, source, createdAt, path, text, provider, account string
	createdAtUnix                                                                 int64
}

func textRowOf(m Memory) textRow {
	return textRow{m.ID, m.Scope, m.Type, m.Title, strings.Join(m.Tags, ","), m.Source, m.CreatedAt, m.Path, m.Text,
		providerToType(m.Provider), m.Account, createdAtUnix(m.CreatedAt)}
}

// refreshTextTables makes the text and message tables equal to live.
func refreshTextTables(ctx context.Context, tx *sql.Tx, live []Memory) error {
	text, err := newTextInserter(ctx, tx, "")
	if err != nil {
		return err
	}
	defer text.Close()
	segs, err := prepareGmailSegStmts(ctx, tx)
	if err != nil {
		return err
	}
	defer segs.Close()
	if err := refreshTextRows(ctx, tx, live, func(m Memory) error { return text.insert(ctx, m) }); err != nil {
		return err
	}
	return segs.Refresh(ctx, tx, live)
}

// refreshTextRows makes memories and memories_fts equal to what clearing them
// and inserting live gives, but touches only the rows that differ. A memory is
// kept only when both tables hold it exactly once with the wanted values.
func refreshTextRows(ctx context.Context, tx *sql.Tx, live []Memory, insert func(Memory) error) error {
	want := make(map[string]textRow, len(live))
	for _, m := range live {
		want[m.ID] = textRowOf(m)
	}
	rewrite := len(want) != len(live) // two files share an id: only the full path defines the result
	keepTable, keepFTS := make(map[string]int64, len(live)), make(map[string]int64, len(live))
	var dropTable, dropFTS []int64
	changed := map[string]bool{} // each memory once, however many of its rows go or come
	if !rewrite {
		rows, err := tx.QueryContext(ctx, `SELECT rowid, id, scope, type, title, tags, source, created_at, path, text, provider, account, created_at_unix FROM memories`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rowid int64
			var c [11]sql.NullString
			var unix sql.NullInt64
			if err := rows.Scan(&rowid, &c[0], &c[1], &c[2], &c[3], &c[4], &c[5], &c[6], &c[7], &c[8], &c[9], &c[10], &unix); err != nil {
				return err
			}
			got := textRow{c[0].String, c[1].String, c[2].String, c[3].String, c[4].String, c[5].String, c[6].String, c[7].String, c[8].String, c[9].String, c[10].String, unix.Int64}
			if w, ok := want[got.id]; ok && w == got {
				keepTable[got.id] = rowid
			} else {
				dropTable = append(dropTable, rowid)
				changed[got.id] = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		rows, err = tx.QueryContext(ctx, `SELECT rowid, id, scope, title, tags, source, text FROM memories_fts`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rowid int64
			var c [6]sql.NullString
			if err := rows.Scan(&rowid, &c[0], &c[1], &c[2], &c[3], &c[4], &c[5]); err != nil {
				return err
			}
			w, ok := want[c[0].String]
			_, twice := keepFTS[c[0].String]
			if ok && !twice && w.scope == c[1].String && w.title == c[2].String && w.tags == c[3].String && w.source == c[4].String && w.text == c[5].String {
				keepFTS[c[0].String] = rowid
			} else {
				dropFTS = append(dropFTS, rowid)
				changed[c[0].String] = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
	}
	var missing []Memory
	for _, m := range live {
		tableRow, inTable := keepTable[m.ID]
		ftsRow, inFTS := keepFTS[m.ID]
		if inTable && inFTS {
			continue
		}
		missing = append(missing, m)
		changed[m.ID] = true
		if inTable {
			dropTable = append(dropTable, tableRow)
		}
		if inFTS {
			dropFTS = append(dropFTS, ftsRow)
		}
	}
	if rewrite || genericutil.RewriteIsCheaper(len(changed), len(live)) {
		// Dropping the text table costs far less than a DELETE of every row, which
		// would record each old word as removed.
		for _, q := range []string{`DELETE FROM memories`, `DROP TABLE memories_fts`, memoriesFTSSchema} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		missing = live
	} else {
		if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM memories WHERE rowid=?`, dropTable); err != nil {
			return err
		}
		if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM memories_fts WHERE rowid=?`, dropFTS); err != nil {
			return err
		}
	}
	for _, m := range missing {
		if err := insert(m); err != nil {
			return err
		}
	}
	return nil
}

// refreshVectors makes mem_vectors equal to what clearing it and calling
// writeVectors gives, but touches only the rows that differ. It computes every
// vector again, so it fits only the static embedder, which is local and cheap.
// A semantic model's vectors take the path in vector_reuse.go.
func refreshVectors(ctx context.Context, tx *sql.Tx, emb Embedder, mems []Memory) error {
	vecs := make([][]byte, len(mems))
	errs := make([]error, len(mems))
	genericutil.ParallelEach(len(mems), func(i int) {
		vec, err := emb.Embed(embeddedText(mems[i]))
		vecs[i], errs[i] = encodeVec(vec), err
	})
	want := make(map[string]int, len(mems))
	for i, m := range mems {
		if errs[i] != nil {
			return errs[i]
		}
		want[m.ID] = i // the last file wins, as with INSERT OR REPLACE
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, memory_id, dim, model, vec FROM mem_vectors`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var drop []int64
	for rows.Next() {
		var rowid int64
		var id, model sql.NullString
		var dim sql.NullInt64
		var vec []byte
		if err := rows.Scan(&rowid, &id, &dim, &model, &vec); err != nil {
			return err
		}
		if i, ok := want[id.String]; ok && dim.Int64 == int64(emb.Dim()) && model.String == emb.ModelID() && bytes.Equal(vec, vecs[i]) {
			delete(want, id.String)
		} else {
			drop = append(drop, rowid)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM mem_vectors WHERE rowid=?`, drop); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO mem_vectors (memory_id, dim, model, vec) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, m := range mems {
		if j, ok := want[m.ID]; !ok || j != i {
			continue
		}
		if _, err := stmt.ExecContext(ctx, m.ID, emb.Dim(), emb.ModelID(), vecs[i]); err != nil {
			return err
		}
	}
	return nil
}
