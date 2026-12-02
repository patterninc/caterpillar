package http

import (
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/patterninc/caterpillar/internal/pkg/duration"
)

const (
	retryAfterHeader  = "Retry-After"
	defaultMaxRetries = 3
	defaultDelay      = duration.Duration(1 * time.Second)
	statusNilResponse = -1
)

// sleep and jitter are vars so tests can record waits and pin the draw.
var (
	sleep  = time.Sleep
	jitter = rand.N[time.Duration]
)

func getStatusCode(response *http.Response) int {
	if response == nil {
		return statusNilResponse
	}
	return response.StatusCode
}

func (h *httpCore) handleBackoff(attempt int, response *http.Response) {
	sleep(h.backoff(attempt, response, time.Now()))
}

// backoff is the wait before the next attempt. With max_backoff set, a 429
// waits a random time between Retry-After and the longer of Retry-After and
// 2^attempt seconds, capped at max_backoff: a rate limiter's Retry-After is the
// time to its next free slot, which many waiting clients share.
func (h *httpCore) backoff(attempt int, response *http.Response, now time.Time) time.Duration {
	if getStatusCode(response) != http.StatusTooManyRequests {
		return time.Duration(h.RetryDelay)
	}
	ra, hasRA := parseRetryAfter(response.Header.Get(retryAfterHeader), now)
	if h.MaxBackoff <= 0 {
		if hasRA {
			return ra
		}
		return exponential(attempt)
	}
	ceiling := min(max(ra, exponential(attempt)), time.Duration(h.MaxBackoff))
	floor := min(ra, ceiling)
	return floor + jitter(ceiling-floor+1)
}

// exponential returns 2^attempt seconds, saturating instead of overflowing.
func exponential(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 30 {
		attempt = 30
	}
	return time.Duration(1<<attempt) * time.Second
}

// parseRetryAfter reads delay-seconds or an HTTP-date (RFC 9110 10.2.3).
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0, false
		}
		return time.Duration(min(n, int(math.MaxInt64/time.Second))) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0), true
	}
	return 0, false
}
