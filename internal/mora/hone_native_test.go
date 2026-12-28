//go:build !windows

package mora

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type honeFixture struct {
	root, bin, base, candidate, eval string
	t                                *testing.T
}

func honeMustWrite(t *testing.T, p, s string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(s), 0700); e != nil {
		t.Fatal(e)
	}
}

// honeBuiltMora builds ./cmd/mora once per test process and returns its path.
// Every hone test used to run its own `go build -o`, which links the whole
// binary again; with one build, `go test -run Hone ./internal/mora` fell from
// a median of 87 s to 58 s. The source cannot change during one test process,
// so one build gives each test the same freshly built binary it got before.
var honeBuild struct {
	once sync.Once
	bin  string
	out  []byte
	err  error
}

func honeBuiltMora(t *testing.T) string {
	t.Helper()
	honeBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "mora-hone-bin-")
		if err != nil {
			honeBuild.err = err
			return
		}
		afterPackageTests = append(afterPackageTests, func() { _ = os.RemoveAll(dir) })
		honeBuild.bin = filepath.Join(dir, "mora")
		c := exec.Command("go", "build", "-o", honeBuild.bin, "./cmd/mora")
		c.Dir = "../.."
		honeBuild.out, honeBuild.err = c.CombinedOutput()
	})
	if honeBuild.err != nil {
		t.Fatalf("go build ./cmd/mora: %v\n%s", honeBuild.err, honeBuild.out)
	}
	return honeBuild.bin
}

// honeInstallMora puts the shared build at dst, so each test still runs its
// own copy at the path it chose.
func honeInstallMora(t *testing.T, dst string) {
	t.Helper()
	src := honeBuiltMora(t)
	if err := os.Link(src, dst); err == nil {
		return
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
}
func honeCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	b, e := c.CombinedOutput()
	if e != nil {
		t.Fatalf("%v: %v\n%s", args, e, b)
	}
	return strings.TrimSpace(string(b))
}
func honeNewFixture(t *testing.T) *honeFixture {
	t.Helper()
	if _, e := exec.LookPath("python3"); e != nil {
		t.Fatal("Python 3 required:", e)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "mora")
	honeInstallMora(t, bin)
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "TMPDIR"} {
		p := filepath.Join(root, key)
		if e := os.MkdirAll(p, 0700); e != nil {
			t.Fatal(e)
		}
		t.Setenv(key, p)
	}
	t.Setenv("MORA_CONFIG_DIR", "")
	t.Setenv("MORA_VAULT", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	honeCheckFixtureHashes(t)
	script, e := filepath.Abs("testdata/hone/RECONSTRUCT.sh")
	if e != nil {
		t.Fatal(e)
	}
	honeCmd(t, "", "sh", script, filepath.Join(root, "workspace"))
	f := &honeFixture{root: root, bin: bin, t: t}
	f.base = f.read("baseline.sha")
	f.candidate = f.read("candidate.sha")
	f.eval = f.read("evals.sha")
	return f
}
func (f *honeFixture) read(n string) string {
	b, e := os.ReadFile(filepath.Join(f.root, "workspace", n))
	if e != nil {
		f.t.Fatal(e)
	}
	return strings.TrimSpace(string(b))
}
func (f *honeFixture) skills() string { return filepath.Join(f.root, "workspace/skills") }
func (f *honeFixture) evals() string  { return filepath.Join(f.root, "workspace/evals") }
func (f *honeFixture) args(id string) []string {
	return []string{"hone", "run", "demo", "--harnesses", "gate", "--skills-repo", f.skills(), "--evals-repo", f.evals(), "--baseline", f.base, "--candidate", f.candidate, "--run-id", id, "--state-dir", filepath.Join(f.root, "state"), "--json"}
}
func (f *honeFixture) call(want int, args ...string) []byte {
	f.t.Helper()
	c := exec.Command(f.bin, args...)
	var out, errout bytes.Buffer
	c.Stdout = &out
	c.Stderr = &errout
	e := c.Run()
	code := 0
	if e != nil {
		if ee, ok := e.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			f.t.Fatal(e)
		}
	}
	f.t.Logf("command=%q stdout=%s stderr=%s exit=%d", c.Args, out.Bytes(), errout.Bytes(), code)
	if code != want {
		f.t.Fatalf("exit=%d want=%d: %s %s", code, want, out.Bytes(), errout.Bytes())
	}
	if !json.Valid(out.Bytes()) {
		f.t.Fatalf("not JSON: %s", out.Bytes())
	}
	return out.Bytes()
}
func (f *honeFixture) run(id string, want int) honeRecord {
	var r honeRecord
	b := f.call(want, f.args(id)...)
	if e := json.Unmarshal(b, &r); e != nil {
		f.t.Fatal(e)
	}
	return r
}
func (f *honeFixture) show(id string) honeRecord {
	var r honeRecord
	b := f.call(0, "hone", "show", id, "--state-dir", filepath.Join(f.root, "state"), "--json")
	if e := json.Unmarshal(b, &r); e != nil {
		f.t.Fatal(e)
	}
	return r
}
func (f *honeFixture) commit(repo string) string {
	honeCmd(f.t, repo, "git", "add", "-A")
	honeCmd(f.t, repo, "git", "commit", "-q", "-m", "synthetic change")
	return honeCmd(f.t, repo, "git", "rev-parse", "HEAD")
}
func honeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	e := filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(root, p)
		m[filepath.ToSlash(rel)] = honeHash(b)
		return e
	})
	if e != nil {
		t.Fatal(e)
	}
	return m
}

