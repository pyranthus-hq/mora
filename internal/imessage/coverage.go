package imessage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/pyranthus-hq/mora/internal/memory"
)

// ActiveChats counts the chats with a message at or after activeSince. eligible holds
// the record IDs of those this fetcher copies: chosen, not denied, and with a message
// inside the copy window. A message with no text and no attachment does not count,
// because it makes no record.
func (f *LiveFetcher) ActiveChats(ctx context.Context, activeSince, windowSince time.Time) (eligible []string, active int, err error) {
	rows, err := f.db.QueryContext(ctx,
		`SELECT c.ROWID, c.guid, c.display_name, c.chat_identifier, MAX(m.date)
		   FROM message m
		   JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
		   JOIN chat c ON c.ROWID = cmj.chat_id
		  WHERE m.date >= ? AND COALESCE(m.associated_message_type, 0) = 0
		    AND (TRIM(COALESCE(m.text, '')) <> '' OR m.attributedBody IS NOT NULL
		         OR EXISTS (SELECT 1 FROM message_attachment_join maj WHERE maj.message_id = m.ROWID))
		  GROUP BY c.ROWID`, timeToCocoaNanos(activeSince))
	if err != nil {
		return nil, 0, fmt.Errorf("count active chats: %w", err)
	}
	defer rows.Close()
	type chatRow struct {
		rowid, last         int64
		guid                string
		display, identifier sql.NullString
	}
	var chats []chatRow
	for rows.Next() {
		var c chatRow
		if err := rows.Scan(&c.rowid, &c.guid, &c.display, &c.identifier, &c.last); err != nil {
			return nil, 0, fmt.Errorf("count active chats: %w", err)
		}
		chats = append(chats, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("count active chats: %w", err)
	}
	rows.Close()
	window := timeToCocoaNanos(windowSince)
	for _, c := range chats {
		if len(f.chatGUIDs) != 0 && !f.chatGUIDs[c.guid] || c.last < window {
			continue
		}
		participants, err := f.chatParticipantsContext(ctx, c.rowid)
		if err != nil {
			return nil, 0, fmt.Errorf("count active chats: %w", err)
		}
		if !f.denySkipConversation(c.display, c.identifier, participants) {
			eligible = append(eligible, memory.StableID(KindIMessageChat, c.guid))
		}
	}
	return eligible, len(chats), nil
}
