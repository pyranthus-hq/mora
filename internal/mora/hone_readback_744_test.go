//go:build !windows

package mora

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// AC-001.1 AC-001.2: evaluation status and fresh-process readback status differ.
// AC-005.2: independently named synthetic skill on the same freshly built binary.
func TestHoneReadback744Outcomes(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mora")
	honeCmd(t, "../..", "go", "build", "-o", bin, "./cmd/mora")
	for _, tc := range []struct {
		name, script string
		code         int
	}{
		{"pass", `print('ok')`, 0},
		{"reject", `raise SystemExit(1)`, 2},
		{"timeout", `import time; time.sleep(5)`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGeneralHone(t, "readback-orchid-744")
			f.task("gate", "main", tc.script, true)
			generalCommit(t, f.evals)
			before := honeSnapshot(t, f.skills)
			r := f.run(tc.name, tc.code, "--harnesses", "codex", "--timeout", "1")
			state := filepath.Join(f.root, "state")
			snapshot := honeSnapshot(t, state)
			c := exec.Command(bin, "hone", "show", tc.name, "--state-dir", state, "--json")
			b, e := c.CombinedOutput()
			if e != nil {
				t.Fatalf("fresh show: %v %s", e, b)
			}
			var got struct{ Result honeRecord }
			if e = json.Unmarshal(b, &got); e != nil {
				t.Fatal(e)
			}
			if !reflect.DeepEqual(got.Result, r) {
				t.Fatalf("changed result: %+v != %+v", got.Result, r)
			}
			if tc.code == 3 && r.Complete {
				t.Fatal("timeout marked complete")
			}
			if !reflect.DeepEqual(snapshot, honeSnapshot(t, state)) || !reflect.DeepEqual(before, honeSnapshot(t, f.skills)) {
				t.Fatal("evidence or source changed")
			}
		})
	}
}

