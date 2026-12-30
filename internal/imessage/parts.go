package imessage

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pyranthus-hq/mora/internal/activity"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// This file decides which record holds which message.
//
// A conversation that fits the body budget is one record with the plain
// conversation ID. When it grows past the budget, its oldest messages move to
// archive records ("~p1", "~p2", ...), and the plain ID keeps the newest ones.
// Nothing is dropped:
//
//   - a message stays in the archive record that holds it, so a new message
//     changes only the newest record;
//   - a late message goes to the archive record that covers its time;
//   - a message that is in the vault but no longer in chat.db is kept;
//   - where both have a message, chat.db wins, so an edit or an unsend shows.

// archiveFill is the part of the budget a new archive record uses. The rest is
// room for messages that arrive late and for longer contact names.
const (
	archiveFillNum = 3
	archiveFillDen = 4
)

// block is one rendered message with the facts its evidence row needs.
type block struct {
	guid   string // empty when the source gave no identity
	at     time.Time
	day    string // local calendar day of the section that holds it
	fromMe bool
	sender string // resolved label
	text   string // exact rendered lines
	home   int    // record that holds it now: 0 newest, n archive n, homeNew unplaced
	stored bool   // read from the record named by home
}

const homeNew = -1

// conversationPlan is the MappedMemory.Payload of one conversation.
type conversationPlan struct {
	conv     convInput
	resolver *Resolver
}

// ErrUnreadableRecord stops a write that would replace a record Mora cannot read,
// because that record can hold messages that chat.db no longer has.
var ErrUnreadableRecord = errors.New("stored iMessage record cannot be read")

// PlanRecords returns the records one conversation needs, in the order they must be
// written. existing holds every stored record of the conversation. The order makes a
// stop at any point safe: a message is always in its new record before it leaves its
// old one, and the next run reads both and finishes the move.
//
// ok is false when mm carries no conversation payload; the caller then writes mm.
// Records that need no change are returned too; the content hash skips them.
func PlanRecords(mm memory.MappedMemory, existing []memory.Memory, budget int) (records []memory.MappedMemory, ok bool) {
	plan, ok := mm.Payload.(conversationPlan)
	if !ok {
		return nil, false
	}
	c, r := plan.conv, plan.resolver

	fresh, silent := liveBlocks(c.messages, r)
	current := map[string]bool{selfLabel: true, r.Resolve(c.chat.identifier): true}
	for _, handle := range c.chat.participants {
		current[r.Resolve(handle)] = true
	}
	parts := mergeStored(fresh, existing, mm.StableID, current)
	order := settle(parts, budget)

	title := renderTitle(c.chat, r)
	for _, n := range order {
		rec := buildRecord(c, r, title, parts[n], n, len(order)-1, silent)
		rec.Scope = mm.Scope
		if n == 0 {
			// One home for attachments, whichever record shows the message: their
			// derived records are keyed on the plain conversation ID.
			rec.Attachments = mm.Attachments
		}
		records = append(records, rec)
	}
	return records, true
}

// liveBlocks renders the chat.db messages in time order. silent counts messages that
// render to nothing; they still count in message_count, as they always did.
func liveBlocks(messages []renderMessage, r *Resolver) (out []block, silent int) {
	msgs := append([]renderMessage(nil), messages...)
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].date.Before(msgs[j].date) })
	out = make([]block, 0, len(msgs))
	for _, m := range msgs {
		line := renderLine(m, r)
		if line == "" {
			silent++
			continue
		}
		sender := selfLabel
		if !m.fromMe {
			sender = r.Resolve(m.sender)
		}
		out = append(out, block{guid: m.guid, at: m.date, day: localDay(m.date), fromMe: m.fromMe, sender: sender, text: line, home: homeNew})
	}
	return out, silent
}

func localDay(t time.Time) string { return t.Local().Format("2006-01-02") }