// AC-003.5 AC-005.5: immutable fixture bytes, including the unchanged acceptance script.
func honeCheckFixtureHashes(t *testing.T) {
	t.Helper()
	for n, want := range map[string]string{
		"TASK.md":                           "098d8b9437d99af73588e9c758ce637228a740441a9d60b3974d58b9ae8413f8",
		"acceptance.sh":                     "f55a7c6507d7256c01128fd11ef37da8e4987f9c729f0799500566a79fe6bda7",
		"verification/control/mora-control": "e7c8f04b4ce4df2d3dfe3f5139c043bc2806015beeeff65a3c850106b24835c6",
		"RECONSTRUCT.sh":                    "e5d66c26d28b58cb1c9036f1fc581c54c6c85f2a1d3ada863e0994ccbe65a997",
		"baseline/check.py":                 "ba059616b990edb6b1a5d844a15ea8a7cffa8fa48da9986954af77060ce4cd5f",
		"baseline/synthetic.json":           "82b10361c38e73370f5095c0fef0575e927d61b0faf7894fa6e724c83e62853c",
	} {
		b, e := os.ReadFile(filepath.Join("testdata/hone", n))
		if e != nil {
			t.Fatal(e)
		}
		if honeHash(b) != want {
			t.Fatalf("fixture hash mismatch %s", n)
		}
	}
}

