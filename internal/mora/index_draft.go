package mora

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	graphpkg "github.com/pyranthus-hq/mora/internal/graph"
	indexstore "github.com/pyranthus-hq/mora/internal/index"
	segmentspkg "github.com/pyranthus-hq/mora/internal/segments"
)

// rebuildDraft holds the slow part of a rebuild, done before the rebuild takes
// SQLite's writer lock, so that other processes can write meanwhile. The draft
// decides nothing. The locked part lists and hashes the vault again and takes a
// piece of the draft only when the inputs of that piece are still the same; it
// derives the rest itself.
type rebuildDraft struct {
	files map[string]vaultFile // by path
	key   string               // corpus and inputs behind graph and commitments; "" matches nothing
	at    time.Time
	// review is the next instant at which the clock alone changes commitments.
	review      string
	graph       graphpkg.Result
	commitments []Commitment
	uncertain   bool                            // some source was not fresh at the draft
	vecs        map[[sha256.Size]byte][]float32 // by embedded text
	staged      int                             // memories in the staged tables; 0 means none
	stagedKey   string                          // liveKey of those memories
}

// vaultFile is one memory file as it was read. sum is over the parsed bytes.
type vaultFile struct {
	path     string
	readable bool
	sum      [sha256.Size]byte
	mem      Memory
	parseErr error
}

// readVaultFiles reads and hashes every file. It parses only the files whose
// bytes are not the ones in known.
func readVaultFiles(cfg Config, paths []string, known map[string]vaultFile) []vaultFile {
	out := make([]vaultFile, len(paths))
	genericutil.ParallelEach(len(paths), func(i int) {
		f := vaultFile{path: paths[i]}
		if b, err := os.ReadFile(f.path); err == nil {
			f.readable, f.sum = true, sha256.Sum256(b)
			if k, ok := known[f.path]; ok && k.readable && k.sum == f.sum {
				f = k
			} else {
				f.mem, f.parseErr = parseVaultMemoryBytes(cfg, f.path, b)
			}
		}
		out[i] = f
	})
	return out
}

// corpus is what a rebuild indexes, derived from one read of the vault.
type corpus struct {
	parsed        []Memory // every visible memory, tombstones too: feeds the graph
	live          []Memory // without tombstones: the searchable corpus and vectors
	liveKey       string   // identifies live, order included
	manifestLines []string
	parsedSHA256  map[string]string
	parsedCount   int // governed historical revisions too; only parse failures count as unparseable
}

func corpusOf(cfg Config, files []vaultFile, governance governance) corpus {
	c := corpus{parsedSHA256: make(map[string]string, len(files))}
	h := sha256.New()
	for _, f := range files {
		// An unreadable file has no manifest line and counts as unparseable.
		if !f.readable {
			continue
		}
		c.manifestLines = append(c.manifestLines, manifestLine(cfg, f.path, f.sum))
		if f.parseErr != nil {
			continue
		}
		c.parsedCount++
		c.parsedSHA256[cleanVaultPath(f.path)] = hex.EncodeToString(f.sum[:])
		// Teach keeps superseded/retracted authored Markdown as auditable evidence
		// while excluding it from the current index, graph, vectors, and
		// commitments. Undo changes only the ledger; the next rebuild restores it.
		if !governance.memoryVisible(f.mem.ID) {
			continue
		}
		c.parsed = append(c.parsed, f.mem)
		// Tombstones (connector-produced deleted_at, e.g. a cancelled calendar
		// event — `mora delete` hard-removes the file instead) must NOT be
		// retrievable. Keep them out of memories / memories_fts (and mem_vectors),
		// the single chokepoint every search arm JOINs through, so they can't leak
		// into search_memory, think, or the recall hook. Mirrors the DeletedAt skip
		// in graph/digest/salience. The graph still receives them via parsed so it
		// can emit their (invalidated) edges.
		if !inSearchIndex(cfg, f.mem) {
			continue
		}
		c.live = append(c.live, f.mem)
		fmt.Fprintf(h, "%q %x\n", f.path, f.sum)
	}
	c.liveKey = hex.EncodeToString(h.Sum(nil))
	return c
}

// draftKey names the inputs of the graph and the commitments. It is empty when
// inputs is, which means unknown.
func draftKey(c corpus, inputs string) string {
	if inputs == "" {
		return ""
	}
	return inputs + " " + manifestDigestOf(append([]string(nil), c.manifestLines...))
}

// graphFor returns the graph of c, from the draft when key proves it is the same.
func (d *rebuildDraft) graphFor(key string, g governance, c corpus) graphpkg.Result {
	if d != nil && d.key != "" && d.key == key {
		return d.graph
	}
	return graphOf(g, withoutTentative(c.parsed))
}

