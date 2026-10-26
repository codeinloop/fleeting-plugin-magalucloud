package mgcclient

import (
	"context"
	"net/http"

	"golang.org/x/time/rate"
)

const (
	readRateLimit = 5
	readBurst     = 10
)

type Limiter interface {
	Wait(ctx context.Context) error
}

func newReadLimiter() Limiter {
	return rate.NewLimiter(rate.Limit(readRateLimit), readBurst)
}

type limitedTransport struct {
	limiter Limiter
	next    http.RoundTripper
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.limiter.Wait(req.Context()); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(req)
}

type emptyBodyGuard struct {
	next http.RoundTripper
}

func (g *emptyBodyGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := g.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusNoContent ||
		(req.Method != http.MethodGet && req.Method != http.MethodPost) {
		return resp, err
	}
	_ = resp.Body.Close()
	return nil, ErrEmptyResponse
}
