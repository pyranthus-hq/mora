package memory

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"
)

const (
	// UnknownSender stands for a message whose sender the source did not record.
	UnknownSender = "Unknown sender"
	// ownerSpeaker is how a reader sees the owner of the vault. A bare "Me" reads as
	// the agent itself, or as the other person of a direct chat.
	ownerSpeaker = "Me (the owner)"
)

// Transcript is the text of a stored chat as a reader sees it: each message starts
// with its time and its speaker. It is made when the text is shown, so the stored
// record keeps its bytes.
type Transcript struct{ pieces []spoken }

// spoken is one message, or the text between two messages (a day header).
type spoken struct {
	stored   string // the text in the record
	head     int    // length of the stored "Name: " at its start
	shown    string // the text for a reader
	label    string // date, time and speaker; empty for text between messages
	day      string
	evidence int // its place in message_evidence
}

type transcriptEvidence struct {
	At     string `json:"at"`
	FromMe bool   `json:"from_me"`
	Sender string `json:"sender"`
	Start  int    `json:"block_start"`
	End    int    `json:"block_end"`
}

// Speaker names the sender of one message for a reader.
func Speaker(sender string, fromMe bool) string {
	if fromMe {
		return ownerSpeaker
	}
	if sender = strings.TrimSpace(sender); sender != "" {
		return sender
	}
	return UnknownSender
}

// SpokenLabel says when a message was sent and who wrote it.
func SpokenLabel(at time.Time, speaker string) string {
	return at.Local().Format("2006-01-02 15:04") + ", " + speaker
}

func isChat(m Memory) bool {
	return m.Provider == "imessage" || m.Type == "imessage" || m.Provider == "whatsapp" || m.Type == "whatsapp"
}

// NewTranscript reads the chat in m. ok is false when m is not a chat, or when the
// record does not say who wrote its messages.
func NewTranscript(m Memory) (t Transcript, ok bool) {
	if !isChat(m) || m.Meta["message_evidence"] == nil {
		return t, false
	}
	var rows []transcriptEvidence
	raw, err := json.Marshal(m.Meta["message_evidence"])
	if err != nil || json.Unmarshal(raw, &rows) != nil {
		return t, false
	}
	cursor := 0
	for i, row := range rows {
		at, err := time.Parse(time.RFC3339, row.At)
		if err != nil || row.Start < cursor || row.End <= row.Start || row.End > len(m.Text) {
			continue
		}
		t.between(m.Text[cursor:row.Start])
		t.message(m.Text[row.Start:row.End], at, row.Sender, row.FromMe, i)
		cursor = row.End
		ok = true
	}
	t.between(m.Text[cursor:])
	return t, ok
}

// MessageTranscript is the transcript of one message alone.
func MessageTranscript(text string, at time.Time, sender string, fromMe bool) Transcript {
	var t Transcript
	t.message(text, at, sender, fromMe, 0)
	// There is no day header above a single message, so its own label has the date.
	p := &t.pieces[0]
	p.shown = "[" + at.Local().Format("2006-01-02 ") + p.shown[1:]
	return t
}

func (t *Transcript) between(text string) {
	if text != "" {
		t.pieces = append(t.pieces, spoken{stored: text, shown: text, evidence: -1})
	}
}

func (t *Transcript) message(text string, at time.Time, sender string, fromMe bool, evidence int) {
	speaker := Speaker(sender, fromMe)
	body, head := text, 0
	if speaker == UnknownSender {
		sender = "" // such a line starts with ": " in the record
	}
	if rest, own := strings.CutPrefix(text, sender+": "); own {
		body, head = rest, len(text)-len(rest)
	}
	// The other lines of a long message have no speaker. The indent keeps them under
	// their own message, also when a line looks like "Name: text".
	shown := fmt.Sprintf("[%s] %s: %s", at.Local().Format("15:04"), speaker, strings.ReplaceAll(body, "\n", "\n    "))
	t.pieces = append(t.pieces, spoken{stored: text, head: head, shown: shown, label: SpokenLabel(at, speaker), day: at.Local().Format("2006-01-02"), evidence: evidence})
}

// Text is the whole chat for a reader.
func (t Transcript) Text() string {
	var b strings.Builder
	for _, p := range t.pieces {
		b.WriteString(p.shown)
	}
	return b.String()
}

