package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// FTSResult is the parent-grain FTS query result and the widened pool limit used.
type FTSResult struct {
	Memories  []memory.Memory
	ParentIDs []string
	PoolLimit int
}

// ExecuteFTS queries the canonical memories FTS join with pre-rank scope/source/time filtering.
func ExecuteFTS(ctx context.Context, db *sql.DB, query, scope string, limit int, filter Filter) (FTSResult, error) {
	match := FTSQuery(query)
	if strings.TrimSpace(match) == "" {
		return FTSResult{}, nil
	}
	sqlLimit := limit
	if limit > 0 {
		sqlLimit = limit * 5
		if sqlLimit < 50 {
			sqlLimit = 50
		}
	}
	// Rank the IDs alone, then read the records of the pool: the ranked list is longer
	// than the pool, and carrying each text through the sort is slow.
	sqlq := `SELECT m.id, bm25(memories_fts) FROM memories_fts JOIN memories m ON m.id = memories_fts.id WHERE memories_fts MATCH ?`
	args := []any{match}
	if scope != "" {
		sqlq += ` AND m.scope = ?`
		args = append(args, scope)
	}
	if clause, fargs := filter.SQLPredicate(); clause != "" {
		sqlq += clause
		args = append(args, fargs...)
	}
	sqlq += ` ORDER BY bm25(memories_fts, 0.0, 1.0, 5.0, 3.0, 1.0, 1.0), m.id LIMIT ?`
	args = append(args, RankedPool(sqlLimit))
	// One read transaction: both queries must see the same index.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FTSResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	type hit struct {
		id    string
		score float64
	}
	var hits []hit
	err = eachRow(ctx, tx, sqlq, args, func(rows *sql.Rows) error {
		var h hit
		err := rows.Scan(&h.id, &h.score)
		hits = append(hits, h)
		return err
	})
	if err != nil {
		return FTSResult{}, err
	}
	if limit > 0 {
		hits = CapConversations(hits, func(h hit) string { return h.id }, sqlLimit)
	}
	wanted := make([]string, len(hits))
	for i, h := range hits {
		wanted[i] = h.id
	}
	encoded, _ := json.Marshal(wanted)
	loaded := map[string]memory.Memory{}
	err = eachRow(ctx, tx, `SELECT id, scope, type, title, tags, source, created_at, path, text FROM memories WHERE id IN (SELECT value FROM json_each(?))`, []any{string(encoded)}, func(rows *sql.Rows) error {
		var m memory.Memory
		var tags string
		err := rows.Scan(&m.ID, &m.Scope, &m.Type, &m.Title, &tags, &m.Source, &m.CreatedAt, &m.Path, &m.Text)
		m.Tags = genericutil.SplitCSV(tags)
		m.VaultDir = filter.VaultDir
		loaded[m.ID] = m
		return err
	})
	var out []memory.Memory
	for _, h := range hits {
		if m, ok := loaded[h.id]; ok {
			m.Score = h.score
			out = append(out, m)
		}
	}
	if err != nil {
		return FTSResult{}, err
	}
	ids := make([]string, len(out))
	for i, m := range out {
		ids[i] = m.ID
	}
	return FTSResult{Memories: out, ParentIDs: ids, PoolLimit: sqlLimit}, nil
}

func eachRow(ctx context.Context, db *sql.Tx, query string, args []any, read func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := read(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
