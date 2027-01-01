package imessage

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pyranthus-hq/mora/internal/memory"
	"github.com/pyranthus-hq/mora/internal/segments"
)

const testBudget = 64 * 1024

// vaultSim keeps records the way the vault does, without the file layer.
type vaultSim struct {
	files map[string]memory.MappedMemory
}

func (v *vaultSim) stored() []memory.Memory {
	var out []memory.Memory
	for _, mm := range v.files {
		out = append(out, memory.Memory{ID: mm.StableID, Provider: mm.Provider, ProviderID: mm.ProviderID, Source: mm.Source, Type: mm.Type,
			Text: strings.TrimSpace(mm.Body), Meta: mm.Meta, ContentHash: mm.ContentHash})
	}
	return out
}

// sync writes at most limit records (limit < 0: all) and returns the changed IDs.
func (v *vaultSim) sync(c convInput, r *Resolver, budget, limit int) []string {
	if v.files == nil {
		v.files = map[string]memory.MappedMemory{}
	}
	var changed []string
	for _, mm := range plan(c, r, v.stored(), budget) {
		if old, ok := v.files[mm.StableID]; ok && old.ContentHash == mm.ContentHash {
			continue
		}
		if limit >= 0 && len(changed) == limit {
			break
		}
		v.files[mm.StableID] = mm
		changed = append(changed, mm.StableID)
	}
	return changed
}

// messages returns the text of each identified message and fails on a double.
func (v *vaultSim) messages(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range v.stored() {
		rows, diag := segments.Derive(m)
		if diag != nil {
			t.Fatalf("%s: %+v", m.ID, diag)
		}
		for _, row := range rows {
			if _, twice := out[row.EvidenceRef]; twice {
				t.Fatalf("%s is in two records", row.EvidenceRef)
			}
			out[row.EvidenceRef] = row.Text
		}
	}
	return out
}

func (v *vaultSim) home(t *testing.T, guid string) string {
	t.Helper()
	for _, m := range v.stored() {
		rows, _ := segments.Derive(m)
		for _, row := range rows {
			if strings.HasSuffix(row.EvidenceRef, "#"+guid) {
				return m.ID
			}
		}
	}
	return ""
}

func longChat(n int, start time.Time, span time.Duration) convInput {
	c := convInput{guid: "chat-long", chat: conversation{displayName: "Made-up group", participants: []string{"+12025550101", "+12025550102"}, isGroup: true}}
	for i := 0; i < n; i++ {
		c.messages = append(c.messages, renderMessage{
			guid: fmt.Sprintf("m%05d", i), date: start.Add(span / time.Duration(n) * time.Duration(i)),
			fromMe: i%3 == 0, sender: "+12025550101", text: fmt.Sprintf("message number %d about topic %d", i, i%97),
		})
	}
	return c
}

func wantAll(t *testing.T, v *vaultSim, c convInput) {
	t.Helper()
	got := v.messages(t)
	if len(got) != len(c.messages) {
		t.Fatalf("records hold %d messages, want %d", len(got), len(c.messages))
	}
	for _, m := range c.messages {
		if !strings.Contains(got["imessage_chat/chat-long#"+m.guid], m.text) {
			t.Fatalf("message %s missing or wrong: %q", m.guid, got["imessage_chat/chat-long#"+m.guid])
		}
	}
}

var testStart = time.Date(2025, 10, 1, 8, 0, 0, 0, time.Local)

func TestLongChatKeepsEveryMessage(t *testing.T) {
	for name, span := range map[string]time.Duration{"14 months": 425 * 24 * time.Hour, "one month": 30 * 24 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			c := longChat(20000, testStart, span)
			var v vaultSim
			v.sync(c, nil, testBudget, -1)
			wantAll(t, &v, c)
			if v.home(t, "m19999") != "imessage_chat/chat-long" || v.home(t, "m00000") != "imessage_chat/chat-long~p1" {
				t.Fatal("the plain ID must hold the newest messages and ~p1 the oldest")
			}
			for id, mm := range v.files {
				if n := utf8.RuneCountInString(mm.Body); n > testBudget || mm.Truncated {
					t.Fatalf("%s: %d characters, truncated=%v", id, n, mm.Truncated)
				}
				if _, present := CommitmentMessages(memory.Memory{ID: id, Provider: "imessage", Type: "imessage", ProviderID: mm.ProviderID, Source: mm.Source, Text: mm.Body, Meta: mm.Meta}); !present {
					t.Fatalf("%s has no commitment evidence", id)
				}
			}
			if again := v.sync(c, nil, testBudget, -1); len(again) != 0 {
				t.Fatalf("second sync changed %v", again)
			}
			c.messages = append(c.messages, renderMessage{guid: "new", date: testStart.Add(span + time.Hour), fromMe: true, text: "one new message"})
			if changed := v.sync(c, nil, testBudget, -1); len(changed) != 1 || changed[0] != "imessage_chat/chat-long" {
				t.Fatalf("one new message changed %v", changed)
			}
		})
	}
}

