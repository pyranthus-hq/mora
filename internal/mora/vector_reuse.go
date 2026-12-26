package mora

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/pyranthus-hq/mora/internal/genericutil"
)

// A stored vector does not say which text it came from, and a semantic model is
// too slow to ask again about every memory. The index therefore records when the
// two are known to agree: a rebuild or a refresh writes this index_meta row in
// the transaction that writes the vectors, and an upsert, which changes text but
// not vectors, adds the id of its memory to the row. Each id stands on its own
// line in hexadecimal, because an id may itself hold a line break.
//
// The key starts with vault_manifest_ on purpose. A binary from before this file
// clears every such key when it upserts, so its unrecorded text change also
// removes the promise, and the next refresh embeds everything again.
const (
	vectorTextsKey     = "vault_manifest_vector_texts"
	vectorTextsVersion = "title+text v1" // change it when writeVectors embeds other input
	// vectorTextsMaxChanged bounds the row, which every upsert reads and writes
	// again. Over it the promise is dropped, and the next refresh embeds all.
	vectorTextsMaxChanged = 300
)

func stampVectorTexts(ctx context.Context, tx *sql.Tx, emb Embedder) error {
	if !embedderIsSemantic(emb) {
		_, err := tx.ExecContext(ctx, `DELETE FROM index_meta WHERE key=?`, vectorTextsKey)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO index_meta(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, vectorTextsKey, vectorTextsVersion)
	return err
}

// markVectorTextChanged records that the text of id may no longer be the text of
// its vector. It does nothing when the index makes no promise.
func markVectorTextChanged(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE index_meta SET value = value || char(10) || ? WHERE key=?`, hex.EncodeToString([]byte(id)), vectorTextsKey); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM index_meta WHERE key=? AND length(value) - length(replace(value, char(10), '')) > ?`, vectorTextsKey, vectorTextsMaxChanged)
	return err
}

// vectorsStillValid returns the ids in live whose stored vector was made by this
// exact model from the title and text they have now. It returns none when there
// is any doubt: no promise or an unreadable one, a model without a digest (new
// weights can hide behind the same name), or two files with one id. A vector
// must also be as long as most vectors of its model, so a cut one is not kept.
// The dim column cannot tell: it holds the length Mora expects, and a model that
// is not the default may give another.
func vectorsStillValid(ctx context.Context, tx *sql.Tx, emb Embedder, live []Memory) (map[string]bool, error) {
	var stamp string
	err := tx.QueryRowContext(ctx, `SELECT value FROM index_meta WHERE key=?`, vectorTextsKey).Scan(&stamp)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || embedderDigestOf(emb) == "" {
		return nil, nil
	}
	lines := strings.Split(stamp, "\n")
	if lines[0] != vectorTextsVersion {
		return nil, nil
	}
	changed := make(map[string]bool, len(lines))
	for _, line := range lines[1:] {
		id, err := hex.DecodeString(line)
		if err != nil {
			return nil, nil
		}
		changed[string(id)] = true
	}
	want := make(map[string]*Memory, len(live))
	for i := range live {
		want[live[i].ID] = &live[i]
	}
	if len(want) != len(live) {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id, COALESCE(m.title,''), COALESCE(m.text,'') FROM memories m
		 JOIN mem_vectors v ON v.memory_id = m.id WHERE v.model = ? AND v.dim = ?
		 AND length(v.vec) = (SELECT length(vec) FROM mem_vectors WHERE model = ? GROUP BY 1 ORDER BY count(*) DESC, 1 DESC LIMIT 1)`,
		emb.ModelID(), emb.Dim(), emb.ModelID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	valid := make(map[string]bool, len(live))
	for rows.Next() {
		var id, title, text string
		if err := rows.Scan(&id, &title, &text); err != nil {
			return nil, err
		}
		if m := want[id]; m != nil && !changed[id] && m.Title == title && m.Text == text {
			valid[id] = true
		}
	}
	return valid, rows.Err()
}

// dropOtherVectors deletes every vector whose id is not in keep and returns the
// live memories that now have none.
func dropOtherVectors(ctx context.Context, tx *sql.Tx, keep map[string]bool, live []Memory) ([]Memory, error) {
	if len(keep) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM mem_vectors`)
		return live, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, memory_id FROM mem_vectors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drop []int64
	for rows.Next() {
		var rowid int64
		var id sql.NullString
		if err := rows.Scan(&rowid, &id); err != nil {
			return nil, err
		}
		if !keep[id.String] {
			drop = append(drop, rowid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM mem_vectors WHERE rowid=?`, drop); err != nil {
		return nil, err
	}
	var missing []Memory
	for _, m := range live {
		if !keep[m.ID] {
			missing = append(missing, m)
		}
	}
	return missing, nil
}
