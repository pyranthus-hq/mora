package imessage

import (
	"strings"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/memory"
)

// sampleConv builds a structured 1:1 conversation input across two days for the
// mapper tests. The handle resolves to "Neil Patel" via resolver1to1.
func sampleConv() convInput {
	return convInput{
		guid: "iMessage;-;+14155551234",
		chat: conversation{participants: []string{"+14155551234"}, identifier: "+14155551234"},
		messages: []renderMessage{
			{date: localDate(2026, 5, 30, 9, 0), fromMe: false, sender: "+14155551234", text: "are we still on for the demo?"},
			{date: localDate(2026, 5, 30, 9, 1), fromMe: true, text: "yes, 3pm"},
			{date: localDate(2026, 5, 31, 8, 5), fromMe: true, text: "works for me"},
		},
		attachments: []Attachment{{Filename: "IMG_0001.HEIC", MimeType: "image/heic", Size: 1234}},
	}
}

// TestMapConversationGrain proves one conversation → exactly one MappedMemory with
// the provider-identity StableID/Provider and the rendered Title/Body (IMSG-03, D-04).
func TestMapConversationGrain(t *testing.T) {
	r := resolver1to1()
	c := sampleConv()

	mm := mapConversation(c, r)

	if want := "imessage_chat/" + c.guid; mm.StableID != want {
		t.Fatalf("StableID = %q, want %q", mm.StableID, want)
	}
	if mm.Provider != "imessage" {
		t.Fatalf("Provider = %q, want %q", mm.Provider, "imessage")
	}
	if mm.ProviderID != c.guid {
		t.Fatalf("ProviderID = %q, want %q", mm.ProviderID, c.guid)
	}
	if mm.Title != "Neil Patel" {
		t.Fatalf("Title = %q, want %q", mm.Title, "Neil Patel")
	}
	wantBody := renderBody(c.messages, r)
	if mm.Body != wantBody {
		t.Fatalf("Body mismatch.\n--- got ---\n%s\n--- want ---\n%s", mm.Body, wantBody)
	}
	if mm.Truncated {
		t.Fatal("unbounded mapping should not be truncated")
	}
	// CreatedAt = newest message time (D-03 recency anchor).
	wantCreated := localDate(2026, 5, 31, 8, 5).UTC().Format(time.RFC3339)
	if mm.CreatedAt != wantCreated {
		t.Fatalf("CreatedAt = %q, want %q (newest message)", mm.CreatedAt, wantCreated)
	}
}

// TestMapConversationContentHashStable proves re-mapping identical input yields an
// identical ContentHash — the precondition for writeMappedMemory's content-hash
// skip (D-05).
func TestMapConversationContentHashStable(t *testing.T) {
	r := resolver1to1()
	c := sampleConv()

	a := mapConversation(c, r)
	b := mapConversation(c, r)

	if a.ContentHash == "" {
		t.Fatal("ContentHash is empty")
	}
	if a.ContentHash != b.ContentHash {
		t.Fatalf("ContentHash unstable across identical input: %q vs %q", a.ContentHash, b.ContentHash)
	}
	// The meaningful-content hash folds identity Meta but deliberately excludes
	// message-evidence schema metadata. That lets the one-time #244 migration
	// rewrite Markdown without manufacturing a Brief [updated] wave.
	metaJSON, _ := memory.CanonicalMeta(wholeMeta(c, r))
	want := memory.ContentHash(a.Title, a.Body)
	if metaJSON != "" {
		want = memory.ContentHash(a.Title, a.Body, metaJSON)
	}
	if a.ContentHash != want {
		t.Fatalf("ContentHash is not ContentHash(Title, Body, meaningful meta)")
	}
}

// TestMapConversationMetaParticipants proves Meta carries STRUCTURED handle↔name
// pairs (S3) — not the old parallel comma-joined lists (which broke whenever a
// resolved name contained a comma) — plus occurred_at, and never message bytes.
func TestMapConversationMetaParticipants(t *testing.T) {
	r := resolver1to1()
	c := sampleConv()

	mm := mapConversation(c, r)

	if mm.Meta == nil {
		t.Fatal("Meta is nil; want participant identity metadata")
	}
	pairs, ok := mm.Meta["participants"].([]map[string]string)
	if !ok {
		t.Fatalf("Meta[participants] = %T, want []map[string]string of handle↔name pairs", mm.Meta["participants"])
	}
	var found bool
	for _, p := range pairs {
		if p["handle"] == "+14155551234" && p["name"] == "Neil Patel" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Meta[participants] = %v, want a {handle:+14155551234, name:Neil Patel} pair", pairs)
	}
	if s, _ := mm.Meta["occurred_at"].(string); s == "" {
		t.Fatal("occurred_at missing from iMessage Meta")
	}
	// No message body must leak into any string-valued meta field (IMSG-07).
	for k, v := range mm.Meta {
		if s, ok := v.(string); ok && strings.Contains(s, "are we still on for the demo?") {
			t.Fatalf("Meta[%s] leaked message body text: %q", k, v)
		}
	}
}

func TestGroupConversationPreservesAuthorWithoutInventingDirectRecipient(t *testing.T) {
	r := resolver1to1()
	c := convInput{
		guid: "group-chat", chat: conversation{isGroup: true, participants: []string{"+14155551234", "+12025550104"}},
		messages: []renderMessage{{guid: "message-1", date: localDate(2026, 8, 24, 9, 0), sender: "+14155551234", text: "status for the room"}},
	}
	mm := mapConversation(c, r)
	if group, ok := mm.Meta["is_group"].(bool); !ok || !group {
		t.Fatalf("group attribution missing: %+v", mm.Meta)
	}
	evidence := mm.Meta["message_evidence"].([]map[string]any)
	if len(evidence) != 1 || evidence[0]["sender"] == "" {
		t.Fatalf("message author missing: %+v", evidence)
	}
	if _, invented := evidence[0]["recipient"]; invented {
		t.Fatalf("ambient group participation was rewritten as a direct recipient: %+v", evidence[0])
	}
}

// TestMapConversationAttachments proves attachment METADATA (filename/MIME/size) is
// carried onto the MappedMemory struct field, never the message bytes (IMSG-07).
func TestMapConversationAttachments(t *testing.T) {
	r := resolver1to1()
	c := sampleConv()

	mm := mapConversation(c, r)

	if len(mm.Attachments) != 1 {
		t.Fatalf("Attachments len = %d, want 1", len(mm.Attachments))
	}
	if mm.Attachments[0].Filename != "IMG_0001.HEIC" || mm.Attachments[0].MimeType != "image/heic" {
		t.Fatalf("attachment metadata not carried: %+v", mm.Attachments[0])
	}
}

func TestMapConversationAddsActivityStamp(t *testing.T) {
	mm := mapConversation(sampleConv(), resolver1to1())
	stamp, ok := mm.Meta["activity_stamp"].(map[string]any)
	if !ok || stamp["version"] != 1 || stamp["evidence_fingerprint"] == "" {
		t.Fatalf("stamp = %#v", mm.Meta["activity_stamp"])
	}
}
