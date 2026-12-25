package previewfilter

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/pyranthus-hq/mora/internal/graph"
	_ "modernc.org/sqlite"
	"reflect"
	"strings"
	"testing"
)

func resolverDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec(`CREATE TABLE entities(id TEXT, display_name TEXT, aliases TEXT, mention_count INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return db
}
func addEntity(t *testing.T, db *sql.DB, id, display, aliases string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO entities VALUES(?,?,?,1)`, id, display, aliases); err != nil {
		t.Fatal(err)
	}
}
func TestResolveEntityByDisplayAndAlias(t *testing.T) {
	db := resolverDB(t)
	addEntity(t, db, "person:neil@example.com", "Neil Patel", `["neil@example.com","Neil Patel"]`)
	addEntity(t, db, "memory:ignore", "Neil Patel", `["ignored@example.com"]`)
	for _, query := range []string{"Neil Patel", "neil@example.com"} {
		got, err := ResolveEntity(context.Background(), db, query)
		if err != nil || !got.OK || got.Canonical != "person:neil@example.com" || len(got.Ambiguous) != 0 || !got.IDSet[got.Canonical] {
			t.Fatalf("query=%q got=%+v err=%v", query, got, err)
		}
	}
}
func TestResolveEntityNoMatchAndEmpty(t *testing.T) {
	db := resolverDB(t)
	addEntity(t, db, "person:neil@example.com", "Neil Patel", `["neil@example.com"]`)
	for _, query := range []string{"Nobody Here", "  "} {
		got, err := ResolveEntity(context.Background(), db, query)
		if err != nil || got.OK || len(got.Ambiguous) != 0 {
			t.Fatalf("query=%q got=%+v err=%v", query, got, err)
		}
	}
}
func TestResolveEntityAmbiguousDeterministic(t *testing.T) {
	db := resolverDB(t)
	addEntity(t, db, "person:riya.s@beta.com", "Riya", `["riya.s@beta.com"]`)
	addEntity(t, db, "person:riya.k@alpha.com", "Riya", `["riya.k@alpha.com"]`)
	got, err := ResolveEntity(context.Background(), db, "Riya")
	want := []string{"Riya <riya.k@alpha.com>", "Riya <riya.s@beta.com>"}
	if err != nil || got.OK || !reflect.DeepEqual(got.Ambiguous, want) {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}
func TestResolveEntityAmbiguousFallbackDisplay(t *testing.T) {
	db := resolverDB(t)
	addEntity(t, db, "person:a@example.com", "", `["Shared"]`)
	addEntity(t, db, "person:b@example.com", "", `["Shared"]`)
	got, err := ResolveEntity(context.Background(), db, "Shared")
	want := []string{"a@example.com <a@example.com>", "b@example.com <b@example.com>"}
	if err != nil || !reflect.DeepEqual(got.Ambiguous, want) {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

// scanResolve is the plain per-name scan that Resolver must agree with.
func scanResolve(entities []candidate, name string) (canonical string, matches map[string]bool) {
	matches = map[string]bool{}
	address := strings.Contains(name, "@") || strings.HasPrefix(name, "+")
	for _, c := range entities {
		if address && AliasIDSet(c.id, c.aliases)[graph.PersonID(name)] {
			canonical = c.id
		}
		for _, v := range append([]string{c.display}, c.aliases...) {
			if strings.EqualFold(v, name) {
				matches[c.id] = true
			}
		}
	}
	return canonical, matches
}

func TestResolverAgreesWithPerNameScan(t *testing.T) {
	db := resolverDB(t)
	entities := []candidate{
		{"person:kim@a.com", "Kim Lee", []string{"kim@a.com", "KIM LEE", "Straße"}},
		{"person:kim@b.com", "\u212Aim Lee", []string{"kim@b.com", "shared@a.com"}}, // Kelvin sign folds to k
		{"person:last@a.com", "ΣΊΣΥΦΟΣ", []string{"shared@a.com", "+15550001"}},
		{"tag:kim", "kim", nil},
		{"person:none@a.com", "", []string{"σίσυφος", "\xff"}},
	}
	for _, c := range entities {
		b, err := json.Marshal(c.aliases)
		if err != nil {
			t.Fatal(err)
		}
		addEntity(t, db, c.id, c.display, string(b))
	}
	r, err := LoadResolver(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kim lee", "KIM", "Kim", "shared@a.com", "KIM@A.COM", "+15550001", "+1999", "ςίσυφος", "strasse", "STRASSE", "straße", "last@a.com", "nobody"} {
		got := r.Resolve(name)
		canonical, matches := scanResolve(entities, name)
		switch {
		case canonical != "":
			if !got.OK || got.Canonical != canonical {
				t.Errorf("%q: got %+v, want %s", name, got, canonical)
			}
		case len(matches) == 1:
			if !got.OK || !matches[got.Canonical] {
				t.Errorf("%q: got %+v, want %v", name, got, matches)
			}
		default:
			if got.OK || len(got.Ambiguous) != len(matches) {
				t.Errorf("%q: got %+v, want %v", name, got, matches)
			}
		}
	}
}
