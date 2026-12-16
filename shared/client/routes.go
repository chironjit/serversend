package client

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/chironjit/serversend/shared/protocol"
)

// routeTransport selects only operator-approved endpoints. Connection probes
// carry no credentials; each endpoint independently verifies TLS and identity.
// Application requests are never replayed here after an ambiguous failure.
type routeTransport struct {
	mu       sync.Mutex
	primary  string
	routes   []*adaptiveTransport
	failed   []time.Time
	selected int
	log      *logSink
}

func NewVerifiedRoutes(origin string, endpoints []string, trust Trust) (*Client, error) {
	if len(endpoints) > 7 {
		return nil, errors.New("at most eight routes are supported")
	}
	if len(endpoints) > 0 && trust.Identity.Validate() != nil {
		return nil, errors.New("pair the server before approving alternate routes")
	}
	c, err := NewVerified(origin, trust)
	if err != nil {
		return nil, err
	}
	t := &routeTransport{log: c.log, primary: origin, routes: []*adaptiveTransport{c.http.Transport.(*adaptiveTransport)}, failed: make([]time.Time, 1)}
	seen := map[string]bool{origin: true}
	for _, endpoint := range endpoints {
		if protocol.ValidateOrigin(endpoint) != nil || seen[endpoint] {
			t.Close()
			return nil, errors.New("routes must be distinct HTTPS origins")
		}
		seen[endpoint] = true
		route, e := NewVerified(endpoint, trust)
		if e != nil {
			t.Close()
			return nil, e
		}
		// Every route reports to the one logger set on the returned client.
		route.identity.log = c.log
		route.http.Transport.(*adaptiveTransport).log = c.log
		t.routes = append(t.routes, route.http.Transport.(*adaptiveTransport))
		t.failed = append(t.failed, time.Time{})
	}
	c.http.Transport = t
	return c, nil
}

func (t *routeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+"://"+r.URL.Host != t.primary {
		return nil, errors.New("unapproved request origin")
	}
	// Routes that failed to connect rest for ten seconds while another can
	// serve. When none can, the one that has rested longest is tried anyway:
	// a request is never refused without an attempt.
	t.mu.Lock()
	now := time.Now()
	var order []int
	oldest := -1
	for offset := range t.routes {
		i := (t.selected + offset) % len(t.routes)
		if !now.Before(t.failed[i]) {
			order = append(order, i)
		} else if oldest < 0 || t.failed[i].Before(t.failed[oldest]) {
			oldest = i
		}
	}
	if len(order) == 0 {
		order = []int{oldest}
	}
	t.mu.Unlock()
	var last error
	for _, i := range order {
		route := t.routes[i]
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, err := route.connection(ctx)
		cancel()
		if err != nil {
			var certificate *tls.CertificateVerificationError
			if errors.Is(err, ErrIdentityChanged) || errors.As(err, &certificate) {
				t.log.log("error", "route refused: server identity or certificate not trusted", "route", route.origin, "error", err)
				return nil, errors.Join(ErrIdentityChanged, err)
			}
			if r.Context().Err() != nil {
				return nil, r.Context().Err()
			}
			t.mu.Lock()
			t.failed[i] = time.Now().Add(10 * time.Second)
			t.mu.Unlock()
			if len(t.routes) > 1 {
				t.log.log("warn", "route unavailable; trying the next", "route", route.origin, "error", err)
			}
			last = err
			continue
		}
		t.mu.Lock()
		changed := t.selected != i
		t.selected = i
		t.mu.Unlock()
		if changed {
			t.log.log("info", "route selected", "route", route.origin)
		}
		request := r.Clone(r.Context())
		target, _ := url.Parse(route.origin)
		request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
		request.Host = target.Host
		// A request that fails on a working connection says nothing about the
		// route. The route's transport drops a dead connection itself, and the
		// next request then fails to connect above.
		return route.RoundTrip(request)
	}
	if len(t.routes) > 1 {
		t.log.log("warn", "no approved route is reachable", "origin", t.primary, "error", last)
	}
	return nil, last
}
func (t *routeTransport) CloseIdleConnections() {
	for _, r := range t.routes {
		r.h2.CloseIdleConnections()
	}
}
func (t *routeTransport) Close() error {
	for _, r := range t.routes {
		_ = r.Close()
	}
	return nil
}
