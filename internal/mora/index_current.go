package mora

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
)

// index_current.go decides whether a rebuild would only write the index it
// already has. A sync that changed no record asks before it pays for one.

// Rows a rebuild stamps in index_meta next to the content manifest.
const (
	// metaRebuildInputs digests what a rebuild reads besides the vault files,
	// after the commitments generation of that rebuild. An older binary rewrites
	// the generation but not this row, so its rebuild never passes for ours. The
	// row is empty when an input changed while the rebuild ran.
	metaRebuildInputs = "rebuild_inputs"
	// metaRebuildValidUntil is the next instant at which the clock alone changes
	// the result: the earliest future review date of a decision, or empty.
	metaRebuildValidUntil = "rebuild_valid_until"
	// metaFullRebuildAt is the time of the last rebuild that filled the full-text
	// tables again. The projection timestamps cannot stand in for it: a write that
	// refreshes only changed rows may move them without healing anything.
	metaFullRebuildAt = "full_rebuild_at"
)

// fullRebuildMaxAge bounds how long syncs with nothing new may keep an index
// whose damage the checks here cannot see.
const fullRebuildMaxAge = 24 * time.Hour

// runningBinary identifies the code that runs. Version and commit do not: two
// builds of one commit with different local edits share both. It is taken once,
// at process start, because an install may replace the file while an old server
// still runs, and that server must not sign its rows with the new file. Empty
// means unknown.
var runningBinary = executableFingerprint()

// executableFingerprint describes the executable's file as it is now.
func executableFingerprint() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", info.Size(), info.ModTime().UnixNano())
}

// rebuildInputs digests every rebuild input that the vault manifest does not
// cover: the binary, the config, the source list, the governance ledger, the
// embedder, and whether stale sources make commitments uncertain.
func rebuildInputs(cfg Config, emb Embedder, now time.Time) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "build %q %q\n", BuildVersion, BuildCommit)
	if runningBinary == "" {
		return "", errors.New("the running binary is unknown")
	}
	fmt.Fprintf(h, "binary %s\n", runningBinary)
	conf, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(h, "config %s\n", conf)
	for _, path := range []string{filepath.Join(cfg.ConfigDir, "sources.json"), governanceStore(cfg).Path()} {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		fmt.Fprintf(h, "file %t %x\n", err == nil, sha256.Sum256(b))
	}
	fmt.Fprintf(h, "embedder %q %d %q\n", emb.ModelID(), emb.Dim(), embedderDigestOf(emb))
	fmt.Fprintf(h, "uncertain %t\n", commitmentSnapshotUncertain(cfg, now))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stampRebuildInputs records the inputs inside the rebuild's transaction. before
// is the digest taken when the rebuild started.
func stampRebuildInputs(ctx context.Context, tx *sql.Tx, cfg Config, emb Embedder, generation, before string, mems []Memory, now time.Time) error {
	after, err := rebuildInputs(cfg, emb, now)
	stamp := generation + " " + after
	if err != nil || after != before {
		stamp = "" // unknown inputs: the next sync rebuilds
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES(?,?),(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		metaRebuildInputs, stamp, metaRebuildValidUntil, nextDecisionReview(mems, now))
	return err
}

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

// ingestJournalsAbsent reports whether no source has an ingest journal. Index
// health reads a journal it cannot open as no journal; here that is a doubt.
func ingestJournalsAbsent(cfg Config) bool {
	root := ingestpkg.JournalRoot(cfg)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		f, err := os.Open(ingestpkg.JournalPath(cfg, e.Name()))
		if err == nil {
			_ = f.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// nextDecisionReview returns the earliest future review date of a decision that
// governs commitments now. Expiry is the only way the clock changes a decision.
func nextDecisionReview(mems []Memory, now time.Time) string {
	var next time.Time
	for _, m := range mems {
		if m.Type != "decision" || !memoryMayGovernCommitments(m, now) {
			continue
		}
		review, err := time.Parse(time.RFC3339, normalizeDecisionValidity(m).ReviewBy)
		if err == nil && (next.IsZero() || review.Before(next)) {
			next = review
		}
	}
	if next.IsZero() {
		return ""
	}
	return next.UTC().Format(time.RFC3339Nano)
}

// indexIsCurrent reports whether the committed index is healthy and a rebuild
// would derive the same rows again. Every doubt is a no, so the caller rebuilds
// and any real error surfaces there.
func indexIsCurrent(ctx context.Context, cfg Config) bool {
	now := indexClock()
	if h := indexHealthOf(cfg, now); h.State != idxFresh || h.PendingOps > 0 || !ingestJournalsAbsent(cfg) {
		return false
	}
	db, err := openIndexROForCheck(ctx, cfg)
	if err != nil {
		return false
	}
	defer db.Close()
	meta, err := readIndexMeta(db)
	if err != nil || meta[metaRebuildInputs] == "" || meta["vault_manifest_digest"] == "" ||
		meta["vault_manifest_algo"] != indexManifestAlgo {
		return false
	}
	if fullRebuildDue(meta, now) {
		return false
	}
	if raw := meta[metaRebuildValidUntil]; raw != "" {
		until, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || !until.After(now) {
			return false
		}
	}
	emb, err := chooseEmbedderFor(cfg)
	if err != nil {
		return false
	}
	inputs, err := rebuildInputs(cfg, emb, now)
	if err != nil || meta["commitments_generation"]+" "+inputs != meta[metaRebuildInputs] {
		return false
	}
	if marker, present, err := readVaultMarker(cfg); err != nil || !present || marker.VaultID != meta["vault_id"] {
		return false
	}
	if !indexTablesIntact(ctx, db) {
		return false
	}
	digest, unreadable, err := vaultManifestNow(cfg)
	return err == nil && unreadable == 0 && digest == meta["vault_manifest_digest"]
}

// indexTablesIntact checks the pages of every table: a damaged file can still
// answer the reads above. It names the ordinary tables one by one, the full-text
// storage tables included, because a check of the whole file also compares each
// full-text index with its text, which costs over ten times as much. So damage
// inside a full-text index whose pages still read well passes here. The full
// rebuild that fullRebuildDue asks for once a day heals it.
func indexTablesIntact(ctx context.Context, db *sql.DB) bool {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL TABLE%'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false
		}
		tables = append(tables, name)
	}
	if rows.Err() != nil {
		return false
	}
	rows.Close()
	for _, name := range tables {
		var check string
		if err := db.QueryRowContext(ctx, `PRAGMA quick_check('`+strings.ReplaceAll(name, "'", "''")+`')`).Scan(&check); err != nil || check != "ok" {
			return false
		}
	}
	return true
}

// openIndexROForCheck opens the index without the self-healing rebuild that
// openIndexRO runs.
func openIndexROForCheck(ctx context.Context, cfg Config) (*sql.DB, error) {
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// vaultManifestNow hashes the vault as it is on disk, the same way a rebuild does.
func vaultManifestNow(cfg Config) (digest string, unreadable int, err error) {
	files, err := allMemoryFiles(cfg)
	if err != nil {
		return "", 0, err
	}
	lines := make([]string, len(files))
	genericutil.ParallelEach(len(files), func(i int) {
		if b, rerr := os.ReadFile(files[i]); rerr == nil {
			lines[i] = manifestLine(cfg, files[i], sha256.Sum256(b))
		}
	})
	// Mirror the rebuild loop: an unreadable file gets no line.
	lines = slices.DeleteFunc(lines, func(line string) bool { return line == "" })
	return manifestDigestOf(lines), len(files) - len(lines), nil
}
