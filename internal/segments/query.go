package segments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/pyranthus-hq/mora/internal/genericutil"
	"github.com/pyranthus-hq/mora/internal/memory"
	"github.com/pyranthus-hq/mora/internal/readable"
	searchpkg "github.com/pyranthus-hq/mora/internal/search"
	"sort"
	"strings"
	"time"
)

const (
	DefaultParentPool  = 50
	EvidenceIDChunkLen = 200
	FusionK            = 10
	ParentWeight       = 1.5
	ArmWeight          = 1.0
)

func Query(ctx context.Context, db *sql.DB, query, scope string, pool int, filter searchpkg.Filter, snippetLen int) ([]string, map[string]memory.GmailSegmentEvidence, error) {
	return WinnerQuery(ctx, db, query, scope, pool, nil, filter, snippetLen)
}
func WinnerQuery(ctx context.Context, db *sql.DB, query, scope string, pool int, parentIDs []string, filter searchpkg.Filter, snippetLen int) ([]string, map[string]memory.GmailSegmentEvidence, error) {
	if pool <= 0 {
		return nil, nil, nil
	}
	match := searchpkg.FTSQuery(query)
	if match == "" {
		return nil, nil, nil
	}
	where, args := "", []any{}
	if scope != "" {
		where += ` AND m.scope = ?`
		args = append(args, scope)
	}
	if predicate, predicateArgs := filter.SQLPredicate(); predicate != "" {
		where += predicate
		args = append(args, predicateArgs...)
	}
	if len(parentIDs) > 0 {
		where += ` AND gs.memory_id IN (SELECT value FROM json_each(?))`
		encoded, _ := json.Marshal(parentIDs)
		args = append(args, string(encoded))
	}
	// One read transaction: every query of this search must see the same index.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	s := winnerSearch{db: tx, match: match, where: where, args: args, vaultDir: filter.VaultDir}
	var winners []winner
	if len(parentIDs) > 0 {
		winners, err = s.all(ctx, pool) // the caller named the records it wants
	} else {
		winners, err = s.best(ctx, pool)
	}
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	evidence := map[string]memory.GmailSegmentEvidence{}
	for _, w := range winners {
		ref, id, sender, at, refsJSON, text := w.ref, w.id, w.sender, w.at, w.refsJSON, w.text
		var refs []string
		_ = json.Unmarshal([]byte(refsJSON), &refs)
		ev := memory.GmailSegmentEvidence{EvidenceRef: ref, Sender: sender, At: at, Direction: Direction(refs), Audience: Audience(refs), Snippet: messageSnippet(text, at, sender, Direction(refs), query, snippetLen)}
		AttachReadable(&ev, text, ReadableSearchRunes)
		evidence[id] = ev
		ids = append(ids, id)
	}
	return ids, evidence, nil
}

// winner is the best matching message of one record.
type winner struct {
	ref, id, sender, at, refsJSON, text string
}

type winnerSearch struct {
	db              *sql.Tx
	match, vaultDir string
	where           string // filters on gs and m
	args            []any
}

// firstChunk is how many ranked messages best looks up first, for each place in the
// pool. Each later chunk is twice as long.
const firstChunk = 4

