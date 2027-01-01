package mora

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type frictionBench struct {
	t             *testing.T
	one, two, out string // bound to project:one, bound to project:two, unbound
}

func newFrictionBench(t *testing.T) frictionBench {
	t.Helper()
	withTempHome(t)
	for _, key := range []string{"MORA_AGENT_SESSION", "MORA_EMBEDDER", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID"} {
		t.Setenv(key, "")
	}
	b := frictionBench{t: t, one: t.TempDir(), two: t.TempDir(), out: t.TempDir()}
	run(t, "init")
	run(t, "config", "mcp-write-policy", "tentative")
	run(t, "project", "bind", "--scope", "project:one", b.one)
	run(t, "project", "bind", "--scope", "project:two", b.two)
	return b
}

func (b frictionBench) try(dir, stdin string, args ...string) (string, error) {
	b.t.Helper()
	b.t.Chdir(dir)
	var out, stderr bytes.Buffer
	err := Run(testCtx(b.t), append([]string{"friction"}, args...), &out, &stderr, strings.NewReader(stdin))
	return out.String(), err
}

func (b frictionBench) ok(dir string, args ...string) string {
	b.t.Helper()
	out, err := b.try(dir, "", args...)
	if err != nil {
		b.t.Fatalf("friction %v: %v", args, err)
	}
	return out
}

func (b frictionBench) log(dir string, args ...string) string {
	b.t.Helper()
	var r struct{ Memory Memory }
	b.decode(b.ok(dir, append([]string{"log"}, args...)...), &r)
	if r.Memory.ID == "" {
		b.t.Fatalf("log saved nothing: %v", args)
	}
	return r.Memory.ID
}

func (b frictionBench) recall(dir string, args ...string) []frictionRecallRow {
	b.t.Helper()
	var r struct{ Results []frictionRecallRow }
	b.decode(b.ok(dir, append([]string{"recall"}, args...)...), &r)
	if r.Results == nil {
		b.t.Fatalf("recall %v gave null in place of a list", args)
	}
	return r.Results
}

func (b frictionBench) decode(raw string, v any) {
	b.t.Helper()
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		b.t.Fatalf("decode %s: %v", raw, err)
	}
}

func TestFrictionToolingIsSharedAndProjectsAreNot(t *testing.T) {
	b := newFrictionBench(t)
	tool := b.log(b.one, "Browser helper zebrafish closes at once", "--scope", "project:tooling", "--kind", "tool")
	own := b.log(b.one, "Quokka importer drops the last row")
	rows := b.recall(b.two, "zebrafish")
	if len(rows) != 1 || rows[0].ID != tool || rows[0].Scope != frictionToolingScope || rows[0].Provenance != "authored" || rows[0].Trust != "tentative" {
		t.Fatalf("tool problem not shared or not labelled: %+v", rows)
	}
	for _, q := range []string{"quokka importer", own} {
		if rows := b.recall(b.two, q); len(rows) != 0 {
			t.Fatalf("project two saw a problem of project one: %+v", rows)
		}
		if rows := b.recall(b.one, q); len(rows) != 1 || rows[0].Scope != "project:one" {
			t.Fatalf("project one lost its own problem: %+v", rows)
		}
	}
	for _, args := range [][]string{{"log", "x y z", "--scope", "project:one"}, {"recall", "--scope", "project:one", "quokka"}, {"repeats", "--scope", "project:one"},
		{"log", "x y z", "--scope", "global"}, {"recover", own, "--outcome", "worked", "--summary", "s", "--applies-when", "a", "--source", "task:1"}} {
		if out, err := b.try(b.two, "", args...); err == nil {
			t.Fatalf("project two reached another scope with %v: %s", args, out)
		}
	}
	// A fix for a shared problem joins it without a scope flag, from any project.
	b.ok(b.two, "recover", tool, "--outcome", "worked", "--summary", "Restart the helper", "--applies-when", "it closes", "--source", "file:/tmp/a b/log.txt", "--source", "task:9")
	rows = b.recall(b.one, tool)
	if len(rows) != 1 || rows[0].Fix != "worked" || len(rows[0].Recoveries) != 1 || !slices.Equal(rows[0].Recoveries[0].MoreEvidence, []string{"task:9"}) {
		t.Fatalf("fix did not join the shared problem: %+v", rows)
	}
	// Only friction opens up: a normal note in the tooling scope stays out.
	run(t, "write", "--scope", frictionToolingScope, "--title", "zebrafish note", "--text", "zebrafish")
	if rows := b.recall(b.two, "zebrafish"); len(rows) != 1 {
		t.Fatalf("a normal note reached friction recall: %+v", rows)
	}
	// Normal scoped search is as strict as before.
	res, err := defaultSearchForMCP(testCtx(t), mustConfig(t), "quokka", "project:two", 10, searchFilters{})
	if err != nil || len(res.Results) != 0 {
		t.Fatalf("scoped search leaked: %+v %v", res.Results, err)
	}
}