// Spoken returns m with the text for a reader. Its evidence rows point into that text.
// Any memory that is not a chat comes back as it is.
func Spoken(m Memory) Memory {
	t, ok := NewTranscript(m)
	if !ok {
		return m
	}
	m.Text = t.Text()
	var rows []map[string]any
	if raw, err := json.Marshal(m.Meta["message_evidence"]); err != nil || json.Unmarshal(raw, &rows) != nil {
		return m
	}
	at := 0
	for _, p := range t.pieces {
		if p.evidence >= 0 {
			rows[p.evidence]["block_start"], rows[p.evidence]["block_end"] = at, at+len(p.shown)
		}
		at += len(p.shown)
	}
	m.Meta = maps.Clone(m.Meta)
	m.Meta["message_evidence"] = rows
	return m
}

// SpokenAll applies Spoken to each memory of a copy of rows.
func SpokenAll(rows []Memory) []Memory {
	if rows == nil {
		return nil
	}
	out := make([]Memory, len(rows))
	for i, m := range rows {
		out[i] = Spoken(m)
	}
	return out
}

// FlatText is a text on one line. Stored is what a search looks in, and Shown is what
// a reader gets. For a text that is not a chat they are the same.
type FlatText struct {
	Stored, Shown []rune
	spans         []flatSpan
}

type flatSpan struct {
	stored, shown         int // where it starts
	storedHead, shownHead int // length of its speaker part
	label, day            string
}

func flatten(text string) []rune { return []rune(strings.Join(strings.Fields(text), " ")) }

// Flat returns the text of m on one line.
func Flat(m Memory) FlatText {
	if t, ok := NewTranscript(m); ok {
		return t.Flat()
	}
	flat := flatten(m.Text)
	return FlatText{Stored: flat, Shown: flat}
}

// Flat returns the transcript on one line.
func (t Transcript) Flat() FlatText {
	var f FlatText
	for _, p := range t.pieces {
		stored, shown := flatten(p.stored), flatten(p.shown)
		if len(stored) == 0 {
			continue
		}
		if len(f.Stored) > 0 {
			f.Stored, f.Shown = append(f.Stored, ' '), append(f.Shown, ' ')
		}
		s := flatSpan{stored: len(f.Stored), shown: len(f.Shown), label: p.label, day: p.day}
		if p.label != "" {
			// The text after the speaker is the same in both, so its length gives the rest.
			body := len(flatten(p.stored[p.head:]))
			s.storedHead, s.shownHead = len(stored)-body, len(shown)-body
		}
		f.spans = append(f.spans, s)
		f.Stored, f.Shown = append(f.Stored, stored...), append(f.Shown, shown...)
	}
	return f
}

// ToShown turns a place in Stored into the same place in Shown.
func (f FlatText) ToShown(at int) int {
	i := sort.Search(len(f.spans), func(i int) bool { return f.spans[i].stored > at }) - 1
	if i < 0 {
		return at
	}
	s := f.spans[i]
	if in := at - s.stored; in < s.storedHead {
		return s.shown
	} else {
		return s.shown + s.shownHead + in - s.storedHead
	}
}

// Cut returns the start and the opening words for a piece of Shown that starts at
// start. The opening says who wrote the first message of the piece, and when. The start
// only moves forward, out of a speaker part or a day header. The opening is empty for a
// text that is not a chat.
func (f FlatText) Cut(start int) (from int, opening string) {
	i := sort.Search(len(f.spans), func(i int) bool { return f.spans[i].shown > start }) - 1
	if start <= 0 || i < 0 {
		return start, ""
	}
	s := f.spans[i]
	if s.label == "" {
		if start-s.shown >= len("## 2006-01-02") || i+1 == len(f.spans) || f.spans[i+1].label == "" {
			return start, "" // text that no message owns
		}
		s = f.spans[i+1]
		start = s.shown
	}
	switch body := s.shown + s.shownHead; {
	case start == s.shown:
		return start, "(" + s.day + ") "
	case start <= body:
		return body, "(" + s.label + ") "
	default:
		return start, "(" + s.label + ", continued) "
	}
}

// LongestOpening is the length of the longest opening Cut can give.
func (f FlatText) LongestOpening() int {
	longest := 0
	for _, s := range f.spans {
		if s.label != "" {
			longest = max(longest, len([]rune("("+s.label+", continued) ")))
		}
	}
	return longest
}