// AC-001.1 AC-001.2 AC-001.4 AC-001.5 AC-003.1 AC-004.3
// AC-001.3 AC-001.5 AC-003.5 AC-004.2 AC-005.4 AC-005.8
func TestHoneReadback744GenuineArchive(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mora")
	honeCmd(t, "../..", "go", "build", "-o", bin, "./cmd/mora")
	source := "testdata/hone/readback-744"
	var pins struct{ Files map[string]string }
	b, err := os.ReadFile(filepath.Join(source, "SOURCE-MANIFEST.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &pins); err != nil {
		t.Fatal(err)
	}
	if len(pins.Files) != 21 {
		t.Fatal("source pins", len(pins.Files))
	}
	for path, hash := range pins.Files {
		b, e := os.ReadFile(filepath.Join(source, path))
		if e != nil || honeHash(b) != hash {
			t.Fatal("source pin", path, e)
		}
	}
	for _, format := range []string{"mora-f642", "drona-real-format"} {
		t.Run(format, func(t *testing.T) {
			root, record := "hone", "record.json"
			if format == "drona-real-format" {
				root, record = "hone-runs", "result.json"
			}
			copyArchive := func(t *testing.T) (string, string) {
				state := t.TempDir()
				dir := filepath.Join(state, root, "fixture-run")
				for path := range pins.Files {
					if strings.HasPrefix(path, format+"/") {
						b, e := os.ReadFile(filepath.Join(source, path))
						if e != nil {
							t.Fatal(e)
						}
						honeMustWrite(t, filepath.Join(dir, strings.TrimPrefix(path, format+"/")), string(b))
					}
				}
				return state, dir
			}
			show := func(t *testing.T, state, id string, code int, diagnostic string) map[string]any {
				t.Helper()
				before := honeSnapshot(t, state)
				c := exec.Command(bin, "hone", "show", id, "--state-dir", state, "--json")
				c.Env = append(os.Environ(), "HOME="+t.TempDir(), "TMPDIR="+t.TempDir())
				b, e := c.CombinedOutput()
				actual := 0
				if e != nil {
					if x, ok := e.(*exec.ExitError); ok {
						actual = x.ExitCode()
					} else {
						t.Fatal(e)
					}
				}
				if actual != code || !strings.Contains(string(b), diagnostic) {
					t.Fatalf("exit %d want %d: %s", actual, code, b)
				}
				if !reflect.DeepEqual(before, honeSnapshot(t, state)) {
					t.Fatal("show wrote archive")
				}
				var got map[string]any
				if json.Unmarshal(b, &got) != nil {
					t.Fatal(string(b))
				}
				return got
			}
			t.Run("valid-readback", func(t *testing.T) {
				state, _ := copyArchive(t)
				got := show(t, state, "fixture-run", 0, "READY_FOR_HUMAN_REVIEW")
				if got["run_id"] != "fixture-run" || got["complete"] != true {
					t.Fatal(got)
				}
			})
			// AC-001.3 AC-005.2: saved failures remain readable, without reevaluation.
			for _, outcome := range []string{"REJECTED", "INCOMPLETE_EVIDENCE"} {
				t.Run("saved-"+outcome, func(t *testing.T) {
					state, dir := copyArchive(t)
					p := filepath.Join(dir, record)
					b, e := os.ReadFile(p)
					if e != nil {
						t.Fatal(e)
					}
					var m map[string]any
					if json.Unmarshal(b, &m) != nil {
						t.Fatal("json")
					}
					m["overall"] = outcome
					complete := outcome != "INCOMPLETE_EVIDENCE"
					if root == "hone" {
						m["complete"] = complete
					} else {
						policy := m["policy"].(string)
						report := "# Drona Hone run fixture-run\n\nVerdict: **" + outcome + "**\n\n" + policy + "\n\nThis result never applies or adopts a change.\n"
						honeMustWrite(t, filepath.Join(dir, "report.md"), report)
						if !complete {
							p := filepath.Join(dir, "records.jsonl")
							b, e := os.ReadFile(p)
							if e != nil {
								t.Fatal(e)
							}
							honeMustWrite(t, p, strings.ReplaceAll(string(b), `"outcome":"pass"`, `"outcome":"timeout"`))
						}
					}
					b, e = json.Marshal(m)
					if e != nil {
						t.Fatal(e)
					}
					honeMustWrite(t, p, string(b))
					got := show(t, state, "fixture-run", 0, outcome)
					if got["complete"] != complete {
						t.Fatal(got)
					}
				})
			}

			// AC-002.1
			t.Run("unknown", func(t *testing.T) { state, _ := copyArchive(t); show(t, state, "unknown", 70, "unknown") })
			// AC-002.2 AC-002.3
			missing := []string{record}
			if root == "hone-runs" {
				missing = append(missing, "manifest.json", "records.jsonl", "report.md")
			} else {
				missing = append(missing, "baseline.json")
			}
			for _, name := range missing {
				t.Run("missing-"+name, func(t *testing.T) {
					state, dir := copyArchive(t)
					if e := os.Remove(filepath.Join(dir, name)); e != nil {
						t.Fatal(e)
					}
					show(t, state, "fixture-run", 70, name)
				})
			}
			// AC-002.4
			malformed := []string{record}
			if root == "hone-runs" {
				malformed = append(malformed, "manifest.json", "records.jsonl")
			}
			for _, name := range malformed {
				t.Run("malformed-"+name, func(t *testing.T) {
					state, dir := copyArchive(t)
					honeMustWrite(t, filepath.Join(dir, name), "{")
					show(t, state, "fixture-run", 70, "malformed")
				})
			}
			mutate := func(t *testing.T, field string, value any, name string) (string, string) {
				state, dir := copyArchive(t)
				p := filepath.Join(dir, name)
				b, e := os.ReadFile(p)
				if e != nil {
					t.Fatal(e)
				}
				var m map[string]any
				if json.Unmarshal(b, &m) != nil {
					t.Fatal("json")
				}
				m[field] = value
				b, e = json.Marshal(m)
				if e != nil {
					t.Fatal(e)
				}
				honeMustWrite(t, p, string(b))
				return state, dir
			}
			// AC-002.5 AC-002.8
			t.Run("identity", func(t *testing.T) {
				state, _ := mutate(t, "run_id", "wrong", record)
				show(t, state, "fixture-run", 70, "identity")
			})

			if root == "hone" {
				// AC-002.8: a changed saved digest is also a tamper refusal.
				t.Run("tamper-saved-digest", func(t *testing.T) {
					state, dir := copyArchive(t)
					p := filepath.Join(dir, record)
					b, e := os.ReadFile(p)
					if e != nil {
						t.Fatal(e)
					}
					var m map[string]any
					if json.Unmarshal(b, &m) != nil {
						t.Fatal("json")
					}
					m["artifacts"].(map[string]any)["baseline.json"] = strings.Repeat("0", 64)
					b, e = json.Marshal(m)
					if e != nil {
						t.Fatal(e)
					}
					honeMustWrite(t, p, string(b))
					show(t, state, "fixture-run", 70, "tamper")
				})
			}

			if root == "hone-runs" {
				for _, field := range []string{"run_id", "suite_hash"} {
					t.Run("manifest-identity-"+field, func(t *testing.T) {
						state, _ := mutate(t, field, "wrong", "manifest.json")
						show(t, state, "fixture-run", 70, "identity")
					})
				}
				// AC-002.6
				for _, field := range []string{"v", "verdict_version"} {
					t.Run("unsupported-"+field, func(t *testing.T) {
						state, _ := mutate(t, field, 99, record)
						show(t, state, "fixture-run", 70, "unsupported")
					})
				}
			}
			// AC-002.7 AC-002.8
			t.Run("tamper-and-restore", func(t *testing.T) {
				state, dir := copyArchive(t)
				name := "baseline.json"
				if root == "hone-runs" {
					name = "report.md"
				}
				p := filepath.Join(dir, name)
				original, e := os.ReadFile(p)
				if e != nil {
					t.Fatal(e)
				}
				honeMustWrite(t, p, "changed")
				show(t, state, "fixture-run", 70, "tamper")
				honeMustWrite(t, p, string(original))
				show(t, state, "fixture-run", 0, "READY_FOR_HUMAN_REVIEW")
			})
		})
	}
}

// AC-003.1: preserve default selection and explicitly pin the demo harness.
// AC-005.6: the independent portable v2 runner supplies the separate 25/25
// acceptance receipts; this test preserves its default-harness and demo controls.
func TestHoneReadback744HarnessContract(t *testing.T) {
	honeCmd(t, "../..", "go", "test", "-count=1", "-run", "^TestGeneralHoneSkillsAndHarnesses$", "./internal/mora")
	b, e := os.ReadFile("testdata/hone/acceptance.sh")
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(string(b), "hone run demo --harnesses codex") != 2 {
		t.Fatal("demo must select codex for both runs")
	}
	for _, marker := range []string{"PASS_NATIVE_HONE_PASS_CASE", "PASS_NATIVE_HONE_REJECT_CASE", "PASS_EMPTY_STUB_REJECTED"} {
		if !strings.Contains(string(b), marker) {
			t.Fatal(marker)
		}
	}
}

// AC-003.2: the existing general fixtures check isolation, regression and no adoption.
func TestHoneReadback744Governance(t *testing.T) {
	honeCmd(t, "../..", "go", "test", "-count=1", "-run", "^TestGeneralHonePairedVerdicts$", "./internal/mora")
	honeCmd(t, "../..", "go", "test", "-count=1", "-run", "^TestGeneralHoneTypedAssertions$", "./internal/mora")
}

// Qualification gates AC-004.1 AC-005.1 AC-005.3 require external command
// receipts, including the seven exact PASS markers, package and repository tests.
// AC-005.4 is an external factory-state gate: this change never resumes the
// historical run 01M9JZSN8HV6DVH6FX7DKPA85H or writes factory state.
// These gates cannot be proven by a unit test or by inventing a final commit.

// A synthetic old-native result; genuine archives are never relabelled.
func honeReadbackLegacy744Case(t *testing.T, verdict, mutation, diagnostic string) {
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
	honeCmd(t, "../..", "go", "build", "-o", bin, "./cmd/mora")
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

// AC-001.1 AC-001.2 AC-001.4 AC-001.6 AC-001.7 AC-003.1 AC-004.1 AC-005.9
func TestHoneReadback744LegacyResultCompatibility(t *testing.T) {
	for _, verdict := range []string{"READY_FOR_HUMAN_REVIEW", "REJECTED", "INCOMPLETE_EVIDENCE"} {
		t.Run(verdict, func(t *testing.T) { honeReadbackLegacy744Case(t, verdict, "", "") })
	}
	for _, tc := range []struct{ mutation, cause string }{
		{"identity", "identity mismatch"}, {"tamper", "changed artifact"}, {"malformed", "malformed"},
		{"missing", "missing artifact"}, {"markers", "ambiguous"}, {"both", "ambiguous"}, {"duplicate", "ambiguous"},
	} {
		t.Run(tc.mutation, func(t *testing.T) { honeReadbackLegacy744Case(t, "REJECTED", tc.mutation, tc.cause) })
	}
	// AC-001.5 AC-001.4: directory name never downgrades a marked Drona result.
	for _, tc := range []struct{ name, cause string }{
		{"manifest.json", "Drona archive: missing artifact manifest.json"},
		{"records.jsonl", "Drona archive: missing artifact records.jsonl"},
		{"report.md", "Drona archive: missing artifact report.md"},
		{"version", "unsupported Drona format version"},
	} {
		t.Run("Drona-under-hone-"+tc.name, func(t *testing.T) {
			state := t.TempDir()
			dir := filepath.Join(state, "hone", "fixture-run")
			for _, name := range []string{"result.json", "manifest.json", "records.jsonl", "report.md"} {
				data, err := os.ReadFile(filepath.Join("testdata/hone/readback-744/drona-real-format", name))
				if err != nil {
					t.Fatal(err)
				}
				honeMustWrite(t, filepath.Join(dir, name), string(data))
			}
			if tc.name == "version" {
				path := filepath.Join(dir, "result.json")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var result map[string]any
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				result["v"] = 99
				data, err = json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				honeMustWrite(t, path, string(data))
			} else if err := os.Remove(filepath.Join(dir, tc.name)); err != nil {
				t.Fatal(err)
			}
			before := honeSnapshot(t, state)
			var out bytes.Buffer
			err := honeShow(&out, state, "fixture-run")
			code, ok := ExitCodeFor(err)
			if !ok || code != 70 || !strings.Contains(out.String(), tc.cause) {
				t.Fatalf("%v %s", err, out.String())
			}
			if !reflect.DeepEqual(before, honeSnapshot(t, state)) {
				t.Fatal("show wrote archive")
			}
		})
	}

}

// AC-002.5: affirmative matching remains ordinary substring matching.
func TestHone744MissingObservationBoundary(t *testing.T) {
	task := honeTask{}
	if err := json.Unmarshal([]byte(`{"assertions":[{"type":"stdout_contains","value":"status=pass"}]}`), &task); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		output string
		pass   bool
	}{
		{"xstatus=pass-extra", true}, {"status=fail", false},
		{"xstatus=fail", false}, {"", false}, {"no status", false},
	} {
		if honeAssertions(task, honeObservation{Stdout: tc.output}, t.TempDir()) != tc.pass {
			t.Fatalf("output %q", tc.output)
		}
	}
}