func TestFrictionRecallRanksByRareWords(t *testing.T) {
	b := newFrictionBench(t)
	if rows := b.recall(b.one, "anything at all"); len(rows) != 0 {
		t.Fatalf("empty store: %+v", rows)
	}
	for i, s := range []string{
		"Review of the parser stops early", "Review of the login page shows an old picture", "Review tool hides the walrus warning",
		"Review of the invoice total rounds down", "Review of the calendar skips Monday", "Review of the walnut export loses names",
	} {
		b.log(b.one, s, "--source", fmt.Sprintf("task:%d", i))
	}
	for _, q := range []string{"review", "review the billing contract", "please run a review tomorrow"} {
		if rows := b.recall(b.one, q); len(rows) != 0 {
			t.Fatalf("%q matched on one common word: %+v", q, rows)
		}
	}
	rows := b.recall(b.one, "review why the walrus is gone")
	if len(rows) != 1 || !strings.Contains(rows[0].Report.Symptom, "walrus") || rows[0].Fix != "no fix known" || !rows[0].DefectOpen {
		t.Fatalf("rare word did not find its report: %+v", rows)
	}
	id := rows[0].ID
	fix := func(at, outcome, summary string) {
		if out, err := b.try(b.one, fmt.Sprintf(`{"report_id":%q,"author":"a","source":"s","evidence":"card:1","at":%q,"outcome":%q,"summary":%q,"applies_when":"always"}`, id, at, outcome, summary), "recover"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	for _, step := range []struct{ at, outcome, want string }{
		{"2026-01-01T00:00:00Z", "failed", "no fix known"},
		{"2026-01-02T00:00:00Z", "worked", "worked"},
		{"2026-01-03T00:00:00Z", "counterexample", "worked once, later failed or disproved"},
	} {
		fix(step.at, step.outcome, "Tried the marmot switch")
		if rows := b.recall(b.one, "marmot"); len(rows) != 1 || rows[0].Fix != step.want {
			t.Fatalf("after %s: %+v", step.outcome, rows)
		}
	}
	// Repeats of one problem share all their words, so none of them is rare.
	for range 4 {
		b.log(b.one, "Gizmo exporter truncates umlauts")
	}
	if rows := b.recall(b.one, "gizmo exporter truncates umlauts"); len(rows) != 4 {
		t.Fatalf("repeated problem not found: %+v", rows)
	}
}

func TestFrictionRepeats(t *testing.T) {
	b := newFrictionBench(t)
	entry := func(at, extra string) {
		in := fmt.Sprintf(`{"author":"a","source":"s","evidence":"card:1","symptom":"Something odd happened","expected":"not that","at":%q%s}`, at, extra)
		if out, err := b.try(b.one, in, "log"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	entry("2026-01-01T00:00:00Z", "") // the shape of a record from before these fields
	for _, at := range []string{"2026-01-05T00:00:00Z", "2026-01-02T00:00:00Z", "2026-02-01T00:00:00Z"} {
		entry(at, `,"category":"tool","signature":"cli-hang"`)
	}
	if out, err := b.try(b.one, `{"author":"a","source":"s","evidence":"card:1","symptom":"Docs lie","at":"2026-02-02T00:00:00Z"}`, "log", "--category", "docs", "--signature", "docs-old"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	type reply struct {
		Results []frictionRepeat
		Without int `json:"without_signature"`
	}
	var all, late reply
	b.decode(b.ok(b.one, "repeats"), &all)
	want := []frictionRepeat{
		{"project:one", "cli-hang", "tool", 3, "2026-01-02T00:00:00Z", "2026-02-01T00:00:00Z"},
		{"project:one", "docs-old", "docs", 1, "2026-02-02T00:00:00Z", "2026-02-02T00:00:00Z"},
	}
	if !slices.Equal(all.Results, want) || all.Without != 1 {
		t.Fatalf("counts: %+v", all)
	}
	b.decode(b.ok(b.one, "repeats", "--since", "2026-01-31"), &late)
	if len(late.Results) != 2 || late.Results[0].Count != 1 || late.Without != 0 {
		t.Fatalf("--since: %+v", late)
	}
	if first, second := b.ok(b.one, "repeats"), b.ok(b.one, "repeats"); first != second {
		t.Fatal("output is not stable")
	}
	for _, args := range [][]string{{"--category", "nope"}, {"--signature", "has space"}, {"--kind", "nope"}, {"--kind", "tool", "--category", "tool"}} {
		if _, err := b.try(b.one, "", append([]string{"log", "a problem"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := b.try(b.one, "", "repeats", "--since", "soon"); err == nil {
		t.Fatal("accepted a bad --since")
	}
}

// The forms agents pass to Drona today, unchanged.
func TestFrictionTakesDronaArguments(t *testing.T) {
	b := newFrictionBench(t)
	id := b.log(b.one, "Tool\nbreaks  oddly", "--kind", "stale-memory", "--expected", "it works", "--task", "ship it", "--scope", "project:one", "--source", "file:/tmp/x y.txt", "--json")
	row := b.recall(b.one, id)[0]
	if r := row.Report; r.Symptom != "Tool breaks oddly" || r.Category != "memory" || r.Expected != "it works" || r.Task != "ship it" || r.Evidence != "file:/tmp/x y.txt" || r.Author != "agent" {
		t.Fatalf("lost an argument: %+v", r)
	}
	b.ok(b.one, "recover", id, "--outcome", "failed", "--summary", "no luck", "--source", "mora:mem_1", "--applies-when", "Mondays", "--scope", "project:one", "--json")
	if row := b.recall(b.one, id)[0]; len(row.Recoveries) != 1 || row.Recoveries[0].Outcome != "failed" {
		t.Fatalf("recovery: %+v", row)
	}
	// Without --source the report points at the folder, as Drona does.
	bare := b.log(b.one, "Bare problem report")
	if r := b.recall(b.one, bare)[0].Report; !strings.HasPrefix(r.Evidence, "file:"+string(filepath.Separator)) && os.PathSeparator == '/' {
		t.Fatalf("evidence: %q", r.Evidence)
	}
	if _, err := b.try(b.one, "", "log", "leak", "--expected", "AKIA"+"ABCDEFGHIJKLMNOP"); err == nil {
		t.Fatal("saved a credential")
	}
}

func TestRecallFindsAReportOfCommonWordsByItsText(t *testing.T) {
	b := newFrictionBench(t)
	id := b.log(b.one, "Tests fail on build", "--expected", "green")
	b.log(b.one, "Build tool fails the release")
	for _, q := range []string{"tests fail on build", "build: failed test"} {
		if rows := b.recall(b.one, q); len(rows) != 1 || rows[0].ID != id {
			t.Errorf("%q: %+v", q, rows)
		}
	}
	for _, q := range []string{"tests fail", "tests fail on build in review"} {
		if rows := b.recall(b.one, q); len(rows) != 0 {
			t.Errorf("%q is a weak match: %+v", q, rows)
		}
	}
}
