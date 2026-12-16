package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/api"
)

func TestUnreachableServerIsHeldAndProbed(t *testing.T) {
	fixture := &durableUploadFixture{puts: map[int64]int{}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(fixture.handler))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	sum := sha256.Sum256(server.Certificate().Raw)
	c := durableFixtureClient(t, server.URL, hex.EncodeToString(sum[:]))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	m := &Manager{ctx: ctx, client: c, emit: func(Item) {}}
	if err := m.enableDurable(config); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); <-m.Stopped() }()
	q := m.durable
	hold := func() (serverHold, bool) {
		q.mu.Lock()
		defer q.mu.Unlock()
		h, ok := q.holds[c]
		return h, ok
	}
	down := &url.Error{Op: "Post", URL: server.URL, Err: errors.New("connection refused")}

	q.answered(c, down)
	first, held := hold()
	if !held || first.wait != holdStart {
		t.Fatalf("no hold after a network failure: %+v", first)
	}
	// Tasks that were already running fail too; they must not lengthen it.
	q.answered(c, down)
	if h, _ := hold(); h != first {
		t.Fatalf("a straggler changed the hold: %+v", h)
	}

	path := filepath.Join(root, "source")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 8192), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Upload([]string{path}, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond) // longer than a worker's idle poll
	var attempts int
	if err := q.store.db.QueryRow(`SELECT attempts FROM transfer_tasks`).Scan(&attempts); err != nil || attempts != 0 || m.Transfers()[0].State != "queued" {
		t.Fatalf("held task was claimed: attempts=%d err=%v %+v", attempts, err, m.Transfers())
	}

	// A failed probe doubles the wait up to the limit; a stopped one does not.
	probe := func() time.Duration {
		q.mu.Lock()
		defer q.mu.Unlock()
		h := q.holds[c]
		h.probing = true
		q.holds[c] = h
		return h.wait
	}
	for want := 2 * holdStart; ; want = min(2*want, holdLimit) {
		before := probe()
		q.answered(c, context.Canceled)
		if h, _ := hold(); h.probing || h.wait != before {
			t.Fatalf("stopped probe changed the hold: %+v", h)
		}
		probe()
		q.answered(c, down)
		if h, _ := hold(); h.probing || h.wait != want {
			t.Fatalf("want wait %s: %+v", want, h)
		}
		if want == holdLimit {
			break
		}
	}

	// Any answer from the server, even a refusal, ends the hold and the
	// queued task runs.
	q.answered(c, api.Error{Code: api.Conflict})
	if _, held := hold(); held {
		t.Fatal("hold survived an answer")
	}
	for deadline := time.Now().Add(5 * time.Second); m.Transfers()[0].State != "done"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("released task did not run: %+v", m.Transfers())
		}
	}
}
