package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chironjit/serversend/apps/desktop/internal/applog"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
)

func loggedQueue(t *testing.T) (*durableQueue, func() string) {
	t.Helper()
	log := applog.Open(t.TempDir())
	t.Cleanup(log.Close)
	m := &Manager{ctx: t.Context(), emit: func(Item) {}}
	m.SetLog(log)
	return &durableQueue{manager: m}, func() string {
		data, err := os.ReadFile(log.Path())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
}

// Errors of the kinds a private transfer meets, each naming the private file.
func privateFailures(path string) []error {
	name := filepath.Base(path)
	network := &url.Error{Op: "Put", URL: "https://files.example:58443/api/v1/uploads/33333333333333333333333333333333/chunks/2", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}}
	return []error{
		&fs.PathError{Op: "open source", Path: path, Err: syscall.EACCES},
		fmt.Errorf("%q cannot be used as a file name on the server", name),
		fmt.Errorf("staging %s: %w", path, syscall.ENOSPC),
		fmt.Errorf("could not reach the server: %w", network),
		&url.Error{Op: "Post", URL: "https://files.example:58443/api/v1/uploads", Err: &fs.PathError{Op: "read", Path: path, Err: syscall.EIO}},
		&source.SkipError{Path: path, Reason: source.LinkReason},
		errors.Join(errors.New(name), api.Error{Code: api.Overloaded, Message: "The server is busy", RetryAfterSeconds: 5}),
		fmt.Errorf("uploading %s: %w", name, client.ErrSourceChanged),
	}
}

func TestPrivateTransfersNeverLogNamesOrPaths(t *testing.T) {
	q, logged := loggedQueue(t)
	path := filepath.Join(t.TempDir(), "Tax returns", "passport-scan.pdf")
	task := durableTask{ID: 41, BatchID: 3, Kind: "upload", Name: "passport-scan.pdf", Total: 5 << 20, Attempts: 2, Payload: durablePayload{Private: true, Path: path, Root: filepath.Dir(path)}}
	for _, failure := range privateFailures(path) {
		q.logOutcome(task, "failed", privateAttention, failure, 0)
		// Retries reported by the client for this task follow the same rules.
		q.taskLogger(task)("warn", "request failed; retrying", "attempt", 1, "error", failure)
	}
	q.logScanned(durableTask{ID: 40, BatchID: 3, Kind: "scan_upload", Payload: durablePayload{Private: true, Path: filepath.Dir(path)}}, []durableTask{{Kind: "upload", State: "failed", Error: "open " + path + ": permission denied", Payload: durablePayload{Private: true, Path: path}}})
	got := logged()
	for _, private := range []string{"passport-scan", "Tax returns", filepath.Dir(path)} {
		if strings.Contains(got, private) {
			t.Fatalf("%q reached the log:\n%s", private, got)
		}
	}
	for _, kept := range []string{
		`msg="transfer failed" task=41 batch=3 kind=upload private=true size=5242880 state=failed attempt=3`,
		`error="open source: permission denied"`,
		`error="(details withheld for a private transfer)"`,
		`error_types="*fmt.wrapError > syscall.Errno"`,
		"error=\"no space left on device\"",
		`error="Put https://files.example:58443/api/v1/uploads/33333333333333333333333333333333/chunks/2: dial tcp: connect: connection refused"`,
		`error="Post https://files.example:58443/api/v1/uploads: read: input/output error"`,
		`error="overloaded: The server is busy"`,
		`msg="request failed; retrying" task=41`,
		`msg="folder entry failed" parent_task=40 batch=3 kind=upload private=true state=failed`,
	} {
		if !strings.Contains(got, kept) {
			t.Fatalf("%q missing from the log:\n%s", kept, got)
		}
	}
}

func TestStandardTransfersLogPathAndFullErrorChain(t *testing.T) {
	q, logged := loggedQueue(t)
	path := filepath.Join(t.TempDir(), "report.txt")
	task := durableTask{ID: 9, BatchID: 2, Kind: "download", Total: 1234, Attempts: 0, Payload: durablePayload{Path: path}}
	failure := fmt.Errorf("could not reach the server: %w", &url.Error{Op: "Get", URL: "https://files.example:58443/api/v1/files/1/versions/2/chunks/0", Err: io.ErrUnexpectedEOF})
	q.logOutcome(task, "waiting_network", failure.Error(), failure, time.Now().Add(5*time.Second).UnixMilli())
	q.logOutcome(task, "done", "", nil, 0)
	q.logOutcome(task, "queued", "", errContinue, 0)
	q.logOutcome(task, "queued", "", context.Canceled, 0)
	q.logOutcome(task, "done", client.ErrContentMismatch.Error(), nil, 0)
	for range 3 {
		q.logOutcome(task, "waiting_vault", "", errors.New("vault is locked"), time.Now().Add(time.Second).UnixMilli())
	}
	q.logStorage("", errors.New("database is locked"))
	q.logStorage("database is locked", errors.New("database is locked"))
	q.logStorage("", context.Canceled)
	got := logged()
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected five entries, got %d:\n%s", len(lines), got)
	}
	for i, kept := range []string{
		`level=WARN msg="transfer waiting for the network" task=9 batch=2 kind=download private=false size=1234 path=` + path + ` state=waiting_network attempt=1 done=0 retry_in=5s`,
		`level=INFO msg="transfer interrupted; requeued"`,
		`level=WARN msg="transfer completed with a warning"`,
		`level=INFO msg="transfer waiting for the vault to be unlocked"`,
		`level=ERROR msg="queue storage error" error="database is locked"`,
	} {
		if !strings.Contains(lines[i], kept) {
			t.Fatalf("entry %d lacks %q:\n%s", i, kept, got)
		}
	}
	if !strings.Contains(lines[0], `chunks/0\": unexpected EOF" error_types="*fmt.wrapError > *url.Error > *errors.errorString"`) {
		t.Fatalf("error chain missing:\n%s", lines[0])
	}
}

func TestFailedTaskOutcomeReachesTheLog(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := openDurable(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	fixture := &durableUploadFixture{puts: map[int64]int{}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(fixture.handler))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	digest := sha256.Sum256(server.Certificate().Raw)
	c := durableFixtureClient(t, server.URL, hex.EncodeToString(digest[:]))
	scope := protocol.Scope{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222"}
	missing := filepath.Join(root, "missing-report.txt")
	if _, err = store.create(t.Context(), scope, "selection", []durableTask{{Kind: "upload", Name: "missing-report.txt", Payload: durablePayload{Path: missing}}}); err != nil {
		t.Fatal(err)
	}
	task, err := store.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	q := durableFixtureQueue(t, store, c)
	log := applog.Open(filepath.Join(root, "log"))
	defer log.Close()
	q.manager.SetLog(log)
	c.SetLogger(q.manager.record)
	q.run(t.Context(), c, task)
	data, err := os.ReadFile(log.Path())
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	// Which waiting or failed state a missing source maps to is the queue's concern.
	if !strings.Contains(got, ` task=1 batch=1 kind=upload private=false size=0 path=`+missing+` state=`) || !strings.Contains(got, " attempt=1 ") || !strings.Contains(got, `error_types="*fs.PathError`) {
		t.Fatalf("outcome missing:\n%s", got)
	}
	if strings.Contains(got, "memory-session") {
		t.Fatalf("access token reached the log:\n%s", got)
	}
	// Without a log, and with a nil one, the queue behaves the same.
	silent := &Manager{}
	silent.record("error", "discarded")
	silent.recordFailure("sign-in", nil, errors.New("discarded"))
	if silent.LogPath() != "" {
		t.Fatal("unexpected log path")
	}
}