// commitmentsFor is graphFor for commitments, which also depend on the clock.
func (d *rebuildDraft) commitmentsFor(key string, g governance, c corpus, cfg Config, now time.Time) []Commitment {
	// The key holds the source state at the listing; it can change until now.
	if d != nil && d.key != "" && d.key == key && !now.Before(d.at) && d.uncertain == commitmentSnapshotUncertain(cfg, now) {
		review, err := time.Parse(time.RFC3339Nano, d.review)
		if d.review == "" || (err == nil && review.After(now)) {
			return d.commitments
		}
	}
	return deriveCommitments(c.parsed, cfg, now, g)
}

func embeddedText(m Memory) string { return m.Title + "\n" + m.Text }

// draftEmbedder answers from the vectors of the draft and asks the embedder only
// for text that has none.
type draftEmbedder struct {
	Embedder
	vecs map[[sha256.Size]byte][]float32
}

func (d *rebuildDraft) embedder(emb Embedder) Embedder {
	if d == nil || len(d.vecs) == 0 {
		return emb
	}
	return draftEmbedder{Embedder: emb, vecs: d.vecs}
}

func (e draftEmbedder) Embed(text string) ([]float32, error) {
	vec, ok := e.vecs[sha256.Sum256([]byte(text))]
	if !ok {
		return e.Embedder.Embed(text)
	}
	// A model that changed since the draft must not sign the draft's vectors.
	if g, semantic := e.Embedder.(*rebuildEmbedder); semantic && !g.checked {
		if err := g.check(); err != nil {
			return nil, err
		}
		g.checked = true
	}
	return vec, nil
}

// draftRebuild does the slow work of a rebuild. It stages tables only when alone is
// true: the caller then has the rebuild turn, and no other process uses them.
func draftRebuild(ctx context.Context, cfg Config, db *sql.DB, runID string, policy rebuildPolicy, emb Embedder, alone bool) (*rebuildDraft, error) {
	inputs, _ := rebuildInputs(cfg, emb, indexClock()) // an error leaves "", which never matches
	paths, err := allMemoryFiles(cfg)
	if err != nil {
		return nil, err
	}
	governance, err := loadGovernance(cfg)
	if err != nil {
		return nil, err
	}
	files := readVaultFiles(cfg, paths, nil)
	d := &rebuildDraft{vecs: map[[sha256.Size]byte][]float32{}}
	c := corpusOf(cfg, files, governance)

	stage, embed := draftNeeds(ctx, cfg, policy, emb, c.live)
	if stage && alone {
		if err := stageTextTables(ctx, cfg, db, runID, c.live); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// The locked part can still fill the tables itself, only slower.
			fmt.Fprintf(os.Stderr, "warn: could not prepare the index tables ahead: %v\n", err)
		} else {
			d.staged, d.stagedKey = len(c.live), c.liveKey
		}
	}
	if err := d.embedAll(cfg, emb, embed); err != nil {
		return nil, err
	}
	d.derive(cfg, emb, files, c, governance, inputs)
	return d, nil
}

// derive drafts the graph and the commitments of c, which was read from files.
// inputs is rebuildInputs from before that read.
func (d *rebuildDraft) derive(cfg Config, emb Embedder, files []vaultFile, c corpus, g governance, inputs string) {
	d.files = make(map[string]vaultFile, len(files))
	for _, f := range files {
		d.files[f.path] = f
	}
	d.key, d.at, d.uncertain = "", indexClock().UTC(), commitmentSnapshotUncertain(cfg, indexClock())
	d.graph, d.commitments = graphAndCommitments(c, cfg, d.at, g)
	d.review = nextDecisionReview(c.parsed, d.at)
	if after, err := rebuildInputs(cfg, emb, indexClock()); err == nil && after == inputs {
		d.key = draftKey(c, inputs)
	}
}

// graphAndCommitments derives both side by side. They only read c.
func graphAndCommitments(c corpus, cfg Config, now time.Time, g governance) (graph graphpkg.Result, commitments []Commitment) {
	var wg sync.WaitGroup
	wg.Go(func() { commitments = deriveCommitments(c.parsed, cfg, now, g) })
	graph = graphOf(g, withoutTentative(c.parsed))
	wg.Wait()
	return graph, commitments
}

// lateEmbeds is how many texts a rebuild may still send to a model while it holds
// the writer lock, and embedPasses how often it lets the lock go to embed more
// than that first. Each pass meets only what arrived during the one before.
const (
	lateEmbeds  = 8
	embedPasses = 4
	// derivePasses is how often a rebuild of a large vault lets the lock go to derive
	// the graph and the commitments again, because a note changed since its draft.
	// While notes keep changing, the last pass derives them under the lock.
	derivePasses = 2
)

