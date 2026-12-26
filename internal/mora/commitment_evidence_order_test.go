package mora

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Equal messages at one time differ only in their reference, and the first of
// them closes a commitment and is cited. The order among them must stay what one
// sort over the whole list in message order gives. More than 12 rows are needed:
// below that the sort keeps equal rows in place.
func TestCommitmentEvidenceKeepsTheOrderOfEqualMessages(t *testing.T) {
	type row struct{ at, id, text, ref string }
	var mems []Memory
	var want []row
	for chat, count := range []int{40, 1, 13, 200} {
		id := fmt.Sprintf("imessage_chat/%d", 9-chat) // the ids run against the list order
		body, entries, last := "## 2026-08-05", []map[string]any{}, ""
		for i := range count {
			line := "Me: I sent the review notes."
			if i%5 == 1 {
				line = "Me: I sent the budget."
			}
			body += "\n" + line
			last = fmt.Sprintf("2026-08-05T10:%02d:00Z", i/16)
			ref := fmt.Sprintf("%s#m%03d", id, i)
			entries = append(entries, map[string]any{
				"evidence_ref": ref, "at": last, "from_me": true, "sender": "Me",
				"block_start": len(body) - len(line), "block_end": len(body),
			})
			want = append(want, row{last, id, strings.TrimPrefix(line, "Me: "), ref})
		}
		mems = append(mems, Memory{
			ID: id, Type: "imessage", Provider: "imessage", Source: "chat", CreatedAt: last, Text: body,
			Meta: map[string]any{
				"occurred_at": last, "message_count": fmt.Sprint(count),
				"participants":            []map[string]string{{"handle": "+15550100104", "name": "Lucia"}},
				"message_evidence_schema": 1, "message_evidence": entries,
			},
		})
	}
	sort.Slice(want, func(i, j int) bool {
		if want[i].at != want[j].at {
			return want[i].at < want[j].at
		}
		if want[i].id != want[j].id {
			return want[i].id < want[j].id
		}
		return want[i].text < want[j].text
	})
	var got []row
	for _, e := range commitmentEvidenceFromMemories(mems, Config{}) {
		got = append(got, row{e.OccurredAt, e.MemoryID, e.Text, e.MessageRef})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("evidence order changed:\n got %v\nwant %v", got, want)
	}
}
