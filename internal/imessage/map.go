package imessage

import (
	"strconv"
	"time"

	"github.com/pyranthus-hq/mora/internal/memory"
)

// convInput is the structured per-conversation input the mapper renders into a
// MappedMemory. chatdb.assembleConversation (same package) builds it so the
// per-message structure (date / is_from_me / sender handle / text / attachment
// metadata) survives intact to the renderer — a flat memory.Item Body would lose
// it. PlanRecords (parts.go) owns the MappedMemory shape.
type convInput struct {
	guid        string          // chat GUID → provider identity (StableID/ProviderID)
	chat        conversation    // title-relevant shape (display name, participants, isGroup)
	messages    []renderMessage // every rendered message (renderer sorts chronologically)
	attachments []Attachment    // attachment metadata + on-disk Path across the conversation (IMSG-07 amended: rendered output stays path-free)
}

// MessageCount reports how many rendered messages a fetched conversation Item
// carries, or 0 when the Item did not come from a LiveFetcher. The connect
// progress counter uses it so "messages read" is a count, not a guess.
func MessageCount(it memory.Item) int {
	c, ok := it.Payload.(convInput)
	if !ok {
		return 0
	}
	return len(c.messages)
}

// imessageProvider / imessageType are the frontmatter provider/type for an iMessage
// conversation memory (mirrors google's "gmail"/"email"). Set directly because this
// mapper bypasses memory.MapItem (D-03 inverted truncation), so the kind-registry
// default ("source"/"imessage_chat") never applies here.
const (
	imessageProvider = "imessage"
	imessageType     = "imessage"
)

// MapConversationFn returns the memory.IngestParams.Map adapter for conversations.
// One conversation can become several records, and the split depends on what the
// vault already holds. So the adapter only names the conversation and passes the
// structured input on; PlanRecords renders it at the write step.
func MapConversationFn(r *Resolver) func(memory.Item, string, int) memory.MappedMemory {
	return func(it memory.Item, scope string, _ int) memory.MappedMemory {
		mm := memory.MappedMemory{
			StableID:   memory.StableID(KindIMessageChat, it.ProviderID),
			Type:       imessageType,
			Source:     it.ProviderID,
			Provider:   imessageProvider,
			ProviderID: it.ProviderID,
			Scope:      scope,
		}
		if c, ok := it.Payload.(convInput); ok {
			mm.Title = renderTitle(c.chat, r)
			// The Path of each attachment stays inside the process: rendered output
			// is path-free (IMSG-07 amendment).
			mm.Attachments = append([]Attachment(nil), c.attachments...)
			mm.Payload = conversationPlan{conv: c, resolver: r}
			return mm
		}
		// Defensive: an Item without a payload degrades to its flat fields.
		mm.Title, mm.Body = it.Title, it.Body
		mm.ContentHash = memory.ContentHash(it.Title, it.Body)
		return mm
	}
}

// newestMessageTime returns the most-recent message timestamp — the conversation's
// recency anchor used for CreatedAt (D-03). Zero when there are no messages (never a
// fabricated date).
func newestMessageTime(msgs []renderMessage) time.Time {
	var newest time.Time
	for _, m := range msgs {
		if m.date.After(newest) {
			newest = m.date
		}
	}
	return newest
}

// conversationMeta carries the participant handles and their resolved names for the
// entity graph (no NER): identity metadata only, NEVER message bytes. Each pair is
// self-contained, because a resolved name can contain a comma. count and newest
// describe the messages of this record, not of the whole conversation.
func conversationMeta(c conversation, r *Resolver, count int, newest time.Time) map[string]any {
	handles := participantHandles(c)
	pairs := make([]map[string]string, 0, len(handles))
	for _, h := range handles {
		pairs = append(pairs, map[string]string{"handle": h, "name": r.Resolve(h)})
	}
	meta := map[string]any{
		"participants":  pairs,
		"message_count": strconv.Itoa(count),
	}
	if c.isGroup {
		meta["is_group"] = true
	}
	if !newest.IsZero() {
		meta["occurred_at"] = newest.UTC().Format(time.RFC3339)
	}
	return meta
}

// participantHandles is the conversation's other-party handles in chat.db order: the
// group participants, else the 1:1 identifier. Used for the Meta identity pairs.
func participantHandles(c conversation) []string {
	if len(c.participants) > 0 {
		return append([]string(nil), c.participants...)
	}
	if c.identifier != "" {
		return []string{c.identifier}
	}
	return nil
}