// notEmbedded lists the memories in live that need a vector the draft lacks.
func (d *rebuildDraft) notEmbedded(live []Memory, kept map[string]bool) []Memory {
	var out []Memory
	for _, m := range live {
		if _, ok := d.vecs[sha256.Sum256([]byte(embeddedText(m)))]; !ok && !kept[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

func (d *rebuildDraft) embedAll(cfg Config, emb Embedder, mems []Memory) error {
	vecs, errs := make([][]float32, len(mems)), make([]error, len(mems))
	if embedderIsSemantic(emb) {
		guarded := guardRebuildModel(cfg, emb)
		for i, m := range mems { // one at a time, as the model serves them
			if vecs[i], errs[i] = guarded.Embed(embeddedText(m)); errs[i] != nil {
				return errs[i]
			}
		}
	} else {
		genericutil.ParallelEach(len(mems), func(i int) { vecs[i], errs[i] = emb.Embed(embeddedText(mems[i])) })
	}
	for i, m := range mems {
		if errs[i] != nil {
			return errs[i]
		}
		d.vecs[sha256.Sum256([]byte(embeddedText(m)))] = vecs[i]
	}
	return nil
}

// stageMinimum is the vault size from which a rebuild that refills the text
// tables stages them. A smaller one fills them in well under a second.
var stageMinimum = 500

// draftNeeds predicts, from a snapshot of the index, whether the locked part will
// refill the text tables and which memories it will embed. A wrong guess costs
// time, never correctness.
func draftNeeds(ctx context.Context, cfg Config, policy rebuildPolicy, emb Embedder, live []Memory) (stage bool, embed []Memory) {
	if ready, _, err := indexReadyForUpsert(ctx, cfg); err != nil || !ready {
		return false, live // cold or old index: the locked part builds the schema
	}
	big := len(live) >= stageMinimum
	if policy != policyRefresh {
		return big, live
	}
	if testHookDraftGuess != nil {
		testHookDraftGuess(cfg)
	}
	db, err := sql.Open("sqlite", roIndexDSN(cfg))
	if err != nil {
		return big, live
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil { // the index went away since the look above; the locked part builds it
		return big, live
	}
	defer tx.Rollback() //nolint:errcheck // a read has nothing to keep
	if !indexRowsReusable(ctx, tx) || fullRebuildDueIn(ctx, tx, indexClock()) {
		return big, live
	}
	embed = live
	if embedderIsSemantic(emb) {
		kept, err := vectorsStillValid(ctx, tx, emb, live)
		if err != nil {
			return big, live // the locked part meets the same fault and rebuilds in full
		}
		embed = nil
		for _, m := range live {
			if !kept[m.ID] {
				embed = append(embed, m)
			}
		}
	}
	return big && textMostlyChanged(ctx, tx, live), embed
}

// textMostlyChanged reports whether refreshTextRows would rewrite the tables.
func textMostlyChanged(ctx context.Context, tx *sql.Tx, live []Memory) bool {
	want := make(map[string]*Memory, len(live))
	for i := range live {
		want[live[i].ID] = &live[i]
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(title,''), COALESCE(text,'') FROM memories`)
	if err != nil {
		return false
	}
	defer rows.Close()
	same, stored := 0, 0
	for rows.Next() {
		var id, title, text string
		if rows.Scan(&id, &title, &text) != nil {
			return false
		}
		stored++
		if m := want[id]; m != nil && m.Title == title && m.Text == text {
			same++
		}
	}
	return rows.Err() == nil && genericutil.RewriteIsCheaper(max(stored, len(live))-same, len(live))
}

// stagePrefix starts the names of the staged tables. They are the text tables of
// the next index, filled beside the live ones in short transactions. The commit
// drops the live ones and gives the staged ones their names, so an older Mora
// finds the tables it knows. A rebuild that dies leaves them behind, unused, and
// the next one drops them.
const stagePrefix = "rebuild_"

var stagedTables = []string{"memories", "memories_fts", "gmail_segments", "gmail_segments_fts", "gmail_segment_diagnostics"}

const (
	// A batch ends at either limit, so that it keeps the writer lock for about half
	// a second, with many short notes or with a few long ones.
	stageBatch     = 2000
	stageBatchText = 8 << 20
	// stagePause lets a waiting writer in between two batches: SQLite looks for
	// the lock again after at most 100 ms.
	stagePause = 110 * time.Millisecond
)

func dropStagedTables(ctx context.Context, tx *sql.Tx) error {
	for _, name := range stagedTables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+stagePrefix+name); err != nil {
			return err
		}
	}
	return nil
}

func inIndexTx(ctx context.Context, cfg Config, limit time.Duration, db *sql.DB, runID string, do func(*sql.Tx) error) error {
	return outwaitRebuilds(ctx, cfg, limit, runID, func(ctx context.Context) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op once Commit succeeds
		if err := do(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// stageBatchLen returns how many of mems the next batch takes, at least one.
func stageBatchLen(mems []Memory) int {
	text := 0
	for i, m := range mems {
		if text += len(m.Title) + len(m.Text); i == stageBatch || (i > 0 && text > stageBatchText) {
			return i
		}
	}
	return len(mems)
}

func stageTextTables(ctx context.Context, cfg Config, db *sql.DB, runID string, live []Memory) error {
	if err := inIndexTx(ctx, cfg, rebuildWaitLimit, db, runID, func(tx *sql.Tx) error {
		if err := dropStagedTables(ctx, tx); err != nil {
			return err
		}
		for _, ddl := range append([]string{memoriesSchema, memoriesFTSSchema}, gmailSegSchemaStmts...) {
			if _, err := tx.ExecContext(ctx, strings.Replace(ddl, "IF NOT EXISTS ", stagePrefix, 1)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for rest := live; len(rest) > 0; {
		if len(rest) < len(live) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(stagePause):
			}
		}
		batch := rest[:stageBatchLen(rest)]
		rest = rest[len(batch):]
		if err := inIndexTx(ctx, cfg, rebuildWaitLimit, db, runID, func(tx *sql.Tx) error { return insertTextRows(ctx, tx, stagePrefix, batch) }); err != nil {
			return err
		}
	}
	return nil
}

// stagedTablesIntact guards against an index file replaced since the draft.
func stagedTablesIntact(ctx context.Context, tx *sql.Tx, d *rebuildDraft) bool {
	if d == nil || d.staged == 0 {
		return false
	}
	var fts, tables int
	if tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+stagePrefix+`memories_fts`).Scan(&fts) != nil || fts != d.staged {
		return false
	}
	return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('`+
		stagePrefix+strings.Join(stagedTables, `','`+stagePrefix)+`')`).Scan(&tables) == nil && tables == len(stagedTables)
}

// useStagedTables puts the staged tables in the place of the live ones.
func useStagedTables(ctx context.Context, tx *sql.Tx) error {
	for _, name := range stagedTables {
		for _, q := range []string{`DROP TABLE IF EXISTS ` + name, `ALTER TABLE ` + stagePrefix + name + ` RENAME TO ` + name} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	return nil
}

// textInserter adds one memory to the memories table and its full-text table.
type textInserter struct{ mem, fts *sql.Stmt }

func newTextInserter(ctx context.Context, tx *sql.Tx, prefix string) (*textInserter, error) {
	mem, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO `+prefix+`memories VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, err
	}
	fts, err := tx.PrepareContext(ctx, `INSERT INTO `+prefix+`memories_fts VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = mem.Close()
		return nil, err
	}
	return &textInserter{mem, fts}, nil
}

func (t *textInserter) Close() { _ = t.mem.Close(); _ = t.fts.Close() }

func (t *textInserter) insert(ctx context.Context, m Memory) error {
	// #241: provider canonicalized (providerToType) and CreatedAt parsed to Unix
	// seconds ONCE here, at write time — the arms compare against these
	// precomputed columns, never a live file or a lexical string.
	tags := strings.Join(m.Tags, ",")
	if _, err := t.mem.ExecContext(ctx,
		m.ID, m.Scope, m.Type, m.Title, tags, m.Source, m.CreatedAt, m.Path, m.Text,
		providerToType(m.Provider), m.Account, createdAtUnix(m.CreatedAt)); err != nil {
		return err
	}
	_, err := t.fts.ExecContext(ctx, m.ID, m.Scope, m.Title, tags, m.Source, m.Text)
	return err
}

// insertTextRows fills the text and message tables whose names start with prefix.
func insertTextRows(ctx context.Context, tx *sql.Tx, prefix string, mems []Memory) error {
	text, err := newTextInserter(ctx, tx, prefix)
	if err != nil {
		return err
	}
	defer text.Close()
	segs, err := segmentspkg.PrepareIn(ctx, tx, prefix)
	if err != nil {
		return err
	}
	defer segs.Close()
	for _, m := range mems {
		if err := text.insert(ctx, m); err != nil {
			return err
		}
		if err := segs.Write(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// foldWAL returns the write-ahead log to index.db after a rebuild. The first pass
// copies the pages without the writer lock. Only the second one takes it, to empty
// the file, and it gives up at once when a reader is in the way, because every
// writer would wait with it. Best effort: SQLite's own checkpoints catch up.
func foldWAL(ctx context.Context, db *sql.DB) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return
	}
	defer conn.Close()
	for _, q := range []string{`PRAGMA wal_checkpoint(PASSIVE)`, `PRAGMA busy_timeout=50`, `PRAGMA wal_checkpoint(TRUNCATE)`} {
		_, _ = conn.ExecContext(ctx, q)
	}
	_, _ = conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, indexstore.WriterBusyTimeout.Milliseconds()))
}
