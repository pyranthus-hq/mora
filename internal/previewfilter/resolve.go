package previewfilter

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/pyranthus-hq/mora/internal/graph"
	"sort"
	"strings"
	"unicode"
)

type Resolution struct {
	Canonical string
	IDSet     map[string]bool
	OK        bool
	Ambiguous []string
}
type candidate struct {
	id, display string
	aliases     []string
}

// ResolveEntity resolves one name. A caller with many names must load one
// Resolver and reuse it, because each load reads the whole entities table.
func ResolveEntity(ctx context.Context, db *sql.DB, name string) (Resolution, error) {
	if strings.TrimSpace(name) == "" {
		return Resolution{}, nil
	}
	r, err := LoadResolver(ctx, db)
	if err != nil {
		return Resolution{}, err
	}
	return r.Resolve(name), nil
}

// Resolver answers name lookups from one read of the entities table.
type Resolver struct {
	entities []candidate
	byID     map[string]int   // address or handle id -> last entity that carries it
	byName   map[string][]int // case-folded display name or alias -> entities
}

// LoadResolver reads every non-memory entity once.
func LoadResolver(ctx context.Context, db *sql.DB) (*Resolver, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, display_name, aliases FROM entities WHERE id NOT LIKE 'memory:%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	r := &Resolver{byID: map[string]int{}, byName: map[string][]int{}}
	for rows.Next() {
		var c candidate
		var aliasesJSON string
		if err := rows.Scan(&c.id, &c.display, &aliasesJSON); err != nil {
			return nil, err
		}
		aliasesOK := aliasesJSON != "" && json.Unmarshal([]byte(aliasesJSON), &c.aliases) == nil
		i := len(r.entities)
		r.entities = append(r.entities, c)
		for id := range AliasIDSet(c.id, c.aliases) {
			r.byID[id] = i
		}
		r.byName[foldKey(c.display)] = append(r.byName[foldKey(c.display)], i)
		if aliasesOK {
			for _, alias := range c.aliases {
				r.byName[foldKey(alias)] = append(r.byName[foldKey(alias)], i)
			}
		}
	}
	return r, rows.Err()
}

// foldKey maps two strings to one key exactly when strings.EqualFold holds.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		return low
	}, s)
}

// Resolve matches an address or handle first, then a display name or alias.
func (r *Resolver) Resolve(name string) Resolution {
	name = strings.TrimSpace(name)
	if name == "" {
		return Resolution{}
	}
	if strings.Contains(name, "@") || strings.HasPrefix(name, "+") {
		if i, ok := r.byID[graph.PersonID(name)]; ok {
			c := r.entities[i]
			return Resolution{Canonical: c.id, IDSet: AliasIDSet(c.id, c.aliases), OK: true}
		}
	}
	uniq := map[string]candidate{}
	for _, i := range r.byName[foldKey(name)] {
		uniq[r.entities[i].id] = r.entities[i]
	}
	switch len(uniq) {
	case 0:
		return Resolution{}
	case 1:
		for _, c := range uniq {
			return Resolution{Canonical: c.id, IDSet: AliasIDSet(c.id, c.aliases), OK: true}
		}
	}
	ids := make([]string, 0, len(uniq))
	for id := range uniq {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ambiguous := make([]string, 0, len(ids))
	for _, id := range ids {
		display := uniq[id].display
		if display == "" {
			display = strings.TrimPrefix(id, "person:")
		}
		ambiguous = append(ambiguous, display+" <"+strings.TrimPrefix(id, "person:")+">")
	}
	return Resolution{Ambiguous: ambiguous}
}
