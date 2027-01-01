package mora

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"strings"
	"time"
)

// indexUpsert incrementally reflects a single authored memory into the search
// index — reprocessing ONLY that memory, instead of the DELETE-then-reinsert-
// everything (re-parse every vault file, rebuild the whole entity graph, re-embed
// every vector) that rebuildIndex performs. It is the hot-path replacement for
// rebuildIndex on `mora write` and MCP write_memory: N concurrent agent writers
// otherwise each serialize a full-vault rebuild (O(N × vault) work + writer-lock
// thrash that overruns busy_timeout and surfaces as degraded index_stale warnings).
//
// This is a large CONSTANT-FACTOR win, not an asymptotic one: ~59× faster than a
// full rebuild at ~1k memories (BenchmarkIndexUpsert1k vs BenchmarkRebuildIndex1k),
// dominated by the fsync/commit. It is NOT O(1) per write — `DELETE FROM
// memories_fts WHERE id=?` is a full FTS vtable SCAN (skipped for a new id, see
// clearRowsForUpsert) and `SELECT COUNT(*) FROM
// memories` walks the PK index (both EXPLAIN QUERY PLAN-verified), so the per-write
// cost still grows linearly with vault size, just with a tiny constant. The win is
// that it skips the whole vault's re-parse / graph-rebuild / re-embed work.
//
// It touches ONLY the memories table and its FTS row — the single chokepoint every
// search arm JOINs through, so a written memory is immediately findable via FTS. It
// does NOT update the entity graph (entities/edges) or per-memory vectors
// (mem_vectors):
//
//   - The entity graph is a whole-corpus product: buildGraph derives structural
//     entities (scope / tag / [[wikilink]] / category, plus a per-memory hub) from
//     EVERY memory Meta-INDEPENDENTLY, and canonicalizePersons merges person
//     identities ACROSS memories while writeGraph's INSERT OR REPLACE recomputes an
//     entity's mention_count from the rows it sees. So an authored write genuinely
//     adds graph nodes (at minimum its scope: entity and hub) — but a CORRECT
//     single-memory graph delta is not a local operation, and rebuilding the graph
//     per write is the O(vault) cost this change removes.
//   - Vectors feed only the HYBRID retrieval path, which defaultSearch enables ONLY
//     when a semantic embedder (Ollama) is configured; under the default static-hash
//     embedder search is FTS-only, so a missing vector has no effect there (the
//     embedder-gated routing rule: defaultSearch enables hybrid only under a semantic
//     embedder — hybrid.go). Under a semantic embedder the new memory is a real but BOUNDED, self-
//     healing recall gap on the hybrid arm: fully searchable via FTS immediately, and
//     it gains its vector at the next full rebuild.
//
// Both reconcile on the next FULL rebuild, which still runs on the untouched paths:
// the scheduled index-hourly job, `mora index rebuild`, connector sync, and delete —
// so the graph/vector lag is bounded by the rebuild cadence, not indefinite. The
// vault (Markdown files) remains the source of truth; the index is a derived,
// eventually-consistent cache (invariant I1).
//
// Identity safety: indexUpsert honors the SAME vault-identity guard as rebuildIndex
// (vaultid.go). A write to a vault whose marker does not match the index the write
// would touch returns errRebuildBlocked WITHOUT modifying the index, so callers keep
// today's degraded-success handling (CLI: warn + exit 0; MCP: index_stale + warning,
// never isError). Cold-start and legacy/unbound states delegate to the full
// rebuildIndex, which creates the complete schema and binds identity.
func indexUpsert(ctx context.Context, cfg Config, m Memory) error {
	return outwaitRebuilds(ctx, cfg, writeWaitLimit, "", func(ctx context.Context) error { return indexUpsertOnce(ctx, cfg, m) })
}

// indexUpsertBusyDeadline bounds how long indexUpsert keeps re-entering its
// transaction while the index is contended. It composes with the DSN's 15s
// busy_timeout rather than replacing it: an attempt can itself block for that
// long inside SQLite's busy handler, so the worst-case surfacing latency is
// this deadline plus one wait, not this deadline.
var indexUpsertBusyDeadline = 5 * time.Second // a variable only so that a test can shorten it

