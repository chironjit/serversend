package client

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chironjit/serversend/shared/api"
)

type resetBody struct{ sent bool }

func (b *resetBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errors.New("stream reset by peer")
	}
	b.sent = true
	return copy(p, "partial"), nil
}
func (*resetBody) Close() error { return nil }

// Failures a retry can cure must be classified as transient: a response cut
// off mid-body, an internal server error and a bare gateway status.
func TestInterruptedAndServerSideFailuresAreTransient(t *testing.T) {
	body := &networkBody{ReadCloser: &resetBody{}, url: "https://server.test/x"}
	if _, err := io.ReadAll(body); !transientTransferError(err) {
		t.Fatalf("cut-off body: %v", err)
	}
	if n, err := (&networkBody{ReadCloser: io.NopCloser(strings.NewReader(""))}).Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatal("end of body must stay io.EOF")
	}
	if !transientTransferError(api.Error{Code: api.InternalError, Message: "try again"}) {
		t.Fatal("internal server error not retried")
	}
	if transientTransferError(api.Error{Code: api.NotFound, Message: "gone"}) {
		t.Fatal("a definite answer was retried")
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusBadGateway)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	c, err := New(server.URL, fingerprint(server.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = c.do(t.Context(), call{method: "GET", path: "/capabilities"})
	var failure api.Error
	if !errors.As(err, &failure) || failure.Code != api.Unavailable || failure.RetryAfterSeconds != 7 || !transientTransferError(err) {
		t.Fatalf("bare 502: %v", err)
	}
}
