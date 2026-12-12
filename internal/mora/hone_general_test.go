//go:build !windows

package mora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type generalHoneFixture struct {
	t                                           *testing.T
	root, skills, evals, base, candidate, skill string
}

func generalGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Hone Test", "GIT_AUTHOR_EMAIL=hone@example.invalid", "GIT_COMMITTER_NAME=Hone Test", "GIT_COMMITTER_EMAIL=hone@example.invalid")
	data, e := c.CombinedOutput()
	if e != nil {
		t.Fatalf("git %v: %v %s", args, e, data)
	}
	return strings.TrimSpace(string(data))
}
func generalCommit(t *testing.T, dir string) string {
	generalGit(t, dir, "add", "-A")
	generalGit(t, dir, "commit", "--allow-empty", "-qm", "fixture")
	return generalGit(t, dir, "rev-parse", "HEAD")
}
func newGeneralHone(t *testing.T, skill string) *generalHoneFixture {
	t.Helper()
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	f := &generalHoneFixture{t: t, root: root, skills: filepath.Join(root, "skills"), evals: filepath.Join(root, "evals"), skill: skill}
	for _, repo := range []string{f.skills, f.evals} {
		if e := os.Mkdir(repo, 0700); e != nil {
			t.Fatal(e)
		}
		generalGit(t, repo, "init", "-q")
	}
	honeMustWrite(t, filepath.Join(f.skills, "skills/active", skill, "SKILL.md"), "baseline good")
	f.base = generalCommit(t, f.skills)
	honeMustWrite(t, filepath.Join(f.skills, "skills/active", skill, "SKILL.md"), "candidate good")
	f.candidate = generalCommit(t, f.skills)
	f.task("gate", "main", `import pathlib,sys; text=(pathlib.Path(sys.argv[1])/'SKILL.md').read_text(); print(text); sys.exit(0 if 'good' in text else 1)`, false)
	f.task("shadow", "shadow", `print('shadow')`, false)
	f.task("development", "dev", `raise Exception('development must not run')`, true)
	generalCommit(t, f.evals)
	return f
}
func (f *generalHoneFixture) task(part, id, script string, critical bool) {
	f.t.Helper()
	value := map[string]any{"task_id": id, "skill_id": f.skill, "prompt": part + " " + id, "critical": critical, "command": []string{"python3", "-I", "-c", script, "{skill}", "{exam}", "{fixture}", "{home}", "{arm}", "{harness}", "{prompt}"}}
	data, e := json.Marshal(value)
	if e != nil {
		f.t.Fatal(e)
	}
	honeMustWrite(f.t, filepath.Join(f.evals, "evals/suite", part, id+".json"), string(data))
}
func (f *generalHoneFixture) args(id string, extra ...string) []string {
	return append([]string{"run", f.skill, "--skills-repo", f.skills, "--evals-repo", f.evals, "--baseline", f.base, "--candidate", f.candidate, "--state-dir", filepath.Join(f.root, "state"), "--run-id", id, "--json"}, extra...)
}
func generalCall(t *testing.T, want int, args ...string) []byte {
	t.Helper()
	var out, stderr bytes.Buffer
	e := cmdHone(context.Background(), args, &out, &stderr)
	code := 0
	if e != nil {
		var exit exitCodeError
		if !errors.As(e, &exit) {
			t.Fatal(e)
		}
		code = exit.code
	}
	if code != want {
		t.Fatalf("code %d want %d: %s %s", code, want, &out, &stderr)
	}
	return out.Bytes()
}
func (f *generalHoneFixture) run(id string, want int, extra ...string) honeRecord {
	f.t.Helper()
	var r honeRecord
	if e := json.Unmarshal(generalCall(f.t, want, f.args(id, extra...)...), &r); e != nil {
		f.t.Fatal(e)
	}
	return r
}

// AC-001.1 AC-001.2 AC-001.6 AC-001.7 AC-003.1 AC-003.2
func TestGeneralHoneSkillsAndHarnesses(t *testing.T) {
	for _, skill := range []string{"brief", "release-notes", "demo", "ordinary-739"} {
		t.Run(skill, func(t *testing.T) {
			f := newGeneralHone(t, skill)
			for i, labels := range []string{"omitted", "", "codex"} {
				extra := []string{}
				want := []string{"claude", "codex"}
				if labels != "omitted" {
					extra = []string{"--harnesses", labels}
				}
				if labels == "codex" {
					want = []string{"codex"}
				}
				r := f.run(fmt.Sprint(i), 0, extra...)
				if r.Skill != skill || r.Adopted || r.Overall != "READY_FOR_HUMAN_REVIEW" || len(r.Harnesses) != len(want) {
					t.Fatalf("%+v", r)
				}
				for _, h := range want {
					if r.Harnesses[h].Paired != 2 || r.Harnesses[h].Verdict != r.Overall {
						t.Fatalf("%+v", r.Harnesses)
					}
				}
			}
			generalCall(t, 64, "adopt", "anything", "--state-dir", f.root)
			generalCall(t, 64, "apply", "anything", "--state-dir", f.root)
		})
	}
}

