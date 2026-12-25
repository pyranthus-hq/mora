package google

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gmailBackoffFixture rejects the first threads.get, then holds that worker in
// its backoff until release is closed. The other workers finish pacing only
// once the backoff has begun, so nothing is in flight when it starts: every
// value on during is a request another worker sent inside the backoff.
func gmailBackoffFixture(t *testing.T, code int, body string) (f *LiveFetcher, backingOff, release chan struct{}, during chan string) {
	t.Helper()
	backingOff, release = make(chan struct{}), make(chan struct{})
	during = make(chan string, 64)
	var requests, paced atomic.Int32
	var once sync.Once
	f = concurrentGmailFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			w.WriteHeader(code)
			fmt.Fprint(w, body)
			return
		}
		select {
		case <-release:
		default:
			during <- r.URL.Path
		}
		fmt.Fprint(w, `{"id":"ok"}`)
	})
	f.gmailWait = func(ctx context.Context, delay time.Duration) error {
		gate := backingOff
		if delay == time.Second { // first retry backoff; any other delay is pacing
			once.Do(func() { close(backingOff) })
			gate = release
		} else if paced.Add(1) == 1 {
			return nil
		}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f, backingOff, release, during
}

func TestGmailRateLimitCoolsDownAllWorkers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		body   string
		shared bool
	}{
		{"429", 429, `{"error":{"code":429,"message":"rate"}}`, true},
		{"403 rateLimitExceeded", 403, `{"error":{"code":403,"errors":[{"reason":"rateLimitExceeded"}]}}`, true},
		{"403 userRateLimitExceeded", 403, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`, true},
		// A server error says nothing about quota, so the others keep reading.
		{"503", 503, `{"error":{"code":503,"message":"retry"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, backingOff, release, during := gmailBackoffFixture(t, tc.code, tc.body)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				threads, err := f.getGmailThreads(ctx, []string{"a", "b", "c", "d", "e", "f", "g", "h"})
				for i, th := range threads {
					if th == nil {
						err = errors.Join(err, fmt.Errorf("thread %d missing", i))
					}
				}
				done <- err
			}()
			<-backingOff
			if tc.shared {
				select {
				case path := <-during:
					t.Errorf("another worker requested %s while the rate-limit backoff was running", path)
				case <-time.After(100 * time.Millisecond):
				}
			} else {
				select {
				case <-during:
				case <-ctx.Done():
					t.Error("a server error stopped the other workers")
				}
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("page did not complete after the backoff: %v", err)
			}
		})
	}
}

func TestGmailCooldownIsCancellable(t *testing.T) {
	f, backingOff, _, _ := gmailBackoffFixture(t, 429, `{"error":{"code":429,"message":"rate"}}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.getGmailThreads(ctx, []string{"a", "b", "c", "d", "e"})
		done <- err
	}()
	<-backingOff
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled workers did not leave the cooldown")
	}
}

// Overlapping backoffs: the shared cooldown ends with the last one.
func TestGmailCooldownWaitsForEveryBackoff(t *testing.T) {
	var c gmailCooldown
	if err := c.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.begin()
	c.begin()
	c.end()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cooldown ended before the last backoff: %v", err)
	}
	c.end()
	if err := c.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
}
