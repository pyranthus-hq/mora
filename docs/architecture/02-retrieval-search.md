# Retrieval & Search Engine

Mora turns a query string into a ranked list of memories. FTS5/BM25 gives the
exact-match base. Mora has two embedders: a fixed static-hash floor and an
optional Ollama semantic model. It can add a 1-hop graph search and join results
with RRF. A router selects static keyword search (parent FTS plus Gmail
message-segment FTS) or hybrid search from measured recall.

## Files

| File | Lines | Responsibility |
|---|---|---|
| `internal/mora/hybrid.go` | 382 | The four-arm hybrid engine: `hybridSearch`/`hybridSearchTrace`, the `defaultSearch` router + `embedderIsSemantic` gate, parent FTS (`ftsSearchIDs`), vector (`vectorSearchIDs`), graph (`graphExpandIDs`), Gmail segment retrieval, `rrf` fusion, `vectorsAvailable`, the query-time gazetteer loader, the `retrievalTrace` attribution seam, pool sizing |
| `internal/mora/embed.go` | 113 | The `Embedder` interface, the static-hash feature-hashing embedder (`staticEmbedder`), `defaultEmbedder`, `normalize`, `cosine`, `encodeVec`/`decodeVec` BLOB codec |
| `internal/mora/embed_ollama.go` | 117 | The opt-in `ollamaEmbedder` (localhost-only), `chooseEmbedder` selection logic, `isLoopbackURL` egress guard, daemon `reachable` probe |
| `internal/mora/search.go` | n/a | The CLI/MCP search plumbing: `searchMemories` (static parent-FTS + Gmail-segment path), `ftsQuery`/`ftsToken`/`ftsIsStopword` (query construction + stopword filtering), `snippetMemories`, `budgetSearchResults`, `buildContext`, `parseSearchArgs`. (The `ftsStopwords` var and the `mcpSearchDefaultLimit`/`searchSnippetLen` consts remain in `mora.go`. The FTS5/`mem_vectors` schema DDL and `writeVectors` index-time embedding live in `index.go`, part of the `rebuildIndex` pipeline.) |
| `internal/mora/cluster.go` | n/a | Post-retrieval corroboration clustering, legacy slot discipline, and the shared result-assembly chokepoint used by both static and hybrid paths. |
| `internal/search/later_related.go` | n/a | Precision-first title signatures and derived `later_related_evidence` receipts over the visible deeper candidate pool; never asserts closure or supersession. |

Cross-arm helpers `loadMemoriesByID` (`graph_read.go:152`), `gazetteerScan`/`normalizeGazName`/`tokenizeWords` (`gazetteer.go`), and `snippet`/`matchSnippet` (`think.go`) are owned by sibling docs but called here. They are described only at the boundary.

---

## The router: `defaultSearch` and the embedder gate

There are **two** search paths. The choice between them is this subsystem's main
design rule. `defaultSearch` (`hybrid.go:70`) supports both `mora search` (CLI,
`mora.go:497`) and the `search_memory` MCP tool (`mora.go:2979`):

```go
func defaultSearch(ctx context.Context, cfg Config, query, scope string, limit int) ([]Memory, error) {
	if embedderIsSemantic(chooseEmbedder()) {
		return hybridSearch(ctx, cfg, query, scope, limit)
	}
	return searchMemories(ctx, cfg, query, scope, limit)
}
```

`embedderIsSemantic` (`hybrid.go:59`) is a one-liner: `e.ModelID() != defaultEmbedder().ModelID()`. The static-hash embedder reports `"static-hash-v1"` (`embed.go:31`). Anything else (Ollama reports `"ollama:<model>@<digest>"`, `embed_ollama.go`) is "semantic."

**Why gate at all — the empirical regression.** The T2 recall eval (2026-06-06) measured, on Adit's real-query golden set, that hybrid retrieval beat the then-parent-FTS-only baseline **only when a real semantic embedder was active**. Under the static-hash floor, hybrid *regressed* recall: **0.591 → 0.394 @5** (cited in the `embedderIsSemantic` doc comment, `hybrid.go`). The static-hash vector arm is lexical-feature cosine, not prose semantics, so it injects ranking noise that drags the BM25 anchor down. The current router therefore sends static-hash searches to the **static keyword surface** (`searchMemories`: parent FTS plus Gmail/iMessage segment FTS) and reserves vector/graph hybrid search for the case where it was proven to help.

**Why gate on `chooseEmbedder()`, not just `MORA_EMBEDDER`** (`hybrid.go`): a vector-empty hybrid is **not** equivalent to the static keyword surface. The graph-expansion arm still feeds IDs into RRF and shifts the ranking, so a hybrid call with `MORA_EMBEDDER=ollama` but the daemon **down** would not reproduce the measured baseline. `chooseEmbedder` resolves the *actually active* embedder (Ollama opted-in **and** reachable), so "Ollama configured but daemon dead" correctly degrades to static parent+segment retrieval. (This was a Codex-review catch, noted in the comment.)

**One model resolution per request:** the router passes its resolved embedder to the internal hybrid implementation, avoiding a second serial Ollama probe and keeping the routing decision and vector model digest consistent. Direct hybrid callers still resolve once when stored vectors exist. Production and deeper attribution vector arms reuse one query embedding; the deeper SQL pool remains trace-only and never changes the production fusion.

**`context_memory` / `think` do not gate** — they call `hybridSearch` unconditionally (`mora.go:551` for the `mora context` CLI, `mora.go:2997` for the MCP `context_memory`). They are still safe under static-hash because `hybridSearchTrace` now **drops the vector arm entirely when the embedder is not semantic** (`useVec = embedderIsSemantic(emb)`, `hybrid.go`): the static-hash vectors are deterministic noise, and fusing a noise arm via RRF *demotes* strong FTS hits (the FUSION-dominant regression where hybrid scored below the then-parent-FTS-only baseline on the live recall eval). Under static-hash these surfaces therefore fuse parent FTS + graph + Gmail segments. The vector arm joins only when Ollama is active. See `docs/design/2026-06-10-retrieval-ranking.md`.