// mergeStored joins the chat.db messages with the stored ones and groups them by the
// record that must hold them. The homeNew group holds text without identity that must
// leave the newest record. current holds the names that people in the chat have now.
func mergeStored(fresh []block, existing []memory.Memory, base string, current map[string]bool) map[int][]block {
	// Archive records first, highest number first. A move always goes to a new, higher
	// number. So when a stopped run left a message in two records, the higher one wins.
	files := append([]memory.Memory(nil), existing...)
	number := func(m memory.Memory) int { _, n := memory.SplitConversationID(m.ID); return n }
	sort.SliceStable(files, func(i, j int) bool { return number(files[i]) > number(files[j]) })

	byGUID := make(map[string]int, len(fresh))
	merged := make([]block, 0, len(fresh))
	var pools []*loosePool
	looseHome := homeNew // the archive record that already collects loose text
	for _, f := range files {
		n := number(f)
		named, loose := storedBlocks(f, base)
		for _, b := range named {
			if _, seen := byGUID[b.guid]; seen {
				continue
			}
			b.home, b.stored = n, true
			byGUID[b.guid] = len(merged)
			merged = append(merged, b)
		}
		if len(loose) > 0 {
			pools = append(pools, newLoosePool(n, loose))
			if n > 0 && len(named) == 0 && looseHome == homeNew {
				looseHome = n
			}
		}
	}
	// chat.db wins over the stored copy but the message stays where it is.
	kept := merged
	merged = make([]block, 0, len(kept)+len(fresh))
	liveHome := make([]block, 0, len(fresh))
	inDB := make(map[string]bool, len(fresh))
	for _, b := range fresh {
		if b.guid != "" {
			if inDB[b.guid] {
				continue // one message joined twice to the chat
			}
			inDB[b.guid] = true
			if at, ok := byGUID[b.guid]; ok {
				b.home, b.stored = kept[at].home, true
			}
		}
		liveHome = append(liveHome, b)
	}
	for _, b := range kept {
		if !inDB[b.guid] {
			merged = append(merged, b)
		}
	}
	keptNamed := len(merged)
	merged = append(merged, liveHome...)

	// Text without identity: drop what an identified message already says, keep the
	// rest once.
	seenLoose := map[string]int{}
	var looseKept []block
	for _, b := range merged {
		current[b.sender] = true
	}
	for _, pool := range pools {
		pool.findRenames(merged, current)
		for pass := looseExact; pass <= looseNearDay; pass++ {
			for i := range merged {
				if pool.take(i, &merged[i], pass) && merged[i].home == homeNew {
					merged[i].home, merged[i].stored = pool.home, true
				}
			}
		}
		here := map[string]int{}
		for _, b := range pool.rest() {
			key := b.day + "\x00" + b.text
			here[key]++
			if here[key] <= seenLoose[key] {
				continue
			}
			seenLoose[key]++
			b.home, b.stored = pool.home, true
			if pool.home == 0 {
				b.home, b.stored = looseHome, false
			}
			looseKept = append(looseKept, b)
		}
	}

	// A new message goes to the archive record that covers its time, else to the
	// newest record.
	type span struct {
		part int
		to   int64
	}
	last := map[int]int64{}
	for _, b := range merged {
		if b.home > 0 && b.guid != "" {
			if to, ok := last[b.home]; !ok || b.at.Unix() > to {
				last[b.home] = b.at.Unix()
			}
		}
	}
	spans := make([]span, 0, len(last))
	for n, to := range last {
		spans = append(spans, span{n, to})
	}
	sort.Slice(spans, func(i, j int) bool {
		return spans[i].to < spans[j].to || spans[i].to == spans[j].to && spans[i].part < spans[j].part
	})
	for i := range merged {
		if merged[i].home != homeNew {
			continue
		}
		merged[i].home = 0
		at := merged[i].at.Unix()
		if k := sort.Search(len(spans), func(k int) bool { return spans[k].to > at }); k < len(spans) {
			merged[i].home = spans[k].part
		}
	}

	// Stored-only messages come first inside the same second, in stored order. That
	// order repeats on the next run, so an unchanged conversation stays unchanged.
	parts := map[int][]block{0: nil}
	for _, group := range [][]block{looseKept, merged[:keptNamed], merged[keptNamed:]} {
		for _, b := range group {
			parts[b.home] = append(parts[b.home], b)
		}
	}
	for n := range parts {
		p := parts[n]
		sort.SliceStable(p, func(i, j int) bool { return p[i].at.Unix() < p[j].at.Unix() })
	}
	return parts
}

