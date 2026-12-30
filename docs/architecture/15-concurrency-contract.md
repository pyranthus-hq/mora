# Mora — Concurrency contract

Mora runs short processes on one host. Its processes and goroutines can run
**together**. An interactive `mora write` can overlap an MCP
`write_memory`, an `index-hourly` rebuild, and an `ingest-hourly` sync. Many
`search`/`read` calls can also run at once. All can touch one vault and one
`index.db`. This AS-BUILT contract states what stays correct when they overlap.
It also states which controls keep it correct.

The rules below apply to the full system. Focused unit tests pin each rule.
`internal/mora/concurrency_contract_test.go` tests them together. It runs an
N-writer, concurrent-reader, and full-rebuild storm under `-race`.

## Source-run isolation

Multi-source work is planned before connector construction and runs through one
bounded coordinator. At most four sources execute concurrently, and each started
source receives its own 15-minute deadline. A source deadline produces only that
source's failed, retryable receipt; healthy siblings continue.

Global cancellation is different: it stops new scheduling, marks every unfinished
planned source cancelled, preserves already completed outcomes, and makes the
command fail even if those completed outcomes are usable. Receipts remain in the
immutable planned-source order, independent of completion timing.

The coordinator returns only after all started workers have stopped. Network
requests and SQLite queries carry the source context; protected app processes get
an interrupt, bounded forced cleanup, and a completed `Wait`. Consequently no
provider request, vault writer, or protected child may continue after its source
receipt or the aggregate command returns.

Concurrency follows one principle: **one host, one user, many short processes
and in-process goroutines.** Cross-host and multi-user work belongs to a durable
execution runtime, a formally rejected direction. See the
[overview](./00-overview.md) and do-not-build ledger. Mora uses atomic files and
a one-host file lease. These controls fit one machine's Mora processes.

## The four guarantees

| # | Guarantee | Mechanism | Anchor |
|---|---|---|---|
| G1 | **No lost writes** — a write reported as saved is on disk exactly once. A same-instant id collision never silently overwrites a rival's memory | Create-exclusive publish (`os.Link`, fails `EEXIST`) + bounded id re-mint | `createMemory`, `atomicio.CreateExclusive` |
| G2 | **No torn reads** — no reader ever parses half-written frontmatter | Every memory file is published fully-formed via an atomic link/rename of a staged temp | `atomicio.Write`, `atomicio.CreateExclusive` |
| G3 | **No surfaced `database is locked`** — concurrent reader *processes* never block a writer, and a contended writer waits out its rival's commit instead of erroring | `journal_mode(WAL)` on the index (readers read a snapshot, never hold a lock a writer must wait for) + `busy_timeout(15000)` on every writer and read-only DSN + `_txlock=immediate` on writers + a bounded fresh-transaction retry on the write path | `rwIndexDSN`, `roIndexDSN`, `rebuildIndexWithPolicy`, `indexUpsert`, `retryWhileIndexBusy` |
| G4 | **Bounded eventual consistency** — the vault is the source of truth. The index converges | Tiny synchronous upsert on the write path. Serialized full rebuilds reconcile the rest | `indexUpsert`, `rebuildIndexWithPolicy` |

## 1. Per-memory atomic files

The vault is the source of truth (invariant I1). Every durable write goes
through one of two publish primitives — `atomicio.Write` (`internal/atomicio`)
or `atomicio.CreateExclusive` (through Mora’s thin `atomicCreate` adapter) — and both are **content-atomic** — the target name only ever appears with the full body behind
it, so a concurrent reader (`rebuildIndex`, `findMemory`, `listMemories`,
`digest`, `meetingprep`, share) never observes a partial file.