// AC-001.3 AC-001.4 AC-001.5
func TestGeneralHoneInputBounds(t *testing.T) {
	f := newGeneralHone(t, "bounds")
	for _, n := range []string{"0", "901"} {
		generalCall(t, 64, f.args("invalid", "--timeout", n)...)
	}
	for _, skill := range []string{"../escape", "a/b", ".."} {
		a := f.args("unsafe")
		a[1] = skill
		generalCall(t, 64, a...)
	}
	if _, e := os.Stat(filepath.Join(f.root, "state/hone-runs")); !os.IsNotExist(e) {
		t.Fatal("invalid input created state")
	}
	generalCall(t, 70, "show", "unknown", "--state-dir", f.root, "--json")
	for _, n := range []string{"1", "900"} {
		f.run("timeout-"+n, 0, "--timeout", n)
	}
}

// AC-002.1 AC-002.2 AC-002.3 AC-002.4 AC-002.5 AC-002.6 AC-002.7
func TestGeneralHonePreflight(t *testing.T) {
	messages := map[string]bool{}
	for _, cause := range []string{"outside", "unchanged", "symlink", "missing", "modified", "untracked", "contamination"} {
		t.Run(cause, func(t *testing.T) {
			f := newGeneralHone(t, "preflight")
			switch cause {
			case "outside":
				honeMustWrite(t, filepath.Join(f.skills, "skills/active/second/SKILL.md"), "second")
				f.candidate = generalCommit(t, f.skills)
			case "unchanged":
				f.candidate = f.base
			case "symlink":
				if e := os.Symlink("SKILL.md", filepath.Join(f.skills, "skills/active", f.skill, "alias")); e != nil {
					t.Fatal(e)
				}
				f.candidate = generalCommit(t, f.skills)
			case "missing":
				f.skill = "ghost"
			case "modified":
				honeMustWrite(t, filepath.Join(f.evals, "evals/suite/gate/main.json"), "modified")
			case "untracked":
				honeMustWrite(t, filepath.Join(f.evals, "evals/suite/gate/untracked"), "dirty")
			case "contamination":
				data, e := os.ReadFile(filepath.Join(f.evals, "evals/suite/gate/main.json"))
				if e != nil {
					t.Fatal(e)
				}
				honeMustWrite(t, filepath.Join(f.evals, "evals/suite/development/duplicate.json"), string(data))
				generalCommit(t, f.evals)
			}
			var reply struct {
				Error struct {
					Message string `json:"message"`
				}
			}
			if e := json.Unmarshal(generalCall(t, 64, f.args("refused")...), &reply); e != nil {
				t.Fatal(e)
			}
			if reply.Error.Message == "" {
				t.Fatal("missing cause")
			}
			if cause != "modified" && cause != "untracked" {
				if messages[reply.Error.Message] {
					t.Fatal("causes share diagnostic")
				}
				messages[reply.Error.Message] = true
			}
			expected := map[string]string{"outside": "outside", "unchanged": "no committed changes", "symlink": "symlink", "missing": "no gate", "modified": "dirty", "untracked": "untracked", "contamination": "identical prompt"}[cause]
			if !strings.Contains(reply.Error.Message, expected) {
				t.Fatal(reply.Error.Message)
			}
			if _, e := os.Stat(filepath.Join(f.root, "state/hone-runs")); !os.IsNotExist(e) {
				t.Fatal("preflight created a run")
			}
		})
	}
}