// settle moves messages until every record fits the budget, and returns the record
// numbers in write order: new archive records, changed archive records, newest record.
func settle(parts map[int][]block, budget int) []int {
	next := 1
	var archives []int
	for n := range parts {
		if n > 0 {
			archives = append(archives, n)
			if n >= next {
				next = n + 1
			}
		}
	}
	sort.Ints(archives)
	fill := budget * archiveFillNum / archiveFillDen
	var created []int
	create := func(p []block) {
		parts[next] = p
		created = append(created, next)
		next++
	}

	if loose := parts[homeNew]; len(loose) > 0 {
		delete(parts, homeNew)
		for _, chunk := range chunks(loose, fill) {
			create(chunk)
		}
	}
	for _, n := range archives {
		p := parts[n]
		if budget <= 0 || renderedSize(p) > 0 && markedSize(p) <= budget {
			continue
		}
		split := chunks(p, fill)
		keep, best := 0, -1
		for i, chunk := range split {
			stayed := 0
			for _, b := range chunk {
				if b.stored {
					stayed++
				}
			}
			if stayed > best {
				keep, best = i, stayed
			}
		}
		for i, chunk := range split {
			if i == keep {
				parts[n] = chunk
			} else {
				create(chunk)
			}
		}
	}
	// The newest record gives up its oldest messages, and always keeps the last run.
	head := parts[0]
	size := renderedSize(head)
	if len(archives)+len(created) > 0 {
		size = markedSize(head)
	}
	if budget > 0 && size > budget {
		runs := chunks(head, fill)
		k := len(runs) - 1
		from := len(head) - len(runs[k])
		for k > 0 && markedSize(head[from-len(runs[k-1]):]) <= budget {
			k--
			from -= len(runs[k])
		}
		for _, run := range runs[:k] {
			create(run)
		}
		parts[0] = head[from:]
	}

	order := make([]int, 0, len(created)+len(archives)+1)
	order = append(order, created...)
	order = append(order, archives...)
	return append(order, 0)
}

// chunks cuts a time-ordered list into runs that each fit limit. One message larger
// than limit is a run of its own: a message is never cut.
func chunks(p []block, limit int) [][]block {
	if limit <= 0 {
		return [][]block{p}
	}
	var out [][]block
	start, size, day := 0, markerRoom, ""
	for i, b := range p {
		n := blockSize(b, day)
		if i > start && size+n > limit {
			out = append(out, p[start:i:i])
			start, size = i, markerRoom
			n = blockSize(b, "")
		}
		size += n
		day = b.day
	}
	return append(out, p[start:])
}

// markerRoom is an upper bound for the note above a split record's transcript.
const markerRoom = 200

// blockSize is the size in characters of one message, with its day header.
func blockSize(b block, prevDay string) int {
	n := utf8.RuneCountInString(b.text) + 1
	if b.day != prevDay {
		n += len("\n## 2006-01-02\n")
	}
	return n
}

func renderedSize(p []block) int {
	size, day := 0, ""
	for _, b := range p {
		size += blockSize(b, day)
		day = b.day
	}
	if len(p) > 0 {
		size -= 2 // no blank line before the first day, no newline after the last message
	}
	return size
}

func markedSize(p []block) int { return renderedSize(p) + markerRoom }

