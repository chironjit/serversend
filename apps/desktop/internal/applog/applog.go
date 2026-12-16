// Package applog is the desktop's local diagnostic log: one size-bounded,
// owner-only text file that never leaves the device. Logging is best effort
// and must never affect the caller, so no method returns an error.
package applog

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	// FileName is the current log; one previous file is kept as FileName+".1".
	FileName = "serversend.log"
	// MaxBytes bounds each of the two files.
	MaxBytes = 5 << 20
)

// Log is safe for concurrent use. A nil *Log discards everything.
type Log struct {
	logger *slog.Logger
	file   *file
}

// Open returns a log writing to dir/FileName. It always returns a usable Log:
// when the file cannot be opened safely, entries are discarded and opening is
// retried on a later write.
func Open(dir string) *Log { return open(dir, MaxBytes) }

func open(dir string, limit int64) *Log {
	f := &file{path: filepath.Join(dir, FileName), limit: limit}
	return &Log{file: f, logger: slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: redact}))}
}

// Path is the current log file, whether or not it exists yet.
func (l *Log) Path() string {
	if l == nil {
		return ""
	}
	return l.file.path
}

// Log records one entry. level is "debug", "info", "warn" or "error" (anything
// else is recorded as info); attrs are alternating keys and values as for slog.
func (l *Log) Log(level, message string, attrs ...any) {
	if l == nil {
		return
	}
	severity := slog.LevelInfo
	switch level {
	case "debug":
		severity = slog.LevelDebug
	case "warn":
		severity = slog.LevelWarn
	case "error":
		severity = slog.LevelError
	}
	l.logger.Log(context.Background(), severity, message, attrs...)
}

// Close releases the file. Later entries reopen it.
func (l *Log) Close() {
	if l == nil {
		return
	}
	l.file.mu.Lock()
	defer l.file.mu.Unlock()
	l.file.close()
}

// Secret-bearing attributes are dropped by name, whatever their value.
var secretKey = regexp.MustCompile(`(?i)token|password|passphrase|secret|credential|authorization|cookie|challenge|recovery|idempotency|totp|otp|nonce|vault_?key|^code$|^key$`)

var (
	bearer = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s"',;]+`)
	// Query strings can carry names and continuation cursors; origins and
	// paths (opaque identifiers) are kept.
	query = regexp.MustCompile(`(https?://[^\s"'?]+)\?[^\s"']*`)
)

const redacted = "[redacted]"

// Scrub removes credentials and URL query strings from free text.
func Scrub(text string) string {
	text = bearer.ReplaceAllString(text, "$1 "+redacted)
	return query.ReplaceAllString(text, "$1?"+redacted)
}

func redact(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
		return a
	}
	if secretKey.MatchString(a.Key) {
		return slog.String(a.Key, redacted)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Scrub(a.Value.String()))
	case slog.KindAny:
		// Errors and other values are flattened to scrubbed text, so no
		// structure is serialized field by field.
		return slog.String(a.Key, Scrub(fmt.Sprint(a.Value.Any())))
	}
	return a
}

// file is an append-only writer with size-based rotation.
type file struct {
	mu    sync.Mutex
	path  string
	limit int64
	f     *os.File
	size  int64
}

func (w *file) Write(entry []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Report success regardless: a failed entry is dropped, not retried.
	if int64(len(entry)) > w.limit {
		return len(entry), nil
	}
	if w.f == nil && !w.open() {
		return len(entry), nil
	}
	if w.size+int64(len(entry)) > w.limit {
		w.close()
		// Rename replaces a link at the destination rather than following it.
		if os.Rename(w.path, w.path+".1") != nil || !w.open() {
			return len(entry), nil
		}
	}
	n, err := w.f.Write(entry)
	w.size += int64(n)
	if err != nil {
		w.close()
	}
	return len(entry), nil
}

func (w *file) close() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

// open never follows a link: a new file is created exclusively, and an
// existing one must be the same regular file before and after opening.
func (w *file) open() bool {
	if os.MkdirAll(filepath.Dir(w.path), 0o700) != nil {
		return false
	}
	before, err := os.Lstat(w.path)
	var f *os.File
	switch {
	case os.IsNotExist(err):
		f, err = os.OpenFile(w.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
	case err != nil || !before.Mode().IsRegular():
		return false
	default:
		f, err = os.OpenFile(w.path, os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (before != nil && !os.SameFile(before, info)) {
		_ = f.Close()
		return false
	}
	_ = f.Chmod(0o600) // tighten a file created by an older build or by hand
	w.f, w.size = f, info.Size()
	return true
}

// Types describes an error chain by its Go types, outermost first. It carries
// no message text, so it is safe where the messages are not.
func Types(err error) string {
	var names []string
	var walk func(error)
	walk = func(err error) {
		if err == nil || len(names) >= 16 {
			return
		}
		names = append(names, fmt.Sprintf("%T", err))
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		case interface{ Unwrap() []error }:
			for _, each := range wrapped.Unwrap() {
				walk(each)
			}
		}
	}
	walk(err)
	return strings.Join(names, " > ")
}