func TestStoppedMoveFinishesOnTheNextRun(t *testing.T) {
	c := longChat(20000, testStart, 425*24*time.Hour)
	var whole vaultSim
	total := len(whole.sync(c, nil, testBudget, -1))
	// The record v0.17.2 left behind: the newest messages only, with its old note.
	tail := c
	tail.messages = c.messages[19000:]
	for stop := 0; stop <= total; stop++ {
		var v vaultSim
		v.sync(tail, nil, 0, -1)
		head := v.files["imessage_chat/chat-long"]
		shiftNote(&head)
		v.files[head.StableID] = head
		v.sync(c, nil, testBudget, stop)
		v.sync(c, nil, testBudget, -1)
		wantAll(t, &v, c)
		if again := v.sync(c, nil, testBudget, -1); len(again) != 0 {
			t.Fatalf("stop after %d writes: third run still changed %v", stop, again)
		}
	}
}

// shiftNote puts the v0.17.2 truncation note on top of a record.
func shiftNote(mm *memory.MappedMemory) {
	note := "> Truncated — showing the most recent messages of this conversation; older messages were dropped to fit the size budget.\n\n"
	mm.Body, mm.Truncated, mm.ContentHash = note+mm.Body, true, "old"
	for _, row := range mm.Meta["message_evidence"].([]map[string]any) {
		row["block_start"] = row["block_start"].(int) + len(note)
		row["block_end"] = row["block_end"].(int) + len(note)
	}
}

func TestDeletedEditedAndLateMessages(t *testing.T) {
	c := longChat(20000, testStart, 425*24*time.Hour)
	var v vaultSim
	v.sync(c, nil, testBudget, -1)
	want := append([]renderMessage(nil), c.messages...)

	// m09000 leaves the database, m09001 is edited, one message arrives late.
	home := v.home(t, "m09000")
	next := c
	next.messages = append(append([]renderMessage(nil), c.messages[:9000]...), c.messages[9001:]...)
	next.messages[9000].text = "edited text"
	want[9001].text = "edited text"
	late := renderMessage{guid: "late", date: c.messages[9000].date.Add(time.Minute), fromMe: true, text: "I arrived late"}
	next.messages = append(next.messages, late)
	want = append(want, late)

	changed := v.sync(next, nil, testBudget, -1)
	if len(changed) != 1 || changed[0] != home || v.home(t, "late") != home || v.home(t, "m09000") != home {
		t.Fatalf("changed %v, want only %s", changed, home)
	}
	wantAll(t, &v, convInput{messages: want})
	if again := v.sync(next, nil, testBudget, -1); len(again) != 0 {
		t.Fatalf("repeat changed %v", again)
	}
}

// A sliding window drops old messages from the fetch. The vault keeps them.
func TestMessagesOutsideTheWindowStay(t *testing.T) {
	c := longChat(3000, testStart, 100*24*time.Hour)
	var v vaultSim
	v.sync(c, nil, testBudget, -1)
	window := c
	window.messages = c.messages[2900:]
	if changed := v.sync(window, nil, testBudget, -1); len(changed) != 0 {
		t.Fatalf("a shorter window changed %v", changed)
	}
	wantAll(t, &v, c)
}

func TestTextWithoutIdentityIsKeptOnce(t *testing.T) {
	c := longChat(40, testStart, 5*24*time.Hour)
	var v vaultSim
	v.sync(c, nil, testBudget, -1)
	old := v.files["imessage_chat/chat-long"]
	old.Meta, old.ContentHash = map[string]any{}, "old" // a record from before message identity
	v.files[old.StableID] = old

	window := c
	window.messages = c.messages[30:]
	for stop := 0; stop < 3; stop++ {
		if stop < 2 {
			v.sync(window, nil, testBudget, 1)
			continue
		}
		if changed := v.sync(window, nil, testBudget, -1); len(changed) != 0 {
			t.Fatalf("third run changed %v", changed)
		}
	}
	var all strings.Builder
	for _, mm := range v.files {
		all.WriteString(mm.Body + "\n")
	}
	for _, m := range c.messages {
		if n := strings.Count(all.String(), ": "+m.text+"\n"); n != 1 {
			t.Fatalf("%q is stored %d times", m.text, n)
		}
	}
}

