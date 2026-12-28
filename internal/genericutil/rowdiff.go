package genericutil

import (
	"context"
	"database/sql"
)

// RewriteIsCheaper reports whether so many of a table's rows differ that
// clearing and refilling it beats editing rows one by one.
func RewriteIsCheaper(changed, total int) bool { return changed > 500 && changed > total/5 }

// DeleteRowIDs runs a one-argument DELETE for each row id.
func DeleteRowIDs(ctx context.Context, tx *sql.Tx, query string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
