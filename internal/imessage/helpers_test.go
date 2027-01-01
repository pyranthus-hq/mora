package imessage

import (
	"github.com/pyranthus-hq/mora/internal/memory"
)

// plan runs the write-step planner with the given stored records.
func plan(c convInput, r *Resolver, existing []memory.Memory, budget int) []memory.MappedMemory {
	mm := MapConversationFn(r)(Item{Kind: KindIMessageChat, ProviderID: c.guid, Payload: c}, "", 0)
	records, _ := PlanRecords(mm, existing, budget)
	return records
}

// mapConversation renders a conversation that fits in one record.
func mapConversation(c convInput, r *Resolver) memory.MappedMemory { return plan(c, r, nil, 0)[0] }

func renderBody(msgs []renderMessage, r *Resolver) string {
	blocks, _ := liveBlocks(msgs, r)
	body, _ := renderBlocks("", blocks)
	return body
}

func renderEvidence(msgs []renderMessage, r *Resolver) (body string, evidence, diagnostics []map[string]any) {
	mm := mapConversation(convInput{guid: "chat-guid", messages: msgs}, r)
	evidence, _ = mm.Meta["message_evidence"].([]map[string]any)
	diagnostics, _ = mm.Meta["message_evidence_diagnostics"].([]map[string]any)
	return mm.Body, evidence, diagnostics
}

func wholeMeta(c convInput, r *Resolver) map[string]any {
	newest := newestMessageTime(c.messages)
	return conversationMeta(c.chat, r, len(c.messages), newest)
}