// TestRandomHistoriesLoseNothing runs many made-up histories with small records,
// stops, gaps, edits, late messages and unidentified messages.
func TestRandomHistoriesLoseNothing(t *testing.T) {
	for seed := int64(0); seed < 200; seed++ {
		rng := rand.New(rand.NewSource(seed))
		budget := 700 + rng.Intn(900)
		db := map[string]renderMessage{}
		want := map[string]string{}
		var v vaultSim
		clock := testStart
		for step := 0; step < 12; step++ {
			for i, n := 0, rng.Intn(25); i < n; i++ {
				guid := fmt.Sprintf("s%dn%d", step, i)
				at := clock
				if rng.Intn(6) == 0 {
					at = testStart.Add(time.Duration(rng.Int63n(int64(clock.Sub(testStart)) + 1)))
				}
				text := fmt.Sprintf("text %s %s", guid, strings.Repeat("é", rng.Intn(60)))
				if rng.Intn(5) == 0 {
					text += "\n## 2025-01-01\n\nsecond line"
				}
				db[guid] = renderMessage{guid: guid, date: at, fromMe: rng.Intn(2) == 0, sender: "+12025550101", text: text}
				want[guid] = text
				clock = clock.Add(time.Duration(rng.Intn(7200)) * time.Second / 2)
			}
			for guid, m := range db {
				switch rng.Intn(20) {
				case 0:
					if v.home(t, guid) != "" {
						delete(db, guid)
					}
				case 1:
					m.text = "edited " + guid
					db[guid], want[guid] = m, m.text
				}
			}
			c := convInput{guid: "chat-long", chat: conversation{displayName: "Made-up"}}
			for _, m := range db {
				c.messages = append(c.messages, m)
			}
			sort.Slice(c.messages, func(i, j int) bool {
				a, b := c.messages[i], c.messages[j]
				return a.date.Before(b.date) || a.date.Equal(b.date) && a.guid < b.guid
			})
			if len(c.messages) == 0 {
				continue
			}
			for rng.Intn(3) == 0 {
				v.sync(c, nil, budget, rng.Intn(3))
			}
			v.sync(c, nil, budget, -1)
			got := v.messages(t)
			for guid, text := range want {
				if !strings.Contains(got["imessage_chat/chat-long#"+guid], strings.TrimSpace(text)) {
					t.Fatalf("seed %d step %d: %s lost or old", seed, step, guid)
				}
			}
			if len(got) != len(want) {
				t.Fatalf("seed %d step %d: %d messages, want %d", seed, step, len(got), len(want))
			}
			if again := v.sync(c, nil, budget, -1); len(again) != 0 {
				t.Fatalf("seed %d step %d: repeat changed %v", seed, step, again)
			}
			for id, mm := range v.files {
				if n := utf8.RuneCountInString(mm.Body); n > budget {
					t.Fatalf("seed %d: %s has %d characters, budget %d", seed, id, n, budget)
				}
			}
		}
	}
}

// Two people can write the same words on one day. Text of an old record without
// message identity belongs to one of them only.
func TestLooseTextOfAnotherPersonIsKept(t *testing.T) {
	at := time.Date(2026, 5, 4, 12, 0, 0, 0, time.Local)
	old := memory.Memory{ID: "imessage_chat/g", Provider: "imessage", Type: "imessage", Text: "## 2026-05-04\nalice@example.com: Yes\nold-name: Hello"}
	c := convInput{guid: "g", chat: conversation{isGroup: true, participants: []string{"alice@example.com", "bob@example.com", "new-name"}},
		messages: []renderMessage{{guid: "1", date: at, sender: "bob@example.com", text: "Yes"}, {guid: "2", date: at.Add(time.Minute), sender: "new-name", text: "Hello"}}}
	all := ""
	for _, r := range plan(c, nil, []memory.Memory{old}, testBudget) {
		all += r.Body + "\n"
	}
	for text, want := range map[string]int{"alice@example.com: Yes": 1, "bob@example.com: Yes": 1, "new-name: Hello": 1, "old-name: Hello": 0} {
		if got := strings.Count(all, text); got != want {
			t.Errorf("%q is there %d times, want %d:\n%s", text, got, want, all)
		}
	}
}

// The newest message stays in the main record, also inside the second in which an
// archive record ends.
func TestNewestMessageOfASharedSecondStaysInTheMainRecord(t *testing.T) {
	at := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	var c convInput
	c.guid = "g"
	for i := range 40 {
		c.messages = append(c.messages, renderMessage{guid: fmt.Sprint(i), date: at, fromMe: true, text: strings.Repeat("word ", 20)})
	}
	v := &vaultSim{}
	v.sync(c, nil, 1000, -1)
	c.messages = append(c.messages, renderMessage{guid: "last", date: at.Add(900 * time.Millisecond), fromMe: true, text: "newest"})
	v.sync(c, nil, 1000, -1)
	if body := v.files["imessage_chat/g"].Body; !strings.Contains(body, "newest") {
		t.Fatalf("the newest message is not in the main record:\n%s", body)
	}
}
