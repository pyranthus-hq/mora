package search

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
)

type Filter struct {
	// Source is the ORIGINAL, UNMODIFIED caller-supplied value (whitespace
	// included), e.g. "gmail" or "gmail:work" — kept byte-for-byte for the
	// "filters" response receipt only, which promises to echo back exactly
	// what the caller sent (docs/architecture/06-mcp-server.md's "Response
	// receipt" bullet). Parsing/validation runs on a TRIMMED copy
	// (parseSearchFilters), but Source itself is never trimmed or otherwise
	// normalized. Every matching comparison — sqlPredicate, passes,
	// excludedByFilterSources, filteredMissingSources, compactHealthFiltered
	// — MUST use normalizedSource()/SourceFamily/SourceInstance instead,
	// never Source directly (see normalizedSource's doc comment for why the
	// raw string is unsafe to compare with). "" means no source filter.
	Source string
	// SourceFamily/SourceInstance are Source's PARSED, NORMALIZED, VALIDATED
	// components — SourceFamily run through providerToType (the same
	// provider->catalog-type alias digestSourceMatches applies, e.g.
	// "applecal" -> "applecalendar"), so it matches the CANONICAL value every
	// retrieval arm's SQL predicate compares memories.provider against
	// (index-time-normalized, see index.go/index_upsert.go/share_gen.go).
	// SourceInstance is "" when Source has no ":account" suffix (any account
	// of that family matches); otherwise the exact account label. Set ONLY
	// when Source != "" (parseSearchFilters validates+populates both
	// together, failing closed on anything that doesn't parse).
	SourceFamily, SourceInstance string
	// SinceHours is a positive look-back window in hours; "" (0) means no
	// time filter.
	SinceHours int
	// EventSinceHours is a separate explicit source-event window, never CreatedAt.
	EventSinceHours     int
	ExcludeDispositions []string
	// ExcludedMemoryIDs is a trusted query-time projection of local, applied
	// corrections. It is never parsed from caller arguments or used for shares.
	ExcludedMemoryIDs []string
	// Scopes, when set, limits results to exactly these memory scopes, and
	// NoProjectScopes drops every project:* scope. Both are trusted values set by
	// the recall hook from the folder binding, never parsed from caller arguments.
	// Like every other predicate they run in the SQL WHERE clause of each arm.
	Scopes          []string
	NoProjectScopes bool
	// Authorize marks a profile grant; profiles exclude all provider rows.
	Authorize           bool
	ProfileAuthoredOnly bool
	// AuthoredOnly and NoShares enforce trusted workspace isolation.
	AuthoredOnly bool
	NoShares     bool

	// Now is the reference instant SinceHours is computed against. It is
	// captured ONCE per MCP call (mcp.go handlers) and threaded down, so a
	// single call sees one consistent clock across every retrieval arm —
	// never a fresh time.Now() call deep inside an arm.
	Now time.Time
}

func One(filters []Filter) Filter {
	if len(filters) > 0 {
		return filters[0]
	}
	return Filter{}
}
func CreatedAtUnix(createdAt string) int64 {
	ts, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return math.MinInt64
	}
	return ts.Unix()
}

