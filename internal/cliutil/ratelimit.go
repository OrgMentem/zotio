// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cliutil

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type adaptiveLimiterWaiter struct {
	at       time.Time
	interval time.Duration
	wake     chan struct{}
}

// AdaptiveLimiter paces outbound requests. The configured rate is a hard
// maximum: it never ramps above it. After a 429 it halves and records a
// ceiling, then ramps back up toward min(max, 0.9*ceiling) after consecutive
// successes. Per-session only — not persisted. Methods are safe to call on a
// nil receiver.
type AdaptiveLimiter struct {
	mu          sync.Mutex
	rate        float64
	max         float64
	ceiling     float64
	successes   int
	rampAfter   int
	lastRequest time.Time // zero-value: first Wait() returns immediately
	waiters     []*adaptiveLimiterWaiter
}

// NewAdaptiveLimiter returns a limiter starting at ratePerSec, or nil when
// rate-limiting should be disabled. Methods on the nil limiter no-op.
func NewAdaptiveLimiter(ratePerSec float64) *AdaptiveLimiter {
	if ratePerSec <= 0 {
		return nil
	}
	return &AdaptiveLimiter{
		rate:      ratePerSec,
		max:       ratePerSec,
		rampAfter: 10,
	}
}

func (l *AdaptiveLimiter) Wait() {
	// preserve the existing no-arg API while routing
	// through the cancellable implementation used by HTTP requests.
	l.WaitContext(context.Background())
}

func (l *AdaptiveLimiter) WaitContext(ctx context.Context) {
	if l == nil {
		return
	}
	// callers may pass a request context so a
	// rate-limit sleep exits promptly on Ctrl-C/SIGTERM cancellation.
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	// Reserve the next send slot while holding the lock, then sleep outside the
	// lock. Each reservation remains cancellable: cancelling a waiter compacts
	// later reservations and wakes them to recalculate their deadline.
	l.mu.Lock()
	delay := time.Duration(float64(time.Second) / l.rate)
	last := l.lastRequest
	if n := len(l.waiters); n > 0 && l.waiters[n-1].at.After(last) {
		last = l.waiters[n-1].at
	}
	next := last.Add(delay)
	if now := time.Now(); next.Before(now) {
		next = now
	}
	waiter := &adaptiveLimiterWaiter{at: next, interval: delay, wake: make(chan struct{}, 1)}
	l.waiters = append(l.waiters, waiter)
	l.mu.Unlock()

	for {
		l.mu.Lock()
		deadline := waiter.at
		l.mu.Unlock()
		if d := time.Until(deadline); d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-waiter.wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				continue
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				l.mu.Lock()
				l.refundWaiter(waiter)
				l.mu.Unlock()
				return
			}
		}

		l.mu.Lock()
		if ctx.Err() != nil {
			l.refundWaiter(waiter)
			l.mu.Unlock()
			return
		}
		l.removeWaiter(waiter)
		if waiter.at.After(l.lastRequest) {
			l.lastRequest = waiter.at
		}
		l.mu.Unlock()
		return
	}
}

func (l *AdaptiveLimiter) removeWaiter(waiter *adaptiveLimiterWaiter) int {
	for i, queued := range l.waiters {
		if queued == waiter {
			l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
			return i
		}
	}
	return -1
}

func (l *AdaptiveLimiter) refundWaiter(waiter *adaptiveLimiterWaiter) {
	index := l.removeWaiter(waiter)
	// A successor can claim its slot before an overdue waiter cancels.
	// Capacity before that issued slot is no longer available for a refund.
	if index < 0 || index == len(l.waiters) || !waiter.at.After(l.lastRequest) {
		return
	}
	previous := l.lastRequest
	if index > 0 && l.waiters[index-1].at.After(previous) {
		previous = l.waiters[index-1].at
	}
	first := l.waiters[index]
	// Rates can change between reservations. Keep the first follower at least
	// its own interval from the previous slot, then shift all followers equally.
	advance := min(waiter.interval, first.at.Sub(previous.Add(first.interval)))
	if advance <= 0 {
		return
	}
	for _, queued := range l.waiters[index:] {
		queued.at = queued.at.Add(-advance)
		select {
		case queued.wake <- struct{}{}:
		default:
		}
	}
}