// renderBlocks builds the day-grouped transcript: "## YYYY-MM-DD" sections with
// "Name: text" lines, oldest first, and one blank line between days. It returns the
// byte range of each block in the body as parseMemory will read it back.
func renderBlocks(marker string, p []block) (string, [][2]int) {
	var b strings.Builder
	if marker != "" {
		b.WriteString("> " + marker + "\n\n")
	}
	spans := make([][2]int, len(p))
	day := ""
	for i, m := range p {
		if m.day != day {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString("## " + m.day + "\n")
			day = m.day
		}
		start := b.Len()
		b.WriteString(m.text)
		spans[i] = [2]int{start, b.Len()}
		b.WriteString("\n")
	}
	body := strings.TrimRight(b.String(), "\n")
	// parseMemory trims the stored body, so the last block can end earlier.
	if durable := len(strings.TrimSpace(body)); len(p) > 0 && spans[len(p)-1][1] > durable {
		spans[len(p)-1][1] = durable
	}
	return body, spans
}

// buildRecord renders one record. n is its number and archives how many archive
// records the conversation has.
func buildRecord(c convInput, r *Resolver, title string, p []block, n, archives, silent int) memory.MappedMemory {
	base := memory.StableID(KindIMessageChat, c.guid)
	id := memory.ConversationPartID(base, n)

	count, newest := len(p), time.Time{}
	if n == 0 && count == 0 {
		newest = newestMessageTime(c.messages)
	}
	for _, b := range p {
		if b.at.After(newest) {
			newest = b.at
		}
	}
	marker := ""
	switch {
	case n > 0:
		marker = fmt.Sprintf("Earlier messages of this conversation, %s to %s. Newer messages are in the main record of the conversation.", p[0].day, p[len(p)-1].day)
	case archives > 0:
		marker = fmt.Sprintf("Newest messages of this conversation. Older messages are in %d earlier record(s) with the same title.", archives)
	default:
		// The whole conversation: same facts and bytes as before records could split.
		count += silent
		if t := newestMessageTime(c.messages); t.After(newest) {
			newest = t
		}
	}
	body, spans := renderBlocks(marker, p)

	hashMeta := conversationMeta(c.chat, r, count, newest)
	contentHash := memory.ContentHash(title, body)
	if metaJSON, _ := memory.CanonicalMeta(hashMeta); metaJSON != "" {
		contentHash = memory.ContentHash(title, body, metaJSON)
	}

	// The evidence rows and the stamp stay out of the hash: they only restate the
	// body, and hashing them would rewrite every old file once.
	meta := conversationMeta(c.chat, r, count, newest)
	meta["message_evidence_schema"] = 1
	var evidence, diagnostics []map[string]any
	for i, b := range p {
		at := b.at.UTC().Format(time.RFC3339)
		if b.guid == "" {
			diagnostics = append(diagnostics, map[string]any{"reason": "missing_provider_guid", "at": at})
			continue
		}
		evidence = append(evidence, map[string]any{
			"evidence_ref": base + "#" + b.guid, "at": at, "from_me": b.fromMe,
			"sender": b.sender, "block_start": spans[i][0], "block_end": spans[i][1],
		})
	}
	if len(evidence) > 0 {
		meta["message_evidence"] = evidence
	}
	if len(diagnostics) > 0 {
		meta["message_evidence_diagnostics"] = diagnostics
	}
	if n > 0 {
		meta["conversation_id"] = base
		meta["archive_part"] = n
	}
	meta["activity_stamp"] = activity.StampMeta(memory.Memory{ID: id, Provider: imessageProvider, Type: imessageType, Text: body, Meta: meta})

	size := utf8.RuneCountInString(body)
	mm := memory.MappedMemory{
		StableID:     id,
		Type:         imessageType,
		Title:        title,
		Body:         body,
		Tags:         []string{"imessage"},
		Source:       c.guid,
		Provider:     imessageProvider,
		ProviderID:   c.guid,
		ContentHash:  contentHash,
		OriginalSize: size,
		IngestedSize: size,
		Meta:         meta,
	}
	if !newest.IsZero() {
		mm.CreatedAt = newest.UTC().Format(time.RFC3339)
	}
	return mm
}

