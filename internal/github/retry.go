package github

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxRetryAttempts = 5
	baseRetryDelay   = time.Second
	maxBackoffDelay  = 30 * time.Second
	maxRetryWait     = 2 * time.Minute
)

func isRetryableStatus(statusCode int, headers http.Header, body []byte) bool {
	if statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError {
		return true
	}
	if statusCode != http.StatusForbidden {
		return false
	}
	return isRateLimitResponse(headers, body)
}

func isRateLimitResponse(headers http.Header, body []byte) bool {
	if headers.Get("Retry-After") != "" {
		return true
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	return strings.Contains(strings.ToLower(string(body)), "rate limit")
}

func retryDelay(headers http.Header, attempt int, now time.Time) (time.Duration, bool) {
	if delay, ok := parseRetryAfter(headers.Get("Retry-After"), now); ok {
		if delay > maxRetryWait {
			return 0, false
		}
		return delay, true
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		if delay, ok := parseRateLimitReset(headers.Get("X-RateLimit-Reset"), now); ok {
			if delay > maxRetryWait {
				return 0, false
			}
			return delay, true
		}
	}
	delay := min(baseRetryDelay<<attempt, maxBackoffDelay)
	return delay, true
}

func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return baseRetryDelay, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if ts, err := http.ParseTime(raw); err == nil {
		delay := ts.Sub(now)
		if delay <= 0 {
			return baseRetryDelay, true
		}
		return delay, true
	}
	return 0, false
}

func parseRateLimitReset(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	epoch, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	// Add 1s past the reset boundary so the next request lands in the fresh window.
	delay := time.Unix(epoch, 0).Sub(now) + time.Second
	if delay <= 0 {
		return baseRetryDelay, true
	}
	return delay, true
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