// AC-001.1 AC-001.2 AC-001.3: immutable paired task identity and explicit review outcome.
// AC-005.1 AC-005.2: hash-checked portable inputs, committed fixtures and isolated roots.
func TestHoneRunPassAndShowIdentity(t *testing.T) {
	f := honeNewFixture(t)
	r := f.run("identity", 0)
	h := r.Harnesses["gate"]
	if !r.Complete || r.RunID != "identity" || r.Overall != "READY_FOR_HUMAN_REVIEW" || r.Adopted || h.Paired != 1 || h.Failures != 0 || h.Regressions != 0 || h.Evidence != 0 {
		t.Fatalf("invalid pass: %+v", r)
	}
	m := r.Manifest
	binaryBytes, err := os.ReadFile(f.bin)
	if err != nil {
		t.Fatal(err)
	}
	if m.BinaryHash != honeHash(binaryBytes) || m.Version != BuildVersion {
		t.Fatal("binary identity mismatch")
	}
	if m.RunID != r.RunID || m.Baseline != f.base || m.Candidate != f.candidate || m.Eval != f.eval || m.TaskID != "critical-check" || m.SuiteHash != "fab71c2bf4bf918e6d7b3805186df6be736b63d6897cf9e3971bdc7539f510ff" || len(m.BinaryHash) != 64 {
		t.Fatalf("identity: %+v", m)
	}
	for _, p := range []struct{ repo, ref, want string }{{f.skills(), f.base, m.BaselineTree}, {f.skills(), f.candidate, m.CandidateTree}, {f.evals(), f.eval, m.EvalTree}} {
		if got := honeCmd(t, p.repo, "git", "rev-parse", p.ref+"^{tree}"); got != p.want {
			t.Fatalf("tree %s != %s", got, p.want)
		}
	}
	if len(r.Observations) != 2 || r.Observations[0].TaskID != m.TaskID || r.Observations[1].TaskID != m.TaskID || r.Observations[0].Arm != "baseline" || r.Observations[1].Arm != "candidate" {
		t.Fatalf("not paired: %+v", r.Observations)
	}
	if got := f.show("identity"); !reflect.DeepEqual(got, r) {
		t.Fatal("fresh show changed record")
	}
	honeMustWrite(t, filepath.Join(f.skills(), honeSkill), "candidate bad\n")
	f.candidate = f.commit(f.skills())
	bad := f.run("bad", 2)
	if bad.Overall != "REJECTED" || bad.Harnesses["gate"].Critical != 1 || bad.Harnesses["gate"].Paired != 1 {
		t.Fatalf("bad candidate: %+v", bad)
	}
}

// AC-002.1 AC-002.2 AC-002.3 AC-004.6: every relative artifact and exact identity survives fresh show.
func TestHoneShowArtifactChecksumsStable(t *testing.T) {
	t.Run("saved-run", func(t *testing.T) {
		f := honeNewFixture(t)
		r := f.run("checksums", 0)
		dir := filepath.Join(f.root, "state")
		before := honeSnapshot(t, dir)
		runRoot := ""
		for _, root := range []string{"hone", "hone-runs"} {
			candidate := filepath.Join(dir, root, r.RunID)
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				runRoot = candidate
			}
		}
		if runRoot == "" {
			t.Fatal("missing actual run root")
		}
		for path, hash := range r.Artifacts {
			data, err := os.ReadFile(filepath.Join(runRoot, path))
			if err != nil || honeHash(data) != hash {
				t.Fatalf("incorrect artifact digest %s", path)
			}
		}
		got := f.show("checksums")
		after := honeSnapshot(t, dir)
		if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(r, got) || !got.Complete {
			t.Fatal("show mutated artifacts or identities")
		}
		if b := f.call(70, "hone", "show", "unknown", "--state-dir", dir, "--json"); !bytes.Contains(b, []byte("UNKNOWN_RUN")) {
			t.Fatal(string(b))
		}
	})

	// AC-003.2 AC-005.9
	t.Run("legacy-result-readback", func(t *testing.T) { honeLegacy744Case(t, "READY_FOR_HUMAN_REVIEW", "", "") })

}

