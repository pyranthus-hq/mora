#!/usr/bin/env python3
"""Run one shard of a Go package's tests on every core, and prove coverage.

`go test` runs the tests of ONE package serially in ONE process unless a test
calls t.Parallel(). internal/mora has ~2,300 tests and almost none can be
parallel (t.Setenv / t.Chdir forbid it), so a 4-core runner spent ~6 minutes
on one core. This script compiles the test binary once and runs it as N
worker PROCESSES, one per core, each on a disjoint slice of the top-level
tests. Process isolation keeps every test exactly
as hermetic as it is under `go test` (one process, serial), just not alone on
the machine.

Partitioning is deterministic so every CI shard computes the SAME full plan
and can prove it locally, with no aggregation job:

  * the test list comes from the compiled binary (`-test.list`), not a regex;
  * weights come from a COMMITTED timings file (so the plan is a function of
    the checked-out commit and every shard agrees on it), else 1s each; a
    test missing from the timings gets the median weight. Main's full runs
    record fresh per-test times (--record, uploaded as an artifact) and
    scripts/ci/refresh-test-timings.sh rewrites the committed file from them;
  * tests are dealt longest-first onto the lightest bin (LPT), ties broken
    by name.

Before running, the script asserts the plan assigns every listed test to
exactly one shard. After running, it asserts every test assigned to THIS
shard reported a terminal result (pass/fail/skip) — a worker that panics or
times out mid-slice cannot silently drop the rest of its slice. Then it
writes this shard's per-test durations for main to record.

Nothing is retried. A failing test fails the shard and its output is printed.

Usage (from the repo root):

  python3 scripts/ci/gotest_shard.py --pkg ./internal/mora --shard 0 --shards 4 \
      --build-flag=-race --seed scripts/ci/test-timings/linux-race.tsv \
      --record out.tsv
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import signal
import statistics
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

DEFAULT_WEIGHT = 1.0
# An exclusive test occupies the whole machine, so it costs a shard this many
# worker-seconds per second. A constant, not os.cpu_count(): the cross-shard plan
# must not depend on the machine that computes it.
EXCLUSIVE_FACTOR = 4


def log(msg: str) -> None:
    print(msg, flush=True)


def run(cmd: list[str], **kw) -> subprocess.CompletedProcess:
    return subprocess.run(cmd, check=True, text=True, **kw)


def load_timings(paths: list[Path]) -> dict[str, float]:
    out: dict[str, float] = {}
    for p in paths:
        for line in p.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            name, _, secs = line.partition("\t")
            try:
                out[name] = float(secs)
            except ValueError:
                raise SystemExit(f"bad timings line in {p}: {line!r}")
    return out


def lpt(names: list[str], weight: dict[str, float], bins: int) -> list[list[str]]:
    """Longest-processing-time-first onto the lightest bin. Deterministic."""
    order = sorted(names, key=lambda n: (-weight[n], n))
    loads = [0.0] * bins
    out: list[list[str]] = [[] for _ in range(bins)]
    for n in order:
        i = min(range(bins), key=lambda b: (loads[b], b))
        out[i].append(n)
        loads[i] += weight[n]
    return [sorted(b) for b in out]


def go_duration_seconds(s: str) -> float:
    """Seconds in a Go duration such as 20m, 1h30m or 90s; 0 means no limit."""
    if s.strip() in ("0", ""):
        return 0.0
    parts = re.findall(r"(\d+(?:\.\d+)?)(h|ms|m|s)", s)
    if not parts or "".join(n + u for n, u in parts) != s.strip():
        raise SystemExit(f"--timeout {s!r} is not a Go duration such as 20m")
    scale = {"h": 3600, "m": 60, "s": 1, "ms": 0.001}
    return sum(float(n) * scale[u] for n, u in parts)


# What this script started, so an interrupt or an error can clean it up.
LIVE: set[subprocess.Popen] = set()
WORKDIRS: list[Path] = []


def kill_tree(proc: subprocess.Popen) -> None:
    """Stop one worker: test2json and the test binary it started, nothing else."""
    if os.name == "nt":
        subprocess.run(["taskkill", "/F", "/T", "/PID", str(proc.pid)],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    else:
        try:
            os.killpg(proc.pid, signal.SIGKILL)  # the worker's own process group
        except ProcessLookupError:
            pass


class Worker(threading.Thread):
    def __init__(self, idx, binary, pkg_dir, names, timeout, extra, env, limit_s=0.0):
        super().__init__(daemon=True)
        self.idx, self.binary, self.pkg_dir = idx, binary, pkg_dir
        self.names, self.timeout, self.extra, self.env = names, timeout, extra, env
        # The outer limit. -test.timeout only starts once the tests start, so a
        # binary that hangs in init() would otherwise hold the job until the CI
        # job limit. 0 = no outer limit.
        self.limit_s = limit_s
        self.timed_out = False
        self.results: dict[str, str] = {}  # top-level test -> pass|fail|skip
        self.elapsed: dict[str, float] = {}
        self.output: dict[str, list[str]] = {}
        self.stray: list[str] = []  # output not attributed to a test
        self.rc = None
        self.wall = 0.0

    def run(self):
        pattern = "^(" + "|".join(self.names) + ")$"
        cmd = ["go", "tool", "test2json", "-t", str(self.binary),
               "-test.v=test2json", "-test.run", pattern,
               "-test.timeout", self.timeout, *self.extra]
        start = time.monotonic()
        # Each worker gets its own process group, so the outer limit can stop
        # this worker's whole tree (go -> test2json -> test binary) and no other.
        group = ({"creationflags": subprocess.CREATE_NEW_PROCESS_GROUP} if os.name == "nt"
                 else {"start_new_session": True})
        proc = subprocess.Popen(cmd, cwd=self.pkg_dir, env=self.env, text=True,
                                encoding="utf-8", errors="replace",
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, **group)
        LIVE.add(proc)

        def expire():
            self.timed_out = True
            kill_tree(proc)

        watchdog = threading.Timer(self.limit_s, expire) if self.limit_s > 0 else None
        if watchdog:
            watchdog.daemon = True
            watchdog.start()
        for line in proc.stdout:
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                self.stray.append(line)
                continue
            test = ev.get("Test")
            action = ev.get("Action")
            if not test:
                if action == "output":
                    self.stray.append(ev.get("Output", ""))
                continue
            top = test.split("/", 1)[0]
            if action == "output":
                self.output.setdefault(top, []).append(ev.get("Output", ""))
            elif action in ("pass", "fail", "skip") and "/" not in test:
                self.results[test] = action
                self.elapsed[test] = float(ev.get("Elapsed", 0.0))
        self.rc = proc.wait()
        LIVE.discard(proc)
        if watchdog:
            watchdog.cancel()
        self.wall = time.monotonic() - start


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--pkg", required=True, help="package path, e.g. ./internal/mora")
    ap.add_argument("--shard", type=int, required=True)
    ap.add_argument("--shards", type=int, required=True)
    ap.add_argument("--workers", type=int, default=0, help="0 = one per core")
    ap.add_argument("--build-flag", action="append", default=[],
                    help="flag for `go test -c`, e.g. --build-flag=-race")
    ap.add_argument("--test-flag", action="append", default=[],
                    help="extra flag for the test binary, e.g. --test-flag=-test.shuffle=on")
    ap.add_argument("--timeout", default="20m")
    ap.add_argument("--grace", default="90s",
                    help="outer limit per worker = --timeout + this; stops a worker "
                         "whose binary hangs before -test.timeout starts")
    ap.add_argument("--seed", action="append", default=[],
                    help="committed timings TSV; the first that exists is used")
    ap.add_argument("--record", help="write this shard's per-test durations here")
    ap.add_argument("--exclusive", default="",
                    help="regex (full match) of tests that run alone on the machine, "
                         "one at a time, after the parallel phase")
    ap.add_argument("--plan-only", action="store_true",
                    help="print and verify the plan, run nothing")
    a = ap.parse_args()
    if not 0 <= a.shard < a.shards:
        raise SystemExit(f"--shard {a.shard} out of range for --shards {a.shards}")

    workers = a.workers or os.cpu_count() or 1
    timeout_s = go_duration_seconds(a.timeout)
    limit_s = timeout_s + go_duration_seconds(a.grace) if timeout_s else 0.0
    pkg_dir = Path(a.pkg).resolve()
    work = Path(tempfile.mkdtemp(prefix="gotest-shard-"))
    WORKDIRS.append(work)
    exe = ".exe" if os.name == "nt" else ""
    binary = work / f"pkg.test{exe}"

    t0 = time.monotonic()
    run(["go", "test", "-c", "-vet=off", *a.build_flag, "-o", str(binary), a.pkg])
    build_s = time.monotonic() - t0

    grace_s = go_duration_seconds(a.grace)
    try:
        listed = run([str(binary), "-test.list", "."], cwd=pkg_dir,
                     capture_output=True, timeout=grace_s or None).stdout.split()
    except subprocess.TimeoutExpired:
        log(f"::error::the test binary did not list its tests within {a.grace} "
            f"(--grace); it may hang before the tests start")
        return 1
    # `go test` runs Test*, Example* and Fuzz* seed corpora; never benchmarks.
    names = sorted(n for n in listed if not n.startswith("Benchmark"))
    if not names:
        raise SystemExit(f"no tests listed in {a.pkg}")

    source = "uniform"
    timings: dict[str, float] = {}
    seed = next((Path(p) for p in a.seed if Path(p).is_file()), None)
    if seed:
        timings, source = load_timings([seed]), str(seed)
    known = [timings[n] for n in names if n in timings]
    fallback = statistics.median(known) if known else DEFAULT_WEIGHT
    weight = {n: max(timings.get(n, fallback), 0.001) for n in names}
    unknown = sum(1 for n in names if n not in timings)

    exclusive_re = re.compile(a.exclusive) if a.exclusive else None
    exclusive = {n for n in names if exclusive_re and exclusive_re.fullmatch(n)}
    if exclusive_re and not exclusive:
        raise SystemExit(f"::error::--exclusive {a.exclusive!r} matches no listed test")
    plan_weight = {n: weight[n] * (EXCLUSIVE_FACTOR if n in exclusive else 1) for n in names}
    plan = lpt(names, plan_weight, a.shards)
    # Proof 1: the plan is a partition of the listed tests.
    flat = [n for s in plan for n in s]
    if sorted(flat) != names or len(set(flat)) != len(flat):
        raise SystemExit("::error::shard plan is not an exact partition of the listed tests")
    fp = hashlib.sha256("\n".join(f"{i}\t{n}" for i, s in enumerate(plan) for n in s)
                        .encode()).hexdigest()[:16]
    log(f"package {a.pkg}: {len(names)} tests, weights from {source} "
        f"({unknown} without a recorded time, weighted {fallback:.2f}s)")
    log(f"plan {fp}: " + ", ".join(
        f"shard {i}={len(s)} tests/{sum(plan_weight[n] for n in s):.0f}s" for i, s in enumerate(plan)))
    mine = plan[a.shard]
    parallel = [n for n in mine if n not in exclusive]
    alone = [n for n in mine if n in exclusive]
    slices = [s for s in lpt(parallel, weight, min(workers, len(parallel) or 1)) if s]
    log(f"shard {a.shard}: {len(parallel)} tests on {len(slices)} worker processes, "
        f"then {len(alone)} alone ({' '.join(alone) or 'none'}); "
        f"test binary built in {build_s:.1f}s")
    if a.plan_only:
        return 0

    # A coverage build: give each worker the GOCOVERDIR `go test -cover` would,
    # so re-exec'd child test binaries do not warn about it on stderr.
    cover = any(f.startswith(("-cover", "-coverpkg")) for f in a.build_flag)
    base_env = dict(os.environ)
    threads = []
    covdirs = []
    # The exclusive slice is the last worker; it starts after the others finish.
    for i, s in enumerate(slices + ([alone] if alone else [])):
        # Same environment `go test` gives the binary. TMPDIR is deliberately
        # NOT moved: t.TempDir() names are already unique per process, and some
        # tests' payloads embed the temp path (MCP budget ceilings count bytes),
        # so a longer TMPDIR would change what they measure.
        env = dict(base_env)
        extra = list(a.test_flag)
        if cover:
            cov = work / f"cover{i}"
            cov.mkdir()
            covdirs.append(str(cov))
            env["GOCOVERDIR"] = str(cov)
            extra.append(f"-test.gocoverdir={cov}")
        threads.append(Worker(i, binary, pkg_dir, s, a.timeout, extra, env, limit_s))
    t1 = time.monotonic()
    par = threads[:len(slices)]
    for w in par:
        w.start()
    for w in par:
        w.join()
    for w in threads[len(slices):]:
        # Contention tests whose contract is "a fixed busy_timeout absorbs every
        # collision" assume a machine of their own, as they had under `go test`.
        w.start()
        w.join()
    run_s = time.monotonic() - t1

    failed: list[str] = []
    missing: list[str] = []
    bad_exit: list[Worker] = []
    elapsed: dict[str, float] = {}
    for w in threads:
        elapsed.update(w.elapsed)
        for n in w.names:
            r = w.results.get(n)
            if r is None:
                missing.append(n)
            elif r == "fail":
                failed.append(n)
                log(f"\n--- FAIL: {n} (worker {w.idx})")
                sys.stdout.write("".join(w.output.get(n, [])))
        if w.rc != 0 and not any(w.results.get(n) == "fail" for n in w.names):
            bad_exit.append(w)
    timed_out = [w for w in threads if w.timed_out]
    for w in timed_out:
        log(f"\n::error::worker {w.idx} was still running {limit_s:.0f}s after it started "
            f"(--timeout {a.timeout} + --grace {a.grace}); its test binary never finished, "
            f"for example a hang before the tests start. Stopped that worker only.")
        unfinished = [n for n in w.names if n not in w.results]
        log(f"worker {w.idx} left {len(unfinished)} test(s) unfinished: {' '.join(unfinished[:50])}")
        sys.stdout.write("".join(w.stray[-200:]))
    for w in bad_exit:
        # Exit status without a failing test: panic, timeout, or a race report
        # after the last test. Show what the process said outside any test.
        log(f"\n::error::worker {w.idx} exited {w.rc} without a failing test; its output:")
        sys.stdout.write("".join(w.stray[-200:]))
        last = [n for n in w.names if n in w.output and n not in w.results]
        for n in last:
            log(f"\n--- INCOMPLETE: {n}")
            sys.stdout.write("".join(w.output[n][-200:]))

    for w in threads:
        log(f"worker {w.idx}: {len(w.names)} tests, exit {w.rc}, {w.wall:.1f}s")
    slow = sorted(elapsed.items(), key=lambda kv: -kv[1])[:5]
    unrecorded = sorted(((elapsed[n], n) for n in mine if n not in timings and n in elapsed),
                        reverse=True)[:10]
    if unrecorded:
        # Tests the committed timings lack get the median weight; print what they
        # really took so the timings file can be corrected.
        log("slowest without a recorded time: "
            + ", ".join(f"{n} {t:.1f}s" for t, n in unrecorded))
    log("slowest: " + ", ".join(f"{n} {s:.1f}s" for n, s in slow))
    log(f"shard {a.shard}: build {build_s:.1f}s, run {run_s:.1f}s, "
        f"{len(failed)} failed, {len(missing)} without a result")

    if covdirs:
        pct = subprocess.run(["go", "tool", "covdata", "percent", "-i=" + ",".join(covdirs)],
                             text=True, capture_output=True)
        log("coverage (this shard, merged across workers): "
            + (pct.stdout.strip() or pct.stderr.strip()))

    if a.record:
        Path(a.record).parent.mkdir(parents=True, exist_ok=True)
        with open(a.record, "w", encoding="utf-8") as f:
            for n in sorted(elapsed):
                f.write(f"{n}\t{elapsed[n]:.3f}\n")

    rc = 0
    if failed:
        log(f"::error::{len(failed)} test(s) failed: {' '.join(failed)}")
        rc = 1
    if missing:
        # Proof 2: every test assigned to this shard reported a result.
        log(f"::error::{len(missing)} assigned test(s) never reported a result: "
            f"{' '.join(missing[:50])}")
        rc = 1
    if bad_exit or timed_out:
        rc = 1
    if rc == 0:
        log(f"ok  {a.pkg} shard {a.shard}/{a.shards}: {len(mine)} tests")
    return rc


def _interrupted(signum, frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    # A cancelled CI job sends SIGINT or SIGTERM. Either way, stop only the
    # workers this script started and remove its temp folder.
    signal.signal(signal.SIGTERM, _interrupted)
    signal.signal(signal.SIGINT, _interrupted)  # also when started with SIGINT ignored
    try:
        code = main()
    except KeyboardInterrupt:
        log("::error::interrupted; stopped this script's own workers")
        code = 130
    finally:
        for p in list(LIVE):
            kill_tree(p)
        for d in WORKDIRS:
            shutil.rmtree(d, ignore_errors=True)
    sys.exit(code)
