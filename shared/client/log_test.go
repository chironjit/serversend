package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedEvents struct {
	mu     sync.Mutex
	events []string
}

func (r *recordedEvents) log(level, message string, attrs ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	event := level + " " + message + " " + fmt.Sprint(attrs...)
	for i := 0; i+1 < len(attrs); i += 2 {
		if key, _ := attrs[i].(string); key == "error" {
			if _, ok := attrs[i+1].(error); !ok {
				event += " error-is-not-an-error-value"
			}
		}
	}
	r.events = append(r.events, event)
}

func (r *recordedEvents) has(fragment string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range r.events {
		if strings.Contains(event, fragment) && !strings.Contains(event, "error-is-not-an-error-value") {
			return true
		}
	}
	return false
}

func TestLoggerIsOptionalAndNilSafe(t *testing.T) {
	var sink *logSink
	sink.log("info", "discarded")
	(&logSink{}).log("info", "discarded")
	var nilLogger Logger
	if ctx := WithLogger(t.Context(), nilLogger); ctx != t.Context() {
		t.Fatal("a nil logger changed the context")
	}
	logOperation(t.Context(), "info", "discarded")

	server, _ := dualTransportFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { testPasswordResponse(w) }), false)
	c, err := New(server.URL, fingerprint(server.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SetLogger(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := c.Password(ctx, "user", "secret"); err != nil {
		t.Fatal(err)
	}
	// A client built without a sink also accepts, and ignores, a logger.
	(&Client{}).SetLogger(func(string, string, ...any) { t.Error("unexpected event") })
}

func TestLoggerReportsFallbackAndRetry(t *testing.T) {
	server, _ := dualTransportFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { testPasswordResponse(w) }), false)
	c, err := New(server.URL, fingerprint(server.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	var recorded recordedEvents
	c.SetLogger(recorded.log)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := c.Password(ctx, "user", "do-not-log-this-password"); err != nil {
		t.Fatal(err)
	}
	if !recorded.has("info HTTP/3 unavailable; falling back to HTTP/2") || !recorded.has("info connected") {
		t.Fatalf("fallback was not reported: %q", recorded.events)
	}

	calls := 0
	err = retryTransfer(WithLogger(t.Context(), recorded.log), func() error {
		if calls++; calls == 1 {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if err != nil || calls != 2 || !recorded.has("warn request failed; retrying") {
		t.Fatalf("err=%v calls=%d events=%q", err, calls, recorded.events)
	}
	for _, event := range recorded.events {
		if strings.Contains(event, "do-not-log-this-password") || strings.Contains(event, "challenge") {
			t.Fatalf("secret reached the log hook: %q", event)
		}
	}
}