// retryWhileIndexBusy re-runs op while it reports SQLite contention, until the
// deadline. It exists because busy_timeout is a per-WAIT budget, not a
// per-CALLER guarantee: a writer that queues behind a long rebuild can exhaust
// its wait and surface a raw "database is locked" to a caller the concurrency
// contract promises will never see one. That was observed exactly once, on the
// Windows CI runner under TestConcurrencyContractStress, and did not reproduce
// on a rerun of the same commit — which is the shape of a budget exhausted
// under an unlucky stall, not a lock-handling bug.
//
// Re-entering means a FRESH transaction every attempt, never a retried
// statement inside a failed one: a transaction that lost the race is finished,
// and only a new one can take the writer lock. This is safe to repeat because
// the upsert is idempotent by construction — it deletes and reinserts the rows
// for ONE memory id, so a partial attempt that rolled back leaves nothing for
// the next attempt to reconcile.
//
// The backoff is jittered for the reason atomicio.RenameReplaceWithRetry
// jitters: deterministic sleeps make contending writers retry in lockstep and
// keep colliding. A non-busy error surfaces on the first attempt and pays
// nothing.
func retryWhileIndexBusy(ctx context.Context, op func() error) error {
	var deadline time.Time
	for attempt := 0; ; attempt++ {
		err := op()
		if !isIndexBusyErr(err) {
			return err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(indexUpsertBusyDeadline)
		} else if !time.Now().Before(deadline) {
			return err
		}
		capMs := 1 << min(attempt, 5) // backoff ceiling grows 1,2,4,8,16,32,32… ms
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(1+mrand.IntN(capMs)) * time.Millisecond):
		}
	}
}

func indexUpsertOnce(ctx context.Context, cfg Config, m Memory) error {
	return indexMutateOnce(ctx, cfg, false,
		func() error { _, err := rebuildIndex(ctx, cfg); return err },
		func(tx *sql.Tx) error { return stageUpsert(ctx, cfg, tx, m) })
}

