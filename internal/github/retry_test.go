package github

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestIsRetryableStatus(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		headers    http.Header
		body       string
		want       bool
	}{
		{
			name:       "retries 429 too many requests",
			statusCode: http.StatusTooManyRequests,
			want:       true,
		},
		{
			name:       "retries 502 bad gateway",
			statusCode: http.StatusBadGateway,
			want:       true,
		},
		{
			name:       "retries 503 service unavailable",
			statusCode: http.StatusServiceUnavailable,
			want:       true,
		},
		{
			name:       "retries 403 with retry-after header",
			statusCode: http.StatusForbidden,
			headers:    http.Header{"Retry-After": []string{"5"}},
			want:       true,
		},
		{
			name:       "retries 403 with zero rate limit remaining",
			statusCode: http.StatusForbidden,
			headers:    http.Header{"X-Ratelimit-Remaining": []string{"0"}},
			want:       true,
		},
		{
			name:       "retries 403 with secondary rate limit message",
			statusCode: http.StatusForbidden,
			body:       `{"message":"You have exceeded a secondary rate limit."}`,
			want:       true,
		},
		{
			name:       "does not retry 403 missing permission",
			statusCode: http.StatusForbidden,
			headers:    http.Header{"X-Ratelimit-Remaining": []string{"4999"}},
			body:       `{"message":"Resource not accessible by personal access token"}`,
			want:       false,
		},
		{
			name:       "does not retry 404 not found",
			statusCode: http.StatusNotFound,
			want:       false,
		},
		{
			name:       "does not retry 401 unauthorized",
			statusCode: http.StatusUnauthorized,
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := tc.headers
			if headers == nil {
				headers = http.Header{}
			}
			got := isRetryableStatus(tc.statusCode, headers, []byte(tc.body))
			if got != tc.want {
				t.Fatalf("isRetryableStatus(%d) = %v, want %v", tc.statusCode, got, tc.want)
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		headers http.Header
		attempt int
		want    time.Duration
		wantOK  bool
	}{
		{
			name:    "uses integer retry-after seconds",
			headers: http.Header{"Retry-After": []string{"7"}},
			attempt: 0,
			want:    7 * time.Second,
			wantOK:  true,
		},
		{
			name:    "uses HTTP-date retry-after",
			headers: http.Header{"Retry-After": []string{fixedNow.Add(12 * time.Second).Format(http.TimeFormat)}},
			attempt: 0,
			want:    12 * time.Second,
			wantOK:  true,
		},
		{
			name:    "rejects retry-after exceeding max wait",
			headers: http.Header{"Retry-After": []string{"300"}},
			attempt: 0,
			wantOK:  false,
		},
		{
			name: "uses x-ratelimit-reset when remaining is zero",
			headers: http.Header{
				"X-Ratelimit-Remaining": []string{"0"},
				"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(10*time.Second).Unix(), 10)},
			},
			attempt: 0,
			want:    11 * time.Second,
			wantOK:  true,
		},
		{
			name: "rejects x-ratelimit-reset exceeding max wait",
			headers: http.Header{
				"X-Ratelimit-Remaining": []string{"0"},
				"X-Ratelimit-Reset":     []string{strconv.FormatInt(fixedNow.Add(30*time.Minute).Unix(), 10)},
			},
			attempt: 0,
			wantOK:  false,
		},
		{
			name:    "falls back to exponential backoff on attempt 0",
			headers: http.Header{},
			attempt: 0,
			want:    time.Second,
			wantOK:  true,
		},
		{
			name:    "falls back to exponential backoff on attempt 3",
			headers: http.Header{},
			attempt: 3,
			want:    8 * time.Second,
			wantOK:  true,
		},
		{
			name:    "caps exponential backoff at maxBackoffDelay",
			headers: http.Header{},
			attempt: 6,
			want:    maxBackoffDelay,
			wantOK:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := retryDelay(tc.headers, tc.attempt, fixedNow)
			if ok != tc.wantOK {
				t.Fatalf("retryDelay ok = %v, want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("retryDelay = %v, want %v", got, tc.want)
			}
		})
	}
}