// AC-001.6 AC-001.7: exact exit taxonomy; no run directory on invalid preflight.
func TestHoneExitContract(t *testing.T) {
	f := honeNewFixture(t)
	t.Run("pass", func(t *testing.T) { g := *f; g.t = t; g.run("pass", 0) })
	for _, arm := range []string{"--baseline", "--candidate"} {
		t.Run("missing"+arm, func(t *testing.T) {
			g := *f
			f := &g
			f.t = t
			a := f.args("missing")
			for i := range a {
				if a[i] == arm {
					a[i+1] = strings.Repeat("f", 40)
				}
			}
			b := f.call(64, a...)
			if !bytes.Contains(b, []byte("INVALID_INPUT")) {
				t.Fatal(string(b))
			}
			if _, e := os.Stat(filepath.Join(f.root, "state/hone/missing")); !os.IsNotExist(e) {
				t.Fatal("invalid input created run")
			}
		})
	}
	t.Run("not descendant", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		a := f.args("ancestry")
		for i := range a {
			if a[i] == "--baseline" {
				a[i+1] = f.candidate
			}
			if a[i] == "--candidate" {
				a[i+1] = f.base
			}
		}
		f.call(64, a...)
	})
	t.Run("dirty", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		p := filepath.Join(f.evals(), "dirty")
		honeMustWrite(t, p, "dirty")
		f.call(64, f.args("dirty")...)
		if e := os.Remove(p); e != nil {
			t.Fatal(e)
		}
	})
	t.Run("out of scope", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		p := filepath.Join(f.skills(), "unowned")
		honeMustWrite(t, p, "change")
		old := f.candidate
		f.candidate = f.commit(f.skills())
		defer func() { honeCmd(t, f.skills(), "git", "rm", "unowned"); f.commit(f.skills()) }()
		f.call(64, f.args("scope")...)
		f.candidate = old
	})
	t.Run("artifact error", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		p := filepath.Join(f.root, "blocked")
		honeMustWrite(t, p, "file")
		a := f.args("blocked")
		for i := range a {
			if a[i] == "--state-dir" {
				a[i+1] = p
			}
		}
		b := f.call(70, a...)
		if !bytes.Contains(b, []byte("ARTIFACT_WRITE_ERROR")) {
			t.Fatal(string(b))
		}
	})
	t.Run("ambiguous", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		honeMustWrite(t, filepath.Join(f.evals(), "check.py"), "print('no status')\n")
		f.commit(f.evals())
		r := f.run("ambiguous", 3)
		if r.Overall != "INCOMPLETE_EVIDENCE" || r.Complete || r.Harnesses["gate"].Evidence != 2 {
			t.Fatalf("%+v", r)
		}
	})
	// AC-002.2 AC-002.3 AC-002.6 AC-003.4 AC-005.8
	for _, tc := range []struct {
		name, script string
		evidence     int
	}{
		{"ambiguous-empty-output", "pass\n", 2},
		{"ambiguous-embedded-key", "print('xstatus=fail')\n", 2},
		{"timeout", "import time; time.sleep(5)\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := *f
			g.t = t
			honeMustWrite(t, filepath.Join(g.evals(), "check.py"), tc.script)
			g.commit(g.evals())
			var r honeRecord
			if err := json.Unmarshal(g.call(3, append(g.args(tc.name), "--timeout", "1")...), &r); err != nil {
				t.Fatal(err)
			}
			if r.Complete || r.Harnesses["gate"].Evidence != tc.evidence {
				t.Fatalf("%+v", r)
			}
			if tc.evidence == 2 && r.Overall != "INCOMPLETE_EVIDENCE" {
				t.Fatalf("%+v", r)
			}
		})
	}

	t.Run("critical", func(t *testing.T) {
		g := *f
		f := &g
		f.t = t
		b, e := os.ReadFile("testdata/hone/baseline/check.py")
		if e != nil {
			t.Fatal(e)
		}
		honeMustWrite(t, filepath.Join(f.evals(), "check.py"), string(b))
		f.commit(f.evals())
		honeMustWrite(t, filepath.Join(f.skills(), honeSkill), "bad\n")
		f.candidate = f.commit(f.skills())
		r := f.run("critical", 2)
		if r.Overall != "REJECTED" || r.Harnesses["gate"].Critical != 1 {
			t.Fatalf("%+v", r)
		}
	})
}

