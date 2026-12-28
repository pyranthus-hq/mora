#!/usr/bin/env bash
# Fails unless the CI test matrix is exactly "0".."SHARDS-1" in order, then
# "rest". Every matrix job runs it with its own SHARD, JOB_INDEX (strategy.job-index)
# and JOB_TOTAL (strategy.job-total), so together they prove that every shard of
# internal/mora runs exactly once.
set -euo pipefail
: "${SHARD:?}" "${SHARDS:?}" "${JOB_INDEX:?}" "${JOB_TOTAL:?}"
fail() { echo "::error::test matrix does not cover shards 0..$((SHARDS - 1)) plus rest: $*"; exit 1; }
[ "$JOB_TOTAL" -eq "$((SHARDS + 1))" ] || fail "$JOB_TOTAL matrix jobs, want $((SHARDS + 1))"
if [ "$SHARD" = rest ]; then
  [ "$JOB_INDEX" -eq "$SHARDS" ] || fail "rest is matrix job $JOB_INDEX, want the last ($SHARDS)"
else
  [ "$SHARD" = "$JOB_INDEX" ] || fail "shard '$SHARD' is matrix job $JOB_INDEX"
fi
echo "matrix ok: shard $SHARD is job $JOB_INDEX of $JOB_TOTAL (SHARDS=$SHARDS)"