```mermaid
flowchart TD
    Q["query string"] --> R{"defaultSearch:<br/>embedderIsSemantic(chooseEmbedder())?"}
    R -->|"static-hash<br/>(default, or Ollama daemon down)"| F["searchMemories<br/>parent FTS + Gmail segments<br/>RRF only when segment arm participates"]
    R -->|"Ollama opted-in AND reachable<br/>(semantic)"| H["hybridSearch<br/>4 arms → RRF<br/>(hybrid.go)"]
    F --> OUT["ranked []Memory"]
    H --> OUT
    CTX["context_memory / think<br/>(always hybrid, ungated)"] --> H
```

---

## Arm 1 — FTS5 / BM25 (the correctness anchor)

The index is an FTS5 virtual table `memories_fts(id, scope, title, tags, source, text)` (`mora.go:2037`) over the projected `memories` table. Both the static path's parent arm (`searchMemories`, `search.go`) and the hybrid FTS arm (`ftsSearchIDs`, `hybrid.go`) `MATCH` against it and order by the BM25 score then `m.id` — `searchMemories` writes it as `ORDER BY score, m.id` where `score` aliases `bm25(memories_fts)` (`search.go`), and `ftsSearchIDs` writes `ORDER BY bm25(memories_fts), m.id` (`hybrid.go`). The secondary `m.id` sort is **load-bearing for determinism**: BM25 alone leaves equal-score rows in undefined order, which would jitter the pool boundary run-to-run.