// ScopeAllowed is the Go-side twin of the scope predicates in SQLPredicate.
func (f Filter) ScopeAllowed(scope string) bool {
	if f.NoProjectScopes && strings.HasPrefix(scope, "project:") {
		return false
	}
	return len(f.Scopes) == 0 || slices.Contains(f.Scopes, scope)
}
func (f Filter) Active() bool {
	return f.Source != "" || f.SinceHours > 0 || f.EventSinceHours > 0 || len(f.ExcludeDispositions) > 0 || len(f.Scopes) > 0 || f.NoProjectScopes || f.AuthoredOnly || f.Authorize || f.NoShares
}
func (f Filter) Receipt() map[string]any {
	out := map[string]any{}
	if f.Source != "" {
		out["source"] = f.Source
	}
	if f.SinceHours > 0 {
		out["since_hours"] = f.SinceHours
	}
	if f.EventSinceHours > 0 {
		out["event_since_hours"] = f.EventSinceHours
	}
	if len(f.ExcludeDispositions) > 0 {
		out["exclude_dispositions"] = f.ExcludeDispositions
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
func (f Filter) NormalizedSource() string {
	if f.SourceFamily == "" {
		return ""
	}
	if f.SourceInstance == "" {
		return f.SourceFamily
	}
	return f.SourceFamily + ":" + f.SourceInstance
}
func (f Filter) SQLPredicate() (clause string, args []any) {
	var parts []string
	if f.SourceFamily != "" {
		parts = append(parts, "m.provider = ?")
		args = append(args, f.SourceFamily)
		if f.SourceInstance != "" {
			parts = append(parts, "m.account = ?")
			args = append(args, f.SourceInstance)
		}
	}
	if f.SinceHours > 0 {
		parts = append(parts, "m.created_at_unix >= ?")
		args = append(args, f.Now.Add(-time.Duration(f.SinceHours)*time.Hour).Unix())
	}
	if f.EventSinceHours > 0 {
		cutoff := f.Now.Add(-time.Duration(f.EventSinceHours) * time.Hour)
		parts = append(parts, `EXISTS (SELECT 1 FROM activity_stamps ast WHERE ast.memory_id=m.id AND ast.scope=m.scope AND (ast.event_at_unix > ? OR (ast.event_at_unix = ? AND ast.event_at_nanos >= ?)) AND (ast.event_at_unix < ? OR (ast.event_at_unix = ? AND ast.event_at_nanos <= ?)))`)
		args = append(args, cutoff.Unix(), cutoff.Unix(), cutoff.Nanosecond(), f.Now.Unix(), f.Now.Unix(), f.Now.Nanosecond())
	}
	if len(f.ExcludedMemoryIDs) > 0 {
		encoded, _ := json.Marshal(f.ExcludedMemoryIDs)
		parts = append(parts, "m.id NOT IN (SELECT value FROM json_each(?))")
		args = append(args, string(encoded))
	}
	if len(f.Scopes) > 0 {
		encoded, _ := json.Marshal(f.Scopes)
		parts = append(parts, "m.scope IN (SELECT value FROM json_each(?))")
		args = append(args, string(encoded))
	}
	if f.NoProjectScopes {
		parts = append(parts, "substr(m.scope, 1, 8) <> 'project:'")
	}
	if f.AuthoredOnly {
		if f.ProfileAuthoredOnly {
			parts = append(parts, "COALESCE(m.provider, '') = ''")
		} else {
			parts = append(parts, authoredOnlySQL)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(parts, " AND "), args
}

// authoredOnlySQL is the indexed counterpart to memory.DeriveProvenance's
// authored branch. Managed project retrieval must apply it before ORDER BY and
// LIMIT: filesystem records intentionally have no provider, so provider alone
// is not an authorship boundary. The index already stores every field needed
// to recognize connector IDs, filesystem documents, and agent-note mirrors.
const authoredOnlySQL = `(
 m.id NOT LIKE 'gmail\_thread/%' ESCAPE '\'
 AND m.id NOT LIKE 'imessage\_chat/%' ESCAPE '\'
 AND m.id NOT LIKE 'calendar\_event/%' ESCAPE '\'
 AND m.id NOT LIKE 'applecal\_event/%' ESCAPE '\'
 AND m.id NOT LIKE 'whatsapp\_conversation/%' ESCAPE '\'
 AND m.id NOT LIKE 'github:%'
 AND m.id NOT LIKE 'eywa\_fact/%' ESCAPE '\'
 AND (
  instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/filesystem/claude-memory/') > 0
  OR instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/filesystem/claude-project-memory/') > 0
  OR instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/filesystem/claude-remember/') > 0
  OR instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/filesystem/codex-memory/') > 0
  OR (',' || lower(COALESCE(m.tags, '')) || ',') LIKE '%,claude-memory,%'
  OR (',' || lower(COALESCE(m.tags, '')) || ',') LIKE '%,claude-project-memory,%'
  OR (',' || lower(COALESCE(m.tags, '')) || ',') LIKE '%,claude-remember,%'
  OR (',' || lower(COALESCE(m.tags, '')) || ',') LIKE '%,codex-memory,%'
  OR (
   COALESCE(m.provider, '') = ''
   AND (
    m.id LIKE 'mem\_%' ESCAPE '\'
    OR (
     instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/memories/') > 0
     AND instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/filesystem/') = 0
    )
    OR (
     instr('/' || replace(COALESCE(m.path, ''), '\', '/'), '/sources/') = 0
     AND (',' || lower(COALESCE(m.tags, '')) || ',') NOT LIKE '%,filesystem,%'
    )
   )
  )
 )
)`
