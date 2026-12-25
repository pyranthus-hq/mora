# Native Mora Hone evaluation contract

Goal: implement the Mora-native equivalent of deterministic skill evaluation, preserving the Drona migration #18 workflow while making native operation independent of an installed Drona executable.

## Supported native CLI and exits

Required public surface (exact option names are part of this contract):

```sh
mora hone run demo --skills-repo <skills-repo> --evals-repo <evals-repo> \
  --baseline <immutable-commit> --candidate <immutable-commit> \
  --run-id <stable-id> --state-dir <isolated-state-dir> --json
mora hone show <stable-id> --state-dir <isolated-state-dir> --json
```

Exit contract mirrors Drona migration #18: `0` = complete candidate eligible for human review; `2` = evaluated candidate rejected; `3` = incomplete/ambiguous evidence requiring human review; `64` = fail-closed invalid refs/scope/dirty exam; `70` = runtime or artifact error. `READY_FOR_HUMAN_REVIEW` never means adopted. These codes are target API requirements, not yet verified on Mora main. A command-not-found/unknown-command exit is unsupported capability, not the expected failing-candidate result. Require structured JSON plus named PASS markers; an exit code alone is never enough.

## Acceptance contract

1. On a disposable HOME, reconstruct two distinct immutable commits in a local skills Git repository with exactly one changed owned file at `skills/active/demo/SKILL.md`. Baseline content is `baseline good`; candidate content is `candidate good focused`. Use the copied baseline eval fixture at `baseline/synthetic.json` and `baseline/check.py`; place the task in a committed `evals/suite/gate/` tree, with empty development and shadow partitions. Fixture schema: `task_id`, `skill_id`, `critical`, `prompt`, `command`, and typed `assertions`. The command invokes `python3 {exam}/check.py`; it reads `MORA_HONE_SKILL_PATH`, falling back to `DRONA_HONE_SKILL_PATH` for compatibility, and prints `status=pass|fail`. Python 3 is an explicit runtime prerequisite; fixture files are relative to this task directory. Keep the eval repository clean and pinned. For deterministic reconstruction use `RECONSTRUCT.sh` with the supplied files, fixed `main` branch, identity, and commit timestamps; compare immutable refs and normalize only run ID, timestamps, and product-name strings in human-readable reports. Keep exact structured results, task IDs, suite hash, commit/tree identities, exit codes, and artifact checksums unnormalized.
2. Run the native Mora command against explicit baseline and candidate refs, recording exact command, stdout, stderr, exit, commit IDs, tree IDs, binary version, and digest. Native execution must not shell out to or require separately installed Drona. The test may use the Drona baseline implementation only to reconstruct fixture conventions.
3. The passing candidate must produce a complete evaluation record with one baseline/candidate pair for the same gate task, zero failures/regressions/evidence errors, and a human-review-required outcome. It must never auto-adopt, apply, or overwrite the candidate skill.
4. Run `show` in a fresh process and require complete=true, identical run ID, immutable baseline/candidate/eval identities, and unchanged artifact checksums before/after readback.
5. Make a second candidate commit that changes only the owned skill file to include `bad`. Require exit exactly `2`, JSON `overall=REJECTED`, one paired task and a candidate critical failure; assert the stored skill bytes and refs were not changed by the run and no apply/adopt operation exists. Record exact stdout/stderr/JSON receipts.
6. Require fail-closed preflight for missing refs, non-descendant candidates, dirty eval trees, and out-of-scope file changes. Preserve legacy Drona IDs and project scope/history through the supported import path and one replay: stable IDs, no duplicates, preserved scope and evidence, and explicit pending/approval semantics. Do not silently claim compatibility from a read/log alone.
7. Run entirely in disposable HOME/config/data/state/temp roots; tests must assert all created state stays beneath those roots. Native isolation must use the platform-supported process boundary and fail closed when unavailable. Python 3 is required for this shared compatibility fixture. Do not touch production skills, installed apps, shared factory state, network services, or benchmarks.
8. Acceptance entrypoint: `./acceptance.sh <fresh-work-directory>` from this directory. It must emit `PASS_NATIVE_HONE_PASS_CASE`, `PASS_NATIVE_HONE_REJECT_CASE`, and `PASS_EMPTY_STUB_REJECTED` only after validating structured outcomes, exit codes, fresh-process readback, and unchanged skill bytes. A missing native command is reported as `FAIL_UNSUPPORTED`; an empty-success stub must fail. These marker names and expected failure distinctions are acceptance requirements. If implementation needs a different execution harness, retain the exact assertions and named checks in Go tests rather than weakening them.
9. Migration #18 scope distinction: this slice verifies native Hone run/show, deterministic paired evaluation, isolated artifact identity, fail-closed basic refs/scope/dirty exam, and no auto-adoption. Separate required migration slices remain: legacy command-spelling inventory/mapping for `brief`, `wound`, `recovery`, `review`, `hone`; end-to-end old/new spelling parity; unchanged pre-existing agent instructions; legacy Drona feedback ID/scope/history import and replay; staged remote redirect with rollback. Native operation must not invoke or require installed Drona; existing Drona commands and records remain unmodified and continue working.