// storedEvidence is one persisted evidence row. It is read leniently: the search
// projection rejects a whole record for one bad row, but a reader that must not lose
// messages keeps every row it can place.
type storedEvidence struct {
	Ref    string `json:"evidence_ref"`
	At     string `json:"at"`
	FromMe bool   `json:"from_me"`
	Sender string `json:"sender"`
	Start  int    `json:"block_start"`
	End    int    `json:"block_end"`
}

// storedBlocks reads the messages of one stored record. A message with an evidence
// row keeps its identity. Any other text comes back as loose lines with their day.
func storedBlocks(m memory.Memory, base string) (named []block, loose []looseLine) {
	var rows []storedEvidence
	if raw, err := json.Marshal(m.Meta["message_evidence"]); err == nil {
		if json.Unmarshal(raw, &rows) != nil {
			rows = nil // malformed evidence: the text below is kept as loose lines
		}
	}
	cursor, day := 0, ""
	for _, row := range rows {
		at, err := time.Parse(time.RFC3339, row.At)
		guid, own := strings.CutPrefix(row.Ref, base+"#")
		if err != nil || !own || guid == "" || row.Start < cursor || row.End <= row.Start || row.End > len(m.Text) {
			continue
		}
		loose, day = looseLines(loose, m.Text[cursor:row.Start], day)
		cursor = row.End
		named = append(named, block{
			guid: guid, at: at, day: localDay(at), fromMe: row.FromMe, sender: row.Sender,
			// The vault trims the end of a record. Trim every stored text the same way,
			// so a message reads the same at the end of a record and inside it.
			text: strings.TrimRight(m.Text[row.Start:row.End], " \t\r\n"),
		})
	}
	loose, _ = looseLines(loose, m.Text[cursor:], day)
	return named, loose
}

type looseLine struct{ day, text string }

// looseLines collects the message lines of text that no evidence row covers. It skips
// day headers and the note above the first day.
func looseLines(out []looseLine, text, day string) ([]looseLine, string) {
	before := len(out)
	for _, line := range strings.Split(text, "\n") {
		if d, ok := strings.CutPrefix(line, "## "); ok {
			if _, err := time.Parse("2006-01-02", strings.TrimSpace(d)); err == nil {
				day = strings.TrimSpace(d)
				continue
			}
		}
		blank := strings.TrimSpace(line) == ""
		if day == "" && strings.HasPrefix(line, "> ") || blank && len(out) == before {
			continue
		}
		out = append(out, looseLine{day, line})
	}
	return out, day
}

// loosePool matches the loose lines of one stored record with identified messages.
type loosePool struct {
	home    int
	lines   []looseLine
	used    []bool
	index   map[string][]int  // pass, day and line text to positions
	taken   map[int]bool      // messages that already found their lines
	renamed map[string]string // a name in this record to the name the person has now
}

const (
	looseExact   = iota // same day, same line
	looseLabel          // same day, same text under another contact name
	looseNearDay        // the same on the day before or after: the time zone moved
)

func newLoosePool(home int, lines []looseLine) *loosePool {
	p := &loosePool{home: home, lines: lines, used: make([]bool, len(lines)), index: map[string][]int{}, taken: map[int]bool{}}
	for i, l := range lines {
		exact, label := "e"+l.day+"\x00"+l.text, "l"+l.day+"\x00"+afterLabel(l.text)
		p.index[exact] = append(p.index[exact], i)
		p.index[label] = append(p.index[label], i)
	}
	return p
}

func labelOf(line string) string {
	label, _, ok := strings.Cut(line, ": ")
	if !ok {
		return ""
	}
	return label
}

