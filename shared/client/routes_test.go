package client

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/protocol"
)

func TestApprovedRoutesValidationAndFailureCache(t *testing.T) {
	origin := "https://127.0.0.1:58443"
	trust := Trust{Identity: protocol.TrustedIdentity{ServerID: "11111111111111111111111111111111", PublicKey: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}}
	for _, endpoints := range [][]string{{origin}, {"http://127.0.0.2:80"}, {"https://127.0.0.2:58443/path"}, {"https://127.0.0.2:58443", "https://127.0.0.2:58443"}, make([]string, 8)} {
		if c, err := NewVerifiedRoutes(origin, endpoints, trust); err == nil {
			c.Close()
			t.Fatal("invalid approved endpoints accepted")
		}
	}
	if c, err := NewVerifiedRoutes(origin, []string{"https://127.0.0.2:58443"}, Trust{}); err == nil {
		c.Close()
		t.Fatal("alternate route accepted before pairing")
	}
	c, err := NewVerifiedRoutes(origin, []string{"https://127.0.0.2:58443"}, trust)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	routes := c.http.Transport.(*routeTransport)
	request, _ := http.NewRequestWithContext(t.Context(), "POST", "https://unapproved.test:58443/auth/password", nil)
	if _, err = routes.RoundTrip(request); err == nil {
		t.Fatal("unapproved origin reached transport")
	}
	for i := range routes.failed {
		routes.failed[i] = time.Now().Add(time.Minute)
	}
	// With every route resting, the request is still attempted rather than refused.
	routes.failed[1] = time.Now().Add(time.Second)
	if _, err = c.Password(t.Context(), "user", "never-send"); err == nil || strings.Contains(err.Error(), "temporarily unavailable") {
		t.Fatal("request refused without an attempt", err)
	}
	if !routes.failed[1].After(time.Now().Add(5*time.Second)) || !routes.failed[0].After(time.Now().Add(30*time.Second)) {
		t.Fatal("the longest-rested route was not the one tried")
	}
}

// One failed request on a working connection must not make the next wait.
func TestFailedRequestDoesNotBlockTheRoute(t *testing.T) {
	tcp, _ := dualTransportFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Test") == "abort" {
			panic(http.ErrAbortHandler)
		}
		testPasswordResponse(w)
	}), false)
	c, err := NewWithOptions(tcp.URL, fingerprint(tcp.Certificate()), TransportOptions{PreferHTTP3: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.http.Transport = &routeTransport{log: c.log, primary: tcp.URL, routes: []*adaptiveTransport{c.http.Transport.(*adaptiveTransport)}, failed: make([]time.Time, 1)}
	for _, kind := range []string{"abort", "", "abort", ""} {
		response, err := c.do(t.Context(), call{method: "POST", path: "/auth/password", header: http.Header{"Test": {kind}}})
		if err == nil {
			response.Body.Close()
		}
		if (err != nil) != (kind == "abort") {
			t.Fatalf("%q request: %v", kind, err)
		}
	}
}