**Trusted-source / time-window predicates (issue #241).** `memories` carries three additional indexed columns introduced by D's predecessor v4 and included in canonical combined schema v5: `provider` (the connector family, canonicalized via `providerToType` at write time — `index.go`/`index_upsert.go`/`share_gen.go`), `account` (the raw account label, e.g. `"work"`), and `created_at_unix` (`CreatedAt` parsed once, at write time, as an RFC3339 instant — `createdAtUnix`, `search_filters.go`; a value that fails to parse is stamped `math.MinInt64`, NOT `0`/epoch — `0` looks like a safe "always in the past" choice, but `sqlPredicate`'s cutoff is `now - since_hours`, and at a large enough `since_hours` (up to `maxSinceHours`, ~292 years) that cutoff itself goes negative, before 1970; a row stamped `0` would then satisfy `created_at_unix >= cutoff` and leak through the exact filter meant to exclude it. `math.MinInt64` is below any cutoff the bounded arithmetic can ever produce, so a malformed timestamp fails closed regardless of window size). When `search_memory`/`context_memory` supply an optional `source`/`since_hours` filter (`searchFilters`, `search_filters.go`), every arm — `searchMemories`, `ftsSearchIDs`, `vectorSearchIDs`, `graphExpandIDs`, `gmailSegmentQueryArm`, and `share.go`'s `searchShareIndex` for a subscribed corpus — appends the SAME predicate (`searchFilters.sqlPredicate`: `AND provider = ?` [`AND account = ?`] [`AND created_at_unix >= ?`]) to its query **before** `ORDER BY`/`LIMIT`, so a filtered-out row is never fetched, never ranked, and can never crowd a matching row out of the pool. The vector arm applies it on the same `SELECT` that feeds the cosine-similarity loop, so a filtered-out row never earns a cosine score in the first place. The segment arm applies it to the joined parent `memories` row before segment BM25 ordering, so an excluded Gmail message cannot earn a segment rank or be hydrated back into the result set. See [MCP server](./06-mcp-server.md)'s "Trusted-source / time-window filters" section for the full caller-facing contract (grammar, fail-closed cases, the `filters`/`excluded_by_filter` response shape, and why `source="filesystem"` is rejected rather than silently unmatchable).

### `ftsQuery` — query construction and OR-dilution history

`ftsQuery` (`search.go`) turns a natural-language query into an FTS5 MATCH string. The evolution baked into its comments matters:

1. **Original bug — implicit AND.** Space-joining tokens made FTS5 treat the query as an implicit AND of *every* token, so "what did neil say about the offsite" required every word (stopwords included) and matched nothing (`mora.go:3451-3455`).
2. **First fix — OR-join.** OR-joining lets any term match while BM25 ranks the best matches first.
3. **Second bug — OR-dilution.** A pure OR of *every* token lets stopwords ("the/with/what"), which match nearly everything, balloon the candidate pool so that docs hitting several common words (while missing the rare, meaningful ones) outrank the true match (`mora.go:3457-3460`, and the `ftsStopwords` doc at `mora.go:3396-3399`).
4. **Current fix — drop content-free function words before the OR-join.** Measured: dropping function words lifted FTS recall@5 **0.591 → 0.667**, and the hybrid surface **0.394 → 0.439**, with no query regressing inside the top-5 cutoff (`mora.go:3460-3463`).

Construction, in order (`mora.go:3467-3490`):
- Split on whitespace; `ftsToken` each field.
- Filter out stopwords (`ftsIsStopword`).
- **All-stopword fallback:** if every token was a stopword, keep them all (`content = toks`, `mora.go:3483-3484`) — never emit an empty MATCH, because FTS5 errors on `""` (`fts5: syntax error near ""`).
- Double-quote each term, escaping `"`→`""`, so operators/specials (`AND OR NOT * : -`) inside a term can't raise a syntax error (`mora.go:3488`).
- Join with `" OR "`.

`ftsToken` (`search.go`) normalizes a raw field into `(term, key)`: it trims surrounding punctuation `"':;,.!?()[]{}<>-`, lowercases for the `key`, and **takes the part before any apostrophe** (straight `'` or curly `’`) so contractions collapse to their head: `what's`→`what`, `it's`→`it`, `what’s`→`what` (`search.go`). The `IndexAny(..., "'’") > 0` guard (strictly `> 0`) means a *leading* apostrophe doesn't truncate to empty.

`ftsIsStopword` (`search.go`) is **deliberately case-aware** — this is the subtle part:
- Not in `ftsStopwords`? Never a stopword (`mora.go:3441`).
- **Single-character** function word (`"a"`, `"i"`)? Always dropped regardless of case — pure noise (`mora.go:3444-3446`).
- Otherwise, drop **only if written in all-lowercase** (`term == strings.ToLower(term)`, `mora.go:3447`). An explicit capital or all-caps form (`Will`, `WHO`, `IT`, `CAN`, `AM`) signals a proper noun or acronym that's discriminative in a real query, so it survives. This generalizes past a hand-picked collision list to protect every name/acronym (Mora, Neil, GEO, MFA, IP, SF, …) (`mora.go:3433-3439`).

`ftsStopwords` (`mora.go:3403`) is deliberately conservative: only true English function words, **no** question-content or borderline-topical words (`actually`/`most`/`now`/`latest`/`plan`/…) which can be discriminative in a real query (`mora.go:3400-3402`).

When `ftsQuery` returns `""` (empty or all-punctuation query), both `searchMemories` (`search.go`) and `ftsSearchIDs` (`hybrid.go:211`) short-circuit to zero results rather than crashing on an empty MATCH.

---

## The two embedders

```mermaid
classDiagram
    class Embedder {
        <<interface>>
        +Embed(text) []float32
        +Dim() int
        +ModelID() string
    }
    class staticEmbedder {
        +dim = 256
        +ModelID() = "static-hash-v1"
        feature-hashing, FNV-1a, signed, TF, L2-norm
    }
    class ollamaEmbedder {
        +dim = 768
        +ModelID() = "ollama:<model>@<digest>"
        POST localhost /api/embeddings
    }
    Embedder <|.. staticEmbedder
    Embedder <|.. ollamaEmbedder
```

The `Embedder` interface (`embed.go:12`) is `Embed/Dim/ModelID`. `ModelID()` is **stored per vector** so a model change triggers re-embed and a query in a different model never reads the wrong vectors (`embed.go:15`, enforced in the vector arm — see below).

The Ollama model id carries the resolved **content digest** — `"ollama:<model>@<digest>"` — not just the bare name. Ollama tags are *mutable*: `ollama pull nomic-embed-text` can re-resolve the same name to new weights (a new digest). Keying only on the name would let those new-digest **query** vectors silently match already-stored **old-digest** vectors (same name, same 768-dim → `cosine` returns a garbage-but-nonzero score, no error) — two different embedding spaces compared as if one. Stamping the digest makes a re-pull change `ModelID()`, so the stored vectors no longer match the query model and the vector arm **cleanly empties** (FTS + graph still answer) until a re-index. The digest comes from the `/api/tags` probe that already runs at embedder construction (no extra request, no new egress). A rebuild also checks the digest before its first embed and after every one (`guardRebuildModel`, `rebuild_model_guard.go`), because an embed reply does not say which digest answered. If one of these checks sees a different digest, the rebuild stops and rolls back. Two cases are not detected: a change that is restored between two checks, and any change of a model for which Ollama lists no digest. In those cases one rebuild can still store two model versions under one id. The checks cost one local `/api/tags` request per memory. If the daemon lists no digest the id degrades to the bare `"ollama:<model>"` form, keeping older indexes compatible. Only a complete reply counts as "no digest": a `/api/tags` reply that is cut off, is not valid JSON, has no `models` list, has an undecodable entry for the configured model, or is over 32 MiB fails closed as `errEmbedderUnavailable`. A broken entry for another model is ignored. **Migration:** after upgrading to a digest-stamping binary, an existing Ollama vault's vectors (stored under the bare id) won't match the new digest-stamped query id, so semantic retrieval stays off (FTS + graph only) until a one-time `mora index rebuild` re-embeds them — expected, not corruption.

### Static-hash (the default, deterministic, zero-dep floor)

`staticEmbedder` (`embed.go:24`, dim 256, `defaultEmbedder` at `embed.go:28`) is a deterministic **feature-hashing** embedder — the "hashing trick":
- Tokenize via `tokenizeWords`. For each token, add the token itself **plus** its boundary-padded character trigrams (`charNGrams`, `embed.go:35`) so `launching` and `launch` share subword features.
- Each feature is FNV-1a hashed (`embed.go:46-48`); `sum % dim` picks the bucket. A **high bit of the hash sets the sign** (`+1`/`-1`) to keep buckets unbiased (`embed.go:50-55`). TF accumulates via repeated `+1`/`-1`.
- L2-normalize in place. A zero vector (no tokens) stays zero so a token-less memory has a defined embedding (`normalize`, `embed.go:67`).

It is weaker than a transformer but **$0, pure-Go, single-binary, no model download, no CGO**, and the FTS5/BM25 anchor carries exact matching (`embed.go:18-23`). It is the *floor*; Ollama is the prose-grade upgrade.

### Ollama (opt-in semantic upgrade)

`ollamaEmbedder` (`embed_ollama.go:23`, dim 768) POSTs to a local daemon's `/api/embeddings` (`embed_ollama.go:35`), default model `nomic-embed-text`. Robustness invariants:
- On any HTTP/decode error or empty embedding, it returns a **zero vector** (`embed_ollama.go:37,44`) — never crashes indexing.
- Ollama returns unnormalized vectors, so `Embed` calls `normalize` (`embed_ollama.go:50`) — RRF/cosine assume unit vectors.

**Zero-egress is a hard security invariant.** This is the *only* path in Mora that touches a network socket (`embed_ollama.go:18`). An explicit `ollama` opt-in pointed at a non-loopback `MORA_OLLAMA_URL` **fails closed** — `embedderForPref` returns `errEmbedderUnavailable`, never a silent static substitute — and `isLoopbackURL` accepts only `localhost` or a loopback IP. Memory text must never leave the machine (Codex I2 review).

**Fail-closed embedder resolution (HEALTH-12, Packet D).** `Embed` returns `([]float32, error)`: an unreachable daemon or a transport/decode failure is a real error, and `ollamaEmbedder.Embed` **never fabricates a zero vector** (the recorded incident: a daemon that died mid-rebuild committed zero vectors stamped with the real model id while `mora index rebuild` exited 0). `embedderForPref("ollama")` returns Ollama only when the daemon answers a 2s `GET /api/tags` `probe()` (that single probe doubles as reachability and digest resolution, so a broken reply is refused like an unreachable daemon). An explicit ollama opt-in whose daemon is down returns `errEmbedderUnavailable`, **not** a static fallback. Callers propagate it with an asymmetry: **write paths** (all rebuild triggers funnel through `rebuildIndexWithPolicy`, which resolves the embedder before `BeginTx`) **hard-fail** — a doomed rebuild refuses rather than re-embedding the whole vault with the static floor, and the previous vectors are preserved by the deferred `tx.Rollback`. **Read paths** (search, hybrid routing) **degrade visibly** — they answer from FTS and the index health arm reads `degraded`/`dirty` so the banner discloses it — and they refuse to trigger a rebuild (both the unconditional rebuild-on-missing door and the schema-stale auto-heal door) while the embedder is unresolvable, so a `mora search` can no longer silently re-embed the vault with the static fallback. **Production callers use `chooseEmbedderFor(cfg)`**, which resolves the preference in precedence order: the `MORA_EMBEDDER` env var when SET (incl. `""` → static, the CI-determinism knob), else the durable `embedder = "ollama"` key in `config.toml`, else the static floor. This is what makes a one-time `config.toml` opt-in turn on semantic retrieval for BOTH the CLI and the MCP server (no per-host env wiring). **Index-time and query-time both call it with the same cfg** so the model id stored per vector matches the query model. A mismatch just makes the vector arm empty — FTS + graph still answer. (`chooseEmbedder()` is the env-only shim retained for call sites/tests without a Config. It too returns `(Embedder, error)`.)

---

## Arm 2 — vector cosine search

Vectors live in `mem_vectors(memory_id PK, dim, model, vec BLOB)` (`mora.go:2046`). `writeVectors` (`index.go`) embeds `title + "\n" + body` per memory at index time, storing `Dim()`, `ModelID()`, and the little-endian float32 BLOB (`encodeVec`, `embed.go:96`). Because the static embedder is deterministic, the same vault produces **byte-identical vectors across rebuilds** (`mora.go:2144-2146`).

`vectorSearchIDs` (`hybrid.go:230`):
- Embeds the query with the chosen embedder.
- Selects `(memory_id, vec)` **filtered by `v.model = emb.ModelID()`** (`hybrid.go:232`) — this is what makes a model mismatch a clean empty arm rather than a dim-mismatch corruption.
- Brute-force cosine over all rows (`<100ms to ~250k vectors`, `hybrid.go:228`). `cosine` (`embed.go:84`) is a plain dot product (both sides unit-normalized) and **returns 0 on dim mismatch** — defensive against a stray cross-model vector.
- **Drops zero-similarity rows** (`sim > 0`, `hybrid.go:254`) so a query never pulls wholly unrelated memories on vector alone.
- Sorts by sim desc, then id asc (deterministic tie-break, `hybrid.go:261-266`). Returns up to `pool` ids.

`vectorsAvailable` (`hybrid.go`) checks the table exists **and is populated**, so a pre-I2 index degrades gracefully to parent FTS plus Gmail segments.

---

## Arm 3 — graph expansion (GraphRAG-lite, no LLM)

`graphExpandIDs` (`hybrid.go:277`) resolves the **people named in the query** and pulls their 1-hop evidence memories into the pool:
1. `loadPersonGazetteer` (`hybrid.go:330`) builds, from `entities WHERE id LIKE 'person:%'`, a multi-token-name `gazetteer` plus an exact `aliasToID` map (emails/handles/single tokens). The two maps resolve collisions by **different rules**: the multi-token gazetteer keeps the **smallest id** on a name clash (`hybrid.go:351-352`), while `aliasToID` is **first-wins** — the first id to claim a token keeps it (`if _, exists := aliasToID[tok]; !exists`, `hybrid.go:356-358`). The gazetteer's min-id rule is commutative (order-independent). The alias-map first-wins depends on the row order of the `entities` SELECT, which has no `ORDER BY` (`hybrid.go:331`) — see Open questions.
2. `gazetteerScan(gaz, query)` matches multi-token names. A second loop matches each query token exactly against `aliasToID` (precise queries like `neil@x.com`) (`hybrid.go:283-291`).
3. For each matched person id (sorted, `hybrid.go:299`), select `DISTINCT evidence_id` from `edges` where `dst = person AND invalidated_at IS NULL`, **newest-first** (`ORDER BY m.created_at DESC, e.evidence_id ASC`), deduped across people (`hybrid.go:303-323`).

No matched people → nil arm (`hybrid.go:292`). This is what makes "what did Neil say" pull Neil's whole thread even when the query words don't lexically appear in the body.

---

## Arm 4 — Gmail segment-grain FTS (issue #243)

`gmailSegmentQueryArm` (`internal/mora/gmail_segments_search.go`) is a fourth candidate source, present in **both** `searchMemories` (static parent+segment) and `hybridSearchTrace` (hybrid): it runs the SAME query against `gmail_segments_fts` (the per-*message* derived projection — see [data model](./01-data-model-and-storage.md)) and maps hits to **parent** thread memory ids before fusion/slot accounting. A parent-aware SQL window first selects each thread's strongest matching segment (best FTS5 hidden `rank`, the same order as `bm25(gmail_segments_fts)`, then lowest `evidence_ref`), orders those winners by score, `evidence_ref`, then `memory_id`, and only then applies the same bounded parent pool as the other production arms. A thread with many strong messages therefore contributes exactly one candidate and cannot consume a raw segment-row LIMIT or make the parent/evidence maps unbounded. This is what proves a rare term buried in one short message of a long, diluted thread can still win — parent-grain FTS scores the *whole* joined body, so a long thread loses BM25's length normalization to short single-occurrence decoys; the segment arm scores that one message's *own* short text instead.

In `hybridSearchTrace`, the segment arm is a fourth list passed to `rrfWeighted([...], weights, fp.k)`. Its weight is `gmailSegmentArmWeight = 1.0`, alongside the FTS, vector, and graph arms. It is also stored in `retrievalTrace.Segment`. A segment hit is a text hit, not a graph-only association. It can help the separate confidence check only when one returned row contains every meaningful query term. Different rows cannot pool partial matches. `searchMemories` uses `admitGmailSegmentCandidates` to load segment matches whose parent missed the wider parent FTS pool. `fuseGmailSegmentArm` then runs a two-arm RRF: parent weight `1.5`, segment weight `1.0`, and `k = 10`. The two lists stay separate, so a segment-only row never gets a fake parent rank. If there are no segment matches, this path changes nothing. If the segment arm participates, scores move to the positive RRF scale. Confidence then reports `scale="rrf_fused"` and uses gap-based strength plus the exact-word check.

Bounding candidate parents does not weaken DQ5's match-based receipt rule. After final slot accounting, `completeGmailSegmentEvidence` performs a separate winner lookup only for missing Gmail ids in the bounded final result, chunked to keep SQLite bind counts bounded. Thus a parent returned by another arm still receives its strongest matching segment even when its segment rank fell below the candidate pool. Deep-trace evidence is discarded and never participates in production receipts.

A parent row that survives to the final (post-cluster, post-truncate) result set and has at least one query-matching segment carries an additional `"evidence"` key: `{evidence_ref, sender, at, snippet}` — the parent's strongest matching segment's identity, with `snippet` drawn from **that segment's own text only** (`matchSnippet`, same helper/window as the ordinary search snippet) so it can never quote a sibling message. Attachment (`attachGmailSegmentEvidence`) is a pure function of "does this returned parent have a query-matching segment" — independent of *why* the parent was returned (parent-grain title match, segment match, or both) — so a parent that already matched at parent grain (e.g. its title) still carries the receipt when it also independently has a matching segment.

**The segment arm is best-effort BY DESIGN**, asymmetric with the FTS/vector/graph arms: an error from `gmailSegmentQueryArm` is swallowed by both callers and simply skips the arm (no segment promotion, no evidence, degrading to plain parent-grain retrieval) rather than failing `search_memory` outright — no logging exists for this specific failure, an accepted tradeoff of that policy, not an oversight.

---

## RRF fusion + pool sizing

`rrfWeighted` (`hybrid.go`) is **weighted rank-based Reciprocal Rank Fusion**: `score(id) = Σ wᵢ/(k + rank+1)` across four arm positions (parent FTS, vector, graph, Gmail segment). An unavailable or non-participating arm contributes an empty list, so static-hash omits vector and a query with no segment hits receives no contribution from that position. Rank-based fusion is deliberate — it combines both BM25 rankings and cosine's `[0,1]` scores **without normalization**. The weights + damping live in `defaultFusion = {fts:1.5, vec:1, graph:1, k:10}`, with `gmailSegmentArmWeight=1.0` appended (overridable per-`Config` via `fusionOv` for the `TestEvalWeightSweep` tuning grid). **The damping `k` is the load-bearing knob, not the weights:** the textbook `k=60` is far too flat for a ~50-doc pool — a rank-50 also-ran contributes `1/110`, nearly the `1/61` of a rank-0 hit — so weak cross-arm agreement demoted strong FTS hits. Dropping to `k=10` sharpens the head and migrated FUSION→HIT. A gentle `fts=1.5` anchors the exact-match arm (heavier FTS regressed — it buries the vector arm's vocabulary-mismatch rescues). `rrf` remains as the equal-weight wrapper. Tuned on the live golden set. See `docs/design/2026-06-10-retrieval-ranking.md`.

