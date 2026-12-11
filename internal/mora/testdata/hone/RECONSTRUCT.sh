#!/bin/sh
# Reconstruct the portable Hone skill/eval fixture from files beside this script.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
OUT=${1:?usage: RECONSTRUCT.sh OUTPUT_DIRECTORY}
mkdir -p "$OUT/skills/skills/active/demo" "$OUT/evals/evals/suite/gate" "$OUT/evals/evals/suite/development" "$OUT/evals/evals/suite/shadow"
printf 'baseline good\n' > "$OUT/skills/skills/active/demo/SKILL.md"
cp "$ROOT/baseline/check.py" "$OUT/evals/check.py"
cp "$ROOT/baseline/synthetic.json" "$OUT/evals/evals/suite/gate/synthetic.json"
for repo in skills evals; do
  git -C "$OUT/$repo" init -q -b main
  git -C "$OUT/$repo" config user.name 'Hone Fixture'
  git -C "$OUT/$repo" config user.email 'hone-fixture@example.invalid'
  git -C "$OUT/$repo" config core.autocrlf false
done
export GIT_AUTHOR_NAME='Hone Fixture' GIT_COMMITTER_NAME='Hone Fixture'
export GIT_AUTHOR_EMAIL='hone-fixture@example.invalid' GIT_COMMITTER_EMAIL='hone-fixture@example.invalid'
export GIT_AUTHOR_DATE='2026-01-01T00:00:00Z' GIT_COMMITTER_DATE='2026-01-01T00:00:00Z'
git -C "$OUT/skills" add -A
git -C "$OUT/skills" commit -q -m baseline
git -C "$OUT/skills" rev-parse HEAD > "$OUT/baseline.sha"
printf 'candidate good focused\n' > "$OUT/skills/skills/active/demo/SKILL.md"
export GIT_AUTHOR_DATE='2026-01-01T00:01:00Z' GIT_COMMITTER_DATE='2026-01-01T00:01:00Z'
git -C "$OUT/skills" add -A
git -C "$OUT/skills" commit -q -m candidate
git -C "$OUT/skills" rev-parse HEAD > "$OUT/candidate.sha"
export GIT_AUTHOR_DATE='2026-01-01T00:00:00Z' GIT_COMMITTER_DATE='2026-01-01T00:00:00Z'
git -C "$OUT/evals" add -A
git -C "$OUT/evals" commit -q -m exam
git -C "$OUT/evals" rev-parse HEAD > "$OUT/evals.sha"