func (l *AdaptiveLimiter) OnSuccess() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.successes++
	if l.successes >= l.rampAfter {
		newRate := l.rate * 1.25
		if l.ceiling > 0 && newRate > l.ceiling*0.9 {
			newRate = l.ceiling * 0.9
		}
		// The configured rate is a maximum, not a starting point.
		if newRate > l.max {
			newRate = l.max
		}
		l.rate = newRate
		l.successes = 0
	}
}

func (l *AdaptiveLimiter) OnRateLimit() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ceiling = l.rate
	l.rate = l.rate / 2
	if l.rate < 0.5 {
		l.rate = 0.5
	}
	if l.rate > l.max {
		l.rate = l.max
	}
	l.successes = 0
}

func (l *AdaptiveLimiter) Rate() float64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// MaxRetryWait caps the wait derived from a Retry-After header so a buggy
// or hostile upstream cannot pin a CLI for hours.
const MaxRetryWait = 60 * time.Second

const (
	defaultRetryWait               = 5 * time.Second
	unixEpochSecondsThreshold      = 1_000_000_000
	unixEpochMillisecondsThreshold = 1_000_000_000_000
)

// retryAfterNow is the clock RetryAfterOrFallback reads. It defaults to
// time.Now (so production behavior is unchanged) and is overridable in tests
// for exact, non-flaky assertions on HTTP-date / epoch Retry-After parsing.
// test seam for deterministic time-dependent tests.
var retryAfterNow = time.Now

// RetryAfterOrFallback parses an HTTP Retry-After header (RFC 7231:
// delta-seconds or HTTP-date), plus the common Unix epoch
// seconds/milliseconds variants some APIs emit. Waits are capped at
// MaxRetryWait, and a missing or unparseable header yields 5s.
//
// It also reports whether the returned wait is that synthetic default rather
// than a value the server actually supplied. A caller that scales its own
// backoff needs the distinction: a server-supplied wait must be honoured as
// sent, while the synthetic default is ours to adjust.
func RetryAfterOrFallback(resp *http.Response) (wait time.Duration, fallback bool) {
	if resp == nil {
		return defaultRetryWait, true
	}
	header := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if header == "" {
		return defaultRetryWait, true
	}
	if value, err := strconv.ParseInt(header, 10, 64); err == nil {
		if value <= 0 {
			// Non-positive delta-seconds carry no usable delay, so the wait
			// below is ours, not the server's.
			return defaultRetryWait, true
		}
		return retryAfterFromNumber(value), false
	}
	if t, err := http.ParseTime(header); err == nil {
		wait := t.Sub(retryAfterNow())
		if wait > MaxRetryWait {
			return MaxRetryWait, false
		}
		if wait > 0 {
			return wait, false
		}
	}
	return defaultRetryWait, true
}

func retryAfterFromNumber(value int64) time.Duration {
	if value <= 0 {
		return defaultRetryWait
	}
	if value > int64(MaxRetryWait/time.Second) {
		if wait := retryAfterEpochWait(value); wait > 0 {
			if wait > MaxRetryWait {
				return MaxRetryWait
			}
			return wait
		}
		return MaxRetryWait
	}
	return time.Duration(value) * time.Second
}

func retryAfterEpochWait(value int64) time.Duration {
	switch {
	case value >= unixEpochMillisecondsThreshold:
		return time.UnixMilli(value).Sub(retryAfterNow())
	case value >= unixEpochSecondsThreshold:
		return time.Unix(value, 0).Sub(retryAfterNow())
	default:
		return 0
	}
}