// AC-003.3 AC-003.4 AC-003.5 AC-003.6 AC-003.7
func TestGeneralHonePairedVerdicts(t *testing.T) {
	for _, kind := range []string{"critical", "regression", "both", "timeout", "codex"} {
		t.Run(kind, func(t *testing.T) {
			f := newGeneralHone(t, "paired")
			script := `import sys; sys.exit(1 if sys.argv[5]=='candidate' else 0)`
			if kind == "both" {
				script = `raise SystemExit(1)`
			}
			if kind == "timeout" {
				script = `import time; time.sleep(3)`
			}
			if kind == "codex" {
				script = `import sys; sys.exit(1 if sys.argv[5]=='candidate' and sys.argv[6]=='codex' else 0)`
			}
			f.task("gate", "main", script, kind == "critical")
			generalCommit(t, f.evals)
			code := 2
			verdict := "REJECTED"
			extra := []string{}
			if kind == "both" || kind == "timeout" {
				code = 3
				verdict = "NEEDS_HUMAN"
			}
			if kind == "timeout" {
				extra = []string{"--timeout", "1"}
			}
			r := f.run("paired", code, extra...)
			if r.Overall != verdict {
				t.Fatal(r.Overall)
			}
			h := r.Harnesses["codex"]
			if h.Paired != 2 {
				t.Fatal(h)
			}
			if kind == "critical" && (h.Critical != 1 || len(h.CriticalIDs) != 1 || h.CriticalIDs[0] != "main") {
				t.Fatal(h)
			}
			if (kind == "regression" || kind == "codex") && (h.Regressions != 1 || h.Failures != 1 || h.Critical != 0) {
				t.Fatal(h)
			}
			if kind == "both" && (h.Failures != 1 || h.Regressions != 0) {
				t.Fatal(h)
			}
			if h.Verdict != verdict {
				t.Fatal(h)
			}
			if kind == "timeout" && (h.Evidence != 1 || h.Failures != 0) {
				t.Fatal(h)
			}
			if kind == "codex" && r.Harnesses["claude"].Verdict != "READY_FOR_HUMAN_REVIEW" {
				t.Fatal(r.Harnesses)
			}
		})
	}
}

// AC-003.8: every typed assertion is checked for both matching and mismatching evidence.
func TestGeneralHoneTypedAssertions(t *testing.T) {
	home := t.TempDir()
	honeMustWrite(t, filepath.Join(home, "result.txt"), "present")
	for _, a := range []string{`{"type":"stdout_contains","value":"present"}`, `{"type":"stdout_not_contains","value":"missing"}`, `{"type":"stderr_contains","value":"warning"}`, `{"type":"file_exists","path":"result.txt"}`, `{"type":"file_contains","path":"result.txt","value":"present"}`, `{"type":"exit_code","value":0}`} {
		var task honeTask
		if e := json.Unmarshal([]byte(`{"assertions":[`+a+`]}`), &task); e != nil {
			t.Fatal(e)
		}
		if !honeAssertions(task, honeObservation{Stdout: "present", Stderr: "warning"}, home) {
			t.Fatal(a)
		}
		negative := honeObservation{Stdout: "missing"}
		if strings.Contains(a, "exit_code") {
			negative.Exit = 1
		}
		if honeAssertions(task, negative, t.TempDir()) {
			t.Fatal("accepted failing evidence", a)
		}
	}
	if honeAssertions(honeTask{}, honeObservation{Exit: 1}, home) {
		t.Fatal("missing implicit exit zero")
	}
}