- **`atomicio.Write(path, body, mode)`** — the general persistence primitive
  (updates, connector re-writes, status files, watermarks, `sources.json`,
  control files). It stages through a **unique** temp (`os.CreateTemp(dir,
  "."+base+"-*.tmp")`, never a fixed `<path>.tmp` — a fixed name once let two
  writers truncate each other's in-flight temp, incident #16), `chmod`s to the
  caller's mode, then `os.Rename`s into place. `os.Rename` **replaces** an
  existing target (last-writer-wins), which is the correct idempotent behavior
  when re-rendering an existing memory onto its own stable path.
  - Windows wrinkle: `os.Rename` → `MoveFileEx(MOVEFILE_REPLACE_EXISTING)`;
    concurrent writers racing onto the SAME target transiently fail with sharing
    violations, so the rename retries with **jittered**, capped backoff up to a
    5 s deadline (`atomicio.RenameReplaceWithRetry`/`renameReplaceRetryable`. Always a
    single attempt off Windows). Deterministic backoff made 16 goroutines retry
    in lockstep and keep colliding — the jitter is load-bearing (#73/#74).

- **`atomicio.CreateExclusive(path, body, mode, …)`** — the **create-exclusive** primitive behind Mora’s `atomicCreate` adapter for
  brand-new authored memories. Unlike `atomicio.Write`, it MUST NOT clobber: it
  stages a unique temp and `os.Link`s it onto the target. `os.Link` is both
  create-exclusive (fails `os.ErrExist` on a present target, never replaces) and
  content-atomic, so a racing second writer gets `EEXIST` — exactly one wins.
  This mirrors `loop.go`'s proven `publishLockFile`. On Windows `os.Link` is
  `CreateHardLinkW`, which likewise fails on a present target (and needs no
  `MoveFileEx` retry because it never replaces).
  - Fallback: some filesystems (exFAT/FAT32, some SMB/NFS) refuse hard links
    (`EPERM`/`ENOTSUP`, never `EEXIST`). Since `vault_dir` is user-configurable,
    `atomicio.CreateExclusive` preserves the no-clobber guarantee there via
    `os.OpenFile(O_CREATE|O_EXCL)` to claim the path, then renames its temp onto
    its **own** claimed placeholder. Documented tradeoff: only on this branch can
    a concurrent reader briefly observe an EMPTY placeholder — which every
    parse-error caller already skips with `continue`, so it degrades to
    "ignored until the rename lands", never a crash. The pure-link path
    (POSIX/NTFS) has no such window.

## 2. Create-exclusive IDs (no lost writes)

Authored ids are minted by `newID`: `mem_<yyyymmdd_hhmmss>_<8 hex>` — a
**second-granularity** timestamp plus 4 `crypto/rand` bytes. Two authored writes
in the same second can therefore mint the same id and thus the same
`memoryPath`. Under the old `atomicio.Write` publish, the second writer's
`os.Rename` would replace the first's file: both callers report success, but one
memory is silently lost.

`createMemory` closes this hole (the single path for `cmdWrite` and MCP
`write_memory`):

1. mint an id (`newIDFn`, a test seam over `newID`),
2. render, publish it through `atomicio.CreateExclusive`,
3. on `os.ErrExist` (a real id collision), **re-mint and retry**, bounded by
   `maxCreateAttempts` (8) — a liveness backstop, since each retry draws fresh
   entropy so exhausting it is astronomically improbable.

Two correctness details reinforce it:

- `newID` handles a `crypto/rand` failure explicitly: it falls back to
  `math/rand/v2` entropy (ids are uniqueness tokens, not secrets) and warns —
  never an all-zero suffix, which would collide every time within a second and
  stall the re-mint loop.
- Only **new** authored memories use `createMemory`. Updates and connector
  re-writes deliberately keep `writeMemory`/`writeMappedMemory` →
  `atomicio.Write`, because re-rendering an existing memory onto its own **stable**
  path is a correct idempotent overwrite, not a collision.

The re-mint-on-collision mechanism itself is pinned by `createexclusive_test.go`,
which forces a `newIDFn` collision deterministically (single-path single-winner,
bounded retry, CSPRNG fallback). The contract stress test's G1 assertion covers the
integration-level property — every reported-saved memory on disk exactly once under
real contention — but its writers mint natural 4-byte-random ids that effectively
never collide, so it does not itself provoke the create-exclusive re-mint path;
`createexclusive_test.go` is the authority for that mechanism.

## 3. Tiny upsert transactions (the write hot path)

Every authored write reflects itself into the index synchronously, but does NOT
rebuild the whole index. `indexUpsert` (`internal/mora/index_upsert.go`) writes
just three things inside one small `_txlock=immediate` transaction: the memory's
`memories` row, its `memories_fts` row — the single chokepoint every search arm
JOINs through — and the `index_meta` bookkeeping (`memory_count` + `vault_id`,
kept consistent for the identity guard). It uses insert shapes byte-identical to
`rebuildIndex` and deliberately does NOT touch the entity graph or vectors, so the
new memory is immediately findable via FTS while the rest reconciles later (§6).

Why this matters for concurrency: the write path used to call the full
`rebuildIndex` (DELETE-all + reinsert every vault file). N concurrent agent
writers therefore each serialized an O(N × vault) rebuild, thrashed the writer
lock, and overran `busy_timeout` — surfacing as degraded `index_stale` warnings.
The tiny upsert removes that whole-vault work from the write path (a large
constant-factor win — ~59× at ~1k memories — not asymptotic. The per-write
`DELETE FROM memories_fts WHERE id=?` is still a full FTS vtable scan, so an
upsert runs it only for an id the index already holds; a delete always runs it).

- **Cold-start / legacy gate.** `indexReadyForUpsert` probes on a **read**
  connection (holding no write lock) whether the index exists, carries this
  binary's schema version, has the three tables, and is identity-bound. Any "not
  ready" state (missing db, stale schema, partial schema, never-bound
  `vault_id`) delegates to the full `rebuildIndex`, which builds the complete
  schema and binds identity — cheap precisely in these one-time cases. Deciding
  on a read connection means the delegated rebuild's own immediate tx is never
  blocked by ours.
- **Identity guard.** `indexUpsert` runs the SAME validate-before-commit
  vault-identity guard as `rebuildIndex` (`assessRebuild`, `vaultid.go`): a write
  against a vault whose `internal/index`-owned `.mora-vault.json` marker does not match the index rolls
  back and returns `errRebuildBlocked` **without touching the index**, so callers
  keep degraded-success semantics (CLI: warn + exit 0; MCP: `index_stale`
  warning, never `isError`) — failing a write that already landed on disk would
  invite a retry that mints a duplicate.

Pinned by `index_upsert_test.go`.

## 4. Serialized full rebuilds

`rebuildIndexWithPolicy` (the scheduled `index-hourly` job, `mora index
rebuild`, connector sync, delete, and the cold-start delegate) does the whole
destructive DELETE-all + reinsert **inside one `_txlock=immediate`
transaction**:

- **`_txlock=immediate`** grabs the writer lock at `BeginTx` rather than lazily
  upgrading a deferred read lock mid-transaction — two concurrent rebuilds would
  otherwise both start, then one hits `SQLITE_BUSY` on its first write with no
  way to retry inside an open tx. Immediate + `busy_timeout(15000)` means the
  second rebuild simply **waits** for the first to commit. (Verified rather than
  assumed: the driver honors the DSN parameter and issues `begin immediate` for
  every non-read-only transaction — `modernc.org/sqlite@v1.29.0/sqlite.go`,
  `beginMode`.)

- **`busy_timeout` is a per-WAIT budget, not a per-CALLER guarantee**, and the
  difference is what G3 promises. A writer that queues behind a long rebuild can
  exhaust its 15s wait and hand the caller the raw `database is locked` the
  contract says it will never see. That was observed once, on the Windows CI
  runner under `TestConcurrencyContractStress`, and did not reproduce on a rerun
  of the same commit — an unlucky stall, not a lock-handling bug. The write path
  therefore closes the gap itself: `retryWhileIndexBusy` re-enters `indexUpsert`
  in a FRESH transaction, with jittered backoff, until a 5s deadline. A
  transaction that lost the race is finished; only a new one can take the writer
  lock. Repetition is safe because the upsert deletes and reinserts the rows for
  ONE memory id, so a rolled-back attempt leaves nothing to reconcile. Worst-case
  surfacing latency is the deadline plus one in-SQLite wait, because the two
  budgets compose.

  The mechanism was proven by shrinking the DSN's `busy_timeout` to 150 ms under
  the stress test, which reproduces the CI failure verbatim, and then re-running
  it with the retry in place: the `write_memory` lock errors disappear.

  One 5s budget is too short while a rebuild of a large vault runs. So a write that
  still finds the lock taken asks whether a rebuild is alive (`otherRebuildAlive`,
  from the operation receipts, which every Mora version writes, and from the turn
  below, which processes with other state folders see too) and then tries
  again. It starts no new try after 40s (`writeWaitLimit`), so with the last try it
  answers within about a minute: the note is in the vault, and the answer says
  that search does not have it yet. The limit is one moment for the whole write: a
  rebuild that the write itself starts, on a cold index, keeps it too.
- **Rebuilds take turns outside SQLite** (`takeRebuildTurn`, `index_turn.go`). An
  operating-system file lock beside `index.db` puts them in line, so none of them
  spends its SQLite wait on another one. The system frees the lock when its owner
  dies. On a file system without locks, such as some network folders, a rebuild goes
  on without the turn and without staged tables, and only SQLite's lock protects
  the index. A rebuild waits up to 15 minutes for its turn. The one that ends a
  `mora write` waits 15s (`catchUpWaitLimit`) and starts no further pass after
  that, because the note is already in search by then; its marker stays for the
  next write or scheduled rebuild.
- **The slow work comes before the lock** (`draftRebuild`, `index_draft.go`). The
  rebuild reads and parses the vault, embeds, and derives graph and commitments
  first. When it has to refill the text tables, it fills staged ones
  (`rebuild_*`) in short transactions with a pause between them for writers. The
  draft decides nothing: under the lock the rebuild lists and hashes the vault
  again and takes from the draft only what its inputs prove unchanged. It then
  gives the staged tables their real names and edits the rows that differ. A
  rebuild that dies leaves the live tables as they were, and the next one drops
  the staged ones. While both sets exist, the index file needs room for both.
  When a note changed after the draft, a rebuild of a large vault gives the lock
  back, derives graph and commitments again, and lists again, at most twice; if
  notes keep changing, it then derives them under the lock.
  When another process publishes many notes after the draft, a rebuild with a
  model embedder gives the lock back, embeds them, and lists again; it does so at
  most four times, and embeds what is left under the lock.
- **List the vault INSIDE the tx** (`listRebuildFiles`, after the lock is held).
  The draft's own earlier listing never decides what is indexed. Listing before the lock let two rebuilds interleave: rebuild A lists, rebuild B
  (fired by a newer write) lists + commits, then A commits LAST carrying its
  OLDER snapshot — silently dropping the just-written memory. Because the lock
  serializes rebuilds, whichever commits later necessarily listed later, so a
  committed index can no longer be clobbered by an older rebuild's stale
  snapshot. (A memory written AFTER the surviving rebuild's listing is ordinary
  until-next-reconcile staleness — see §6 — not this race.) This is the P1 fix.
- **One transaction for the whole rebuild** (schema, DELETEs, `memories`+FTS,
  Mora’s graph compile + `graphstore.Write(tx, result)`, `writeVectors`) so a mid-rebuild failure rolls back to the prior
  committed index rather than leaving a half-empty one.

The reconcile after a write and the refresh after a sync use the same transaction
and the same listing under the lock. They only skip text and vector rows that
already hold the wanted values (`policyRefresh`, see the data model page), so the
rules in this section hold for them too.

Interaction with the write path: a full rebuild can never drop a committed
on-disk memory (it re-lists the vault from disk under the lock), and a write's
`indexUpsert` either lands before the rebuild's listing (included) or is blocked
on the writer lock and commits after the rebuild (re-added) — so every written
memory survives every interleaving. Pinned by `mora_rebuild_atomic_test.go` (the
lock is held at listing time), `index_draft_test.go` (a write, an edit and a delete
between the draft and the lock) and the G4 assertion in the contract stress test.

## 5. The `sources.json` lease

`sources.json` (the consent/source registry in `ConfigDir`) is the one piece of
state mutated by a **read-modify-write**, not a single write. `atomicio.Write`
makes each `saveSources` durable and temp-collision-free, but two callers each
doing `loadSources → mutate → saveSources` still race: the last rename wins and
silently drops the other's mutation (a lost enable bit, deny-list, or persisted
window). A manual `mora sources ...` racing the scheduled `ingest-hourly` sync is
exactly this shape.

