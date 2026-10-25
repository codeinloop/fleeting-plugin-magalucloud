package mgcclient

import (
	"context"
	"net/http"

	"golang.org/x/time/rate"
)

// Read rate limit (D-021, D-026): token bucket of 5 requests per second with a
// burst of 10. No limit is documented by Magalu (QST-003), so this is a
// conservative internal constant, not a configuration key.
const (
	readRateLimit = 5
	readBurst     = 10
)

// Limiter is the subset of *rate.Limiter used by the client; tests inject a
// counting implementation instead of sleeping.
type Limiter interface {
	Wait(ctx context.Context) error
}

// newReadLimiter returns the default read limiter.
func newReadLimiter() Limiter {
	return rate.NewLimiter(rate.Limit(readRateLimit), readBurst)
}

// limitedTransport waits on the limiter before every HTTP request, including
// SDK retries. It is only installed on the clients that perform reads, never
// on create or delete, which the runner already throttles through
// scale_throttle (D-009, REL-003).
type limitedTransport struct {
	limiter Limiter
	next    http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.limiter.Wait(req.Context()); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// emptyBodyGuard turns a 204 No Content answer to a GET or a POST into
// ErrEmptyResponse before the SDK sees it (REL-001, D-044). A DELETE answers
// 204 on success and passes through.
type emptyBodyGuard struct {
	next http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (g *emptyBodyGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := g.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusNoContent ||
		(req.Method != http.MethodGet && req.Method != http.MethodPost) {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, ErrEmptyResponse
}
