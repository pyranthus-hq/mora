package applecal

import (
	"context"
	"errors"
	"testing"

	"github.com/pyranthus-hq/mora/internal/memory"
)

func TestFetchPageContextCancelledBeforeQuery(t *testing.T) {
	f, err := NewLiveFetcher(seedDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = f.FetchPageContext(ctx, KindAppleCalEvent, memory.FetchWindow{}, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchPageContext error = %v, want context.Canceled", err)
	}
}

func TestFetchPageContextCancellationStopsParticipantLookup(t *testing.T) {
	f, err := NewLiveFetcher(seedDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	testHookBeforeParticipantLookup = cancel
	t.Cleanup(func() { testHookBeforeParticipantLookup = nil })

	_, err = f.FetchPageContext(ctx, KindAppleCalEvent, memory.FetchWindow{}, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchPageContext error = %v, want context.Canceled", err)
	}
}
