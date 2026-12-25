package mora

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The list finds every note in one listing of the vault. It must show exactly
// what a lookup by id shows, because keep and reject look the note up by id.
func TestReviewListMatchesLookupByID(t *testing.T) {
	cfg := reviewSetup(t)
	plain := reviewSaved(t, "Plain note")
	moved := reviewSaved(t, "Hand named file")
	twice := reviewSaved(t, "Two tentative files")
	settled := reviewSaved(t, "Settled twin")

	at := func(id string) (path, body string) {
		m, err := findMemory(cfg, id)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(m.Path)
		if err != nil {
			t.Fatal(err)
		}
		return m.Path, string(raw)
	}
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// A file whose name says nothing about the id.
	path, body := at(moved)
	write(filepath.Join(filepath.Dir(path), "renamed by hand.md"), body)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Two files claim one id. The copy sorts first; the lookup prefers
	// the file named after the id.
	path, body = at(twice)
	write(filepath.Join(filepath.Dir(path), "a copy.md"), strings.Replace(body, "Body of", "Other body of", 1))
	// The file named after the id is no longer tentative, its copy still is. The
	// lookup finds the settled one, so the copy is not offered for review.
	path, body = at(settled)
	write(filepath.Join(filepath.Dir(path), "b copy.md"), body)
	write(path, strings.Replace(body, "mora-tentative", "settled", 1))

	notes, err := listReviewNotes(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, n := range notes {
		seen[n.ID]++
		want, err := loadReviewNote(cfg, reviewKindSaved, n.ID)
		if err != nil {
			t.Fatalf("%s is listed but cannot be looked up: %v", n.ID, err)
		}
		if !reflect.DeepEqual(n, want) {
			t.Errorf("listed note differs from the lookup\n got %+v\nwant %+v", n, want)
		}
	}
	if want := map[string]int{plain: 1, moved: 1, twice: 2}; !reflect.DeepEqual(seen, want) {
		t.Errorf("listed = %v, want %v", seen, want)
	}
}

// The list lists the vault once, not once for each note: a listing the caller
// holds is enough to find a note that a fresh search can no longer see.
func TestSavedReviewNoteUsesTheListingItIsGiven(t *testing.T) {
	cfg := reviewSetup(t)
	id := reviewSaved(t, "Only note")
	m, err := findMemory(cfg, id)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), filepath.Base(m.Path))
	if err := os.Rename(m.Path, outside); err != nil {
		t.Fatal(err)
	}
	n, err := loadSavedReviewNoteIn(cfg, []string{outside}, id)
	if err != nil {
		t.Fatalf("the vault was listed again: %v", err)
	}
	if n.Title != "Only note" {
		t.Errorf("title = %q", n.Title)
	}
	// A file that moved after the listing is still found.
	if err := os.Rename(outside, m.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSavedReviewNoteIn(cfg, []string{outside}, id); err != nil {
		t.Errorf("a stale listing hid the note: %v", err)
	}
}