// best finds the first pool winners, with a limit on the records of one conversation.
// A common word matches a large part of all messages. So best reads the ranking from
// the top, and stops when the pool is full.
func (s winnerSearch) best(ctx context.Context, pool int) ([]winner, error) {
	ranking, err := s.db.QueryContext(ctx, `SELECT evidence_ref, rank FROM gmail_segments_fts WHERE gmail_segments_fts MATCH ? ORDER BY rank`, s.match)
	if err != nil {
		return nil, err
	}
	defer ranking.Close()
	var winners []winner
	taken, seen := searchpkg.ConversationCap{}, map[string]bool{}
	scores := map[string]float64{} // the messages of the current chunk
	pick := func() error {
		refs := make([]string, 0, len(scores))
		for ref := range scores {
			refs = append(refs, ref)
		}
		encoded, _ := json.Marshal(refs)
		found, err := s.query(ctx, `SELECT gs.evidence_ref, gs.memory_id, '', '', '', '' FROM json_each(?) chunk JOIN gmail_segments gs ON gs.evidence_ref = chunk.value JOIN memories m ON m.id = gs.memory_id WHERE `+searchpkg.ProvenanceSQL+` = '`+memory.ProvenanceEvidence+`'`+s.where,
			append([]any{string(encoded), s.vaultDir}, s.args...))
		if err != nil {
			return err
		}
		sort.Slice(found, func(i, j int) bool {
			if a, b := scores[found[i].ref], scores[found[j].ref]; a != b {
				return a < b
			}
			return found[i].ref < found[j].ref
		})
		for _, w := range found {
			if len(winners) < pool && !seen[w.id] && taken.Take(w.id) {
				winners = append(winners, w)
			}
			seen[w.id] = true
		}
		clear(scores)
		return nil
	}
	last, chunk := 0.0, max(100, pool*firstChunk)
	for len(winners) < pool && ranking.Next() {
		var ref string
		var score float64
		if err := ranking.Scan(&ref, &score); err != nil {
			return nil, err
		}
		// Messages with one score stay in one chunk, because their reference decides
		// the order.
		if len(scores) >= chunk && score != last {
			if err := pick(); err != nil {
				return nil, err
			}
			chunk *= 2
		}
		last = score
		if conversation, _, _ := strings.Cut(ref, "#"); !taken.Full(conversation) {
			scores[ref] = score
		}
	}
	if err := ranking.Err(); err != nil {
		return nil, err
	}
	if len(winners) < pool && len(scores) > 0 {
		if err := pick(); err != nil {
			return nil, err
		}
	}
	for i := range winners {
		w := &winners[i]
		if err := s.db.QueryRowContext(ctx, `SELECT sender, at, block_refs, text FROM gmail_segments WHERE evidence_ref = ?`, w.ref).Scan(&w.sender, &w.at, &w.refsJSON, &w.text); err != nil {
			return nil, err
		}
	}
	return winners, nil
}

// all reads every matching message and returns the first n winners.
func (s winnerSearch) all(ctx context.Context, n int) ([]winner, error) {
	q := `WITH ranked_segments AS (SELECT gs.evidence_ref, gs.memory_id, gmail_segments_fts.rank AS segment_score FROM gmail_segments_fts JOIN gmail_segments gs ON gs.evidence_ref = gmail_segments_fts.evidence_ref JOIN memories m ON m.id = gs.memory_id WHERE gmail_segments_fts MATCH ? AND ` + searchpkg.ProvenanceSQL + ` = '` + memory.ProvenanceEvidence + `'` + s.where + `), parent_winners AS (SELECT evidence_ref, segment_score, ROW_NUMBER() OVER (PARTITION BY memory_id ORDER BY segment_score, evidence_ref) AS parent_rank FROM ranked_segments), first_winners AS (SELECT evidence_ref, segment_score FROM parent_winners WHERE parent_rank = 1 ORDER BY segment_score, evidence_ref LIMIT ?) SELECT gs.evidence_ref, gs.memory_id, gs.sender, gs.at, gs.block_refs, gs.text FROM first_winners w JOIN gmail_segments gs ON gs.evidence_ref = w.evidence_ref ORDER BY w.segment_score, w.evidence_ref`
	return s.query(ctx, q, append(append([]any{s.match, s.vaultDir}, s.args...), n))
}

