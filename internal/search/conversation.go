package search

import "github.com/pyranthus-hq/mora/internal/memory"

const (
	// conversationRows is how many records of one conversation a candidate pool
	// takes. A long chat has many records, and without a limit one busy chat could
	// fill the pool and hide every other result.
	conversationRows = 3
	// crowdedPoolFactor is how much longer the ranked list is that a pool is cut from.
	// It holds IDs only, so a long list costs little.
	crowdedPoolFactor = 40
	// conversationRefs is how many other records of a conversation a result names.
	conversationRefs = 4
)

// ConversationCap counts the records that a pool took from each conversation.
type ConversationCap map[string]int

// Full reports that a pool takes no more records of this conversation.
func (c ConversationCap) Full(conversation string) bool { return c[conversation] >= conversationRows }

// Take counts the record and reports whether the pool may have it.
func (c ConversationCap) Take(recordID string) bool {
	key := memory.ConversationID(recordID)
	if c.Full(key) {
		return false
	}
	c[key]++
	return true
}

// RankedPool is how many ranked rows to read for a pool of this size, so that the
// pool stays full after CapConversations.
func RankedPool(pool int) int { return pool * crowdedPoolFactor }

// CapConversations keeps the first pool rows in rank order, with at most
// conversationRows of one conversation.
func CapConversations[T any](rows []T, id func(T) string, pool int) []T {
	taken := ConversationCap{}
	kept := rows[:0:0]
	for _, row := range rows {
		if len(kept) == pool {
			break
		}
		if taken.Take(id(row)) {
			kept = append(kept, row)
		}
	}
	return kept
}