**Pool sizing** (`hybrid.go`): each established arm is queried at `pool = limit * 5`, floored at 50. The segment candidate query returns at most `pool` distinct parent memories, selecting one winning segment per parent before its SQL `LIMIT`; only those bounded parents can enter the candidate union or fusion. After slot accounting, separate final-result evidence completion looks up only missing Gmail ids from the bounded result, in fixed-size chunks, so a parent admitted by another arm can still receive its strongest matching segment without retaining an unbounded arm list. The graph arm's per-person LIMIT is `pool`, but its deduped union across people may *exceed* pool and is fused whole. Capping it would change the fused ranking for multi-person queries and break byte-identity.

After fusion (`hybrid.go:158-173`): collect ids, sort by **fused score desc, then id asc** (stable tie-break), record the full ranking into `tr.Fused`, then truncate to `limit`. `loadMemoriesByID` (`graph_read.go:152`) hydrates full memories (it returns newest-first, so the result is **re-ordered back to the fused ranking** and each `m.Score` is stamped with its fused score, `hybrid.go:179-191`).

If all four arms are empty, the function returns nil before fusion.

```mermaid
sequenceDiagram
    participant C as defaultSearch
    participant H as hybridSearchTrace
    participant FTS as ftsSearchIDs (BM25)
    participant V as vectorSearchIDs (cosine)
    participant G as graphExpandIDs (1-hop)
    participant S as gmailSegmentQueryArm (message FTS)
    participant RRF as rrfWeighted (k=10)
    participant DB as loadMemoriesByID

    C->>H: query, limit (semantic embedder)
    Note over H: pool = max(limit*5, 50)
    H->>FTS: ftsQuery(q) MATCH, pool
    FTS-->>H: ftsIDs (BM25 rank)
    H->>H: vectorsAvailable(db)?
    H->>V: emb=chooseEmbedder(), pool
    V-->>H: vecIDs (cosine rank, sim>0)
    H->>G: gazetteer + alias match, pool
    G-->>H: graphIDs (newest-first)
    H->>S: ftsQuery(q) MATCH
    S-->>H: segment parent ids + exact evidence receipts
    H->>RRF: [ftsIDs, vecIDs, graphIDs, segmentIDs]
    RRF-->>H: fused score per id
    Note over H: sort score desc, id asc → truncate to limit
    H->>DB: loadMemoriesByID(top ids)
    DB-->>H: memories (re-ordered to fused, Score stamped)
    H-->>C: []Memory
```

