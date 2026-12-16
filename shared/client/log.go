package client

import (
	"context"
	"sync/atomic"
)

// Logger receives diagnostic events: level is "debug", "info", "warn" or
// "error", and attrs are alternating keys and values. Errors are passed as
// error values under the key "error" so the receiver decides how much of them
// to record. Events never carry tokens, credentials, codes, keys or challenge
// values; a file-level error may name a local path.
type Logger func(level, message string, attrs ...any)

// logSink is shared by a client and its transports. A nil sink, or one with
// no logger set, discards events.
type logSink struct{ logger atomic.Pointer[Logger] }

func (s *logSink) log(level, message string, attrs ...any) {
	if s == nil {
		return
	}
	if logger := s.logger.Load(); logger != nil && *logger != nil {
		(*logger)(level, message, attrs...)
	}
}

// SetLogger reports this client's connection, route, identity and session
// refresh events to logger. The default, and nil, log nothing.
func (c *Client) SetLogger(logger Logger) {
	if c.log != nil {
		c.log.logger.Store(&logger)
	}
}

type loggerKey struct{}

// WithLogger attaches logger to one operation: retries made on behalf of ctx
// are reported to it, letting the caller attribute them to its own task.
func WithLogger(ctx context.Context, logger Logger) context.Context {
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, loggerKey{}, logger)
}

func logOperation(ctx context.Context, level, message string, attrs ...any) {
	if logger, _ := ctx.Value(loggerKey{}).(Logger); logger != nil {
		logger(level, message, attrs...)
	}
}
