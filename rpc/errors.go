package rpc

import (
	"fmt"

	"github.com/go-faster/errors"
)

// RetryLimitReachedErr means that server does not acknowledge request
// after multiple retries.
//
// Engine.Do no longer returns it: after the last resend it keeps waiting for
// the result until the context is done or the engine is closed. The type is
// kept for compatibility.
type RetryLimitReachedErr struct {
	Retries int
}

func (r *RetryLimitReachedErr) Error() string {
	return fmt.Sprintf("retry limit reached after %d attempts", r.Retries)
}

// Is reports whether err is RetryLimitReachedErr.
func (r *RetryLimitReachedErr) Is(err error) bool {
	_, ok := err.(*RetryLimitReachedErr)
	return ok
}

// ErrEngineClosed means that engine was closed.
var ErrEngineClosed = errors.New("engine was closed")

// ErrResultLost means that the engine was closed after the server
// acknowledged a request but before its result arrived: the server may
// have processed it, so it is not resent transparently. Callers that know
// the request is idempotent (e.g. upload.getFile) may send it again.
//
// The error also matches context.Canceled, as before it existed.
var ErrResultLost = errors.New("result lost: engine closed after acknowledge")