---

## The trace seam: `hybridSearchTrace` (FUSION vs RETRIEVAL attribution)

`hybridSearch` (`hybrid.go:49`) is a thin wrapper over `hybridSearchTrace(..., tracePool=0)` (`hybrid.go:50`) — **one production code path**, the trace discarded. The `retrievalTrace` struct (`hybrid.go:32`) exposes the per-arm ranked lists (`FTS, Vec, Graph, Segment`) and the full pre-limit `Fused` ranking so the T2 eval can bucket every gold-doc miss as COVERAGE / RETRIEVAL / FUSION / HIT.

The clever bit is `PreTruncPool` and the `tracePool` parameter (`hybrid.go:33-38`, `136-152`). Production always fuses arms queried at `pool` (limit\*5) so the fused result is **byte-identical** regardless of `tracePool` (`hybrid.go:77-87`). When the eval passes `tracePool > pool`, every bounded arm — including `Segment` — is re-queried deeper for the trace only (never fused), so a gold doc at arm-rank #55 surfaces as FOUND-BUT-BEYOND-POOL (**FUSION** — fix the pool/RRF) instead of being misread as "no arm found it" (**RETRIEVAL** — which would falsely blame the embedder). At `tracePool<=0` the production arms *are* the trace arms — zero extra queries on the hot path (`hybrid.go:149-152`).