// indexMutateOnce runs ONE small incremental index transaction: the stage
// callback edits rows, then the shared tail applies the vault-identity guard,
// identity binding, count/timestamp stamps and manifest invalidation before
// commit. fallback runs instead on a cold/legacy/unbound index. allowEmpty lets
// a user delete empty the index (Allow mode); identity mismatches still block.
func indexMutateOnce(ctx context.Context, cfg Config, allowEmpty bool, fallback func() error, stage func(*sql.Tx) error) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}

	// Cold-start / legacy gate — decided on a READ connection, holding NO write
	// transaction, so the delegated rebuild's own immediate tx is never blocked by
	// ours. A missing index, a stale schema version, missing tables, or an index
	// that never recorded a vault_id (pre-identity / never-bound) all delegate to
	// the full rebuild: it builds the complete schema, binds identity, and is cheap
	// precisely in these one-time cold-start cases. Once bound, vault_id is only ever
	// rewritten to another non-empty id, so a probe that sees it non-empty guarantees
	// the incremental path below always operates on an identity-bound index.
	ready, indexID, err := indexReadyForUpsert(ctx, cfg)
	if err != nil {
		return err
	}
	if !ready || indexID == "" {
		return fallback()
	}

	// Incremental fast path. Share rebuildIndex's writer DSN (rwIndexDSN) and its
	// one-tiny-immediate-tx discipline: _txlock=immediate grabs the writer lock up
	// front (no mid-tx deferred-to-immediate upgrade that cannot retry), the 15s
	// busy_timeout lets concurrent writers wait out each other's sub-millisecond
	// commit window instead of surfacing a raw "database is locked", and
	// journal_mode(WAL) keeps concurrent reader processes from blocking this write.
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		return err
	}
	defer db.Close()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds; the safety net on any early return

	// Capture prior state before staging the change, for the identity guard.
	oldCount := 0
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories`).Scan(&oldCount); err != nil {
		return err
	}
	curIndexID := ""
	_ = tx.QueryRowContext(ctx, `SELECT value FROM index_meta WHERE key='vault_id'`).Scan(&curIndexID)

	if err := stage(tx); err != nil {
		return err
	}

	// Real post-count (reflects this tx's staged delete+insert). Feeding the TRUE
	// count into assessRebuild keeps decBlockEmpty reachable — a single-row upsert
	// can't empty a populated index, but computing it honestly means the guard can
	// never be fooled by a fabricated count.
	newCount := 0
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories`).Scan(&newCount); err != nil {
		return err
	}

	// Validate-before-commit vault-identity guard (mirrors rebuildIndex): a write
	// against a vault whose marker does not match the index rolls back (via the
	// deferred Rollback) and returns errRebuildBlocked — the index is left untouched
	// and the caller degrades. On the incremental path curIndexID is non-empty
	// (guaranteed by the cold-start gate above), so the live decisions are
	// decProceed vs decBlockIdentity; decBlockEmpty is handled defensively.
	marker, markerPresent, err := readVaultMarker(cfg)
	if err != nil {
		return err
	}
	decision := assessRebuild(oldCount, newCount, marker.VaultID, markerPresent, curIndexID)
	if (decision == decBlockEmpty && !allowEmpty) || decision == decBlockIdentity {
		if werr := writeBlockRecord(cfg, decision, cfg.VaultDir, oldCount, newCount); werr != nil {
			_ = werr // best-effort; do not mask the block error
		}
		return fmt.Errorf("%w: %s", errRebuildBlocked, rebuildBlockMessage(decision, cfg.VaultDir, oldCount))
	}

	// Bind identity exactly as rebuildIndex does (adopt a fresh id if unbound,
	// self-heal a lost marker), then keep index_meta.memory_count consistent with
	// the row count. effID equals curIndexID on the ordinary same-vault write, so
	// this is a single tiny upsert in the common case.
	effID := curIndexID
	if effID == "" {
		seed := marker.VaultID
		if seed == "" {
			seed = "v_" + newID()
		}
		effID, err = createVaultMarkerIfAbsent(cfg, seed)
		if err != nil {
			return err
		}
	} else if !markerPresent {
		if _, err = createVaultMarkerIfAbsent(cfg, effID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES('memory_count',?),('vault_id',?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		fmt.Sprintf("%d", newCount), effID); err != nil {
		return err
	}
	// Gate 2 (Finding 2): the incremental path reflects this write into memories+FTS
	// only, so it advances indexed_at + fts_indexed_at but NEVER
	// graph_indexed_at/vectors_indexed_at — their relation is the honest graph-lag
	// signal (B1 rule 6). Stamped inside this committing tx so it advances only on a
	// committed upsert.
	stampNow := indexClock().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES('indexed_at',?),('fts_indexed_at',?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, stampNow, stampNow); err != nil {
		return err
	}
	// B1a: invalidate the content manifest. The incremental path must not pay an
	// O(vault) hash walk (that is the whole point of skipping the full rebuild), so
	// the manifest is ABSENT until the next full rebuild — doctor then reads
	// "unverified", never a false CRITICAL after every `mora write`.
	if _, err := tx.ExecContext(ctx, `DELETE FROM index_meta WHERE key LIKE 'vault_manifest_%' AND key<>?`, vectorTextsKey); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	_ = clearBlockRecord(cfg) // best-effort: a stale block record must not fail a good write
	return nil
}

// stageUpsert delete-then-inserts one memory's rows (memories + FTS, plus the
// Gmail-segment and activity-stamp projections) inside tx. Insert shapes mirror
// rebuildIndex exactly so an incrementally-added row is byte-identical to a
// fully-rebuilt one. A tombstone (deleted_at set) stays deleted from the
// searchable tables, mirroring rebuild's DeletedAt skip — authored writes are
// never tombstones, so this is defensive.
func stageUpsert(ctx context.Context, cfg Config, tx *sql.Tx, m Memory) error {
	if err := clearRowsForUpsert(ctx, tx, m.ID); err != nil {
		return err
	}
	if err := markVectorTextChanged(ctx, tx, m.ID); err != nil {
		return err
	}
	if inSearchIndex(cfg, m) {
		path, err := memoryPath(cfg, m)
		if err != nil {
			return err
		}
		// The segment and activity projections derive provenance from the path.
		m.Path = path
		m = inVault(cfg, m)
		tags := strings.Join(m.Tags, ",")
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memories VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			m.ID, m.Scope, m.Type, m.Title, tags, m.Source, m.CreatedAt, path, m.Text,
			providerToType(m.Provider), m.Account, createdAtUnix(m.CreatedAt)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memories_fts VALUES (?, ?, ?, ?, ?, ?)`,
			m.ID, m.Scope, m.Title, tags, m.Source, m.Text); err != nil {
			return err
		}
		gsegStmts, err := prepareGmailSegStmts(ctx, tx)
		if err != nil {
			return err
		}
		werr := writeGmailSegments(ctx, gsegStmts, m)
		gsegStmts.Close()
		if werr != nil {
			return werr
		}
		stampStmt, err := prepareActivityStampStmt(ctx, tx)
		if err != nil {
			return err
		}
		werr = writeActivityStamp(ctx, stampStmt, m)
		stampStmt.Close()
		if werr != nil {
			return werr
		}
	}
	return nil
}

// clearRowsForUpsert makes room for one memory's new rows. A brand-new id has no
// rows to remove, but memories_fts and the Gmail-segment tables have no index on
// it, so each of those deletes reads a whole table to find nothing: seconds when
// the file is not in memory. Every writer puts those rows beside a memories row
// in the same transaction, so an id with no memories row has none.
//
// Only the upsert may skip. A delete always runs deleteMemoryRows in full, so
// removed text is scrubbed even if that pairing were ever broken.
func clearRowsForUpsert(ctx context.Context, tx *sql.Tx, id string) error {
	var known bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memories WHERE id=?)`, id).Scan(&known); err != nil {
		return err
	}
	if known {
		return deleteMemoryRows(ctx, tx, id)
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM activity_stamps WHERE memory_id=?`, id)
	return err
}

// deleteMemoryRows removes one memory id from the memories table, its FTS row
// (a plain, non-external-content FTS5 table, so an ordinary DELETE ... WHERE
// id=? is valid) and the Gmail-segment / activity-stamp projections. Issue #243
// parity: the incremental path carries no explicit contract pin, so it mirrors
// the full rebuild's own fail-closed rules.
func deleteMemoryRows(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memories_fts WHERE id=?`, id); err != nil {
		return err
	}
	if err := clearGmailSegmentsFor(ctx, tx, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM activity_stamps WHERE memory_id=?`, id)
	return err
}

// deleteMemoryProjections removes the derived rows that quote or point at one
// memory: its graph hub node and every edge it is evidence for (these feed
// list_entities, get_entity, neighbours and counts), its embedding vector and its
// commitment rows (think and the brief read these without a file check). Unlike
// an upsert, a delete must not leave them for a later rebuild: they would keep
// serving the deleted content. Entity mention_count aggregates are not per
// memory and are corrected by the deferred reconcile; entities left with no
// evidence are already hidden by the evidence-based read paths. Tables a full
// rebuild writes per memory: memories, memories_fts, gmail segments,
// activity_stamps (deleteMemoryRows), plus edges, entities(hub), mem_vectors and
// commitments here.
func deleteMemoryProjections(ctx context.Context, tx *sql.Tx, id string) error {
	for _, q := range []string{
		`DELETE FROM edges WHERE src=?`, // idx_edges_src
		`DELETE FROM edges WHERE evidence_id=?`,
		`DELETE FROM entities WHERE id=?`,
		`DELETE FROM mem_vectors WHERE memory_id=?`,
		`DELETE FROM commitments WHERE memory_id=?`,
	} {
		arg := id
		if strings.Contains(q, "src=?") || strings.Contains(q, "entities") {
			arg = "memory:" + id // hubID(stableID)
		}
		if _, err := tx.ExecContext(ctx, q, arg); err != nil {
			return err
		}
	}
	return nil
}

// indexDelete drops one memory from the search index in a single small
// transaction, replacing the whole-vault rebuild a delete used to run inline
// (which held the SQLite writer lock 30-75s on a real vault). It returns the
// row count left in the index; a cold/legacy index falls back to the (cheap, in
// that case) Allow-mode rebuild. Graph, vector and commitment projections catch
// up in the deferred reconcile; the caller's pending-delete marker suppresses
// the id on every read path until then.
func indexDelete(ctx context.Context, cfg Config, id string) (remaining int, err error) {
	err = outwaitRebuilds(ctx, cfg, writeWaitLimit, "", func(ctx context.Context) error {
		return indexMutateOnce(ctx, cfg, true,
			func() error {
				n, rerr := rebuildIndexWithPolicy(ctx, cfg, policyAllow)
				remaining = n
				return rerr
			},
			func(tx *sql.Tx) error {
				if err := deleteMemoryRows(ctx, tx, id); err != nil {
					return err
				}
				if err := deleteMemoryProjections(ctx, tx, id); err != nil {
					return err
				}
				return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories`).Scan(&remaining)
			})
	})
	return remaining, err
}

