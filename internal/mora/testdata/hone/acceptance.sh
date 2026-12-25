#!/bin/sh
# Native Mora Hone acceptance contract runner. Requires sh, git, python3, mora.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
MORA=${MORA_BIN:-mora}
WORK=${1:?usage: acceptance.sh WORK_DIRECTORY}
mkdir -p "$WORK"
WORK=$(CDPATH= cd -- "$WORK" && pwd)
export HOME="$WORK/home" TMPDIR="$WORK/tmp" XDG_CONFIG_HOME="$WORK/config" XDG_DATA_HOME="$WORK/data" XDG_STATE_HOME="$WORK/state-home"
mkdir -p "$HOME" "$TMPDIR" "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME"
command -v "$MORA" >/dev/null 2>&1 || { echo 'FAIL: MORA_BIN unavailable' >&2; exit 1; }
# Missing command must be diagnosed as unsupported, not mistaken for a valid red.
if [ "${HONE_CONTRACT_CONTROL:-}" != synthetic ]; then
  set +e
  "$MORA" hone --help > "$WORK/native-help.stdout" 2> "$WORK/native-help.stderr"
  rc=$?
  set -e
  if [ "$rc" -ne 0 ]; then
    if grep -qi 'unknown command.*hone' "$WORK/native-help.stderr"; then
      echo 'FAIL_UNSUPPORTED: Mora has no native hone command' >&2
      exit 20
    fi
    echo "FAIL_HELP_EXIT: $rc" >&2; exit 21
  fi
fi
# Reconstruct known Drona-compatible passing control with no hard-coded host paths.
"$ROOT/RECONSTRUCT.sh" "$WORK/pass"
mkdir -m 700 "$WORK/pass/out" "$WORK/pass/state"
BASE=$(cat "$WORK/pass/baseline.sha") CAND=$(cat "$WORK/pass/candidate.sha")
BEFORE=$(shasum -a 256 "$WORK/pass/skills/skills/active/demo/SKILL.md" | awk '{print $1}')
set +e
"$MORA" hone run demo --harnesses codex --skills-repo "$WORK/pass/skills" --evals-repo "$WORK/pass/evals" --baseline "$BASE" --candidate "$CAND" --run-id pass-run --state-dir "$WORK/pass/state" --json > "$WORK/pass/run.stdout" 2> "$WORK/pass/run.stderr"
rc=$?
set -e
python3 - "$WORK/pass/run.stdout" "$rc" <<'PY'
import json,sys
p,rc=sys.argv[1],int(sys.argv[2]); assert rc==0, f'pass run exit {rc}'
x=json.load(open(p)); assert x.get('overall')=='READY_FOR_HUMAN_REVIEW',x
h=x['harnesses']; assert sum(v.get('paired_tasks',0) for v in h.values())==1,x
assert all(v.get(k,0)==0 for v in h.values() for k in ('candidate_failures','regressions','evidence_errors')),x
assert x.get('run_id')=='pass-run',x
PY
"$MORA" hone show pass-run --state-dir "$WORK/pass/state" --json > "$WORK/pass/show.stdout" 2> "$WORK/pass/show.stderr"
python3 - "$WORK/pass/show.stdout" "$BASE" "$CAND" <<'PY'
import json,sys
x=json.load(open(sys.argv[1])); assert x.get('complete') is True,x
assert x['run_id']=='pass-run' and x['manifest']['run_id']=='pass-run',x
assert x['manifest']['baseline_sha']==sys.argv[2] and x['manifest']['candidate_sha']==sys.argv[3],x
PY
AFTER=$(shasum -a 256 "$WORK/pass/skills/skills/active/demo/SKILL.md" | awk '{print $1}')
[ "$BEFORE" = "$AFTER" ] || { echo 'FAIL: run changed candidate bytes' >&2; exit 22; }
echo PASS_NATIVE_HONE_PASS_CASE
# Negative skill control is a distinct candidate commit, with only its owned file changed.
BADROOT="$WORK/fail"; cp -R "$WORK/pass" "$BADROOT"; rm -rf "$BADROOT/state" "$BADROOT/out"; mkdir -m 700 "$BADROOT/state" "$BADROOT/out"
printf 'candidate bad\n' > "$BADROOT/skills/skills/active/demo/SKILL.md"
GIT_AUTHOR_DATE='2026-01-01T00:02:00Z' GIT_COMMITTER_DATE='2026-01-01T00:02:00Z' git -C "$BADROOT/skills" add -A
GIT_AUTHOR_DATE='2026-01-01T00:02:00Z' GIT_COMMITTER_DATE='2026-01-01T00:02:00Z' git -C "$BADROOT/skills" -c user.name='Hone Fixture' -c user.email=hone-fixture@example.invalid commit -q -m failing-candidate
BAD=$(git -C "$BADROOT/skills" rev-parse HEAD)
set +e
"$MORA" hone run demo --harnesses codex --skills-repo "$BADROOT/skills" --evals-repo "$BADROOT/evals" --baseline "$BASE" --candidate "$BAD" --run-id fail-run --state-dir "$BADROOT/state" --json > "$BADROOT/run.stdout" 2> "$BADROOT/run.stderr"
rc=$?
set -e
python3 - "$BADROOT/run.stdout" "$rc" <<'PY'
import json,sys
x=json.load(open(sys.argv[1])); rc=int(sys.argv[2]); assert rc==2 and x.get('overall')=='REJECTED',(rc,x)
assert any(v.get('critical_failures') for v in x['harnesses'].values()),x
PY
[ "$(cat "$BADROOT/skills/skills/active/demo/SKILL.md")" = 'candidate bad' ] || { echo 'FAIL: rejected run changed skill' >&2; exit 23; }
echo PASS_NATIVE_HONE_REJECT_CASE
# Unsupported/missing interface must reject; an empty success stub must not masquerade as evaluation.
if :; then
  STUB="$WORK/empty-mora"; cat > "$STUB" <<'EOF'
#!/bin/sh
if [ "${1:-}" = hone ]; then exit 0; fi
exit 1
EOF
  chmod +x "$STUB"
  set +e
  MORA_BIN="$STUB" "$ROOT/acceptance.sh" "$WORK/stub-case" > "$WORK/stub.stdout" 2> "$WORK/stub.stderr"
  stubrc=$?
  set -e
  [ "$stubrc" -ne 0 ] || { echo 'FAIL: empty stub accepted' >&2; exit 24; }
fi
echo PASS_EMPTY_STUB_REJECTED