One subtlety: when `vecOK`, the embedder is resolved **once** (`emb, embErr := chooseEmbedderFor(cfg)`) and reused for both production and deep-trace vector arms, because a daemon dropping between two resolutions would query an Ollama-keyed index with a static vector (dim/model mismatch → empty arm), silently corrupting the trace. If that single resolution fails (the daemon is down), the vector arm is simply **skipped** — FTS + graph still answer — rather than hard-failing the read.

---

## Snippet + limit + budget coupling

The MCP `search_memory` and `list_memory` surfaces are token-budgeted. Three constants are coupled in `internal/mora/mora.go`:
- `mcpSearchDefaultLimit = 8` — bumped from 5 because the T2 live eval showed gold docs landing at FTS ranks **#5–#7**, just outside the old top-5 window.
- That bump is **safe only because** the MCP path now snippets bodies: `snippetMemories` (`internal/mora/search.go`) flattens each body to one line, clips to a `searchSnippetLen = 240`-rune window **centered on the earliest query-term match** (`matchSnippet`, `internal/mora/think.go` — a deep hit used to be found yet invisible in the head-clipped preview), sets `Truncated`, and **drops the `Meta` map** (unbounded entity-graph frontmatter — agents fetch it via `get_entity`/`read_memory`, not an enumeration preview). `mcpListMemory` passes an empty query, so `matchSnippet` uses the same rune-safe head clip for recent-memory previews. Full bodies would blow the T0 MCP token ceilings.
- **Only the MCP surface snippets.** The CLI `mora search` and `mora list` paths keep full bodies + meta. `mcpSearchMemory` applies `snippetMemories` after `defaultSearch`; `mcpListMemory` applies it after `listMemories`, then both handlers use `budgetSearchResults` to cap the aggregate on whole-memory boundaries. Search reserves room inside the same ceiling for evidence-manifest and ranking receipts; provenance is never appended after budgeting without a bound.

`searchSnippetLen` deliberately matches `think`'s `thinkSnippetLen` (`internal/mora/think.go`) so the two budgeted surfaces clip identically.

---

## Corroborating-record clustering (issue #237)

Both search paths run one more pass, post-fusion/pre-truncate, before the `limit`-sized result is handed back: `clusterAndTruncate` (`cluster.go`) collapses records that describe the same real-world event into one result slot. `searchMemories` widens its SQL `LIMIT` to a deeper candidate pool (`limit*5`, floor 50 — the same formula `hybridSearchTrace` already used for its arm pool) so a cluster's freed slots have real distinct candidates to backfill from, then clusters and truncates to `limit`; `hybridSearchTrace` clusters the fused, pre-truncate `ids` list at the exact point it used to just slice `ids[:limit]`. Three cheap, OR'd anchor rules decide a link: identical non-empty `(Provider, ProviderID)`; identical non-empty normalized `ContentHash` (the rolling-digest and exact-copy rule); or explicit person/entity overlap within a strict 24-hour `meta.occurred_at` window. The person/time rule never falls back to `CreatedAt`, and structural notification labels never count as identities. Clusters form greedily against the strongest head, not through transitive closure, and a candidate exceeding five total members is refused whole. This keeps fan-out from becoming a fabricated single event while giving digest-derived copies one canonical observation with compact lineage. See `internal/mora/cluster_contract_test.go` and `internal/search/cluster_test.go`.

