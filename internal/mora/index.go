package mora

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	embedpkg "github.com/pyranthus-hq/mora/internal/embed"
	graphpkg "github.com/pyranthus-hq/mora/internal/graph"
	"github.com/pyranthus-hq/mora/internal/graphstore"
	indexstore "github.com/pyranthus-hq/mora/internal/index"
	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
)

// sqliteErrorCode classifies one sqlite failure into a published index.* code.
//
// The match is on error prose because the driver gives nothing better: modernc's
// sqlite reports a missing table, a duplicate column, and an unopenable file as
// text, with no error number or sentinel to test against. Replacing that is out
// of scope here. What this function buys is that every such match now lives in
// ONE named place: a future phase that gains a structured signal rewrites this
// body, and the published taxonomy above it does not move.
//
// It is deliberately NOT folded into the call sites' own strings.Contains
// checks. Those gate CONTROL FLOW — which errors the rebuild transaction
// tolerates — and merging them into this classifier would widen what gets
// swallowed. This function only LABELS an error that is already being returned.
func sqliteErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errCodeIndexUnavailable
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unable to open database file"):
		return errCodeIndexUnavailable
	case strings.Contains(msg, "duplicate column name"),
		strings.Contains(msg, "no such table"),
		strings.Contains(msg, "no such column"):
		return errCodeIndexSchemaMismatch
	default:
		// Attributable to neither the index's shape nor its availability. An
		// unexplained sqlite failure is a Mora bug until proven otherwise.
		return errCodeInternalUnexpected
	}
}

func cmdIndex(ctx context.Context, args []string, stdout, stderr io.Writer, stdin io.Reader) (err error) {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit JSON")
	force := fs.Bool("force", false, "rebuild even if the vault looks empty or unfamiliar")
	ifNeeded := fs.Bool("if-needed", false, "rebuild only when this binary's index schema differs")
	if perr := fs.Parse(flagsFirst(args)); perr != nil {
		return newMoraError(errCodeUsageUnknownFlag, "usage", perr, "%v", perr)
	}
	if fs.NArg() == 0 && *jsonOut {
		cfg, err := loadConfigFor(ctx)
		if err != nil {
			return err
		}
		return emitReceipt(stdout, "mora.index", 1, struct {
			Subcommand       string `json:"subcommand"`
			DocumentsIndexed int    `json:"documents_indexed"`
			DurationMS       int64  `json:"duration_ms"`
			State            string `json:"state"`
		}{
			Subcommand: "status",
			State:      indexHealthOf(cfg, indexClock()).State,
		})
	}
	if fs.NArg() != 1 || fs.Arg(0) != "rebuild" || (*force && *ifNeeded) {
		return newMoraError(errCodeUsageUnknownValue, "usage", nil, "usage: mora index rebuild [--force | --if-needed]")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	// Diagnostics never share stdout with a --json receipt (CON-02).
	diagOutput := stdout
	if *jsonOut {
		diagOutput = stderr
	}
	if *ifNeeded {
		current, err := indexSchemaMatches(ctx, cfg)
		if err == nil && current {
			fmt.Fprintln(diagOutput, "index schema current; rebuild not needed")
			return nil
		}
	}
	// index-hourly producer chokepoint (HEALTH-11): stamp the rebuild's own outcome.
	// The updater's --if-needed probe owns its outcome in the update receipt; it
	// must not masquerade as the scheduled index-hourly producer.
	if !*ifNeeded {
		defer stampChokepoint(cfg, diagOutput, args, "index-hourly", producerClock(), &err)
	}
	policy := policyEnforce
	if *force {
		policy = policyAllow
	}
	started := time.Now()
	count, err := rebuildIndexWithPolicy(ctx, cfg, policy)
	if err != nil {
		return err
	}
	if *jsonOut {
		// The registry assigns `index rebuild` its own payload name; Plan 01-05
		// emitted the parent's `mora.index` here, which made one schema name
		// cover two shapes. The subcommand field is unchanged.
		return emitReceipt(stdout, "mora.index.rebuild", 1, struct {
			Subcommand       string `json:"subcommand"`
			DocumentsIndexed int    `json:"documents_indexed"`
			DurationMS       int64  `json:"duration_ms"`
			State            string `json:"state"`
		}{
			Subcommand:       "rebuild",
			DocumentsIndexed: count,
			DurationMS:       time.Since(started).Milliseconds(),
			State:            indexHealthOf(cfg, indexClock()).State,
		})
	}
	// The derived state-cache index page is refreshed inside rebuildIndexWithPolicy.
	fmt.Fprintf(stdout, "indexed %d memories\n", count)
	return nil
}
func dbPath(cfg Config) string { return indexstore.Path(cfg) }
func indexSchemaMatches(ctx context.Context, cfg Config) (bool, error) {
	if ok, err := indexstore.SchemaMatches(ctx, cfg, indexSchemaVersion); err != nil || !ok {
		return ok, err
	}
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return false, err
	}
	defer db.Close()
	if ok, err := indexSchemaPhysicalComplete(ctx, db); err != nil || !ok {
		return ok, err
	}
	return indexFTSTokenizersCurrent(ctx, db)
}

