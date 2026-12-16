package transfer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/chironjit/serversend/apps/desktop/internal/applog"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/source"
	"github.com/chironjit/serversend/shared/vault"
)

// Diagnostic logging. Privacy rules: never record credentials, codes, keys or
// challenge values, and for private (vault) transfers never a name or local
// path; see privateErrorText. Standard transfers may record their local path.

// DataDir is the app's private per-user directory, holding the queue database
// and the diagnostic log.
func DataDir() (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(config, "ServerSend"), nil
}

// SetLog directs diagnostics to log. The default, and nil, record nothing.
func (m *Manager) SetLog(log *applog.Log) { m.log.Store(log) }

// LogPath is the diagnostic log file, or "" when there is none.
func (m *Manager) LogPath() string { return m.log.Load().Path() }

func (m *Manager) record(level, message string, attrs ...any) {
	m.log.Load().Log(level, message, attrs...)
}

// recordFailure logs a failed account or connection action with the cause
// that the displayed message may hide. It never receives what the user typed.
func (m *Manager) recordFailure(action string, c *client.Client, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	attrs := []any{"error", err, "error_types", applog.Types(err)}
	if c != nil {
		attrs = append([]any{"origin", c.Origin()}, attrs...)
	}
	m.record("warn", action+" failed", attrs...)
}

func taskAttrs(t durableTask) []any {
	attrs := []any{"task", t.ID, "batch", t.BatchID, "kind", t.Kind, "private", t.Payload.Private, "size", t.Total}
	if !t.Payload.Private {
		attrs = append(attrs, "path", t.Payload.Path)
	}
	return attrs
}

func errorAttrs(private bool, err error) []any {
	text := err.Error()
	if private {
		text = privateErrorText(err)
		if text == "" {
			text = "(details withheld for a private transfer)"
		}
	}
	return []any{"error", text, "error_types", applog.Types(err)}
}

// privateErrorText keeps only the parts of an error chain that cannot carry a
// file name or local path: server error codes and messages (the server never
// sees private names), network and certificate failures, system error numbers
// and fixed sentinel texts. Wrapper messages are dropped.
func privateErrorText(err error) string {
	switch e := err.(type) {
	case nil:
		return ""
	case api.Error, syscall.Errno, *net.OpError, *net.DNSError, *os.SyscallError, *tls.CertificateVerificationError, x509.UnknownAuthorityError, x509.CertificateInvalidError, x509.HostnameError:
		return e.Error()
	case *url.Error:
		return e.Op + " " + e.URL + ": " + privateErrorText(e.Err)
	case *fs.PathError:
		return e.Op + ": " + privateErrorText(e.Err)
	case *source.SkipError:
		return e.Reason
	}
	for _, fixed := range []error{context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF, client.ErrIdentityChanged, client.ErrTOTPRequired, client.ErrSourceChanged, client.ErrContentMismatch, vault.ErrLocked} {
		if err == fixed {
			return err.Error()
		}
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		return privateErrorText(wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		for _, each := range wrapped.Unwrap() {
			if text := privateErrorText(each); text != "" {
				return text
			}
		}
	}
	return ""
}

// taskLog attributes the client's retries during one task to that task.
func (q *durableQueue) taskLog(ctx context.Context, t durableTask) context.Context {
	return client.WithLogger(ctx, q.taskLogger(t))
}

func (q *durableQueue) taskLogger(t durableTask) client.Logger {
	base := taskAttrs(t)
	return func(level, message string, attrs ...any) {
		all := append([]any{}, base...)
		for i := 0; i+1 < len(attrs); i += 2 {
			if err, ok := attrs[i+1].(error); ok {
				all = append(all, errorAttrs(t.Payload.Private, err)...)
			} else {
				all = append(all, attrs[i], attrs[i+1])
			}
		}
		q.manager.record(level, message, all...)
	}
}

var outcomes = map[string][2]string{
	"failed":                 {"error", "transfer failed"},
	"retry_scheduled":        {"warn", "transfer retry scheduled"},
	"waiting_network":        {"warn", "transfer waiting for the network"},
	"waiting_authentication": {"warn", "transfer waiting for sign-in"},
	"waiting_capacity":       {"warn", "transfer waiting for capacity"},
	"waiting_vault":          {"info", "transfer waiting for the vault to be unlocked"},
	"skipped":                {"warn", "transfer skipped"},
	"cancelled":              {"info", "transfer cancelled"},
	"cancel_pending":         {"warn", "transfer cancellation pending"},
	"queued":                 {"info", "transfer interrupted; requeued"},
	"done":                   {"warn", "transfer completed with a warning"},
}

// logOutcome records every task result except a plain success or a plain
// cancellation, whose decision is already recorded once as a queue action. message is the
// text shown in the queue, already masked for private transfers.
func (q *durableQueue) logOutcome(t durableTask, state, message string, err error, retryAt int64) {
	if q.manager.log.Load() == nil || errors.Is(err, errContinue) || (err == nil && message == "" && (state == "done" || state == "queued" || state == "cancelled")) {
		return
	}
	// A locked vault is polled every second; record the wait once per task.
	q.logMu.Lock()
	waiting := q.vaultWaits[t.ID]
	if state != "waiting_vault" {
		delete(q.vaultWaits, t.ID)
	} else if !waiting {
		if q.vaultWaits == nil || len(q.vaultWaits) >= 4096 {
			q.vaultWaits = map[int]bool{}
		}
		q.vaultWaits[t.ID] = true
	}
	q.logMu.Unlock()
	if state == "waiting_vault" && waiting {
		return
	}
	outcome, known := outcomes[state]
	if !known {
		outcome = [2]string{"info", "transfer " + state}
	}
	attrs := append(taskAttrs(t), "state", state, "attempt", t.Attempts+1, "done", t.Done)
	if retryAt > 0 {
		attrs = append(attrs, "retry_in", time.Until(time.UnixMilli(retryAt)).Round(time.Second).String())
	}
	if message != "" {
		attrs = append(attrs, "message", message)
	}
	if err != nil {
		attrs = append(attrs, errorAttrs(t.Payload.Private, err)...)
	}
	q.manager.record(outcome[0], outcome[1], attrs...)
}

// logScanned records folder entries that were listed but cannot be uploaded.
func (q *durableQueue) logScanned(parent durableTask, children []durableTask) {
	for _, child := range children {
		if child.State != "failed" && child.State != "skipped" {
			continue
		}
		attrs := []any{"parent_task", parent.ID, "batch", parent.BatchID, "kind", child.Kind, "private", parent.Payload.Private, "state", child.State}
		if !parent.Payload.Private {
			attrs = append(attrs, "path", child.Payload.Path, "error", child.Error)
		}
		q.manager.record("warn", "folder entry "+child.State, attrs...)
	}
}

// logStorage records a queue database failure once per distinct message.
func (q *durableQueue) logStorage(previous string, err error) {
	if err != nil && err.Error() != previous && !errors.Is(err, context.Canceled) {
		q.manager.record("error", "queue storage error", "error", err)
	}
}
