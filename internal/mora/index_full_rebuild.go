package mora

import (
	"context"
	"database/sql"
	"time"
)

// metaFullRebuildAt is the time of the last rebuild that filled the full-text
// tables again. The projection timestamps cannot stand in for it: a write that
// refreshes only changed rows may move them without healing anything.
const metaFullRebuildAt = "full_rebuild_at"

// fullRebuildMaxAge bounds how long refreshes may keep an index whose damage
// they cannot see: they compare the stored text, not the words indexed for it.
const fullRebuildMaxAge = 24 * time.Hour

// stampFullRebuild records, inside the rebuild's transaction, that the full-text
// tables were filled again.
func stampFullRebuild(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		metaFullRebuildAt, now.UTC().Format(time.RFC3339Nano))
	return err
}

// fullRebuildDue reports whether the last full rebuild is too old. A time that
// is missing, unreadable or in the future counts as too old.
func fullRebuildDue(meta map[string]string, now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, meta[metaFullRebuildAt])
	return err != nil || at.After(now) || now.Sub(at) > fullRebuildMaxAge
}
