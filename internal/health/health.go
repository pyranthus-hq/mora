// Package health owns deterministic source freshness classification and rendering.
package health

import (
	"fmt"
	"strings"
	"time"
)

const (
	Never         = "never"
	Failed        = "failed"
	Stale         = "stale"
	Fresh         = "fresh"
	UnreadableKey = "sources_config"
)
const (
	GoogleThreshold = 24 * time.Hour
	LocalThreshold  = 48 * time.Hour
	BannerErrorCap  = 200
)

type Source struct {
	Key           string `json:"key"`
	State         string `json:"state"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	AgeHours      int    `json:"age_hours"`
	LastError     string `json:"last_error,omitempty"`
	// ErrorCode is the typed companion to LastError (CON-07), carried beside the
	// prose rather than replacing it. Empty on a fresh source. See
	// internal/mora/eval/error-code-registry.json for the published values and
	// docs/architecture/08-cli-and-ux.md for the error_class -> State mapping.
	// Classify never sets it — the caller owns the error-code taxonomy.
	ErrorCode            string `json:"error_code,omitempty"`
	DiagnosticEvidenceID string `json:"diagnostic_evidence_id,omitempty"`
	// Chats is the chat count of a message source, or nil when it is not known.
	Chats *ChatCoverage `json:"chats,omitempty"`
}

// ChatCoverage says how many of the recently active chats a source copies.
type ChatCoverage struct {
	Copied int `json:"copied"`
	Active int `json:"active"`
	// Days is what "active" means. Chosen says that the user picked single chats.
	Days   int  `json:"-"`
	Chosen bool `json:"-"`
}

// MostLeftOut reports that more than half of the active chats are not copied.
func (c ChatCoverage) MostLeftOut() bool { return c.Copied*2 < c.Active }

// String is the short form for every surface, for example "7 of 60 chats".
func (c ChatCoverage) String() string { return fmt.Sprintf("%d of %d chats", c.Copied, c.Active) }

type Status struct {
	LastSuccessAt          string
	ObservedAt             string
	FreshnessBudgetSeconds int64
	LastError              string
	ErrorCount             int
}

func Threshold(sourceType string) time.Duration {
	switch sourceType {
	case "gmail", "calendar", "applecalendar", "github", "eywa":
		return GoogleThreshold
	default:
		return LocalThreshold
	}
}
func Classify(key, sourceType string, st *Status, now time.Time) Source {
	h := Source{Key: key}
	if st == nil || st.LastSuccessAt == "" {
		h.State = Never
		if st != nil {
			h.LastError = st.LastError
		}
		return h
	}
	h.LastSuccessAt = st.LastSuccessAt
	h.LastError = st.LastError
	t, err := time.Parse(time.RFC3339, st.LastSuccessAt)
	if err != nil {
		h.State = Never
		return h
	}
	age := now.Sub(t)
	if age < 0 {
		age = 0
	}
	h.AgeHours = int(age / time.Hour)
	observed := st.ObservedAt
	if observed == "" {
		observed = st.LastSuccessAt
	}
	observation, observationErr := time.Parse(time.RFC3339, observed)
	budget := Threshold(sourceType)
	if st.FreshnessBudgetSeconds > 0 {
		budget = time.Duration(st.FreshnessBudgetSeconds) * time.Second
	}
	observationAge := now.Sub(observation)
	if observationAge < 0 {
		observationAge = 0
	}
	switch {
	case st.LastError != "" || st.ErrorCount > 0:
		h.State = Failed
	case observationErr != nil || observationAge > budget || age > budget:
		h.State = Stale
	default:
		h.State = Fresh
	}
	return h
}
func StateRank(state string) int {
	switch state {
	case Failed:
		return 0
	case Never:
		return 1
	case Stale:
		return 2
	default:
		return 3
	}
}
func Worst(sources []Source) *Source {
	var worst *Source
	worstRank := 0
	for i := range sources {
		h := &sources[i]
		if h.State == Fresh {
			continue
		}
		rank := StateRank(h.State)
		if worst == nil || rank < worstRank || (rank == worstRank && h.AgeHours > worst.AgeHours) {
			worst = h
			worstRank = rank
		}
	}
	return worst
}
func Banner(sources []Source) string {
	worst := Worst(sources)
	if worst == nil {
		return ""
	}
	return BannerLine(*worst)
}
func SanitizeError(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > BannerErrorCap {
		return strings.TrimSpace(string(r[:BannerErrorCap])) + "…"
	}
	return s
}
func BannerLine(h Source) string {
	var detail string
	if h.State == Never {
		detail = h.Key + " — never synced"
	} else {
		detail = fmt.Sprintf("%s — no successful sync for %dh", h.Key, h.AgeHours)
	}
	if h.LastError != "" {
		detail += fmt.Sprintf(" (%s)", SanitizeError(h.LastError))
	}
	return fmt.Sprintf("🔴 MORA HEALTH: %s. Run: mora doctor", detail)
}