func (s winnerSearch) query(ctx context.Context, q string, args []any) ([]winner, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []winner
	for rows.Next() {
		var w winner
		if err := rows.Scan(&w.ref, &w.id, &w.sender, &w.at, &w.refsJSON, &w.text); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// messageSnippet cuts one message. A chat message says who wrote it and when; the
// text of a mail stays as it is, because a mail has one sender for the whole text.
func messageSnippet(text, at, sender, direction, query string, n int) string {
	when, err := time.Parse(time.RFC3339, at)
	if direction == "" || err != nil {
		return searchpkg.MatchSnippet(text, query, n)
	}
	return searchpkg.FlatSnippet(memory.MessageTranscript(text, when, sender, direction == "outgoing").Flat(), query, n)
}

func isSegmentMemory(m memory.Memory) bool {
	return isGmail(m) || m.Provider == "imessage" || m.Type == "imessage"
}
func CompleteEvidence(ctx context.Context, db *sql.DB, query, scope string, rows []memory.Memory, evidence map[string]memory.GmailSegmentEvidence, filter searchpkg.Filter, snippetLen int) map[string]memory.GmailSegmentEvidence {
	if len(rows) == 0 {
		return evidence
	}
	missing := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, m := range rows {
		if !isSegmentMemory(m) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if _, ok := evidence[m.ID]; !ok {
			missing = append(missing, m.ID)
		}
	}
	if len(missing) == 0 {
		return evidence
	}
	if evidence == nil {
		evidence = map[string]memory.GmailSegmentEvidence{}
	}
	for start := 0; start < len(missing); start += EvidenceIDChunkLen {
		end := start + EvidenceIDChunkLen
		if end > len(missing) {
			end = len(missing)
		}
		chunk := missing[start:end]
		_, found, err := WinnerQuery(ctx, db, query, scope, len(chunk), chunk, filter, snippetLen)
		if err != nil {
			return evidence
		}
		for id, receipt := range found {
			evidence[id] = receipt
		}
	}
	return evidence
}

type HydrateFunc func(path string) (memory.Memory, error)

func AdmitCandidates(ctx context.Context, db *sql.DB, candidates []memory.Memory, segmentIDs []string, pool int, hydrate HydrateFunc) ([]memory.Memory, error) {
	if pool <= 0 || len(segmentIDs) == 0 {
		return candidates, nil
	}
	if len(segmentIDs) > pool {
		segmentIDs = segmentIDs[:pool]
	}
	existing := map[string]bool{}
	for _, m := range candidates {
		existing[m.ID] = true
	}
	var missing []string
	for _, id := range segmentIDs {
		if !existing[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return candidates, nil
	}
	encoded, _ := json.Marshal(missing)
	rows, err := db.QueryContext(ctx, `SELECT id, scope, type, title, tags, source, created_at, path FROM memories WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return candidates, err
	}
	defer rows.Close()
	var found []memory.Memory
	for rows.Next() {
		var m memory.Memory
		var tags string
		if err := rows.Scan(&m.ID, &m.Scope, &m.Type, &m.Title, &tags, &m.Source, &m.CreatedAt, &m.Path); err != nil {
			return candidates, err
		}
		m.Tags = genericutil.SplitCSV(tags)
		found = append(found, m)
	}
	if err := rows.Err(); err != nil {
		return candidates, err
	}
	// Read the files together: one long chat can bring several large records.
	errs := make([]error, len(found))
	genericutil.ParallelEach(len(found), func(i int) {
		if hydrate != nil {
			if full, ferr := hydrate(found[i].Path); ferr == nil {
				found[i] = full
				return
			}
			// The row was not verified against the live file.
			found[i] = memory.WithoutOwnerConfirmedTags(found[i])
		}
		errs[i] = db.QueryRowContext(ctx, `SELECT text FROM memories WHERE id = ?`, found[i].ID).Scan(&found[i].Text)
	})
	loaded := map[string]memory.Memory{}
	for i, m := range found {
		if errors.Is(errs[i], sql.ErrNoRows) {
			continue // removed from the index in the meantime
		}
		if errs[i] != nil {
			return candidates, errs[i]
		}
		loaded[m.ID] = m
	}
	out := append([]memory.Memory(nil), candidates...)
	for _, id := range missing {
		if m, ok := loaded[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}
func FuseCandidates(candidates []memory.Memory, parentIDs, segmentIDs []string) []memory.Memory {
	if len(candidates) == 0 {
		return candidates
	}
	byID := map[string]memory.Memory{}
	for _, m := range candidates {
		byID[m.ID] = m
	}
	ids, scores := searchpkg.FuseRanked([][]string{parentIDs, segmentIDs}, []float64{ParentWeight, ArmWeight}, FusionK)
	out := make([]memory.Memory, 0, len(ids))
	for _, id := range ids {
		m, ok := byID[id]
		if !ok {
			continue
		}
		m.Score = scores[id]
		out = append(out, m)
	}
	return out
}

// Reading projections are bounded separately from match snippets so a
// search page stays inside its envelope while list/read paths can show more.
const (
	ReadableSearchRunes = 1200
	ReadableListRunes   = 1600
)

// AttachReadable adds the reading projection of a segment's full text when
// anything was set aside. The source snippet is left untouched.
func AttachReadable(ev *memory.GmailSegmentEvidence, text string, limit int) {
	r := readable.Email(text)
	if !r.Changed {
		return
	}
	ev.Readable, ev.ReadableTruncated = readable.Bound(r.Text, limit)
	ev.Omitted = r.Omitted
}

func AttachEvidence(rows []memory.Memory, evidence map[string]memory.GmailSegmentEvidence) {
	if len(evidence) == 0 {
		return
	}
	for i := range rows {
		if ev, ok := evidence[rows[i].ID]; ok && memory.DeriveProvenance(rows[i]) == memory.ProvenanceEvidence {
			copy := ev
			rows[i].Evidence = &copy
		}
	}
}