// indexReadyForUpsert reports whether the on-disk index is usable for an
// incremental single-row upsert — it exists, carries the schema version this binary
// writes, has the complete D+E retrieval shape the upsert touches, and returns
// the bound vault_id (empty if the index never recorded one). It opens a READ connection only, so it
// holds no write lock while the caller decides whether to delegate to a full
// rebuild. Any "not ready" condition (including a missing db file) returns
// ready=false with a nil error so the caller cleanly falls back to rebuildIndex.
func indexReadyForUpsert(ctx context.Context, cfg Config) (ready bool, indexID string, err error) {
	if _, statErr := os.Stat(dbPath(cfg)); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, "", nil
		}
		return false, "", statErr
	}
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return false, "", err
	}
	defer db.Close()

	var uv int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&uv); err != nil {
		return false, "", err
	}
	if uv != indexSchemaVersion {
		return false, "", nil // stale/unstamped schema -> full rebuild re-stamps it
	}
	complete, err := indexUpsertSchemaComplete(ctx, db)
	if err != nil {
		return false, "", err
	}
	if !complete {
		return false, "", nil // partial D/E schema -> full rebuild creates the complete v5 union
	}
	var vid string
	switch err := db.QueryRowContext(ctx, `SELECT value FROM index_meta WHERE key='vault_id'`).Scan(&vid); {
	case errors.Is(err, sql.ErrNoRows):
		return true, "", nil // ready but unbound -> caller delegates so identity is bound
	case err != nil:
		return false, "", err
	}
	return true, vid, nil
}