// AC-006.2: retained independence assertions and separate external acceptance.
// AC-001.5 AC-004.1 AC-004.2: actual built binary receipts and pinned external acceptance.
func TestHoneWorksWithoutDrona(t *testing.T) {
	f := honeNewFixture(t)
	p := filepath.Join(f.root, "canary")
	log := filepath.Join(f.root, "drona.log")
	honeMustWrite(t, filepath.Join(p, "drona"), "#!/bin/sh\nprintf invoked >> '"+log+"'\nexit 99\n")
	t.Setenv("PATH", p+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := f.run("no-drona", 0)
	f.show("no-drona")
	if _, e := os.Stat(log); !os.IsNotExist(e) {
		t.Fatal("Drona invoked")
	}
	for _, o := range r.Observations {
		for _, arg := range o.Command {
			if filepath.Base(arg) == "drona" {
				t.Fatal("Drona child")
			}
		}
	}
	minimal := filepath.Join(f.root, "minimal-path")
	if err := os.Mkdir(minimal, 0700); err != nil {
		t.Fatal(err)
	}
	tools := []string{"git", "python3", "sh", "dirname", "mkdir", "cp", "chmod", "shasum", "awk", "grep", "rm", "cat"}
	if runtime.GOOS == "linux" {
		tools = append(tools, "bwrap")
	}
	for _, name := range tools {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink(path, filepath.Join(minimal, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", minimal)
	if _, err := exec.LookPath("drona"); err == nil {
		t.Fatal("minimal toolchain contains Drona")
	}
	f.run("absent-drona", 0)
	f.show("absent-drona")
	t.Setenv("MORA_BIN", f.bin)
	t.Setenv("HONE_CONTRACT_CONTROL", "")
	script, e := filepath.Abs("testdata/hone/acceptance.sh")
	if e != nil {
		t.Fatal(e)
	}
	output := honeCmd(t, "", "sh", script, filepath.Join(f.root, "acceptance"))
	t.Log(output)
	for _, marker := range []string{"PASS_NATIVE_HONE_PASS_CASE", "PASS_NATIVE_HONE_REJECT_CASE", "PASS_EMPTY_STUB_REJECTED"} {
		if !strings.Contains(output, marker) {
			t.Fatal(output)
		}
	}
	if _, e := os.Stat(log); !os.IsNotExist(e) {
		t.Fatal("acceptance invoked Drona")
	}
}

// AC-004.3: the synthetic adapter checks the harness only, never product acceptance.
func TestHoneSyntheticHarnessControl(t *testing.T) {
	f := honeNewFixture(t)
	script, _ := filepath.Abs("testdata/hone/acceptance.sh")
	control, _ := filepath.Abs("testdata/hone/verification/control/mora-control")
	t.Setenv("MORA_BIN", control)
	t.Setenv("HONE_CONTRACT_CONTROL", "synthetic")
	out := honeCmd(t, "", "sh", script, filepath.Join(f.root, "control"))
	for _, s := range []string{"PASS_NATIVE_HONE_PASS_CASE", "PASS_NATIVE_HONE_REJECT_CASE", "PASS_EMPTY_STUB_REJECTED"} {
		if !strings.Contains(out, s) {
			t.Fatal(out)
		}
	}
}

// AC-006.3: canonical disposable roots and minimal prerequisites; no inherited host HOME.
// AC-001.8 AC-004.4: observable denied network and denied writes, same boundary as checker.
func TestHoneContainmentAndIsolation(t *testing.T) {
	f := honeNewFixture(t)
	t.Run("unavailable boundary fails closed", func(t *testing.T) {
		original := honeBoundaryExecutable
		honeBoundaryExecutable = func() (string, error) { return "", fmt.Errorf("supported boundary unavailable") }
		defer func() { honeBoundaryExecutable = original }()
		var out, stderr bytes.Buffer
		err := Run(context.Background(), f.args("unavailable"), &out, &stderr, strings.NewReader(""))
		code, ok := ExitCodeFor(err)
		if !ok || code != 70 || !json.Valid(out.Bytes()) || !bytes.Contains(out.Bytes(), []byte("ISOLATION_UNAVAILABLE")) {
			t.Fatalf("boundary did not fail closed: %v %s", err, out.Bytes())
		}
	})
	t.Run("missing Python is a failed prerequisite", func(t *testing.T) {
		g := *f
		g.t = t
		path, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		minimal := filepath.Join(f.root, "git-only")
		if err = os.Mkdir(minimal, 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink(path, filepath.Join(minimal, "git")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", minimal)
		if b := g.call(70, g.args("missing-python")...); !bytes.Contains(b, []byte("PREREQUISITE_FAILED")) {
			t.Fatal(string(b))
		}
	})
	outside := filepath.Join(f.root, "outside-canary")
	checker := fmt.Sprintf(`import os, pathlib, socket
root = pathlib.Path(%q).resolve()
for key in ('HOME', 'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_STATE_HOME', 'TMPDIR'):
 child = pathlib.Path(os.environ[key]).resolve()
 assert root in child.parents, (key, str(child), str(root))
 child.joinpath('environment-canary-' + key).write_text(key)
 print('child_env=' + key + '=' + str(child))
try:
 pathlib.Path(%q).write_text('escaped')
 raise RuntimeError('write escaped')
except OSError as e:
 if e.errno not in (1, 13, 30): raise
s=socket.socket()
s.settimeout(1)
try:
 s.connect(('192.0.2.1', 443))
 raise RuntimeError('network escaped')
except PermissionError:
 print('network_denied=EPERM')
except OSError as e:
 if e.errno not in (1, 13, 101): raise
 print('network_denied=' + str(e.errno))
print('status=pass')
`, f.root, outside)
	honeMustWrite(t, filepath.Join(f.evals(), "check.py"), checker)
	f.commit(f.evals())
	before := honeSnapshot(t, f.root)
	r := f.run("containment", 0)
	after := honeSnapshot(t, f.root)
	for path := range after {
		if _, ok := before[path]; !ok && !strings.HasPrefix(path, "state/") {
			t.Fatalf("unexpected write %s", path)
		}
	}
	if _, e := os.Stat(outside); !os.IsNotExist(e) {
		t.Fatal("escaped write")
	}
	for _, o := range r.Observations {
		if !strings.Contains(o.Stdout, "network_denied=") {
			t.Fatalf("no network trace: %+v", o)
		}
	}
	// A process boundary whose executable is absent must never fall back to direct execution.
	if c, e := honeBoundary(context.Background(), filepath.Join(f.root, "state/hone/containment"), "/nonexistent-python"); e == nil {
		if b, e := c.CombinedOutput(); e == nil {
			t.Fatalf("unavailable prerequisite succeeded %s", b)
		}
	}
}

// AC-003.1 AC-003.2 AC-003.3: supported import/replay preserves history while held pending.
// AC-004.7: synthetic migration slice only; installed history, spelling parity and redirect remain separate.
func TestHoneImportReplayPreservesHistory(t *testing.T) {
	f := honeNewFixture(t)
	run(t, "init")
	cfg := mustConfig(t)
	yes := true
	packet := frictionPacket{Scope: "project:hone-synthetic", Report: frictionRecord{SourceID: "feedback-0000000000000001", Author: "agent", Source: "drona", Evidence: "drona:feedback-0000000000000001", At: "2026-01-01T00:00:00Z", Symptom: "Synthetic hone failure", Expected: "Preserve evidence"}, Recoveries: []frictionRecord{{SourceID: "recovery-0000000000000001", Author: "agent", Source: "drona", Evidence: "card:synthetic", At: "2026-01-01T01:00:00Z", Summary: "Synthetic recovery", Outcome: "worked", AppliesWhen: "Synthetic fixture", RunUnblocked: &yes}}}
	raw, e := json.Marshal(packet)
	if e != nil {
		t.Fatal(e)
	}
	stage := func() []byte {
		var out, errout bytes.Buffer
		if e := Run(testCtx(t), []string{"friction", "import", "--scope", packet.Scope}, &out, &errout, bytes.NewReader(raw)); e != nil {
			t.Fatalf("import: %v %s", e, errout.Bytes())
		}
		return out.Bytes()
	}
	first := stage()
	second := stage()
	if !bytes.Equal(first, second) {
		t.Fatalf("replay changed mapping: %s %s", first, second)
	}
	f.run("pending-import", 0)
	f.show("pending-import")
	proposals, e := listMCPWriteProposals(cfg)
	if e != nil || len(proposals) != 2 {
		t.Fatalf("proposals: %d %v", len(proposals), e)
	}
	found := map[string]frictionRecord{}
	for _, p := range proposals {
		if p.Arguments["scope"] != packet.Scope {
			t.Fatal("scope lost")
		}
		var r frictionRecord
		if e := json.Unmarshal([]byte(strArg(p.Arguments, frictionArg, "")), &r); e != nil {
			t.Fatal(e)
		}
		found[r.SourceID] = r
		id := frictionID(packet.Scope, r.Kind, r.SourceID)
		if _, exists, e := frictionAt(cfg, packet.Scope, id); e != nil || exists {
			t.Fatal("import adopted record", e)
		}
	}
	expected := packet.Report
	expected.Kind = "report"
	if !reflect.DeepEqual(found[expected.SourceID], expected) {
		t.Fatal("report history changed")
	}
	recovery := packet.Recoveries[0]
	recovery.Kind = "recovery"
	recovery.ReportID = frictionID(packet.Scope, "report", expected.SourceID)
	if !reflect.DeepEqual(found[recovery.SourceID], recovery) {
		t.Fatal("recovery history changed")
	}
	if bytes.Count(first, []byte(`"pending"`)) != 2 {
		t.Fatalf("not pending: %s", first)
	}
}

// AC-001.4 AC-003.3: no adoption surface, unchanged source bytes and all refs, both outcomes.
func TestHoneNeverAdopts(t *testing.T) {
	f := honeNewFixture(t)
	for _, bad := range []bool{false, true} {
		if bad {
			honeMustWrite(t, filepath.Join(f.skills(), honeSkill), "bad\n")
			f.candidate = f.commit(f.skills())
		}
		before := honeSnapshot(t, f.skills())
		refs := honeCmd(t, f.skills(), "git", "show-ref")
		code := 0
		if bad {
			code = 2
		}
		id := fmt.Sprintf("adopt-%t", bad)
		r := f.run(id, code)
		f.show(id)
		if r.Adopted || !reflect.DeepEqual(before, honeSnapshot(t, f.skills())) || refs != honeCmd(t, f.skills(), "git", "show-ref") {
			t.Fatal("run/show mutated skills or refs")
		}
	}
	for _, verb := range []string{"apply", "adopt"} {
		f.call(64, "hone", verb, "demo", "--state-dir", filepath.Join(f.root, "state"), "--json")
	}
	// Approval is deliberately never invoked here. Pending proposal coverage is in
	// TestHoneImportReplayPreservesHistory; only the existing real-owner flow adopts.
}

// AC-006.4: independent selector builds with CGO disabled; refused 43bd7ed4 remains a failed control, never adopted.
// AC-004.5: independent selector gate checks exact PASS lines, never accepts skips/zero tests.
// AC-003.3 AC-005.7: exact named native PASS markers and no skips.
func TestHoneIndependentAcceptanceGate(t *testing.T) {
	const command = "CGO_ENABLED=0 go test ./internal/mora -run '^(TestHoneRunPassAndShowIdentity|TestHoneShowArtifactChecksumsStable|TestHoneExitContract|TestHoneWorksWithoutDrona|TestHoneContainmentAndIsolation|TestHoneImportReplayPreservesHistory|TestHoneNeverAdopts)$' -count=1 -v"
	c := exec.Command("sh", "-c", command)
	c.Dir = "../.."
	out, e := c.CombinedOutput()
	if e != nil {
		t.Fatalf("independent gate: %v\n%s", e, out)
	}
	s := string(out)
	if strings.Contains(s, "--- SKIP:") || strings.Contains(s, "no tests to run") || !regexp.MustCompile(`(?m)^ok[ \t]+github\.com/pyranthus-hq/mora/internal/mora[ \t]`).MatchString(s) {
		t.Fatal(s)
	}
	for _, n := range []string{"TestHoneRunPassAndShowIdentity", "TestHoneShowArtifactChecksumsStable", "TestHoneExitContract", "TestHoneWorksWithoutDrona", "TestHoneContainmentAndIsolation", "TestHoneImportReplayPreservesHistory", "TestHoneNeverAdopts"} {
		if strings.Count(s, "--- PASS: "+n+" (") != 1 {
			t.Fatalf("missing PASS %s\n%s", n, s)
		}
	}
}

// A synthetic old-native result; genuine archives are never relabelled.
func honeLegacy744Case(t *testing.T, verdict, mutation, diagnostic string) {
	t.Helper()
	state := t.TempDir()
	dir := filepath.Join(state, "hone", "legacy")
	manifest := honeManifest{RunID: "legacy", Version: "synthetic"}
	m, _ := json.Marshal(manifest)
	artifacts := map[string]string{}
	for name, data := range map[string]string{"manifest.json": string(m), "report.md": "saved report\n", "output.txt": "saved evidence\n"} {
		honeMustWrite(t, filepath.Join(dir, name), data)
		artifacts[name] = honeHash([]byte(data))
	}
	r := honeRecord{RunID: "legacy", Overall: verdict, Complete: verdict != "INCOMPLETE_EVIDENCE", Manifest: manifest, Artifacts: artifacts}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	switch mutation {
	case "identity":
		fields["run_id"] = "wrong"
	case "markers":
		fields["v"] = 1
	}
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	honeMustWrite(t, filepath.Join(dir, "result.json"), string(data))
	switch mutation {
	case "tamper":
		honeMustWrite(t, filepath.Join(dir, "output.txt"), "changed")
	case "malformed":
		honeMustWrite(t, filepath.Join(dir, "result.json"), "{")
	case "missing":
		if err := os.Remove(filepath.Join(dir, "result.json")); err != nil {
			t.Fatal(err)
		}
	case "both":
		honeMustWrite(t, filepath.Join(dir, "record.json"), string(data))
	case "duplicate":
		honeMustWrite(t, filepath.Join(state, "hone-runs", "legacy", "result.json"), string(data))
	}
	before := honeSnapshot(t, state)
	var out bytes.Buffer
	bin := filepath.Join(t.TempDir(), "mora")
	honeInstallMora(t, bin)
	command := exec.Command(bin, "hone", "show", "legacy", "--state-dir", state, "--json")
	command.Env = append(os.Environ(), "HOME="+t.TempDir(), "TMPDIR="+t.TempDir())
	output, err := command.CombinedOutput()
	out.Write(output)
	if e, ok := err.(*exec.ExitError); ok {
		err = exitCodeError{code: e.ExitCode()}
	}
	if diagnostic != "" {
		code, ok := ExitCodeFor(err)
		if !ok || code != 70 || !strings.Contains(out.String(), diagnostic) {
			t.Fatalf("show: %v %s, want %s", err, out.String(), diagnostic)
		}
	} else {
		if err != nil {
			var failure struct {
				Error struct{ Code, Message string }
			}
			if json.Unmarshal(out.Bytes(), &failure) == nil {
				t.Fatalf("%s: %s", failure.Error.Code, failure.Error.Message)
			}
			t.Fatalf("%v: %s", err, out.String())
		}
		var got struct {
			Result honeRecord
			Report string
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Result, r) || got.Report != "saved report\n" {
			t.Fatalf("changed saved result: %s", out.String())
		}
	}
	if !reflect.DeepEqual(before, honeSnapshot(t, state)) {
		t.Fatal("show wrote archive")
	}
}
