package mora

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/activity"
)

func TestAuthoredEventCLIAndMCPOptIn(t *testing.T) {
	cfg := seedRecencyVault(t)
	run(t, "write", "--title", "authored probe", "--text", "synthetic probe")
	// Compare flag-off receipts for the same window, including its precise bounds.
	now := time.Now()
	oldClock := briefClock
	briefClock = func() time.Time { return now }
	t.Cleanup(func() { briefClock = oldClock })
	decode := func(raw string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	off := run(t, "list", "--event-since-hours", "24", "--json")
	explicitOff := run(t, "list", "--event-since-hours", "24", "--include-authored-writes=false", "--json")
	if off != explicitOff {
		t.Fatal("false changed bytes")
	}
	if rows := decode(off)["memories"]; rows != nil && len(rows.([]any)) != 0 {
		t.Fatal("default admitted authored record")
	}
	on := decode(run(t, "list", "--event-since-hours", "24", "--include-authored-writes", "--limit", "1", "--json"))
	rows := on["memories"].([]any)
	if len(rows) != 1 || on["include_authored_writes"] != true {
		t.Fatalf("opt-in=%+v", on)
	}
	row := rows[0].(map[string]any)
	if row["event_source"] != "authored_write" || !sameAuthoredInstant(t, row["event_at"].(string), row["created_at"].(string)) {
		t.Fatalf("projection=%+v", row)
	}
	for _, key := range []string{"event_since_hours", "since_hours"} {
		result, err := mcpListMemory(testCtx(t), cfg, map[string]any{key: 24, "include_authored_writes": true})
		if err != nil {
			t.Fatal(err)
		}
		out := result.(map[string]any)
		rr := out["memories"].([]Memory)
		if len(rr) != 1 || rr[0].EventSource != "authored_write" || !sameAuthoredInstant(t, rr[0].EventAt, rr[0].CreatedAt) || out["include_authored_writes"] != true {
			t.Fatalf("MCP lost projection: %+v", out)
		}
	}
	for _, args := range []map[string]any{{"include_authored_writes": true}, {"event_since_hours": 24, "include_authored_writes": "true"}, {"event_since_hours": 24, "include_authored_writes": nil}} {
		if _, err := mcpListMemory(testCtx(t), cfg, args); err == nil {
			t.Fatalf("accepted %+v", args)
		}
	}
	if err := Run(testCtx(t), []string{"list", "--include-authored-writes"}, io.Discard, io.Discard, strings.NewReader("")); err == nil {
		t.Fatal("accepted opt-in without event window")
	}
}

func TestAuthoredMirrorResyncCanReenterWindow(t *testing.T) {
	cfg := coreBIngestInitCfg(t)
	root := t.TempDir()
	path := filepath.Join(root, "note.md")
	if err := os.WriteFile(path, []byte("synthetic unchanged note"), 0600); err != nil {
		t.Fatal(err)
	}
	source := Source{Name: "codex-memory", Type: "filesystem", Path: root, Scope: "personal"}
	ingest := func() {
		t.Helper()
		if _, err := ingestFilesystemDetailed(testCtx(t), cfg, source, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	ingest()
	id := "src_" + ContentHash(source.Name+":note.md")
	dest := filepath.Join(sourcesRoot(cfg), source.Type, source.Name, id+".md")
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseMemoryBytes(dest, raw)
	if err != nil {
		t.Fatal(err)
	}
	// Model an existing, old imported authored record without waiting a day.
	m.CreatedAt = time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
	body, err := renderMemory(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	opts := activity.Options{IncludeAuthoredWrites: true}
	if rows := recentSourceEvents([]Memory{m}, time.Now(), 24, 10, opts); len(rows) != 0 {
		t.Fatal("old mirror in window")
	}
	// Force the same unchanged source through the real resync writer by changing mtime.
	if err := os.Chtimes(path, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	ingest()
	raw, err = os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	after, err := parseMemoryBytes(dest, raw)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != m.ID || after.Text != m.Text || after.CreatedAt == m.CreatedAt {
		t.Fatalf("resync did not demonstrate re-dating: %+v", after)
	}
	if rows := recentSourceEvents([]Memory{after}, time.Now(), 24, 10, opts); len(rows) != 1 || rows[0].EventSource != "authored_write" {
		t.Fatalf("expected documented flood risk: %+v", rows)
	}
	if rows := recentSourceEvents([]Memory{after}, time.Now(), 24, 10); len(rows) != 0 {
		t.Fatal("default flood guard changed")
	}
}

func sameAuthoredInstant(t *testing.T, a, b string) bool {
	t.Helper()
	left, err := time.Parse(time.RFC3339Nano, a)
	if err != nil {
		t.Fatal(err)
	}
	right, err := time.Parse(time.RFC3339Nano, b)
	if err != nil {
		t.Fatal(err)
	}
	return left.Equal(right)
}

// Opting into authored event time must not opt into unconfirmed memory. The
// tentative filter must precede the event limit so confirmed rows remain visible.
func TestAuthoredEventsExcludeTentativeBeforeLimit(t *testing.T) {
	useShippedWritePolicyDefault(t)
	withTempHome(t)
	run(t, "init")
	legacyOpenPolicy(t)
	run(t, "write", "--scope", "project:demo", "--type", "fact", "--title", "Confirmed event", "--text", "Confirmed note.")
	cfg := mustConfig(t)
	cfg.MCPWritePolicy = ""
	if err := writeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// Backdate the confirmed note inside the window so every draft is newer.
	confirmed, err := listMemories(cfg, "project:demo", 0)
	if err != nil || len(confirmed) != 1 {
		t.Fatalf("baseline rows = %+v, %v", confirmed, err)
	}
	older := confirmed[0]
	older.CreatedAt = time.Now().Add(-time.Hour).Format(time.RFC3339)
	body, err := renderMemory(older)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mustFindPath(t, cfg, older.ID), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		tentativeMemoryID(t, tentativeServe(t, map[string]any{
			"title": "Draft " + strings.Repeat("x", i+1), "text": "agent draft", "type": "fact", "scope": "project:demo",
		}))
	}
	res, err := mcpListMemory(testCtx(t), cfg, map[string]any{
		"scope": "project:demo", "limit": float64(1), "event_since_hours": 24, "include_authored_writes": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := res.(map[string]any)["memories"].([]Memory)
	if len(rows) != 1 || rows[0].Title != "Confirmed event" || rows[0].EventSource != "authored_write" {
		t.Fatalf("authored event list admitted drafts or lost confirmed row: %+v", rows)
	}

	cliList := func(args ...string) []Memory {
		t.Helper()
		var out struct {
			Memories []Memory `json:"memories"`
		}
		raw := run(t, append([]string{"list", "--scope", "project:demo", "--json"}, args...)...)
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, raw)
		}
		return out.Memories
	}
	event := []string{"--event-since-hours", "24", "--include-authored-writes"}
	for _, limit := range []string{"1", "20"} {
		rows := cliList(append(event, "--limit", limit)...)
		if len(rows) != 1 || rows[0].ID != older.ID || rows[0].EventSource != "authored_write" {
			t.Errorf("CLI event list --limit %s admitted drafts or lost confirmed row: %+v", limit, rows)
		}
	}
	text := run(t, "list", "--event-since-hours", "24", "--include-authored-writes", "--limit", "1")
	if !strings.Contains(text, "Confirmed event") || strings.Contains(text, "Draft ") {
		t.Errorf("CLI event list text admitted drafts or lost confirmed row:\n%s", text)
	}

	// Control: plain list is the owner's own view, so it keeps the newest draft
	// and labels it.
	plain := cliList("--limit", "1")
	if len(plain) != 1 || !strings.HasPrefix(plain[0].Title, "Draft ") || plain[0].Trust != "tentative" {
		t.Errorf("plain list lost the labelled draft: %+v", plain)
	}
	text = run(t, "list", "--limit", "1")
	if !strings.Contains(text, "Draft ") || !strings.Contains(text, "tentative") {
		t.Errorf("plain list text lost the labelled draft:\n%s", text)
	}
}

func TestAuthoredEventsRespectAgentProfile(t *testing.T) {
	seedAgentFixture(t)
	now := time.Date(2026, time.September, 5, 0, 0, 0, 0, time.UTC)
	oldClock := briefClock
	briefClock = func() time.Time { return now }
	t.Cleanup(func() { briefClock = oldClock })
	got, err := callMCPTool(withAgentProfile(testCtx(t), museProfile()), "list_memory", map[string]any{
		"event_since_hours": 120, "include_authored_writes": true, "limit": 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	body := mustJSON(t, got)
	if !strings.Contains(body, "mem_granted") {
		t.Fatalf("missing granted authored event: %s", body)
	}
	for _, leak := range []string{"mem_personal", "personalsecret", "rawsecret", "eywasecret", "gmail_thread/raw1", "eywa/session/raw2"} {
		if strings.Contains(body, leak) {
			t.Fatalf("authored events leaked %q: %s", leak, body)
		}
	}
}