// AC-003.9 AC-004.1 AC-004.2 AC-004.3 AC-004.4 AC-004.5 AC-004.6 AC-004.7
func TestGeneralHoneArtifactsAndReadback(t *testing.T) {
	f := newGeneralHone(t, "artifacts")
	realHome := filepath.Join(f.root, "real-home")
	if e := os.Mkdir(realHome, 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("HOME", realHome)
	f.task("gate", "main", `import sys,pathlib; skill,exam,fixture,home,arm,harness,prompt=sys.argv[1:]; assert pathlib.Path(home)==pathlib.Path.cwd(); assert exam==fixture; assert pathlib.Path(exam).is_dir(); assert harness=='codex'; assert prompt=='gate main'; assert (pathlib.Path(skill)/'SKILL.md').read_text()==arm+' good'`, false)
	generalCommit(t, f.evals)
	beforeSkills := honeSnapshot(t, f.skills)
	r := f.run("artifacts", 0, "--harnesses", "codex")
	dir := filepath.Join(f.root, "state/hone-runs/artifacts")
	for _, name := range []string{"manifest.json", "records.jsonl", "result.json", "report.md", "instruction.diff", "cleanup.json"} {
		if _, e := os.Stat(filepath.Join(dir, name)); e != nil {
			t.Fatal(e)
		}
	}
	data, e := os.ReadFile(filepath.Join(dir, "records.jsonl"))
	if e != nil {
		t.Fatal(e)
	}
	counts := map[string]int{}
	unique := map[string]bool{}
	evals := map[string]map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var row struct {
			Kind, Harness, Arm, Outcome, Invoked string
			Task                                 string `json:"task_id"`
		}
		if e := json.Unmarshal([]byte(line), &row); e != nil {
			t.Fatal(e)
		}
		key := row.Kind + row.Harness + row.Task + row.Arm
		if unique[key] {
			t.Fatal("duplicate record")
		}
		unique[key] = true
		counts[row.Kind]++
		if row.Kind == "exposure" && row.Invoked != "unavailable" {
			t.Fatal(row)
		}
		if row.Kind == "eval" {
			if evals[row.Task] == nil {
				evals[row.Task] = map[string]string{}
			}
			evals[row.Task][row.Arm] = row.Outcome
		}
	}
	h := honeHarness{CriticalIDs: []string{}}
	for _, pair := range evals {
		h.Paired++
		if pair["candidate"] == "fail" {
			h.Failures++
			if pair["baseline"] == "pass" {
				h.Regressions++
			}
		}
		if pair["baseline"] == "error" || pair["candidate"] == "error" {
			h.Evidence++
		}
	}
	h.Verdict, _ = honeVerdict(h)
	if counts["eval"] != 4 || counts["exposure"] != 4 || !reflect.DeepEqual(h, r.Harnesses["codex"]) {
		t.Fatalf("counts %v reduced %+v result %+v", counts, h, r.Harnesses)
	}
	if r.Manifest.Baseline != f.base || r.Manifest.Candidate != f.candidate || !honeCommit.MatchString(r.Manifest.Exam) || r.Manifest.EvalTree != generalGit(t, f.evals, "rev-parse", "HEAD^{tree}") {
		t.Fatal(r.Manifest)
	}
	second := f.run("second", 0, "--harnesses", "codex")
	if second.Manifest.Baseline != r.Manifest.Baseline || second.Manifest.Candidate != r.Manifest.Candidate || second.Manifest.Exam != r.Manifest.Exam || second.Manifest.BaselineTree != r.Manifest.BaselineTree || second.Manifest.CandidateTree != r.Manifest.CandidateTree || second.Manifest.EvalTree != r.Manifest.EvalTree {
		t.Fatal("same inputs changed immutable manifest identities")
	}
	snapshot := honeSnapshot(t, dir)
	var shown struct{ Result honeRecord }
	if e := json.Unmarshal(generalCall(t, 0, "show", "artifacts", "--state-dir", filepath.Join(f.root, "state"), "--json"), &shown); e != nil {
		t.Fatal(e)
	}
	if shown.Result.Overall != r.Overall || !reflect.DeepEqual(shown.Result.Harnesses, r.Harnesses) || !reflect.DeepEqual(snapshot, honeSnapshot(t, dir)) {
		t.Fatal("readback mismatch")
	}
	generalCall(t, 64, f.args("artifacts")...)
	if !reflect.DeepEqual(snapshot, honeSnapshot(t, dir)) {
		t.Fatal("replay changed files")
	}
	r.Overall = "REJECTED"
	data, e = json.Marshal(r)
	if e != nil {
		t.Fatal(e)
	}
	honeMustWrite(t, filepath.Join(dir, "result.json"), string(data))
	snapshot = honeSnapshot(t, dir)
	out := generalCall(t, 0, "show", "artifacts", "--state-dir", filepath.Join(f.root, "state"), "--json")
	if !bytes.Contains(out, []byte("REJECTED")) || !reflect.DeepEqual(snapshot, honeSnapshot(t, dir)) {
		t.Fatal("show failed current disk")
	}
	if !reflect.DeepEqual(beforeSkills, honeSnapshot(t, f.skills)) {
		t.Fatal("source skill changed")
	}
	if _, e := os.Stat(filepath.Join(realHome, ".drona")); !os.IsNotExist(e) {
		t.Fatal("real HOME touched")
	}
}

// AC-001.7: the unchanged original committed demo fixture retains pass/reject exits.
func TestGeneralHoneOriginalDemoVerdicts(t *testing.T) {
	f := honeNewFixture(t)
	generalCall(t, 0, f.args("original-pass")[1:]...)
	honeMustWrite(t, filepath.Join(f.skills(), honeSkill), "candidate bad\n")
	f.candidate = f.commit(f.skills())
	generalCall(t, 2, f.args("original-reject")[1:]...)
}
