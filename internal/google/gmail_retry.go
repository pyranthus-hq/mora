package google

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/api/googleapi"
)

func waitGoogle(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func retryableGmail(err error) bool {
	var api *googleapi.Error
	if !errors.As(err, &api) {
		return false
	}
	return api.Code >= 500 || gmailRateLimited(err)
}

// gmailRateLimited reports whether Gmail rejected a request for quota. Quota is
// per user, so this concerns every worker, unlike a server error.
func gmailRateLimited(err error) bool {
	var api *googleapi.Error
	if !errors.As(err, &api) {
		return false
	}
	if api.Code == 429 {
		return true
	}
	if api.Code == 403 {
		for _, e := range api.Errors {
			if e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded" {
				return true
			}
		}
	}
	return false
}

// gmailCooldown is the rate-limit backoff shared by a fetcher's workers. It is
// active while at least one worker is in such a backoff. The zero value is ready.
type gmailCooldown struct {
	mu     sync.Mutex
	active int
	done   chan struct{} // closed when active returns to 0
}

func (c *gmailCooldown) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == 0 {
		c.done = make(chan struct{})
	}
	c.active++
}

func (c *gmailCooldown) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active--; c.active == 0 {
		close(c.done)
	}
}

// wait blocks until no backoff is active or ctx is cancelled.
func (c *gmailCooldown) wait(ctx context.Context) error {
	for {
		c.mu.Lock()
		active, done := c.active, c.done
		c.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
}

// Bounded, cancellable retry at the individual request: a late-page rate limit
// must not discard and refetch every preceding thread on each attempt.
func gmailRequest[T any](ctx context.Context, wait func(context.Context, time.Duration) error, request func(...googleapi.CallOption) (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		value, err := request()
		if err == nil || !retryableGmail(err) || attempt >= 6 {
			return value, err
		}
		if wait != nil {
			if e := wait(ctx, time.Second*time.Duration(1<<attempt)); e != nil {
				var zero T
				return zero, e
			}
		}
		if ctx.Err() != nil {
			var zero T
			return zero, ctx.Err()
		}
	}
}
