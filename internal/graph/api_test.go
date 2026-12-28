package graph

import (
	"testing"

	"github.com/pyranthus-hq/mora/internal/memory"
)

func TestExportedCompatibilitySurface(t *testing.T) {
	m := memory.Memory{ID: "m1", Type: "email", Provider: "gmail", CreatedAt: "2026-01-01T00:00:00Z", Meta: map[string]any{"occurred_at": "2026-01-02T00:00:00Z"}}
	if ValidFrom(m) != "2026-01-02T00:00:00Z" || PersonID("sam@example.com") == "" || MailboxKey("First.Last+tag@googlemail.com") != "firstlast@gmail.com" {
		t.Fatal("identity adapters")
	}
	if norm, ok := NormalizeGazName("Sam Rivera"); !ok || norm == "" {
		t.Fatal("normalize")
	}
	if got := ScanGazetteer(Gazetteer{"sam rivera": "person:sam"}, "Ask Sam Rivera"); len(got) != 1 {
		t.Fatalf("scan=%v", got)
	}
}