**Legacy slot discipline.** Widening the candidate pool for clustering purposes must not change what a non-clustering query returns — in particular, a memory suppressed by the B4 pending-delete guard (`suppressPendingDeletes`) or by governance (`currentMemories`) must cost its slot exactly like it did before #237, never silently backfilled from the deeper pool. `clusterAndTruncate(rawIDs, visible, limit)` takes both the full candidate pool's ids in rank order **before** visibility filtering (`rawIDs`) and the same pool **after** filtering (`visible`, a rank-order-preserving subsequence). The first `limit` ids of `rawIDs` are the legacy window — exactly what a plain SQL-`LIMIT`-then-filter query would have fetched. A window id that visibility filtering removed entirely is simply absent from `visible` and costs its slot outright, with no replacement. A window id that survives but gets folded into a cluster head frees its slot — that head is provably also in-window, since the greedy walk only ever forms a head from an earlier-or-equal rank position than its members — and *that* freed slot is what backfills from `visible` rows beyond the window, in rank order, skipping any row that is itself suppressed or already absorbed into another cluster. Both callers thread this through: `searchMemories` (`search.go`) snapshots the SQL result's ids before calling `suppressPendingDeletes`/`currentMemories`; `hybridSearchTrace` (`hybrid.go`) uses the fused `ids` list itself as `rawIDs`, since `loadMemoriesByID` already applies the same visibility filtering internally before the fused ranking is rebuilt from it.

**Propagation to think / context_memory / `mora context`.** Clustering runs inside the shared primitives (`searchMemories`/`hybridSearch`/`hybridSearchTrace`), so every caller through them inherits a cluster head's populated `Memory.Corroborating` field — but each surface's own output shape has to forward it, or a folded member becomes unrecoverable (not merely uncited) from that surface. `think` (`think.go`) copies a head's `Corroborating` onto its matching `ThinkEvidence` entry. MCP `context_memory` (`mcp.go`) gains an *optional* top-level `"corroborating"` array — a sibling of `"context"`, present only when at least one item in the result actually folded a member, absent (no key at all) on a zero-cluster query. CLI `mora context --json` (`entities.go`'s `contextItemJSON`) gains a *nested* `"corroborating"` array on the head's own receipt, mirroring `search_memory`/`think` rather than introducing a second shape. All three reuse the same compact four-key ref (`{id,title,source,created_at}`) `search_memory` itself carries.

## Evidence manifests, ranking receipts, and attribution

`search_memory` returns an `evidence_manifest` whose stable IDs close over every top-level result, folded corroborating ref, and message-segment citation in that response. Each entry carries a canonical source instance, timestamp, and a deep link when the provider supplies or safely derives one. A sibling `ranking` array records final position, score, contributing retrieval lanes, the ranking method, and absorbed evidence IDs. Existing `health`, `shares_unhealthy`, and `excluded_by_filter` fields identify unavailable or deliberately excluded sources without interpreting prose errors.

Before the MCP byte cut, `diversifyEvidence` pins the strongest result and greedily promotes unseen source, entity, month, and evidence type. It is a permutation, not deletion: repetition remains in the response when it fits and exact/event duplicates remain accessible through lineage. `context_memory` publishes the manifest beside its assembled text, and `think` evidence carries the same canonical source, timestamp, and optional deep link directly.

iMessage evidence keeps authorship (`sender`), direction (`incoming`/`outgoing`), and audience (`direct`/`group`) separate. A group segment has no invented direct recipient: ambient participants remain conversation context, while only the provider-observed sender owns the message. Gmail continues to preserve explicit To/Cc recipients and segment authors independently.

---

## Invariants & gotchas

- **Later-related evidence is a hint, not inferred truth.** After visibility
  filtering and corroboration clustering, `clusterAndTruncate` annotates each
  surviving row from the same deeper candidate pool with the newest record that
  has a precision-first title match (at least two shared meaningful terms,
  covering at least 75% of the smaller signature) in the same scope. Lifecycle
  words such as `pending`, `merged`, and `completed` are removed from the
  signature so state transitions retain their subject. The newer record must
  have a validated `indexed_at` clock; unknown-clock provider records cannot
  claim to be later. The receipt is `later_related_evidence {id,title,source,indexed_at}`.
  It never reorders rows and never says “superseded” or “closed.” Explicit Teach
  supersession remains the sole authority for that claim, and governed historical
  revisions are removed before this annotation pass.