// indexFTSTokenizersCurrent reports false when memories_fts or gmail_segments_fts
// exists with DDL lacking the porter tokenizer (an index built before stemming).
// It is deliberately NOT part of indexSchemaPhysicalComplete, which the share
// index also uses. Only `index rebuild --if-needed` consumes it; it feeds no
// refusal path, so semantic-embedder users are not blocked by it.
func indexFTSTokenizersCurrent(ctx context.Context, db *sql.DB) (bool, error) {
	for _, name := range []string{"memories_fts", "gmail_segments_fts"} {
		var ddl string
		err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&ddl)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !strings.Contains(strings.ToLower(ddl), "porter") {
			return false, nil
		}
	}
	return true, nil
}
func roIndexDSN(cfg Config) string      { return indexstore.ReadOnlyDSN(cfg) }
func rwIndexDSN(cfg Config) string      { return indexstore.ReadWriteDSN(cfg) }
func checkIndexSchema(db *sql.DB) error { return indexstore.CheckSchema(db, indexSchemaVersion) }

func indexSchemaPhysicalComplete(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(activity_stamps)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	want := map[string]bool{"memory_id": false, "scope": false, "event_at": false, "event_at_unix": false, "event_at_nanos": false, "participation_json": false, "automated": false, "automation_basis": false, "version": false}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &def, &pk); err != nil {
			return false, err
		}
		if _, ok := want[name]; ok {
			want[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, present := range want {
		if !present {
			return false, nil
		}
	}
	return true, nil
}
func indexUpsertSchemaComplete(ctx context.Context, db *sql.DB) (bool, error) {
	return indexstore.UpsertSchemaComplete(ctx, db)
}

func openIndexRO(ctx context.Context, cfg Config) (*sql.DB, error) {
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return nil, err
	}
	verr := checkIndexSchema(db)
	if verr == nil {
		return db, nil
	}
	_ = db.Close()
	if !indexAutoHeal(cfg) {
		return nil, verr
	}
	if _, err := rebuildIndex(ctx, cfg); err != nil {
		return nil, fmt.Errorf("rebuilding a stale index (%v) failed: %w", verr, err)
	}
	db, err = sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return nil, err
	}
	if err := checkIndexSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// rebuildIndex is the ONE chokepoint every inline index repair passes through:
// the rebuild-on-missing in hybridSearchTrace, the graph rebuild in
// ensureIndexDB, and openIndexRO's schema auto-heal all land here. Guarding it
// once is why the read-only guarantee is three lines rather than a survey of
// every read path — and why a repair path added later is covered by default
// instead of by remembering.
//
// used is an optional trailing out-parameter that receives the embedder the
// rebuild indexed with. A caller that queries the fresh vectors next needs it: an
// embedder resolved before the rebuild can carry an older model digest that
// matches no row. It is meaningful only when the returned error is nil.
func rebuildIndex(ctx context.Context, cfg Config, used ...*Embedder) (int, error) {
	if readOnlyCall(ctx) {
		return 0, ErrReadOnlyRepairNeeded
	}
	return rebuildIndexWithPolicy(ctx, cfg, policyEnforce, used...)
}

// refreshIndex is rebuildIndex for the callers that run after every save and
// every sync. It reads and derives the whole vault just the same, but it writes
// only the text, message and vector rows that differ from what is stored. When
// it cannot compare safely, or the last full rebuild is over a day old, it
// rebuilds in full. An explicit `mora index
// rebuild`, a repair and a migration always rebuild in full.
func refreshIndex(ctx context.Context, cfg Config) (int, error) {
	if readOnlyCall(ctx) {
		return 0, ErrReadOnlyRepairNeeded
	}
	count, err := rebuildIndexWithPolicy(ctx, cfg, policyRefresh)
	if !errors.Is(err, errRowRefreshFailed) {
		return count, err
	}
	// The stored rows could not be edited, most likely because a full-text index
	// is damaged. The failed try is rolled back, and a full rebuild drops and
	// fills those tables, so it needs nothing from them.
	fmt.Fprintf(os.Stderr, "warn: %v; rebuilding the index in full\n", err)
	return rebuildIndexWithPolicy(ctx, cfg, policyEnforce)
}

// errRowRefreshFailed marks an error from the statements that only a refresh
// runs, so that refreshIndex can tell it from an error a full rebuild would
// meet too.
var errRowRefreshFailed = errors.New("refreshing the stored index rows failed")

