package http

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/patterninc/caterpillar/internal/pkg/duration"
)

func resp429(retryAfter string) *http.Response {
	h := http.Header{}
	if retryAfter != "" {
		h.Set(retryAfterHeader, retryAfter)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h}
}

func TestBackoff(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		maxBackoff time.Duration
		attempt    int
		resp       *http.Response
		lo, hi     time.Duration
	}{
		{"429 seconds", 0, 1, resp429("7"), 7 * time.Second, 7 * time.Second},
		{"429 http date", 0, 1, resp429(now.Add(90 * time.Second).Format(http.TimeFormat)), 90 * time.Second, 90 * time.Second},
		{"429 date in the past", 0, 1, resp429(now.Add(-time.Minute).Format(http.TimeFormat)), 0, 0},
		{"429 no header is exponential", 0, 3, resp429(""), 8 * time.Second, 8 * time.Second},
		{"429 bad header is exponential", 0, 2, resp429("soon"), 4 * time.Second, 4 * time.Second},
		{"429 large attempt does not overflow", 0, 100, resp429(""), time.Duration(1<<30) * time.Second, time.Duration(1<<30) * time.Second},
		{"max_backoff caps exponential", 60 * time.Second, 19, resp429(""), 0, 60 * time.Second},
		{"max_backoff caps retry-after", 30 * time.Second, 1, resp429("120"), 30 * time.Second, 30 * time.Second},
		{"max_backoff keeps a longer retry-after", 60 * time.Second, 1, resp429("10"), 10 * time.Second, 10 * time.Second},
		{"max_backoff grows past a short retry-after", 60 * time.Second, 4, resp429("1"), 1 * time.Second, 16 * time.Second},
		{"huge retry-after saturates", 0, 1, resp429("9223372037"), time.Duration(math.MaxInt64/time.Second) * time.Second, time.Duration(math.MaxInt64/time.Second) * time.Second},
		{"huge retry-after with max_backoff", 60 * time.Second, 1, resp429("9223372037"), 60 * time.Second, 60 * time.Second},
		{"max_backoff does not touch other statuses", 60 * time.Second, 9, nil, 2 * time.Second, 2 * time.Second},
		{"other status uses retry_delay", 0, 1, &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}}, 2 * time.Second, 2 * time.Second},
		{"nil response uses retry_delay", 0, 1, nil, 2 * time.Second, 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &httpCore{RetryDelay: duration.Duration(2 * time.Second), MaxBackoff: duration.Duration(tc.maxBackoff)}
			for range 200 {
				if got := h.backoff(tc.attempt, tc.resp, now); got < tc.lo || got > tc.hi {
					t.Fatalf("backoff = %s, want in [%s, %s]", got, tc.lo, tc.hi)
				}
			}
		})
	}
}

func TestBackoffJitterSpansFloorToCeiling(t *testing.T) {
	orig := jitter
	t.Cleanup(func() { jitter = orig })
	h := &httpCore{MaxBackoff: duration.Duration(60 * time.Second)}
	resp := resp429("1")

	jitter = func(time.Duration) time.Duration { return 0 }
	if got := h.backoff(4, resp, time.Now()); got != time.Second {
		t.Fatalf("lowest draw = %s, want 1s", got)
	}
	jitter = func(n time.Duration) time.Duration { return n - 1 }
	if got := h.backoff(4, resp, time.Now()); got != 16*time.Second {
		t.Fatalf("highest draw = %s, want 16s", got)
	}
}

func TestBackoffSpreadsWaits(t *testing.T) {
	h := &httpCore{MaxBackoff: duration.Duration(60 * time.Second)}
	seen := map[time.Duration]bool{}
	for range 50 {
		seen[h.backoff(10, resp429("1"), time.Now())] = true
	}
	if len(seen) < 10 {
		t.Fatalf("50 waits took only %d distinct values", len(seen))
	}
}

func TestHandleBackoffSleepsTheComputedWait(t *testing.T) {
	var slept []time.Duration
	orig := sleep
	sleep = func(d time.Duration) { slept = append(slept, d) }
	t.Cleanup(func() { sleep = orig })

	origJitter := jitter
	jitter = func(n time.Duration) time.Duration { return n - 1 }
	t.Cleanup(func() { jitter = origJitter })

	h := &httpCore{RetryDelay: defaultDelay, MaxBackoff: duration.Duration(5 * time.Second)}
	h.handleBackoff(10, resp429(""))
	if len(slept) != 1 || slept[0] != 5*time.Second {
		t.Fatalf("slept %v, want [5s]", slept)
	}
}