## Baseline fixture references

`baseline/` holds historical first-evaluation Drona stdout/status and show stdout/status, plus the synthetic checker and gate task manifest. These historical files contain non-deterministic old refs; compare them as shape evidence only. For repeatable identities, use `./RECONSTRUCT.sh <fresh-dir>` and compare only to that reconstruction's generated baseline/candidate/eval IDs, never to `baseline/*.sha`; normalize only run IDs, timestamps, and prose product labels. Source-of-truth code used to construct them was Drona `lib/drona_hone.py`, `test/test_hone_runner.py`, `test/test_hone_preflight.py`, and `test/test_hone_suite.py`. Drona migration reference: `AKarode/drona#18`.

## Runnable artifact entrypoints and validation

`./RECONSTRUCT.sh <fresh-output-dir>` deterministically creates the two skill commits and clean committed eval repo from the files in `baseline/`; no private machine path is embedded. `./acceptance.sh <fresh-work-dir>` is the native contract runner. With the actual current-main binary (`MORA_BIN=verification/mora`), it exits 20 and prints `FAIL_UNSUPPORTED: Mora has no native hone command`, distinguishing missing capability from expected candidate rejection. A synthetic protocol adapter is provided only as a checker control: `HONE_CONTRACT_CONTROL=synthetic MORA_BIN=verification/control/mora-control ./acceptance.sh <fresh-work-dir>` must exit 0 and emit all three `PASS_*` markers. The adapter is not implementation evidence; current main is still a failing baseline.

Portable fixture prerequisites: POSIX `sh`, Git, Python 3, `mora` executable with native Hone interface for product acceptance. Factory sets offline Go build environment; scripts resolve paths relative to themselves. Drona's current baseline run itself is macOS-only due to `/usr/bin/sandbox-exec`; native implementation must use an available supported isolation boundary and fail closed if none exists.

## Required native Go test mapping before factory acceptance

These are **proposed implementation-worker tests**, not tests currently present. Put them in `internal/mora` alongside the CLI/project tests (or a dedicated `internal/mora/hone_test.go`). Each must run with synthetic HOME/config/data/state and a committed temporary fixture. The factory gate must run the exact names and fail on skips, missing names, or zero tests; proposed discoverable command:

```sh
CGO_ENABLED=0 go test ./internal/mora -run '^(TestHoneRunPassAndShowIdentity|TestHoneShowArtifactChecksumsStable|TestHoneExitContract|TestHoneWorksWithoutDrona|TestHoneContainmentAndIsolation|TestHoneImportReplayPreservesHistory|TestHoneNeverAdopts)$' -count=1 -v
```

The gate must inspect verbose output and require one `--- PASS: <exact-name>` line for each of the seven names, reject `--- SKIP:` for any of them, reject `no tests to run`, and require package `ok`; nonzero command status fails the gate.

| Requirement | Exact proposed test | Fixture and required assertions |
|---|---|---|
| Task/ref/tree/suite identity | `TestHoneRunPassAndShowIdentity` | `RECONSTRUCT.sh` fixture; result and manifest carry exact run ID, task ID, immutable baseline/candidate commits and trees, eval commit/tree and suite hash; run and fresh-process show agree. |
| Artifact checksum stability across show | `TestHoneShowArtifactChecksumsStable` | Snapshot all run artifact relative paths and SHA-256 before and after fresh-process show; require identical sets and hashes; show must be read-only. |
| Exit 0/2/3/64/70 contract | `TestHoneExitContract` | Passing, failing, ambiguous-evidence, invalid-ref/dirty/out-of-scope, and injected runtime/artifact-error cases; assert exact code and structured outcome/error for each. |
| Drona independence | `TestHoneWorksWithoutDrona` | Minimal PATH containing Mora and fixture prerequisites but no `drona`; execute native run/show, assert success and no Drona child/process invocation. |
| Containment and isolation | `TestHoneContainmentAndIsolation` | Synthetic HOME, XDG config/data/state, temp and workspace roots; record filesystem writes and child environment; assert all writes stay beneath approved roots, no egress, and fail closed when the supported host isolation boundary is unavailable. |
| Legacy import/replay | `TestHoneImportReplayPreservesHistory` | Synthetic Drona packet with legacy IDs, project scope, report/recovery evidence and timestamps; import twice; assert stable ID mapping, no duplicates, preserved history/scope/evidence and explicit pending/approval state. |
| No adoption | `TestHoneNeverAdopts` | Passing and rejected runs; assert no apply/adopt API or implicit write, source skill bytes and refs unchanged, and only a human approval path can adopt. |

These names and checks are acceptance requirements for the implementation worker; they do not claim existing coverage. The current shell adapter validates only its explicitly documented markers. Separate Drona #18 spelling parity, existing instruction compatibility, and staged remote redirect/rollback remain outside this slice.