// rowRefreshError marks err, unless a second try would fail for the same
// reason: the caller gave up, or the embedder does not answer.
func rowRefreshError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || errors.Is(err, errEmbedderUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", errRowRefreshFailed, err)
}
func rebuildIndexWithPolicy(ctx context.Context, cfg Config, policy rebuildPolicy, used ...*Embedder) (count int, err error) {
	activity, err := beginOperation(cfg, operationKindIndexRebuild, "preparing", cfg.OperationClock())
	if err != nil {
		return 0, fmt.Errorf("starting index rebuild activity: %w", err)
	}
	progress := startOperationProgress(cfg, activity, "preparing")
	activityCompleted := false
	committed := false
	defer func() {
		if activityCompleted {
			return
		}
		progressErr := progress.Stop()
		err = errors.Join(err, progressErr)
		code := "rebuild_failed"
		if committed {
			code = "post_commit_cleanup_failed"
		}
		finishErr := finishOperation(cfg, activity, operationFailed, "failed", operationCounts{Items: count, Errors: 1}, code, cfg.OperationClock())
		err = errors.Join(err, finishErr)
	}()
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return 0, err
	}
	release, alone, err := takeRebuildTurn(ctx, cfg)
	if err != nil {
		return 0, err
	}
	defer release()
	// A4 — the rebuild marks ITSELF before opening the writer tx. A rebuild that
	// fails, is killed, or is blocked leaves this op, so the index reads dirty and
	// every surface reddens, while the prior committed index is preserved (the
	// deferred tx.Rollback below). Its own op is cleared by the covering commit
	// (rule a: marked_at <= listing_started_at). A no-op on a cold-start index
	// (indexReadyForUpsert==false): the state is already `never`, worse than dirty.
	// The op carries this run's activity id: while that receipt is live and
	// running, health reads the self-op as refreshing; once the run fails or its
	// owner dies, the same op reads dirty.
	if _, markErr := markIndexDirty(ctx, cfg, pendingOp{Kind: opKindRebuild, RunID: activity.RunID}); markErr != nil {
		return 0, fmt.Errorf("marking index rebuild dirty: %w", markErr)
	}
	// On ANY failed return, best-effort stamp the reason in a separate tx (after the
	// writer lock below is released — this defer is registered first, so LIFO runs
	// it last). The pending op is deliberately NOT cleared on failure.
	defer func() {
		if err != nil {
			stampIndexAttemptFailure(cfg, err)
		}
	}()
	// HEALTH-12 / Packet D2 — the ONE fail-closed embedder gate, for ALL 18 rebuild
	// triggers (they every one funnel through here, index.go's rebuildIndexWithPolicy;
	// a gate in cmdIndex alone would close none of them). Resolve BEFORE BeginTx so a
	// doomed rebuild never takes the writer lock — a latency choice, not a second
	// correctness gate. An unreachable configured `ollama` embedder returns
	// errEmbedderUnavailable and this HARD-FAILS: the self-op above stays (index reads
	// dirty), the previous vectors are untouched (no tx was ever opened), and NOTHING
	// is silently re-embedded with the static fallback (the recorded incident).
	if err := progress.Update("choosing_embedder", operationCounts{}); err != nil {
		return 0, err
	}
	emb, err := chooseEmbedderFor(cfg)
	if err != nil {
		return 0, err
	}
	for _, u := range used {
		*u = emb
	}
	// _txlock=immediate acquires the write lock at BeginTx instead of lazily
	// upgrading a deferred read lock mid-transaction — two concurrent rebuilds
	// would otherwise both start, then one hits SQLITE_BUSY on the first write and
	// cannot retry inside an open tx. The 15s busy_timeout matches the RO DSN so a
	// rebuild waits out a contending writer rather than failing fast.
	if err := progress.Update("opening_index", operationCounts{}); err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", rwIndexDSN(cfg))
	if err != nil {
		return 0, err
	}
	defer db.Close()

	// Rebuild the whole index inside ONE transaction so a mid-rebuild failure
	// rolls back to the prior committed index instead of leaving a half-empty
	// one (the DELETE-then-reinsert is destructive). Every write — schema,
	// DELETEs, memories, and FTS — must go through this same tx.
	//
	// The transaction holds SQLite's only writer lock, so the slow work comes
	// first, in the draft. What follows trusts nothing in the draft that it has not
	// compared with the vault as it is under the lock.
	if err := progress.Update("drafting", operationCounts{}); err != nil {
		return 0, err
	}
	draft, err := draftRebuild(ctx, cfg, db, activity.RunID, policy, emb, alone)
	if err != nil {
		return 0, err
	}
	if draft.staged > 0 {
		defer func() {
			if !committed { // best effort: the next rebuild drops them too
				ctx := context.WithoutCancel(ctx)
				_ = inIndexTx(ctx, cfg, writeWaitLimit, db, activity.RunID, func(tx *sql.Tx) error { return dropStagedTables(ctx, tx) })
			}
		}()
	}
	if testHookRebuildDrafted != nil {
		testHookRebuildDrafted(cfg)
	}
	var held *lockedVault
	defer func() {
		if held != nil {
			held.tx.Rollback() //nolint:errcheck // no-op once Commit succeeds; the safety net on any early return
		}
	}()
	for pass := 1; ; pass++ {
		if held, err = lockVault(ctx, cfg, db, activity.RunID, policy, emb, draft, progress); err != nil {
			return 0, err
		}
		var late []Memory
		if embedderIsSemantic(emb) && pass <= embedPasses {
			late = draft.notEmbedded(held.vault.live, held.kept)
		}
		embed := len(late) > lateEmbeds
		derive := pass <= derivePasses && len(held.vault.live) >= stageMinimum && held.inputs != "" &&
			draft.key != draftKey(held.vault, held.inputs)
		if !embed && !derive {
			break
		}
		// Another process changed the vault since the draft. Let the writers in while
		// the slow work is done for what is there now, and look at the vault again.
		_ = held.tx.Rollback()
		if embed {
			if err := draft.embedAll(cfg, emb, late); err != nil {
				return 0, err
			}
		}
		draft.derive(cfg, emb, held.read, held.vault, held.governance, held.inputs)
		if testHookRebuildDrafted != nil {
			testHookRebuildDrafted(cfg)
		}
	}
	tx, vault, files, governance := held.tx, held.vault, held.files, held.governance
	pendingSnapshot, journalSnapshot, listingStartedAt := held.pending, held.journals, held.listingStartedAt
	inputsBefore, keepUnchanged, kept := held.inputs, held.keepUnchanged, held.kept
	parsed, live := vault.parsed, vault.live
	key := draftKey(vault, inputsBefore)

	// Capture old state BEFORE the destructive DELETEs run — on a fresh db the
	// tables do not exist yet, so ignore errors and keep the zero values.
	oldCount := 0
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories`).Scan(&oldCount)
	indexID := ""
	_ = tx.QueryRowContext(ctx, `SELECT value FROM index_meta WHERE key='vault_id'`).Scan(&indexID)

	useStaged := stagedTablesIntact(ctx, tx, draft)
	if useStaged {
		if err := useStagedTables(ctx, tx); err != nil {
			if policy == policyRefresh {
				err = rowRefreshError(ctx, err)
			}
			return 0, err
		}
	} else {
		if err := dropStagedTables(ctx, tx); err != nil { // a dead rebuild may have left some
			return 0, err
		}
		if !keepUnchanged {
			if err := dropFTSTables(ctx, tx); err != nil {
				return 0, err
			}
		}
	}

	stmts := []string{
		// provider/account/created_at_unix (v4, #241): indexed so search.go/
		// hybrid.go/share.go's retrieval arms can filter by source/time
		// INSIDE SQL, before ORDER BY/LIMIT — a TRUE pre-rank predicate against
		// the SAME row the arm is already ranking, never a live vault-file
		// reopen or a lexical CreatedAt string compare mid-ranking. provider is
		// stored CANONICALIZED (providerToType(m.Provider), the same alias
		// sourceInstanceKey applies) so a query-time family filter is an exact
		// `=` match with no per-row alias resolution; created_at_unix is
		// CreatedAt parsed as an RFC3339 instant at write time (createdAtUnix,
		// search_filters.go), so a since_hours cutoff is a plain integer `>=`
		// compare, never string comparison. A FRESH db gets all three from this
		// CREATE; an EXISTING pre-column db gets them from the additive ALTERs
		// below (CREATE TABLE IF NOT EXISTS is a no-op once the table exists).
		memoriesSchema,
		memoriesFTSSchema,
		// Entity graph (I1): rebuildable from the vault Markdown, never the only home of state.
		// salience_micros (Phase 14): the frozen person-ranking sort key. A FRESH db gets it
		// from this CREATE; an EXISTING pre-column db gets it from the additive ALTER below
		// (CREATE TABLE IF NOT EXISTS is a no-op once the table exists, so it can't add it).
		`CREATE TABLE IF NOT EXISTS entities (id TEXT PRIMARY KEY, kind TEXT, display_name TEXT, aliases TEXT, mention_count INTEGER, first_seen TEXT, last_seen TEXT, salience_micros INTEGER)`,
		`CREATE TABLE IF NOT EXISTS edges (src TEXT, rel TEXT, dst TEXT, evidence_id TEXT, valid_from TEXT, valid_to TEXT, observed_at TEXT, invalidated_at TEXT, PRIMARY KEY (src, rel, dst, evidence_id))`,
		// person_merges (P13): the provenance of every applied identity fusion — which
		// two SOURCE person ids were merged, and by which signal (same-mailbox /
		// name-echo / confirmed). A dedicated table (not an edge) so merged-away member
		// ids can never leak into get_entity's evidence/neighbor derivation. Rebuildable.
		`CREATE TABLE IF NOT EXISTS person_merges (member_a TEXT, member_b TEXT, signal TEXT, detail TEXT, PRIMARY KEY (member_a, member_b, signal))`,
		`CREATE INDEX IF NOT EXISTS idx_edges_src ON edges(src)`,
		`CREATE INDEX IF NOT EXISTS idx_edges_dst ON edges(dst)`,
		`CREATE INDEX IF NOT EXISTS idx_edges_rel ON edges(rel)`,
		`CREATE INDEX IF NOT EXISTS idx_entities_kind ON entities(kind)`,
		// Hybrid retrieval (I2): one static-embedding vector per memory, rebuildable.
		`CREATE TABLE IF NOT EXISTS mem_vectors (memory_id TEXT PRIMARY KEY, dim INT, model TEXT, vec BLOB)`,
		// Typed commitments (Gate 3): a whole-vault, generation-stamped projection.
		// row_key is the CommitmentID whenever immutable opening refs exist. Legacy
		// pre-PR1 memories retain an internal row key but never receive a fabricated
		// commitment_id.
		`CREATE TABLE IF NOT EXISTS commitments (
			generation TEXT NOT NULL,
			row_key TEXT PRIMARY KEY,
			commitment_id TEXT UNIQUE,
			memory_id TEXT NOT NULL,
			payload TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_commitments_generation_memory ON commitments(generation, memory_id)`,
		// index_meta: vault-binding key/value store. Rows are rewritten by upsert on
		// each rebuild; deliberately NOT in the DELETE list so vault_id persists
		// across rebuilds and the guard can compare it.
		`CREATE TABLE IF NOT EXISTS index_meta (key TEXT PRIMARY KEY, value TEXT)`,
		activityStampSchemaStmts[0],
		activityStampSchemaStmts[1],
		activityStampSchemaStmts[2],
		activityStampSchemaStmts[3],
		`DELETE FROM entities`,
		`DELETE FROM edges`,
		`DELETE FROM person_merges`,
		`DELETE FROM commitments`,
		// Stamp the schema this binary writes (read paths refuse a mismatch).
		// Inside the same tx as everything else: a rolled-back rebuild must not
		// leave a fresh stamp on a stale index.
		fmt.Sprintf(`PRAGMA user_version = %d`, indexSchemaVersion),
	}
	// Issue #243 — the disposable Gmail evidence-segment projection: created
	// and cleared inside this SAME transaction as every other derived table
	// (frozen interface #1).
	stmts = append(stmts, gmailSegSchemaStmts...)
	if !keepUnchanged && !useStaged {
		stmts = append(stmts, `DELETE FROM memories`, `DELETE FROM memories_fts`)
		stmts = append(stmts, gmailSegDeleteStmts...)
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return 0, err
		}
	}
	// Additive-by-rebuild migration (Phase 14): an EXISTING entities table predating
	// salience_micros is NOT touched by the CREATE TABLE IF NOT EXISTS above (no-op once
	// the table exists), so add the column here. On a FRESH db the column already exists
	// and SQLite errors "duplicate column name" — tolerated so the atomic rebuild tx is
	// never aborted by this idempotent ALTER. Any OTHER error is fatal.
	if _, err := tx.ExecContext(ctx, `ALTER TABLE entities ADD COLUMN salience_micros INTEGER`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column name") {
		return 0, newCodedError(sqliteErrorCode(err), err, "%v", err)
	}
	// v4 (#241): same idempotent-ALTER migration for memories.provider/account/
	// created_at_unix — tolerated as a no-op ("duplicate column name") on a
	// fresh db whose CREATE above already has them.
	for _, col := range []string{
		`ALTER TABLE memories ADD COLUMN provider TEXT`,
		`ALTER TABLE memories ADD COLUMN account TEXT`,
		`ALTER TABLE memories ADD COLUMN created_at_unix INTEGER`,
	} {
		if _, err := tx.ExecContext(ctx, col); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return 0, newCodedError(sqliteErrorCode(err), err, "%v", err)
		}
	}
	count = len(live)
	stampStmt, err := prepareActivityStampStmt(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer stampStmt.Close()
	for _, m := range live {
		if err := writeActivityStamp(ctx, stampStmt, m); err != nil {
			return count, err
		}
	}
	switch {
	case useStaged && draft.stagedKey == vault.liveKey:
		// The staged tables hold exactly this corpus.
	case useStaged || keepUnchanged:
		// Either way the tables hold an earlier corpus: write only what differs.
		if err := refreshTextTables(ctx, tx, live); err != nil {
			return count, rowRefreshError(ctx, err)
		}
	default:
		if err := insertTextRows(ctx, tx, "", live); err != nil {
			return count, err
		}
	}

	// Materialize the entity graph from the just-indexed memories, in the SAME
	// transaction — a graph failure rolls back the whole index too (atomic). The
	// graph applies the confirmed cross-channel merges from the same governance
	// snapshot the parse loop used, so one rebuild cannot see two ledgers.
	if err := progress.Update("graph", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	if inputsBefore != "" && draft.key != key {
		draft.derive(cfg, emb, held.read, vault, governance, inputsBefore)
	}
	if err := storeGraph(ctx, tx, draft.graphFor(key, governance, vault)); err != nil {
		return count, err
	}

	// Materialize per-memory embedding vectors (I2 hybrid retrieval), same tx. `emb`
	// was resolved (and fail-closed-checked) BEFORE BeginTx above, so a config.toml
	// `embedder = "ollama"` opt-in indexes semantic vectors the query path will match,
	// and a mid-rebuild daemon death now surfaces as a real error from Embed (rolling
	// this whole tx back) instead of committing zero vectors.
	// The guard does the same when one of its digest checks sees that the model
	// changed mid-rebuild.
	if err := progress.Update("vectors", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	if keepUnchanged && !embedderIsSemantic(emb) {
		if err := refreshVectors(ctx, tx, draft.embedder(emb), live); err != nil {
			return count, rowRefreshError(ctx, err)
		}
	} else {
		missing, err := dropOtherVectors(ctx, tx, kept, live)
		if err != nil {
			if keepUnchanged {
				err = rowRefreshError(ctx, err)
			}
			return count, err
		}
		if err := writeVectors(ctx, tx, draft.embedder(guardRebuildModel(cfg, emb)), missing); err != nil {
			return count, err
		}
	}
	if err := stampVectorTexts(ctx, tx, emb); err != nil {
		return count, err
	}

	// Commitments are derived over the exact same whole-vault snapshot as the graph
	// and vectors. Their generation also binds the injected rebuild instant and
	// source-health snapshot because state_uncertain is a material input: two
	// different health snapshots must never share one generation id.
	if err := progress.Update("commitments", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	stampNow := indexClock().UTC()
	commitmentGeneration := commitmentGenerationOf(vault.manifestLines, cfg, stampNow)
	if err := storeCommitments(ctx, tx, commitmentGeneration, draft.commitmentsFor(key, governance, vault, cfg, stampNow), parsed, loadSourcesOrEmpty(cfg)...); err != nil {
		return count, err
	}

	// Gate 2 stamps, all INSIDE this committing tx so they advance ONLY on a
	// committed rebuild (never on a rolled-back one):
	//   - the three projection timestamps (Finding 2): a full rebuild advances all
	//     three; indexUpsert advances only fts_indexed_at, so their relation is the
	//     honest graph-lag signal (B1 rule 6).
	//   - MINIMAL embedder provenance (B1 rule 5 / HEALTH-12 mismatch arm): what
	//     RAN, so doctor can flag it against what the config now ASKS for.
	//   - the content manifest (B1a): the committed vault content identity an
	//     out-of-band edit is detected against.
	//   - the SEMANTIC embedder_digest (D3): the resolved Ollama model digest, "" for
	//     the static floor. embedder_model/embedder_dim are the MINIMAL provenance PR 1
	//     already writes; this adds the digest column so a later `ollama pull` that
	//     re-resolves the same model NAME to new weights is a detectable mismatch.
	stampNowText := stampNow.Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES
		 ('indexed_at',?),('fts_indexed_at',?),('graph_indexed_at',?),('vectors_indexed_at',?),
		 ('commitments_generation',?),
		 ('embedder_model',?),('embedder_dim',?),('embedder_digest',?),
		 ('vault_manifest_algo',?),('vault_manifest_digest',?),('vault_manifest_listed',?),('vault_manifest_unparseable',?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		stampNowText, stampNowText, stampNowText, stampNowText, commitmentGeneration,
		emb.ModelID(), fmt.Sprintf("%d", emb.Dim()), embedderDigestOf(emb),
		indexManifestAlgo, manifestDigestOf(vault.manifestLines),
		fmt.Sprintf("%d", len(files)), fmt.Sprintf("%d", len(files)-vault.parsedCount)); err != nil {
		return count, err
	}
	if !keepUnchanged {
		if err := stampFullRebuild(ctx, tx, stampNow); err != nil {
			return count, err
		}
	}

	if err := stampRebuildInputs(ctx, tx, cfg, emb, commitmentGeneration, inputsBefore, parsed, stampNow); err != nil {
		return count, err
	}

	// Bind index metadata: memory_count + vault_dir are always written; vault_id
	// only when a marker is present (so legacy vaults without a marker get no row).
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES('memory_count',?),('vault_dir',?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		fmt.Sprintf("%d", count), cfg.VaultDir); err != nil {
		return count, err
	}
	// Validate-before-commit guard: read the marker, assess the rebuild, and
	// either block (rolling back via the deferred tx.Rollback) or bind the id.
	marker, markerPresent, err := readVaultMarker(cfg)
	if err != nil {
		return count, err
	}
	decision := assessRebuild(oldCount, count, marker.VaultID, markerPresent, indexID)
	if policy != policyAllow && (decision == decBlockEmpty || decision == decBlockIdentity) {
		if werr := writeBlockRecord(cfg, decision, cfg.VaultDir, oldCount, count); werr != nil {
			_ = werr // best-effort; do not mask the block error
		}
		return count, fmt.Errorf("%w: %s", errRebuildBlocked, rebuildBlockMessage(decision, cfg.VaultDir, oldCount))
	}
	// Bind the vault id (adopt a fresh one if neither marker nor index had it).
	effID := indexID
	if decision == decBlockIdentity && markerPresent && marker.VaultID != "" {
		// An explicit (non-enforce) rebuild proceeded past an identity mismatch with
		// the marker present: the operator declared the vault's marker correct, so
		// rebind the index to the MARKER's id. Keeping the old id would leave every
		// later ordinary rebuild blocked again (--force not idempotent).
		effID = marker.VaultID
	}
	if effID == "" {
		seed := marker.VaultID
		if seed == "" {
			seed = "v_" + newID()
		}
		effID, err = createVaultMarkerIfAbsent(cfg, seed)
		if err != nil {
			return count, err
		}
	} else if !markerPresent {
		// The marker was LOST but the index still knows its id (effID==indexID).
		// Without recreating it, the next Enforce rebuild sees markerPresent=false
		// and blocks forever (decBlockIdentity), making --force non-idempotent.
		// Re-stamp the marker bound to the index's own id so identity self-heals.
		if _, err = createVaultMarkerIfAbsent(cfg, effID); err != nil {
			return count, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO index_meta(key,value) VALUES('vault_id',?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, effID); err != nil {
		return count, err
	}
	if err := progress.Update("committing", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	if err := tx.Commit(); err != nil {
		if keepUnchanged { // FTS5 writes its last words here
			err = rowRefreshError(ctx, err)
		}
		return count, err
	}
	committed = true
	if testHookRebuildCommitted != nil {
		testHookRebuildCommitted(cfg)
	}
	foldWAL(ctx, db)
	_ = clearBlockRecord(cfg) // best-effort: a stale block record must not fail a good rebuild

	// A3 — terminal success is forbidden until every covered pending marker and
	// journal actually retires. The database commit above is preserved on cleanup
	// failure, but the command returns a visible partial failure and its activity is
	// terminal `failed`, never a false `completed`.
	if err := progress.Update("retiring_markers", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	coverage := indexstore.Coverage{ListingStartedAt: listingStartedAt, Files: cleanPathSet(files), Parsed: cleanPathSet(memoryPaths(parsed)), ParsedSHA256: vault.parsedSHA256, OwnerAlive: processAlive, Abandoned: warnAbandonedDelete}
	if err := clearCoveredPendingOps(cfg, pendingSnapshot, coverage); err != nil {
		return count, fmt.Errorf("index committed but pending-marker retirement failed: %w", err)
	}
	recovery, recoveryErr := ingestpkg.RecoverJournals(cfg, files, journalSnapshot, ingestRecoverySeams())
	var completionErr error
	for _, runID := range recovery.RetiredRunIDs {
		if err := completeOperationAfterCoverage(cfg, runID, cfg.OperationClock()); err != nil {
			completionErr = errors.Join(completionErr, fmt.Errorf("completing covered ingest %s: %w", runID, err))
		}
	}
	if err := errors.Join(recoveryErr, completionErr); err != nil {
		return count, fmt.Errorf("index committed but ingest-journal retirement failed: %w", err)
	}
	// Only now, with the commit durable and every covered marker and journal
	// retired, does this success supersede an earlier failure stamp. A failure
	// stamped after this rebuild listed belongs to another attempt and stays.
	// Best-effort: a stale diagnosis must not turn a good rebuild into a failure.
	if cerr := outwaitRebuilds(ctx, cfg, rebuildWaitLimit, activity.RunID, func(ctx context.Context) error {
		return indexstore.ClearAttemptFailure(ctx, db, listingStartedAt)
	}); cerr != nil {
		fmt.Fprintf(os.Stderr, "warn: could not clear the previous index failure stamp: %v\n", cerr)
	}

	// Refresh the state-cache index page from the SAME stamp written into index_meta.
	// Best-effort: a cosmetic derived file must not undo a
	// committed rebuild (and returning here would spuriously fire the failure stamp).
	if werr := writeWikiIndex(cfg, count, stampNowText); werr != nil {
		fmt.Fprintf(os.Stderr, "warn: could not refresh state index cache: %v\n", werr)
	}
	if err := progress.Update("finalizing", operationCounts{Items: count, Files: len(files)}); err != nil {
		return count, err
	}
	if err := progress.Stop(); err != nil {
		return count, err
	}
	if err := finishOperation(cfg, activity, operationCompleted, "completed", operationCounts{Items: count, Files: len(files)}, "", cfg.OperationClock()); err != nil {
		return count, err
	}
	activityCompleted = true
	return count, nil
}

// lockedVault is the vault as one rebuild sees it under SQLite's writer lock.
type lockedVault struct {
	tx               *sql.Tx
	pending          []pendingOp
	journals         map[string]os.FileInfo
	listingStartedAt time.Time
	files            []string
	inputs           string // rebuildInputs before the vault was read
	governance       governance
	read             []vaultFile
	vault            corpus
	keepUnchanged    bool
	kept             map[string]bool // memories whose stored semantic vector is still theirs
}

// lockVault takes the writer lock, then lists and reads the vault. The caller ends
// the transaction it returns.
func lockVault(ctx context.Context, cfg Config, db *sql.DB, runID string, policy rebuildPolicy, emb Embedder, draft *rebuildDraft, progress *operationProgress) (held *lockedVault, err error) {
	var tx *sql.Tx
	// The transaction lives as long as the ctx it began with, so it gets the outer one.
	if err := outwaitRebuilds(ctx, cfg, rebuildWaitLimit, runID, func(context.Context) (err error) {
		tx, err = db.BeginTx(ctx, nil)
		return err
	}); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// List the vault only AFTER BeginTx has taken the immediate write lock, so the
	// snapshot is serialized against every other rebuild. Listing BEFORE the lock
	// let two concurrent rebuilds interleave: rebuild A lists, rebuild B (fired by
	// a newer write) lists+commits, then A commits LAST carrying its OLDER list,
	// silently dropping the just-written memory until a later rebuild. Because the
	// lock serializes rebuilds, whichever commits later necessarily listed later,
	// so a committed index can no longer be clobbered by an older rebuild's stale
	// snapshot (a memory written AFTER the surviving rebuild's listing is ordinary
	// until-next-rebuild staleness, not this race). Routed through listRebuildFiles
	// so a test can assert the lock is held at listing time (allMemoryFiles is a
	// pure filesystem walk — it takes no DB lock, so it cannot deadlock this tx).
	// Snapshot the wall clock the instant BEFORE listing (A3): a pending op whose
	// marked_at is at or before this instant is demonstrably covered by this
	// rebuild's listing; one marked AFTER it raced in and is NOT cleared here.
	if err := progress.Update("listing", operationCounts{}); err != nil {
		return nil, err
	}
	// Snapshot the markers and journals first: only what exists before listing can
	// be covered by it, and cleanup below may retire nothing else.
	pendingSnapshot, err := listPendingOps(cfg)
	if err != nil {
		return nil, err
	}
	journalSnapshot, err := ingestpkg.SnapshotJournals(cfg, ingestRecoverySeams())
	if err != nil {
		return nil, err
	}
	listingStartedAt := indexClock()
	files, err := listRebuildFiles(cfg)
	if err != nil {
		return nil, err
	}

	// Content manifest (B1a): one sha256 line per readable file, from the SAME bytes
	// the parse uses — zero extra I/O. The draft saves the parse of a file whose
	// bytes did not change since.
	if err := progress.Update("parsing", operationCounts{Files: len(files)}); err != nil {
		return nil, err
	}
	inputs, _ := rebuildInputs(cfg, emb, indexClock()) // an error leaves "", which never matches
	governance, err := loadGovernance(cfg)
	if err != nil {
		return nil, err
	}
	read := readVaultFiles(cfg, files, draft.files)
	vault := corpusOf(cfg, read, governance)

	// Decided before any statement below touches the schema.
	keepUnchanged := policy == policyRefresh && indexRowsReusable(ctx, tx) && !fullRebuildDueIn(ctx, tx, indexClock())
	var kept map[string]bool // memories whose stored semantic vector is still theirs
	if keepUnchanged && embedderIsSemantic(emb) {
		// Read before the text rows below move to the new text.
		if kept, err = vectorsStillValid(ctx, tx, emb, vault.live); err != nil {
			return nil, rowRefreshError(ctx, err)
		}
	}
	return &lockedVault{tx: tx, pending: pendingSnapshot, journals: journalSnapshot, listingStartedAt: listingStartedAt, files: files,
		inputs: inputs, governance: governance, read: read, vault: vault, keepUnchanged: keepUnchanged, kept: kept}, nil
}

// graphOf derives the structural entity graph from the indexed memories.
func graphOf(g governance, mems []Memory) graphpkg.Result {
	confirmed, _ := g.mergeDecisions()
	merges := make([]graphpkg.ConfirmedMerge, len(confirmed))
	for i, m := range confirmed {
		merges[i] = graphpkg.ConfirmedMerge{A: m.A, B: m.B, GovID: m.GovID}
	}
	return graphpkg.Build(mems, merges)
}

// storeGraph inserts the entity + edge rows on the given transaction. Empty bi-temporal
// timestamps persist as SQL NULL. Statements are prepared once and reused — a
// real vault is ~10^5 edges, so per-row SQL re-parsing dominated the rebuild.
func storeGraph(ctx context.Context, tx *sql.Tx, result graphpkg.Result) error {
	for _, warning := range result.Warnings {
		fmt.Fprintln(os.Stderr, warning)
	}
	return graphstore.Write(ctx, tx, result)
}

// writeVectors embeds each memory (title + body) and inserts its vector on the
// given transaction. The embedder is deterministic, so the same vault produces
// byte-identical vectors across rebuilds. Statement prepared once (a real vault is
// ~10^4 memories).
func writeVectors(ctx context.Context, tx *sql.Tx, emb Embedder, mems []Memory) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO mem_vectors (memory_id, dim, model, vec) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, m := range mems {
		// A failed Embed aborts the rebuild (rolled back by the caller's deferred
		// tx.Rollback). It NEVER falls through to persist a zero/substitute vector —
		// HEALTH-12: a daemon that dies mid-rebuild must not commit degraded vectors
		// stamped with the real model id while the rebuild exits 0.
		vec, err := emb.Embed(embeddedText(m))
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx, m.ID, emb.Dim(), emb.ModelID(), encodeVec(vec)); err != nil {
			return err
		}
	}
	return nil
}

// embedderDigestOf extracts the semantic model digest an embedder carries (D3),
// via an optional Digest() method so the Embedder interface stays minimal. The
// static floor has no digest and returns "".
func embedderDigestOf(emb Embedder) string { return embedpkg.DigestOf(emb) }

// memoriesSchema creates the memories table. The staged tables use the same text.
const memoriesSchema = `CREATE TABLE IF NOT EXISTS memories (id TEXT PRIMARY KEY, scope TEXT, type TEXT, title TEXT, tags TEXT, source TEXT, created_at TEXT, path TEXT, text TEXT, provider TEXT, account TEXT, created_at_unix INTEGER)`

// memoriesFTSSchema creates memories_fts. A refresh that rewrites the table
// uses the same text.
const memoriesFTSSchema = `CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(id, scope, title, tags, source, text, tokenize='porter unicode61')`

// dropFTSTables drops both FTS tables before a full rebuild, which creates and
// fills them again in the same transaction. A DELETE of every row would first
// record each old word as removed, which costs about as much as indexing it. The
// drop also replaces a table from before the porter tokenizer: CREATE VIRTUAL
// TABLE IF NOT EXISTS would keep its old unstemmed matching forever.
func dropFTSTables(ctx context.Context, tx *sql.Tx) error {
	for _, name := range []string{"memories_fts", "gmail_segments_fts"} {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+name); err != nil {
			return err
		}
	}
	return nil
}
