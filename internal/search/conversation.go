package search

import "github.com/pyranthus-hq/mora/internal/memory"

const (
	// conversationRows is how many records of one conversation a candidate pool
	// takes. A long chat has many records, and without a limit one busy chat could
	// fill the pool and hide every other result.
	conversationRows = 3
	// crowdedPoolFactor widens the one repeat query a crowded pool runs.
	crowdedPoolFactor = 6
	// conversationRefs is how many other records of a conversation a result names.
	conversationRefs = 4
)

// CapConversations keeps the first pool rows in rank order, with at most
// conversationRows of one conversation. dropped reports that it left some out.
func CapConversations[T any](rows []T, id func(T) string, pool int) (kept []T, dropped bool) {
	taken := map[string]int{}
	kept = rows[:0:0]
	for _, row := range rows {
		if len(kept) == pool {
			break
		}
		key := memory.ConversationID(id(row))
		if taken[key] == conversationRows {
			dropped = true
			continue
		}
		taken[key]++
		kept = append(kept, row)
	}
	return kept, dropped
}

// ConversationPool runs query for pool rows and caps the records of each
// conversation. When that leaves places free it asks once more, for a wider list.
func ConversationPool[T any](pool int, id func(T) string, query func(limit int) ([]T, error)) ([]T, error) {
	rows, err := query(pool)
	if err != nil || pool <= 0 {
		return rows, err
	}
	kept, dropped := CapConversations(rows, id, pool)
	if !dropped || len(rows) < pool {
		return kept, nil
	}
	if rows, err = query(pool * crowdedPoolFactor); err != nil {
		return nil, err
	}
	kept, _ = CapConversations(rows, id, pool)
	return kept, nil
}