// findRenames decides which old names stand for a name of today. The same text on the
// same day is not enough, because two people can both write "Yes": then one of them
// would lose a message. So the old name must be gone from the chat, the new name must
// be new to this record, and most lines under the old name must fit the new one.
func (p *loosePool) findRenames(messages []block, current map[string]bool) {
	lines, votes := map[string]int{}, map[string]map[string]int{}
	for _, l := range p.lines {
		lines[labelOf(l.text)]++
	}
	seen := map[string]bool{}
	for _, b := range messages {
		first, _, _ := strings.Cut(b.text, "\n")
		key := "l" + b.day + "\x00" + afterLabel(first)
		if lines[b.sender] > 0 || seen[key+"\x00"+b.sender] {
			continue
		}
		seen[key+"\x00"+b.sender] = true
		for _, at := range p.index[key] {
			if old := labelOf(p.lines[at].text); old != "" && !current[old] {
				if votes[old] == nil {
					votes[old] = map[string]int{}
				}
				votes[old][b.sender]++
			}
		}
	}
	p.renamed = map[string]string{}
	for old, names := range votes {
		for name, n := range names {
			if n*2 > lines[old] {
				p.renamed[old] = name
			}
		}
	}
}

// sameSpeaker reports whether a stored line can be the words of sender.
func (p *loosePool) sameSpeaker(line, sender string) bool {
	old := labelOf(line)
	return old == sender || p.renamed[old] == sender && sender != ""
}

func afterLabel(line string) string {
	if _, rest, ok := strings.Cut(line, ": "); ok {
		return rest
	}
	return line
}

// take marks the lines of message b as used and reports whether it found them.
func (p *loosePool) take(id int, b *block, pass int) bool {
	if p.taken[id] {
		return false
	}
	want := strings.Split(strings.TrimRight(b.text, " \t\r\n"), "\n")
	days := []string{b.day}
	first, key := want[0], "e"
	if pass != looseExact {
		first, key = afterLabel(want[0]), "l"
	}
	if pass == looseNearDay {
		d, err := time.Parse("2006-01-02", b.day)
		if err != nil {
			return false
		}
		days = []string{d.AddDate(0, 0, -1).Format("2006-01-02"), d.AddDate(0, 0, 1).Format("2006-01-02")}
	}
	for _, day := range days {
	next:
		for _, at := range p.index[key+day+"\x00"+first] {
			if at+len(want) > len(p.lines) {
				continue
			}
			if pass != looseExact && b.sender != "" && labelOf(want[0]) != "" && !p.sameSpeaker(p.lines[at].text, b.sender) {
				continue
			}
			for i := range want {
				have, line := strings.TrimRight(p.lines[at+i].text, " \t\r"), strings.TrimRight(want[i], " \t\r")
				renamed := pass != looseExact && labelOf(line) == b.sender && p.sameSpeaker(have, b.sender) && afterLabel(have) == afterLabel(line)
				if p.used[at+i] || i > 0 && have != line && !renamed {
					continue next
				}
			}
			for i := range want {
				p.used[at+i] = true
			}
			p.taken[id] = true
			return true
		}
	}
	return false
}

// rest returns the lines no message claimed, one block per "Name: text" line with the
// lines that continue it. Their time of day is unknown, so they open their day.
func (p *loosePool) rest() []block {
	var out []block
	open := false
	for i, l := range p.lines {
		if p.used[i] {
			open = false
			continue
		}
		blank := strings.TrimSpace(l.text) == ""
		if open && out[len(out)-1].day == l.day && !strings.Contains(l.text, ": ") {
			out[len(out)-1].text += "\n" + l.text
			continue
		}
		if blank {
			continue
		}
		at, _ := time.ParseInLocation("2006-01-02", l.day, time.Local)
		out = append(out, block{day: l.day, at: at, text: l.text})
		open = true
	}
	for i := range out {
		out[i].text = strings.TrimRight(out[i].text, " \t\r\n")
	}
	return out
}
