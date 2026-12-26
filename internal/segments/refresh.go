package segments

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	"github.com/pyranthus-hq/mora/internal/memory"
)

type storedRow struct{ ref, memoryID, sender, recipients, at, refs, text string }

// Refresh makes the segment tables equal to what clearing them and calling
// Write for each memory in order gives, but touches only the rows that differ.
func (s *Statements) Refresh(ctx context.Context, tx *sql.Tx, mems []memory.Memory) error {
	derived := make([]struct {
		rows []storedRow
		diag *Diagnostic
		err  error
	}, len(mems))
	genericutil.ParallelEach(len(mems), func(i int) {
		d := &derived[i]
		var rows []Row
		rows, d.diag = Derive(mems[i])
		for _, r := range rows {
			row, err := storedRowOf(r)
			if err != nil {
				d.err = err
				return
			}
			d.rows = append(d.rows, row)
		}
	})
	want := map[string]*storedRow{}
	var order []string
	var diags []Diagnostic
	for i := range derived {
		d := &derived[i]
		if d.err != nil {
			return d.err
		}
		shared := 0
		for k := range d.rows {
			ref := d.rows[k].ref
			if want[ref] != nil {
				shared++ // the first memory in vault order owns the ref, as in Write
				continue
			}
			want[ref] = &d.rows[k]
			order = append(order, ref)
		}
		if d.diag == nil && shared > 0 {
			d.diag = &Diagnostic{MemoryID: mems[i].ID, Reason: DiagSharedRef, MetaCount: len(d.rows), BodyCount: shared}
		}
		if d.diag != nil {
			diags = append(diags, *d.diag)
		}
	}

	// A ref is kept only when both tables hold it once with the wanted value.
	inTable, inFTS := map[string]bool{}, map[string]bool{}
	var dropTable, dropFTS []int64
	changed := map[string]bool{} // each ref once, however many of its rows go or come
	keptTable, keptFTS := map[string]int64{}, map[string]int64{}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, evidence_ref, memory_id, sender, recipients, at, block_refs, text FROM gmail_segments`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var c [7]sql.NullString
		if err := rows.Scan(&id, &c[0], &c[1], &c[2], &c[3], &c[4], &c[5], &c[6]); err != nil {
			return err
		}
		got := storedRow{c[0].String, c[1].String, c[2].String, c[3].String, c[4].String, c[5].String, c[6].String}
		if w := want[got.ref]; w != nil && *w == got {
			inTable[got.ref], keptTable[got.ref] = true, id
		} else {
			dropTable = append(dropTable, id)
			changed[got.ref] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `SELECT rowid, evidence_ref, text FROM gmail_segments_fts`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var ref, text sql.NullString
		if err := rows.Scan(&id, &ref, &text); err != nil {
			return err
		}
		if w := want[ref.String]; w != nil && w.text == text.String && !inFTS[ref.String] {
			inFTS[ref.String], keptFTS[ref.String] = true, id
		} else {
			dropFTS = append(dropFTS, id)
			changed[ref.String] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var missing []string
	for _, ref := range order {
		if inTable[ref] && inFTS[ref] {
			continue
		}
		missing = append(missing, ref)
		changed[ref] = true
		if inTable[ref] {
			dropTable = append(dropTable, keptTable[ref])
		}
		if inFTS[ref] {
			dropFTS = append(dropFTS, keptFTS[ref])
		}
	}

	if genericutil.RewriteIsCheaper(len(changed), len(order)) {
		// A drop costs far less than a DELETE of every row; see dropFTSTables.
		for _, q := range []string{DeleteStatements[0], `DROP TABLE gmail_segments_fts`, SchemaStatements[1]} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		missing = order
	} else {
		if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM gmail_segments WHERE rowid=?`, dropTable); err != nil {
			return err
		}
		if err := genericutil.DeleteRowIDs(ctx, tx, `DELETE FROM gmail_segments_fts WHERE rowid=?`, dropFTS); err != nil {
			return err
		}
	}
	for _, ref := range missing {
		w := want[ref]
		if _, err := s.seg.ExecContext(ctx, w.ref, w.memoryID, w.sender, w.recipients, w.at, w.refs, w.text); err != nil {
			return err
		}
		if _, err := s.fts.ExecContext(ctx, w.ref, w.text); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, DeleteStatements[2]); err != nil {
		return err
	}
	for _, d := range diags {
		if _, err := s.diag.ExecContext(ctx, d.MemoryID, d.Reason, d.MetaCount, d.BodyCount); err != nil {
			return err
		}
	}
	return nil
}

func storedRowOf(r Row) (storedRow, error) {
	recipients, err := json.Marshal(r.Recipients)
	if err != nil {
		return storedRow{}, err
	}
	refs, err := json.Marshal(r.BlockRefs)
	if err != nil {
		return storedRow{}, err
	}
	return storedRow{r.EvidenceRef, r.MemoryID, r.Sender, string(recipients), r.At, string(refs), r.Text}, nil
}