`internal/registry.SourceStore.Mutate` (the P3
fix) closes it with a short-lived, crash-safe **cross-process file lease** held
around the WHOLE read-modify-write — and, crucially, it **reloads inside the
lease**, so a concurrent writer's committed change is always observed, never
clobbered. Every `load → mutate → save` on `sources.json` MUST go through it;
`saveSources` is called directly only while already holding the lease.

The store uses `internal/leasefile`'s guarded publish, TTL/corrupt reap
(`registry.SourceLockTTL` = 30 s, far longer than any legitimate microsecond
hold), compare-and-remove release, and a jittered capped acquire backoff (same
#74 rationale as §1: fixed backoff makes rivals retry in lockstep on Windows). It is a single-host, single-user lease —
which is exactly the concurrency model. Pinned by `internal/registry/source_store_test.go`.

### Wait budgets: every lock loop is bounded by wall-clock time

Four loops wait on a contended `.lock`: `internal/registry.SourceStore.Acquire`, `governance.Store.Acquire` (`internal/governance/store.go`, adapted by Mora),
`internal/health.ProducerStore.Acquire`, and the release-side
`removeLeaseFileGuarded` (`loop.go`). Each is bounded by a **stated wall-clock
deadline** and performs the same before-and-after-sleep check (`sleepWithinDeadline`
in Mora; the equivalent injected-clock checks in `registry.SourceStore` and `health.ProducerStore`), which refuses a
pause that would run past the deadline (so a loop never overshoots its
budget by a backoff draw, and a just-reaped lease's immediate retry is still
deadline-checked). The deadline is always real `time.Now()` — never a caller's
injected logical `now`, which governs only TTL and stamp decisions.

Each path owns its own constant, and the values differ by envelope, not by
convenience:

| Loop | Constant | Budget | Why |
|---|---|---|---|
| `registry.SourceStore.Acquire` | `registry.SourceAcquireTimeout` | 2 s | A registry RMW must WAIT out a holder that releases in microseconds; the margin is for Windows sharing-violation retries. |
| `governance.Store.Acquire` | `governance.AcquireTimeout` | 2 s | Same shape, but contended by every item of an hourly sync (the lease spans check→write in `writeMappedMemory`), so it must be tunable on its own. |
| `health.ProducerStore.Acquire` | `health.ProducerAcquireTimeout` | 2 s | Same shape; a best-effort ledger stamp on the tail of a real job. |
| `removeLeaseFileGuarded` | `leaseRemovalTimeout` | 500 ms | **Deliberately shorter.** Removal runs at shutdown and *inside* the lease guard on the reap path, where every waiting acquirer is blocked behind it; the window it covers is one rival's in-flight `os.Link`/`os.ReadFile`. |

Two rules this encodes. **Removal is not acquisition** — a release path must
never inherit an acquire-sized wait. **No borrowed budgets** — the share
subsystem's `shareLeaseAcquireTimeout` (10 s) covers a clone plus index build and
must not be reused here; a foreign constant silently redefines an unrelated
path's envelope. Exhausting an acquire budget returns the path's fail-fast
"…is locked by another mora process (<path>); retry in a moment" error, which
callers are expected to retry (#115), never a dropped write. Pinned by
`lock_deadline_test.go` (+ `lock_deadline_notwindows_test.go`: off Windows the
removal retry collapses to exactly one `os.Remove`, unchanged).

Every lease transition is additionally serialized by a persistent OS-locked
guard keyed by the lease's physical filesystem identity. Mora resolves the
deepest existing ancestor, normalizes the missing tail, and folds identity case
on Darwin/Windows, so symlink and Unicode aliases converge without rewriting the
physical path spelling. Guards stay within the writable Mora root. For explicitly
removable import and loop roots, the guard anchors in their stable parent so
deletion cannot split one logical guard into two live inodes. Other guards stay
under the lease's containing root. Guard filenames end in `.lock`, so vault Git
ignores them. Failure to create the one deterministic guard fails closed.

> Scope note: `shares.json` (the share grant registry) has the same RMW shape
> and is not yet routed through a lease. It is out of scope here and gated by the
> share subsystem's separate security review.

## 5a. Operation activity owner fences

Operation receipts use the same persistent OS-backed guard domain as file leases
but deliberately do not reuse loop cadence or period-idempotency. Begin publishes
a unique run id; heartbeat and finish re-read the record under the guard and must
match kind, run id, and owner pid before replacement. A reused PID therefore does
not acquire an abandoned run, and an expired heartbeat becomes `stalled` even if
the PID happens to exist. Health readers take no lock that mutates state and never
reap receipts.

Ingest publishes its receipt and journal header before provider dispatch and
releases only that source's lease, not every lease sharing the process PID (two
in-process sources may run concurrently). A successful ingest remains
`awaiting_rebuild`; the rebuild may complete it cross-process only with the run id
from a journal it has actually retired. Rebuild itself heartbeats across every
expensive phase. Its SQLite commit and StateDir cleanup cannot be one filesystem
transaction, so cleanup failure is an explicit partial result: keep the committed
DB, retain dirty evidence, return nonzero, and terminal-fail the rebuild receipt.

## 6. The eventual-consistency window of the index

`index.db` is a **derived, eventually-consistent cache**. The vault Markdown is
the source of truth (invariant I1). The write path keeps this window as tight as
correctness allows and bounds the rest:

- **Immediately consistent on the write path:** the `memories` table and its FTS
  row. A just-written authored memory is findable via `search_memory`/`search`
  the instant `indexUpsert` commits.
- **Eventually consistent (the window):** the **entity graph** (`entities`,
  `edges`) and **per-row vectors** (`mem_vectors`). `indexUpsert` deliberately
  does not touch them, because a correct single-memory graph delta is not a
  local operation (the graph is a whole-corpus product — `buildGraph` +
  `canonicalizePersons` recompute mention counts and merge identities across
  memories) and per-memory re-embedding is the O(vault) cost the upsert removes.
  - The graph gap is bounded by the full-rebuild cadence (the `index-hourly`
    job, `mora index rebuild`, connector sync, delete) — it is never indefinite.
  - The vector gap has **no effect under the default static-hash embedder**,
    where `defaultSearch` uses the static keyword surface (parent FTS plus bounded Gmail/iMessage segment FTS). Embedder-gated routing enables the four-arm hybrid only under a semantic embedder because graph expansion would otherwise perturb the measured static ranking — see [retrieval & search](./02-retrieval-search.md). Under a semantic (Ollama)
    embedder it is a real but bounded, self-healing recall gap on the hybrid arm
    only — the memory is fully searchable via FTS immediately and gains its
    vector at the next full rebuild.

So the honest statement of the contract is: **after a write, the memory is on
disk (durable) and FTS-searchable (indexed) immediately. Its graph edges and
vector reconcile at the next full rebuild.** A reconciling full rebuild after any
storm restores exact vault↔index correspondence — which is what the contract
stress test asserts as G4.

### Multi-process reader/writer coexistence — WAL (+ `busy_timeout`)

The index is opened in **WAL** (`journal_mode(WAL)` on both `roIndexDSN` and the
writer `rwIndexDSN`). This is what makes the contract hold across *processes*, not
just goroutines: in production ~18 long-lived `mora mcp serve` processes (one per
agent session) read the index concurrently. In the default rollback journal a
writer needs an EXCLUSIVE lock incompatible with every reader's SHARED lock, so a
rebuild/write must wait for **all** readers and — under that load — blows past
`busy_timeout` and surfaces `database is locked`. In WAL, readers read the last
committed snapshot and never block the writer (and the writer never blocks them);
a full rebuild builds the whole new index in the `-wal` file while readers keep
serving the old snapshot, then commits atomically (a `wal_checkpoint(TRUNCATE)`
folds it back and resets the `-wal`). WAL persists in the db header, so the first
open of either DSN converts a legacy `delete`-mode index in place.

`busy_timeout(15000)` still matters — WAL still serializes concurrent *writers*
(one writer at a time), and a reader can briefly contend during a checkpoint — so a
contended writer/reader waits out the short window instead of erroring, and
`openIndexRO` won't misread a transient `SQLITE_BUSY` as a stale schema and fire a
spurious rebuild. `humanizeIndexBusy` gives an actionable message only if a caller
genuinely outlasts 15 s. Guarded by `TestIndexIsWAL` / `TestIndexUpsertKeepsWAL`.

**Multi-process proof (Gate 2 / HEALTH-06).** The goroutine-only storms in
`concurrency_contract_test.go` / `index_busy_test.go` / `index_wal_test.go` are
necessary but not sufficient — #108's own lesson was *"test separate PROCESSES."*
`TestNoUserVisibleSQLITEBUSY` (`concurrency_multiproc_test.go`) re-execs the test
binary as 4 writers + 4 readers (CLI `search` + MCP `search_memory`) + 1 rebuild +
1 filesystem sync against one shared HOME and asserts: zero raw or humanized
`SQLITE_BUSY` in any process output. The index is never observed empty while clean;
and for every parseable write, at every observation the memory is in the index **or**
the index is dirty — never "clean and missing." Personal `index.db` only. Share
DSNs are Packet H / PR 5. Cost of mark-dirty: `BenchmarkIndexUpsertWithMarking1k`
beside `BenchmarkIndexUpsert1k` (flip-condition: >2× regression).

> modernc caveat (now load-bearing, not just intent): with `modernc.org/sqlite`,
> `mode=ro` on a non-`file:` DSN is parsed but **not enforced** — connections open
> read-write. That is *why* a "read-only" open can still create the `-wal`/`-shm`
> sidecars WAL needs, so there is no read-only-WAL breakage. The read-path contract
> remains WAL + `busy_timeout` + the convention that read paths never write. Do not
> rely on `mode=ro` for mutual exclusion.

## 7. What is deliberately NOT provided

- **No cross-host / multi-writer-machine coordination.** The lease and file
  atomicity are single-host. Two machines pointed at one shared vault over a
  network filesystem are out of contract.
- **No long-held locks.** There is no resident daemon and no global mutex. The
  sources lease is held for microseconds and never across an ingest/rebuild. The
  design is short-lived processes + files-are-truth (the daemon/watchdog
  direction is formally rejected — see the do-not-build ledger).
- **No transactional coupling between the vault and the index.** They are
  separate stores by design (I1). A crash between the vault write and the index
  upsert leaves the memory durable on disk and reconciled at the next rebuild,
  never lost.

## Verification

- `internal/mora/concurrency_multiproc_test.go` — **HEALTH-06** multi-*process*
  storm (`TestNoUserVisibleSQLITEBUSY`): re-exec'd writers/readers/rebuild/sync
  against one HOME. Zeros raw and humanized `SQLITE_BUSY`. Never "clean and
  missing."
- `internal/mora/concurrency_contract_test.go` — the in-process integration storm:
  N writers through the real `cmdWrite` and MCP `write_memory` paths, concurrent
  `search`/`read` readers, and concurrent full `rebuildIndex`, asserting G1–G4
  (every memory in vault AND index after reconciliation, zero surfaced
  `database is locked`, zero torn files via `parseMemory`). The heavy variant is
  `-short`-gated. A smaller always-on variant keeps the signal under `-short`.
  Run it under `-race`.
- Unit pins: `createexclusive_test.go` (G1/G2), `index_upsert_test.go` (G3/G4
  write path), `index_busy_test.go` (G3 read path), `mora_rebuild_atomic_test.go`
  (G4 serialized rebuild), `sources_lock_test.go` (§5 lease) +
  `TestSourcesRMWNoLostUpdateAcrossProcesses` (cross-process sources.json RMW),
  `lock_deadline_test.go` (§5 wait budgets: per-path constants, contention with
  one winner, give-up at the deadline with the unchanged error strings, bounded
  removal retry).

See also: [data model & storage](./01-data-model-and-storage.md) (memory file
anatomy, `atomicio.Write`, the vault-identity guard), [MCP server](./06-mcp-server.md)
(the write_memory/read/search tool surface), [index health](./20-index-health.md)
(Gate 2 pending-ops ledger), and [sync &
freshness](./11-sync-and-freshness.md) (honest-snapshot sync, the scheduled
jobs).
