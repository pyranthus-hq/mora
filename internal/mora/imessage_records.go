package mora

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pyranthus-hq/mora/internal/imessage"
	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// imessageArchives knows which archive records each conversation has. It lists the
// folder once for a sync, because a listing for each chat would be slow.
type imessageArchives map[string]map[int]bool

func loadIMessageArchives(cfg Config) (imessageArchives, error) {
	dir := filepath.Dir(ingestpkg.MappedTargetPath(cfg, memory.MappedMemory{Provider: "imessage", StableID: "imessage_chat/x"}))
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("list iMessage records: %w", err)
	}
	out := imessageArchives{}
	for _, e := range entries {
		if key, n, ok := archiveNameParts(e.Name()); ok {
			out.add(key, n)
		}
	}
	return out, nil
}

func (a imessageArchives) add(key string, n int) {
	if a[key] == nil {
		a[key] = map[int]bool{}
	}
	a[key][n] = true
}

// archiveNameParts reads the conversation part and the number from a file name.
func archiveNameParts(name string) (key string, n int, ok bool) {
	at := strings.LastIndex(name, memory.ConversationPartMark)
	if at < 0 {
		return "", 0, false
	}
	for _, r := range name[at+len(memory.ConversationPartMark):] {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return name[:at], n, n > 0
}

// writeIMessageConversationRecords stores one conversation as one or more records.
// It reads the stored records first: a message they hold is never lost, also when
// chat.db no longer has it. See imessage.PlanRecords for the write order.
func writeIMessageConversationRecords(cfg Config, archives imessageArchives, mm memory.MappedMemory) (bool, error) {
	pathOf := func(n int) string {
		return ingestpkg.MappedTargetPath(cfg, memory.MappedMemory{Provider: mm.Provider, StableID: memory.ConversationPartID(mm.StableID, n)})
	}
	key, _, _ := archiveNameParts(filepath.Base(pathOf(1)))
	numbers := []int{0}
	for n := range archives[key] {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	var stored []memory.Memory
	for _, n := range numbers {
		m, err := parseVaultMemory(cfg, pathOf(n))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// The record can hold messages that chat.db no longer has. Leave it, say
			// so, and let the sync count this chat as not done.
			return false, fmt.Errorf("%w: %s: %v", imessage.ErrUnreadableRecord, pathOf(n), err)
		}
		if m.ID == memory.ConversationPartID(mm.StableID, n) {
			stored = append(stored, m)
		}
	}

	records, ok := imessage.PlanRecords(mm, stored, connectorBodyBudget)
	if !ok {
		return writeIMessageConversation(cfg, mm)
	}
	wroteAny := false
	for _, rec := range records {
		rec.LastSynced = mm.LastSynced
		_, n := memory.SplitConversationID(rec.StableID)
		write := writeMappedMemoryDetailed
		if n == 0 {
			write = writeIMessageConversation // attachments belong to the main record
		} else {
			archives.add(key, n)
		}
		wrote, err := write(cfg, rec)
		if err != nil {
			return wroteAny, err
		}
		wroteAny = wroteAny || wrote
	}
	return wroteAny, nil
}

// activeChatDays is what "active" means in the chat count: a message in the last 30
// days, or in the copy window when that is shorter. A chat outside the window can not
// be copied, so it must not count as left out.
func activeChatDays(s Source) int {
	if s.SinceDays > 0 && s.SinceDays < 30 {
		return s.SinceDays
	}
	return 30
}

type chatCounter interface {
	ActiveChats(ctx context.Context, since time.Time) ([]imessage.ActiveChat, error)
}

// iMessageChoice fingerprints every setting that decides which chats are copied.
// A stored count is shown only while the settings are the ones it was made with.
func iMessageChoice(s Source) string {
	encoded, _ := json.Marshal([]any{s.ChatGUIDs, s.DenyContacts, s.DenyConversations, s.SinceDays})
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// countActiveChats counts the active chats and those with a record. Both numbers leave
// out the chats that a deny rule or `mora forget` keeps out, because no choice of chats
// can copy them. It returns nil when the fetcher cannot count.
func countActiveChats(ctx context.Context, cfg Config, fetcher any, s Source) (*memory.ChatCoverage, error) {
	counter, ok := fetcher.(chatCounter)
	if !ok {
		return nil, nil
	}
	chats, err := counter.ActiveChats(ctx, time.Now().AddDate(0, 0, -activeChatDays(s)))
	if err != nil {
		return nil, err
	}
	g, err := loadGovernance(cfg)
	if err != nil {
		return nil, err
	}
	out := &memory.ChatCoverage{Choice: iMessageChoice(s)}
	for _, c := range chats {
		if forgotten, _ := g.suppresses(c.Record); forgotten {
			continue
		}
		out.Active++
		if !c.Chosen {
			continue
		}
		_, err := os.Stat(ingestpkg.MappedTargetPath(cfg, c.Record))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			out.Copied++
		}
	}
	return out, nil
}
