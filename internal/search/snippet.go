package search

import (
	"sort"
	"strings"
	"unicode"

	"github.com/pyranthus-hq/mora/internal/memory"
)

const snippetTermCap = 12

func snippetTerms(query string) [][]rune {
	var out [][]rune
	seen := map[string]bool{}
	for _, f := range strings.Fields(query) {
		term, key := Token(f)
		if key == "" || seen[key] || IsStopword(term, key) {
			continue
		}
		kr := []rune(key)
		if len(kr) < 2 {
			continue
		}
		seen[key] = true
		out = append(out, kr)
		if len(out) == snippetTermCap {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}
func earliestQueryMatch(r []rune, query string) int {
	terms := snippetTerms(query)
	if len(terms) == 0 {
		return -1
	}
	lower := make([]rune, len(r))
	for i, c := range r {
		lower[i] = unicode.ToLower(c)
	}
	isWord := func(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) }
	for _, t := range terms {
		for i := 0; i+len(t) <= len(lower); i++ {
			if i > 0 && isWord(lower[i-1]) {
				continue // mid-word — not a token start
			}
			hit := true
			for j, tc := range t {
				if lower[i+j] != tc {
					hit = false
					break
				}
			}
			if !hit {
				continue
			}
			if i+len(t) < len(lower) && isWord(lower[i+len(t)]) {
				continue // prefix of a longer word ("dan" in "abundant")
			}
			return i
		}
	}
	return -1
}
func MatchSnippet(text, query string, n int) string {
	flat := []rune(strings.Join(strings.Fields(text), " "))
	return FlatSnippet(memory.FlatText{Stored: flat, Shown: flat}, query, n)
}

// RecordSnippet is MatchSnippet for the text of a record. In a chat every piece says
// who wrote it and when, also when it starts in the middle of a message.
func RecordSnippet(m memory.Memory, query string, n int) string {
	return FlatSnippet(memory.Flat(m), query, n)
}

// FlatSnippet looks for the query in the stored text and cuts n runes of the shown text.
// The words that name the speaker of a cut come on top of n.
func FlatSnippet(f memory.FlatText, query string, n int) string {
	r := f.Shown
	if len(r) <= n {
		return string(r)
	}
	pos := earliestQueryMatch(f.Stored, query)
	if pos >= 0 {
		pos = f.ToShown(pos)
	}
	leadIn := n / 3 // context ahead of the match so the term doesn't open the window cold
	if pos < 0 || pos <= leadIn {
		// No body match, or the match already sits inside the head window.
		return strings.TrimSpace(string(r[:n])) + "…"
	}
	start := pos - leadIn
	if start+n > len(r) {
		start = len(r) - n
	}
	for start > 0 && start < pos && r[start-1] != ' ' {
		start++ // never open mid-word
	}
	start, opening := f.Cut(start)
	end := start + n
	if end > len(r) {
		end = len(r)
	}
	out := "…" + opening + strings.TrimSpace(string(r[start:end]))
	if end < len(r) {
		out += "…"
	}
	return out
}

// SnippetMemories flattens and match-centers bounded search previews without graph metadata.
func SnippetMemories(mems []memory.Memory, query string, maxRunes int) []memory.Memory {
	if mems == nil {
		return nil
	}
	out := make([]memory.Memory, len(mems))
	for i, m := range mems {
		full := memory.Flat(m)
		m.Truncated = m.Truncated || len(full.Shown) > maxRunes
		m.Text = FlatSnippet(full, query, maxRunes)
		m.Meta = nil
		out[i] = m
	}
	return out
}

// Terms selects bounded, distinctive query terms for snippet matching.
func Terms(query string) [][]rune { return snippetTerms(query) }

// EarliestMatch returns the earliest whole-token query match.
func EarliestMatch(r []rune, query string) int { return earliestQueryMatch(r, query) }
