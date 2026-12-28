package v1

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"
)

const (
	loginUserPolicy = "login-user"

	loginDelayBase = 250 * time.Millisecond
	loginDelayMax  = 5 * time.Second
	// maxDelayedLogins bounds the connections and request data held by waiting logins.
	maxDelayedLogins = 128
)

// loginDelay slows password logins for an account whose failure budget is spent.
// It never refuses an attempt: anyone can spend the budget of a username they
// know, so a refusal would let them lock that account.
//
// Attempts sent in parallel each wait only the capped delay, and a login that
// finds every waiting slot taken proceeds at once. The per-IP limit remains the
// bound on total guesses.
type loginDelay struct {
	limiter *rateLimiter
	slots   chan struct{}
	sleep   func(context.Context, time.Duration) error
}

func newLoginDelay(limiter *rateLimiter) *loginDelay {
	limiter.mustPolicy(loginUserPolicy)
	return &loginDelay{limiter: limiter, slots: make(chan struct{}, maxDelayedLogins), sleep: sleepContext}
}

// loginDelayKey is a fixed-size key derived from the submitted name alone, so
// existing and unknown usernames are treated identically.
func loginDelayKey(username string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	return string(sum[:])
}

// wait returns an error only when ctx ends first.
func (d *loginDelay) wait(ctx context.Context, account string) error {
	delay := delayFor(d.limiter.remaining(loginUserPolicy, account))
	if delay == 0 {
		return nil
	}
	select {
	case d.slots <- struct{}{}:
		defer func() { <-d.slots }()
		return d.sleep(ctx, delay)
	default:
		return nil
	}
}

// recordFailure has no counterpart for successful logins: a delay that vanished
// after the owner signed in would reveal that the account exists.
func (d *loginDelay) recordFailure(account string) {
	d.limiter.record(loginUserPolicy, account)
}

func delayFor(remaining int) time.Duration {
	if remaining > 0 {
		return 0
	}
	delay := loginDelayBase
	for ; remaining < 0 && delay < loginDelayMax; remaining++ {
		delay *= 2
	}
	return min(delay, loginDelayMax)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
