package httpapi

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/chironjit/serversend/shared/api"
)

// Clients give up on anything but a retryable code, so an unexpected storage
// or database failure must not be reported as permanent.
func TestWriteFailureKeepsUnexpectedErrorsRetryable(t *testing.T) {
	for _, c := range []struct {
		err   error
		code  api.ErrorCode
		retry bool
	}{
		{errors.New("database is locked"), api.Unavailable, true},
		{fmt.Errorf("apply file storage changes: %w", syscall.EIO), api.Unavailable, true},
		{fmt.Errorf("write chunk: %w", syscall.ENOSPC), api.CapacityExhausted, false},
		{errors.New("database or disk is full"), api.CapacityExhausted, false},
		{api.Error{Code: api.Conflict, Message: "typed"}, api.Conflict, false},
	} {
		w := httptest.NewRecorder()
		writeFailure(w, httptest.NewRequest("POST", "/", nil), c.err)
		failure, err := api.DecodeError(w.Body)
		if err != nil || failure.Code != c.code || w.Code != c.code.HTTPStatus() || (failure.RetryAfterSeconds > 0) != c.retry || (w.Header().Get("Retry-After") != "") != c.retry {
			t.Fatalf("%v: status %d, %+v, %v", c.err, w.Code, failure, err)
		}
	}
}
