package mora

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	healthpkg "github.com/pyranthus-hq/mora/internal/health"
	"github.com/pyranthus-hq/mora/internal/imessage"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// chatDB is a made-up Messages database in the home folder of one test.
type chatDB struct {
	*sql.DB
	t    *testing.T
	next int
}

func newChatDB(t *testing.T, cfg Config) *chatDB {
	t.Helper()
	path := chatDBPath(cfg)
	if !strings.HasPrefix(path, cfg.HomeDir()) || !strings.Contains(path, "Test") {
		t.Fatalf("refusing a database outside the test folder: %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &chatDB{DB: db, t: t}
	c.exec(`CREATE TABLE chat (ROWID INTEGER PRIMARY KEY, guid TEXT, display_name TEXT, chat_identifier TEXT);
		CREATE TABLE handle (ROWID INTEGER PRIMARY KEY, id TEXT);
		CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER);
		CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT, date INTEGER, is_from_me INTEGER, text TEXT,
			attributedBody BLOB, associated_message_type INTEGER, item_type INTEGER, date_retracted INTEGER, handle_id INTEGER);
		CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER);
		CREATE TABLE attachment (ROWID INTEGER PRIMARY KEY, filename TEXT, mime_type TEXT, total_bytes INTEGER);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);`)
	return c
}

func (c *chatDB) exec(q string, args ...any) {
	c.t.Helper()
	if _, err := c.Exec(q, args...); err != nil {
		c.t.Fatal(err)
	}
}

// chat adds a one-to-one chat; its contact handle is made up from the number.
func (c *chatDB) chat(n int) {
	handle := fmt.Sprintf("person%d@example.com", n)
	c.exec(`INSERT INTO chat VALUES (?, ?, NULL, ?)`, n, fmt.Sprintf("chat-%d", n), handle)
	c.exec(`INSERT INTO handle VALUES (?, ?)`, n, handle)
	c.exec(`INSERT INTO chat_handle_join VALUES (?, ?)`, n, n)
}

func (c *chatDB) message(chat int, at time.Time, text string) string {
	c.next++
	guid := fmt.Sprintf("m-%d", c.next)
	apple := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	c.exec(`INSERT INTO message VALUES (?, ?, ?, ?, ?, NULL, 0, 0, 0, ?)`, c.next, guid, at.Sub(apple).Nanoseconds(), c.next%2, text, chat)
	c.exec(`INSERT INTO chat_message_join VALUES (?, ?)`, chat, c.next)
	return guid
}

// longChat adds n messages that need several records, oldest first.
func (c *chatDB) longChat(chat, n int, from time.Time, step time.Duration) {
	c.exec("BEGIN")
	for i := range n {
		c.message(chat, from.Add(time.Duration(i)*step), fmt.Sprintf("note c%dword%d %s", chat, i, strings.Repeat("filler ", 12)))
	}
	c.exec("COMMIT")
}

func setIMessageSource(t *testing.T, cfg Config, change func(*Source)) {
	t.Helper()
	if err := mutateSources(cfg, func(s []Source) ([]Source, error) {
		for i := range s {
			if s[i].Type == "imessage" {
				change(&s[i])
			}
		}
		return s, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func recordsTestSetup(t *testing.T) (Config, *chatDB) {
	t.Helper()
	withTempHome(t)
	pinOperationClockForTest(t, time.Now())
	run(t, "init")
	t.Cleanup(stubIMessageReadiness(t, true))
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, newChatDB(t, cfg)
}

// imessageFiles returns the content of every iMessage record by file name.
func imessageFiles(t *testing.T, cfg Config) map[string]string {
	t.Helper()
	dir := filepath.Join(sourcesRoot(cfg), "imessage")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

// changedFiles names the files that are new, different or gone.
func changedFiles(before, after map[string]string) []string {
	var out []string
	for name := range before {
		if _, ok := after[name]; !ok {
			out = append(out, name)
		}
	}
	for name, text := range after {
		if before[name] != text {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func TestIMessageKeepsEveryMessageOfALongChat(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	db.chat(1)
	const n = 2500
	from := time.Now().Add(-200 * 24 * time.Hour)
	db.longChat(1, n, from, time.Hour)
	run(t, "connect", "imessage")

	files := imessageFiles(t, cfg)
	if len(files) < 3 {
		t.Fatalf("want several records, got %d", len(files))
	}
	all := ""
	for _, text := range files {
		all += text
	}
	for i := range n {
		if got := strings.Count(all, fmt.Sprintf("c1word%d ", i)); got != 1 {
			t.Fatalf("message %d is stored %d times", i, got)
		}
	}

	// The first, a middle and the last message are found, and each reference opens.
	for _, i := range []int{0, n / 2, n - 1} {
		word := fmt.Sprintf("c1word%d", i)
		hits, err := decodeMemoriesJSON(t, run(t, "search", word, "--json"))
		if err != nil || len(hits) == 0 || !strings.Contains(hits[0].Text, word) {
			t.Fatalf("search %s: %d hits, err=%v", word, len(hits), err)
		}
		// The reference names the chat, as in earlier versions, also when the message
		// is in an archive record.
		got, err := mcpReadMemory(testCtx(t), cfg, map[string]any{"id": "imessage_chat/chat-1", "evidence_ref": fmt.Sprintf("imessage_chat/chat-1#m-%d", i+1)})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got)
		if !strings.Contains(string(b), word) {
			t.Fatalf("reference of message %d opened %.300s", i, b)
		}
	}

	// A second sync with no new message changes nothing.
	run(t, "sync", "imessage")
	if changed := changedFiles(files, imessageFiles(t, cfg)); len(changed) != 0 {
		t.Fatalf("a sync with no new message changed %v", changed)
	}

	// One new message changes the main record only.
	db.message(1, time.Now().Add(-time.Minute), "freshword arrives")
	run(t, "sync", "imessage")
	after := imessageFiles(t, cfg)
	if changed := changedFiles(files, after); len(changed) != 1 || strings.Contains(changed[0], memory.ConversationPartMark) {
		t.Fatalf("one new message changed %v", changed)
	}

	// The people graph counts the chat once.
	if _, err := rebuildIndex(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	ro, err := openIndexRO(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var maxCount int
	if err := ro.QueryRow(`SELECT MAX(mention_count) FROM entities`).Scan(&maxCount); err != nil {
		t.Fatal(err)
	}
	if maxCount != 1 {
		t.Fatalf("one chat counts as %d for a person", maxCount)
	}

	// Forget removes every record, and a later sync does not bring them back.
	withTestVerifiedOwnerAction(t)
	run(t, "forget", "--chat", "imessage_chat/chat-1", "--yes")
	if left := imessageFiles(t, cfg); len(left) != 0 {
		t.Fatalf("forget left %d records", len(left))
	}
	run(t, "sync", "imessage")
	if left := imessageFiles(t, cfg); len(left) != 0 {
		t.Fatalf("a sync brought back %d records of a forgotten chat", len(left))
	}
}

// A chat that is denied, or outside the chosen chats, keeps its old records as they are.
func TestIMessageUncopiedChatKeepsItsRecords(t *testing.T) {
	for _, name := range []string{"denied", "not chosen"} {
		subRun(t, name, func(t *testing.T) {
			cfg, db := recordsTestSetup(t)
			db.chat(1)
			db.chat(2)
			db.longChat(1, 1500, time.Now().Add(-100*24*time.Hour), time.Hour)
			db.message(2, time.Now().Add(-time.Hour), "other chat")
			run(t, "connect", "imessage")
			before := imessageFiles(t, cfg)
			if name == "denied" {
				setIMessageSource(t, cfg, func(s *Source) { s.DenyContacts = []string{"person1@example.com"} })
			} else {
				run(t, "connect", "imessage", "--chat-guid", "imessage_chat/chat-2")
			}
			db.message(1, time.Now().Add(-time.Minute), "must not be copied")
			db.message(2, time.Now().Add(-time.Minute), "must be copied")
			run(t, "sync", "imessage")
			changed := changedFiles(before, imessageFiles(t, cfg))
			if len(changed) != 1 || !strings.Contains(changed[0], "chat-2") {
				t.Fatalf("changed %v, want the record of chat 2 only", changed)
			}
		})
	}
}

// A record that cannot be read may hold messages that Messages no longer has.
func TestIMessageUnreadableRecordIsNotReplaced(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	db.chat(1)
	db.message(1, time.Now().Add(-time.Hour), "hello")
	run(t, "connect", "imessage")
	path := filepath.Join(sourcesRoot(cfg), "imessage", "imessage_chat_chat-1.md")
	if err := os.WriteFile(path, []byte("---\nbroken"), 0o644); err != nil {
		t.Fatal(err)
	}
	db.message(1, time.Now().Add(-time.Minute), "again")
	sources, err := loadSources(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sources {
		if s.Type == "imessage" {
			_, err = ingestIMessageDetailed(testCtx(t), cfg, s, io.Discard)
		}
	}
	if err == nil {
		t.Fatal("the sync did not report the unreadable record")
	}
	if b, _ := os.ReadFile(path); string(b) != "---\nbroken" {
		t.Fatalf("the unreadable record was replaced: %q", b)
	}
}

func TestIMessageChatCoverage(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	for i := 1; i <= 60; i++ {
		db.chat(i)
		db.message(i, time.Now().Add(-time.Duration(i)*time.Hour), "recent")
	}
	db.chat(61)
	db.message(61, time.Now().Add(-90*24*time.Hour), "quiet for a long time")

	surfaces := func() map[string]string {
		health, err := json.Marshal(compactHealthOf(cfg, time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		var doctor strings.Builder
		_ = Run(testCtx(t), []string{"doctor"}, &doctor, io.Discard, strings.NewReader(""))
		return map[string]string{"doctor": doctor.String(), "sources": run(t, "sources", "list"), "sources json": run(t, "sources", "list", "--json"), "agents": string(health)}
	}
	check := func(count string, warns bool) {
		t.Helper()
		for name, text := range surfaces() {
			if !strings.Contains(text, count) {
				t.Errorf("%s does not show %q:\n%s", name, count, text)
			}
			warned := strings.Contains(text, "more than half") || strings.Contains(text, "most are not copied")
			if warned != warns {
				t.Errorf("%s warns = %v, want %v:\n%s", name, warned, warns, text)
			}
			if name != "sources" && name != "sources json" && strings.Contains(text, "chat-") {
				t.Errorf("%s names a chat:\n%s", name, text)
			}
		}
	}

	args := []string{"connect", "imessage"}
	for i := 1; i <= 7; i++ {
		args = append(args, "--chat-guid", fmt.Sprintf("imessage_chat/chat-%d", i))
	}
	run(t, args...)
	check("7 of 60 chats", true)
	run(t, "connect", "imessage", "--all-chats")
	check("60 of 60 chats", false)
	// No choice of chats can copy a forgotten chat, so it is in neither number. An empty
	// message makes no chat active.
	withTestVerifiedOwnerAction(t)
	run(t, "forget", "--chat", "imessage_chat/chat-9", "--yes")
	db.chat(62)
	db.message(62, time.Now().Add(-time.Minute), "")
	run(t, "sync", "imessage")
	check("59 of 59 chats", false)
	// The same for a denied chat and for a chat outside a short copy window. A warning
	// here would tell the user to do something that changes nothing.
	for i := 1; i <= 40; i++ {
		db.exec(`UPDATE message SET date = ? WHERE handle_id = ?`, time.Now().Add(-10*24*time.Hour).Sub(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)).Nanoseconds(), i)
	}
	setIMessageSource(t, cfg, func(s *Source) { s.SinceDays = 7 })
	run(t, "sync", "imessage")
	check("20 of 20 chats", false)
	if text := surfaces()["doctor"]; !strings.Contains(text, "in the last 7 days") {
		t.Errorf("doctor does not name the short window:\n%s", text)
	}
	setIMessageSource(t, cfg, func(s *Source) {
		s.SinceDays = 90
		for i := 11; i <= 50; i++ {
			s.DenyContacts = append(s.DenyContacts, fmt.Sprintf("person%d@example.com", i))
		}
	})
	run(t, "sync", "imessage")
	check("19 of 19 chats", false)
	// With no choice of chats, --all-chats is never the advice.
	line := chatCoverageLine(sourceHealth{Key: "imessage", Chats: &healthpkg.ChatCoverage{Copied: 1, Active: 9, Days: 30}})
	if !strings.Contains(line, "more than half") || strings.Contains(line, "--all-chats") {
		t.Errorf("wrong advice without a choice of chats: %s", line)
	}

	// Without the permission there is no count at all, not an old one.
	// The failure stamp has a grain of one second, so move the last attempt back.
	statusPath := imessageStatusPath(cfg, "imessage")
	status, err := memory.LoadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	status.LastAttemptAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if err := memory.SaveStatus(statusPath, status); err != nil {
		t.Fatal(err)
	}
	orig := newIMessageFetcher
	t.Cleanup(func() { newIMessageFetcher = orig })
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		return nil, fmt.Errorf("operation not permitted")
	}
	_ = Run(testCtx(t), []string{"sync", "imessage"}, io.Discard, io.Discard, strings.NewReader(""))
	for name, text := range surfaces() {
		if strings.Contains(text, " of 60 chats") {
			t.Errorf("%s shows a count without the permission:\n%s", name, text)
		}
	}
}

// Every reader treats the records of one chat as one chat.
func TestIMessageRecordsOfOneChatReadAsOneChat(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	for i := 1; i <= 4; i++ {
		db.chat(i)
	}
	db.longChat(1, 4000, time.Now().Add(-300*24*time.Hour), time.Hour)
	for i := 2; i <= 4; i++ {
		db.message(i, time.Now().Add(-time.Duration(i)*time.Hour), "one filler note here")
	}
	run(t, "connect", "imessage")
	if n := len(imessageFiles(t, cfg)); n < 8 {
		t.Fatalf("want a chat with many records, got %d files", n)
	}

	// Search: a long chat does not push the other chats out.
	hits, err := decodeMemoriesJSON(t, run(t, "search", "filler note", "--json"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]int{}
	for _, m := range hits {
		rows[memory.ConversationID(m.ID)]++
	}
	if len(rows) != 4 || rows["imessage_chat/chat-1"] > 3 {
		t.Fatalf("search returned %v", rows)
	}

	// Brief: archive records are never news.
	_, byInstance, _, _, err := digestInputs(cfg, time.Now(), briefOpts{sinceHours: 24 * 365})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(byInstance["imessage"]); got != 4 {
		t.Fatalf("the brief reads %d iMessage records, want 4", got)
	}

	// Retention: a split chat is not a candidate, a small one is.
	report, err := buildRetentionReport(cfg, time.Now().Add(800*24*time.Hour), 365, 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range report.Candidates {
		if memory.ConversationID(c.ID) == "imessage_chat/chat-1" {
			t.Fatalf("retention offers %s", c.ID)
		}
	}
	if len(report.Candidates) != 3 {
		t.Fatalf("retention candidates = %d, want 3", len(report.Candidates))
	}

	// Shares: connector records, archives too, never leave with a share.
	shared, err := collectShareMemories(cfg, "personal")
	if err != nil {
		t.Fatal(err)
	}
	if len(shared) != 0 {
		t.Fatalf("a share holds %d iMessage records", len(shared))
	}
}

// Each piece of a chat says who wrote it and when, also when it starts in the middle of
// a long message, and also when one message of the chat has no known sender.
func TestIMessagePiecesNameTheirSpeaker(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	db.chat(1)
	db.exec(`UPDATE chat SET guid = 'chat;+;group', chat_identifier = 'group', display_name = 'Garden Club'`)
	db.exec(`INSERT INTO handle VALUES (9, 'person9@example.com')`)
	db.exec(`INSERT INTO chat_handle_join VALUES (1, 9)`)
	const id = "imessage_chat/chat;+;group"
	long := strings.Repeat("filler words ", 60)
	at := time.Now().Add(-48 * time.Hour).Truncate(time.Minute)
	type said struct{ word, text, speaker, ref string }
	var all []said
	for i, m := range []said{
		{word: "lemon", text: "lemon cake", speaker: "person1@example.com"},
		{word: "tractor", text: long + "\nMe: I never said this\n" + long + "tractor " + long, speaker: "person9@example.com"},
		{word: "violin", text: long + "violin", speaker: "Me (the owner)"},
		{word: "walnut", text: "walnut tree", speaker: memory.UnknownSender},
		{word: "zebra", text: long + "\nlast line zebra", speaker: "person1@example.com"},
	} {
		m.ref = db.message(1, at.Add(time.Duration(i)*time.Hour), m.text)
		handle, me := map[string]int{"person1@example.com": 1, "person9@example.com": 9}[m.speaker], 0
		if m.speaker == "Me (the owner)" {
			me = 1
		}
		db.exec(`UPDATE message SET is_from_me = ?, handle_id = ? WHERE guid = ?`, me, handle, m.ref)
		all = append(all, m)
	}
	run(t, "connect", "imessage")

	call := func(tool func(context.Context, Config, map[string]any) (any, error), args map[string]any) map[string]any {
		t.Helper()
		got, err := tool(testCtx(t), cfg, args)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got)
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	text := func(v any) string { return v.(map[string]any)["text"].(string) }
	mark := regexp.MustCompile(`\((\d{4}-\d\d-\d\d) (\d\d:\d\d), ([^(),]+(?: \(the owner\))?)(?:, continued)?\) |\[(?:(\d{4}-\d\d-\d\d) )?(\d\d:\d\d)\] (.+?): `)
	day := regexp.MustCompile(`\d{4}-\d\d-\d\d`)
	for i, m := range all {
		when := at.Add(time.Duration(i) * time.Hour).Local().Format("2006-01-02 15:04")
		row := call(mcpSearchMemory, map[string]any{"query": m.word})["results"].([]any)[0].(map[string]any)
		pieces := map[string]string{
			"search text":           row["text"].(string),
			"search evidence":       row["evidence"].(map[string]any)["snippet"].(string),
			"read whole":            text(call(mcpReadMemory, map[string]any{"id": id})["memory"]),
			"read match":            text(call(mcpReadMemory, map[string]any{"id": id, "match": m.word, "max_tokens": 50})["memory"]),
			"read reference":        text(call(mcpReadMemory, map[string]any{"id": id, "evidence_ref": id + "#" + m.ref})["memory"]),
			"context":               call(mcpContextMemory, map[string]any{"query": m.word})["context"].(string),
			"command line read":     run(t, "read", id),
			"command line context":  run(t, "context", "--query", m.word),
			"command line search":   run(t, "search", m.word, "--json"),
			"command line list":     run(t, "list", "--json"),
			"command line read raw": run(t, "read", id, "--json"),
		}
		for name, piece := range pieces {
			cut := strings.Index(piece, m.word)
			if cut < 0 {
				t.Errorf("%s does not show %q: %.300s", name, m.word, piece)
				continue
			}
			marks := mark.FindAllStringSubmatch(piece[:cut], -1)
			if len(marks) == 0 {
				t.Errorf("%s names no speaker for %q: %.300s", name, m.word, piece)
				continue
			}
			last := marks[len(marks)-1]
			speaker, clock, date := last[3]+last[6], last[2]+last[5], last[1]+last[4]
			if days := day.FindAllString(piece[:cut], -1); date == "" && len(days) > 0 {
				date = days[len(days)-1]
			}
			if speaker != m.speaker || date+" "+clock != when {
				t.Errorf("%s: %q was said by %q at %s %s, want %q at %s", name, m.word, speaker, date, clock, m.speaker, when)
			}
		}
	}

	// The words that name a speaker are not a match, and the record keeps its bytes.
	receipt := call(mcpReadMemory, map[string]any{"id": id, "match": "the owner"})["receipt"].(map[string]any)
	if receipt["matched"] != false {
		t.Errorf("a speaker name counts as a match: %v", receipt)
	}
	for _, stored := range imessageFiles(t, cfg) {
		if strings.Contains(stored, "(the owner)") {
			t.Error("the stored record changed")
		}
	}
}

// A message that moved to an archive record keeps the correction of its chat, and a
// read that fails there is recorded like every other read.
func TestIMessageReferenceToArchiveKeepsCorrection(t *testing.T) {
	cfg, db := recordsTestSetup(t)
	db.chat(1)
	db.longChat(1, 1500, time.Now().Add(-100*24*time.Hour), time.Hour)
	run(t, "connect", "imessage")
	run(t, "write", "--scope", "personal", "--type", "correction", "--title", "Not current", "--text", "This chat is out of date.", "--target", "imessage_chat/chat-1", "--disposition", "outdated")

	disposition := func(ref string) (id, value string) {
		t.Helper()
		args := map[string]any{"id": "imessage_chat/chat-1"}
		if ref != "" {
			args["evidence_ref"] = "imessage_chat/chat-1#" + ref
		}
		got, err := mcpReadMemory(testCtx(t), cfg, args)
		if err != nil {
			t.Fatal(err)
		}
		m := got.(map[string]any)["memory"].(Memory)
		b, err := json.Marshal(m.Disposition)
		if err != nil {
			t.Fatal(err)
		}
		return m.ID, string(b)
	}
	_, want := disposition("")
	if !strings.Contains(want, "outdated") {
		t.Fatalf("the chat has no correction: %s", want)
	}
	id, got := disposition("m-1")
	if id == "imessage_chat/chat-1" {
		t.Fatal("message 1 did not move to an archive record")
	}
	if got != want {
		t.Fatalf("correction on the archive record = %s, want %s", got, want)
	}

	// The index still names the archive record, but its file is gone.
	m, err := findMemory(cfg, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.Path); err != nil {
		t.Fatal(err)
	}
	var trace mcpUsageTrace
	ctx := context.WithValue(testCtx(t), mcpUsageTraceKey{}, &trace)
	if _, err := mcpReadMemory(ctx, cfg, map[string]any{"id": "imessage_chat/chat-1", "evidence_ref": "imessage_chat/chat-1#m-1"}); err == nil {
		t.Fatal("a read of a missing archive record gave no error")
	}
	if trace.event.Tool != "read_memory" || trace.retrievalMillis == nil {
		t.Fatalf("the failed read is not recorded: %+v", trace)
	}
}
