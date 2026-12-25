package mora

import (
	"github.com/pyranthus-hq/mora/internal/activity"
	"github.com/pyranthus-hq/mora/internal/memory"
	"github.com/pyranthus-hq/mora/internal/segments"
	"time"
)

// Explicit source event dates only: recently re-imported old mail must not
// displace old threads with new replies. This lists evidence, not obligations.
func recentSourceEvents(items []Memory, now time.Time, hours, limit int, options ...activity.Options) []Memory {
	out := selectActivityEvents(items, now, hours, limit, options...)
	for i := range out {
		// A provider line alone is not proof: a hand-edited agent note can carry one.
		if out[i].Provider != "gmail" || memory.DeriveProvenance(out[i]) != memory.ProvenanceEvidence {
			continue
		}
		rows, diag := segments.Derive(out[i])
		if diag != nil {
			continue
		}
		var latest *segments.Row
		for j := range rows {
			at, err := time.Parse(time.RFC3339, rows[j].At)
			if err != nil {
				continue
			}
			if latest == nil {
				latest = &rows[j]
				continue
			}
			previous, _ := time.Parse(time.RFC3339, latest.At)
			if at.After(previous) {
				latest = &rows[j]
			}
		}
		if latest != nil {
			body := []rune(latest.Text)
			if len(body) > 1600 {
				body = body[:1600]
			}
			ev := memory.GmailSegmentEvidence{EvidenceRef: latest.EvidenceRef, Sender: latest.Sender, At: latest.At, Snippet: string(body)}
			segments.AttachReadable(&ev, latest.Text, segments.ReadableListRunes)
			out[i].Evidence = &ev
		}
	}
	return out
}