- **Corrections come from the vault, not from the index.** `correctionRecords` (`internal/mora/vault_scan.go`) checks every vault file on each call and reads in full only the corrections and the memories they name. A long-running process remembers a small head for each file (scope, id, correction target) and trusts it only while the file's size, times, device and inode are the same and its last change is at least 2 seconds old. The heads live in memory only. They work on macOS and Linux only; on Windows every call reads every file. They are made for a vault on a local disk: a network disk can report late or coarse file times. A failed read is never remembered, and neither is a file with a damaged `meta:` line, so its warning comes on each call. If a record changed between the check and the full read, only the version from the full read counts, and the targets are chosen again. Other whole-vault readers use `eachVaultMemory`, which parses in parallel and returns records in file order. It holds at most 512 parsed records or 8 MiB of files at once.
- **Retrieval determinism: every ranking is byte-identical across rebuilds.** Every arm has an explicit secondary sort by id (`ftsSearchIDs` `hybrid.go:222`; `vectorSearchIDs` `hybrid.go:265`. Graph arm `hybrid.go:311`), the fused sort tie-breaks on id (`hybrid.go:164-168`), and the multi-token gazetteer resolves ambiguous names by smallest-id (`hybrid.go:351`). **Why:** BM25 ties and Go map iteration are otherwise undefined-order and would jitter the pool boundary and the eval run-to-run.
- **Never feed an empty MATCH to FTS5.** `ftsQuery` returns `""` for empty/punctuation-only queries and both callers short-circuit (`mora.go:2211`, `hybrid.go:211`). The all-stopword fallback keeps every token rather than emit `""` (`mora.go:3483`). **Why:** FTS5 raises `fts5: syntax error near ""` on an empty MATCH — a crash, not a no-result.
- **Stopword dropping is case-aware.** Only **all-lowercase** function words drop (single-char ones always drop); `Will`/`WHO`/`IT` survive (`mora.go:3447`). **Why:** capitalization signals a discriminative proper-noun/acronym. Dropping it would silently lose names from the query.
- **Search routes via `defaultSearch`, gated on the *actually active* embedder.** Static parent+segment retrieval under static-hash (including Ollama-opted-but-down). Hybrid only when `chooseEmbedder()` returns a semantic embedder. **Why:** hybrid regressed recall 0.591→0.394 under static-hash against the measured parent-FTS baseline, and a vector-empty hybrid is not equivalent to the static surface because the graph arm still perturbs RRF.
- **Zero-egress: the Ollama path is localhost-only.** `embedderForPref` refuses non-loopback URLs by **failing closed** (`errEmbedderUnavailable`), never a silent static fallback. It is the only network socket in Mora. **Why:** the whole product thesis is that no memory text leaves the machine, and an opt-in pointed off-machine must be visible, not quietly downgraded.
- **`ModelID()` is stored per vector and filtered at query time** (`hybrid.go:232`); `cosine` returns 0 on dim mismatch (`embed.go:84`). **Why:** switching embedders without a re-index must yield an empty (clean) vector arm, never a corrupted cross-model ranking. The Ollama id embeds the model **digest** (`"ollama:<model>@<digest>"`) so a same-name re-pull (`ollama pull`) — which keeps the dim at 768, evading the `cosine` dim-mismatch guard — is still caught: the digest changes the id, the query no longer matches the stored vectors, and the arm empties instead of silently mixing two embedding spaces.
- **The production fused result is independent of `tracePool`.** Deep-trace arms are recorded but never fused (`hybrid.go:106-110, 136-152`). **Why:** the eval must observe production behavior, not alter it.
- **The `mcpSearchDefaultLimit=8` ↔ `searchSnippetLen=240` ↔ `Meta=nil` triad is coupled** (`mora.go:2164-2193`). **Why:** raising the limit or un-snippeting bodies on the MCP surface re-breaks the T0 token-budget ceiling. Change one and re-run the T0 budget gate.
- **The graph arm's per-person results are deduped but the union is fused uncapped** (`hybrid.go:106-110`). **Why:** capping the multi-person union would change the fused ranking and break byte-identity.

---

## Related

- [data model & storage](./01-data-model-and-storage.md) — the `memories`, `memories_fts`, `mem_vectors`, `entities`, `edges` schema and `rebuildIndex`
- [entity graph](./03-entity-graph.md) — how `person:` entities, aliases, and `edges` (consumed by the graph arm + gazetteer) are derived
- [synthesis: think & digest](./07-synthesis-think-digest.md) — the always-hybrid `context_memory`/`think` callers and `snippet`/`thinkSnippetLen`
- [MCP server](./06-mcp-server.md) — the `search_memory` / `list_memory` / `context_memory` tool handlers and `snippetMemories` token budgeting
- [CLI & UX](./08-cli-and-ux.md) — `cmdSearch`, `parseSearchArgs`, `emit`
- [eval & testing](./09-eval-and-testing.md) — the T2 recall harness, `retrievalTrace` attribution, and the T0 token-budget gate

---

## Open questions / unverified

- **The recall progression 0.591 → 0.667 → 0.727.** Two of these are code-anchored: FTS recall@5 **0.591 → 0.667** from dropping stopwords (`mora.go:3460-3461`), and the static-hash hybrid regression **0.591 → 0.394** (`hybrid.go:57`). The hybrid-static-with-stopword-fix figure **0.394 → 0.439** is also in `mora.go:3461`. The **0.727** figure (presumably FTS-or-hybrid recall@5 with Ollama on) does **not** appear in the code comments. The live-vault Ollama A/B verdict is recorded in the project notes as a histogram shift (**RETRIEVAL 2→0, HIT 10→13**, the `TestEvalAB` verdict), not a recall scalar . Treat 0.727 as unverified from this subsystem's code until a numeric Ollama-on recall@5 is located in the eval output.
- **Live Ollama recall win is asserted by docs, not reproducible from a static checkout.** The win requires `ollama pull nomic-embed-text` + `MORA_EMBEDDER=ollama` + re-index + `MORA_EVAL_LIVE=1` against a real vault. It cannot be confirmed from the committed synthetic corpus, which is too small / lexically leaky to produce a true static-hash RETRIEVAL miss.
- **`aliasToID` first-wins is only as deterministic as the `entities` SELECT row order.** `loadPersonGazetteer` populates `aliasToID` with a first-wins rule (`hybrid.go:356-358`) over a `SELECT id, display_name, aliases FROM entities WHERE id LIKE 'person:%'` that carries **no `ORDER BY`** (`hybrid.go:331`). The multi-token gazetteer's min-id rule (`hybrid.go:351-352`) is commutative and therefore order-independent, but the alias map's winner on a token collision depends on which row SQLite emits first. In practice modernc.org/sqlite scans this single-table query in rowid/PK order so it is stable run-to-run, but the retrieval determinism invariant for `aliasToID` is **not enforced in code** the way the other tie-breaks are — verify before relying on it (e.g. if a future query gains a `JOIN` or the table gains a covering index that changes scan order).
