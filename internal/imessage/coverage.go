package imessage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/pyranthus-hq/mora/internal/memory"
)

// ActiveChat is a chat that this fetcher copies, or would copy if it were chosen.
type ActiveChat struct {
	Record memory.MappedMemory // identity and participants only, no text
	Chosen bool
}

// ActiveChats lists the chats with a message at or after since. It leaves out denied
// chats, because no choice of chats can copy them. A message with no text and no
// attachment does not count, because it makes no record.
func (f *LiveFetcher) ActiveChats(ctx context.Context, since time.Time) ([]ActiveChat, error) {
	rows, err := f.db.QueryContext(ctx,
		`SELECT c.ROWID, c.guid, c.display_name, c.chat_identifier
		   FROM message m
		   JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
		   JOIN chat c ON c.ROWID = cmj.chat_id
		  WHERE m.date >= ? AND COALESCE(m.associated_message_type, 0) = 0
		    AND (TRIM(COALESCE(m.text, '')) <> '' OR m.attributedBody IS NOT NULL
		         OR EXISTS (SELECT 1 FROM message_attachment_join maj WHERE maj.message_id = m.ROWID))
		  GROUP BY c.ROWID`, timeToCocoaNanos(since))
	if err != nil {
		return nil, fmt.Errorf("count active chats: %w", err)
	}
	defer rows.Close()
	type chatRow struct {
		rowid               int64
		guid                string
		display, identifier sql.NullString
	}
	var chats []chatRow
	for rows.Next() {
		var c chatRow
		if err := rows.Scan(&c.rowid, &c.guid, &c.display, &c.identifier); err != nil {
			return nil, fmt.Errorf("count active chats: %w", err)
		}
		chats = append(chats, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("count active chats: %w", err)
	}
	rows.Close()
	var active []ActiveChat
	for _, c := range chats {
		participants, err := f.chatParticipantsContext(ctx, c.rowid)
		if err != nil {
			return nil, fmt.Errorf("count active chats: %w", err)
		}
		if f.denySkipConversation(c.display, c.identifier, participants) {
			continue
		}
		var people []map[string]string
		for _, h := range participantHandles(conversation{participants: participants, identifier: c.identifier.String}) {
			people = append(people, map[string]string{"handle": h})
		}
		active = append(active, ActiveChat{
			Record: memory.MappedMemory{Provider: "imessage", StableID: memory.StableID(KindIMessageChat, c.guid), Meta: map[string]any{"participants": people}},
			Chosen: len(f.chatGUIDs) == 0 || f.chatGUIDs[c.guid],
		})
	}
	return active, nil
}
