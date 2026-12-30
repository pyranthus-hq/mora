package memory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// SyncStatus is the per-source state surfaced by `mora sync status` and used to
// resume an interrupted backfill and continue provider-native incremental sync.
type SyncStatus struct {
	Source       string `json:"source"`
	LastSynced   string `json:"last_synced"`
	ItemCount    int    `json:"item_count"`
	ErrorCount   int    `json:"error_count"`
	LastError    string `json:"last_error,omitempty"`
	Checkpoint   string `json:"checkpoint,omitempty"`     // in-progress page token (resume)
	GmailHistory string `json:"gmail_history,omitempty"`  // legacy reserved field; retained for compatibility
	CalSyncToken string `json:"cal_sync_token,omitempty"` // legacy reserved field; retained for compatibility
	// IncrementalCursor is the provider-native between-run position. Checkpoint
	// remains the in-progress page token and is cleared only after completion.
	IncrementalCursor string `json:"incremental_cursor,omitempty"`
	// PendingSyncCursor is the provider position captured at the START of a
	// snapshot, before the snapshot has finished walking its pages. Gmail hands
	// it over on page one so that changes racing pagination replay through
	// history instead of falling into a gap, but it only becomes a legitimate
	// between-run position once every page has been walked. Committing it to
	// IncrementalCursor early would let a snapshot that died mid-walk resume as
	// an incremental sync and silently skip the rest of the backfill.
	PendingSyncCursor string `json:"pending_sync_cursor,omitempty"`
	// WalkDropped records that an item failed to write earlier in the current
	// walk, so a walk resumed from a checkpoint still withholds the cursor.
	WalkDropped bool `json:"walk_dropped,omitempty"`
	// DroppedWalks counts consecutive completed walks that dropped an item.
	// After maxDroppedWalks the cursor moves on anyway so one item that never
	// writes cannot force a full re-read on every run.
	DroppedWalks int `json:"dropped_walks,omitempty"`
	// CursorMode records which provider endpoint Checkpoint's page token belongs
	// to. A page token cannot identify its own API, and a snapshot page token
	// replayed against the history endpoint (or the reverse) reads the wrong
	// mailbox slice. Empty decodes as CursorModeSnapshot: every checkpoint
	// written before this field existed is a snapshot page token.
	CursorMode string `json:"cursor_mode,omitempty"`
	// AccountEmail binds Google cursors to the live mailbox that issued them.
	// Legacy/unbound cursors must not be reused after credential replacement.
	AccountEmail string `json:"account_email,omitempty"`
	// ChatSelection binds iMessage paging checkpoints to the configured chat GUIDs.
	ChatSelection string `json:"chat_selection,omitempty"`
	// ChatCoverage is the chat count of the last clean iMessage sync. A failed
	// attempt clears it: an old count is not a fact about now.
	ChatCoverage *ChatCoverage `json:"chat_coverage,omitempty"`

	// Last-attempt health (M-3). Health is the LAST attempt's outcome, not a
	// sticky lifetime tally: a clean sync resets ErrorCount/LastError and stamps
	// LastSuccessAt, so a source that errored once then recovered no longer reads
	// "unavailable" forever. LastAttemptAt is stamped on every attempt (success or
	// failure); LastSuccessAt only on a clean finish — so the digest (D-03) can
	// tell "never succeeded" from "succeeded but stale". Appended so prior on-disk
	// JSON round-trips (LoadStatus zero-values them).
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`

	// ErrorCode is the typed companion to LastError (CON-07). LastError stays
	// free-text prose in the same record, unchanged in name, type, and meaning —
	// it is persisted on disk and CON-05 forbids retyping it. ErrorCode carries a
	// published code from internal/mora/eval/error-code-registry.json so a machine
	// can tell a malformed response from unavailable, unauthorized, stale, or
	// empty without matching English.
	//
	// Appended, so a record written before this field existed decodes with an
	// empty ErrorCode. Mora never rewrites those files to backfill: an empty code
	// beside a non-empty LastError READS as connector.unclassified.
	ErrorCode               string `json:"error_code,omitempty"`
	ObservedAt              string `json:"observed_at,omitempty"`
	DurationMS              int64  `json:"duration_ms"`
	FreshnessBudgetSeconds  int64  `json:"freshness_budget_seconds"`
	NextScheduledAt         string `json:"next_scheduled_at,omitempty"`
	ConsecutiveFailureCount int    `json:"consecutive_failure_count"`
	CorrelationID           string `json:"correlation_id,omitempty"`
}

// ChatCoverage counts the chats with a message in the last 30 days. It holds numbers
// only, never a chat.
type ChatCoverage struct {
	Copied int `json:"copied"`
	Active int `json:"active"`
	// Choice fingerprints the chat settings the count was made with.
	Choice string `json:"choice"`
}

func LoadStatus(path string) (*SyncStatus, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &SyncStatus{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s SyncStatus
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// InspectStatusRecord separates sync receipts from filesystem walk manifests
// and interrupted .tmp writes in the shared sync directory. A diagnostic names
// malformed legacy state without altering or deleting its file. A real legacy
// receipt without Source remains readable under its stable filename identity.
func InspectStatusRecord(dir, name string) (status *SyncStatus, diagnostic string) {
	if !strings.HasSuffix(name, ".json") {
		return nil, ""
	}
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "unreadable_status"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil || fields == nil {
		return nil, "invalid_status_json"
	}
	// A walk manifest maps file paths to metadata. Its name is ambiguous: a
	// source named "notes.manifest" has the same suffix, so use content too.
	_, source := fields["source"]
	_, lastSynced := fields["last_synced"]
	_, lastAttempt := fields["last_attempt_at"]
	_, checkpoint := fields["checkpoint"]
	_, cursor := fields["incremental_cursor"]
	_, itemCount := fields["item_count"]
	_, lastError := fields["last_error"]
	_, lastSuccess := fields["last_success_at"]
	if !source && !lastSynced && !lastAttempt && !checkpoint && !cursor && !itemCount && !lastError && !lastSuccess {
		if strings.HasSuffix(name, ".manifest.json") {
			return nil, ""
		}
		return nil, "unrecognized_status"
	}
	var st SyncStatus
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, "invalid_status_fields"
	}
	if strings.TrimSpace(st.Source) == "" {
		st.Source = ""
		return &st, "legacy_missing_source"
	}
	return &st, ""
}

func SaveStatus(path string, s *SyncStatus) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Cursor modes for SyncStatus.CursorMode. Empty is read as CursorModeSnapshot
// so records written before the field existed keep resuming correctly.
const (
	CursorModeSnapshot = "snapshot"
	CursorModeHistory  = "history"
)
