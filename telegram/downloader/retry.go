package downloader

import (
	"context"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/exchange"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const maxRetryAttempts = 20

func retryLimitErr(ctx context.Context, op string, attempts int, err error) error {
	err = errors.Wrapf(err, "%s: retry limit reached (%d)", op, attempts)
	observerFrom(ctx).exhausted(ctx, op, err)
	return err
}

func isCDNFingerprintErr(err error) bool {
	return errors.Is(err, exchange.ErrKeyFingerprintNotFound)
}

func isCDNMasterFallbackErr(err error) bool {
	// Token invalidation requires fetching fresh redirect/token window from
	// master DC.
	return tgerr.Is(
		err,
		"FILE_TOKEN_INVALID",
		"REQUEST_TOKEN_INVALID",
	)
}

func isRetryableTimeout(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	if tgerr.Is(err, tg.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isConnError reports whether err is a connection closed under a request,
// before or after the server acknowledged it (rpc.ErrResultLost):
// by the server (media servers close connections of an account under
// sustained load), by the network, or by the pool. The request got no
// answer; part requests are idempotent, so it is sent again, on another
// connection of the pool.
func isConnError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, pool.ErrConnDead) ||
		errors.Is(err, rpc.ErrEngineClosed) ||
		errors.Is(err, rpc.ErrResultLost)
}

// isRetryable reports whether a part request that failed with err is sent
// again: a timeout or a closed connection, while ctx is alive.
func isRetryable(ctx context.Context, err error) bool {
	return isRetryableTimeout(ctx, err) || (ctx.Err() == nil && isConnError(err))
}

// connRetryPause is the pause before the attempt-th resend after a closed
// connection: 100 ms doubling up to 2 s, so that a lost network is not
// hammered while the pool reconnects.
var connRetryPause = defaultConnRetryPause

func defaultConnRetryPause(attempt int) time.Duration {
	d := 100 * time.Millisecond
	for i := 1; i < attempt && d < 2*time.Second; i++ {
		d *= 2
	}
	return min(d, 2*time.Second)
}

// retryConn waits before resending a request after a closed connection, or
// returns an error after maxRetryAttempts in a row.
func retryConn(ctx context.Context, op string, attempt int, err error) error {
	if attempt >= maxRetryAttempts {
		return retryLimitErr(ctx, op, attempt, err)
	}
	t := time.NewTimer(connRetryPause(attempt))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func retryRequest[T any](
	ctx context.Context,
	op string,
	onRetry func(attempt int, err error),
	fn func() (T, error),
) (_ T, err error) {
	var zero T
	timeoutRetries := 0
	retryAttempt := 0
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}

		result, err := fn()
		if _, ok := tgerr.AsFloodWait(err); ok {
			// Let Scheduler of the request shrink its window before sleeping,
			// as the request is retried here while still holding its slot.
			reportBackoff(ctx, err)
		}
		if flood, waitErr := tgerr.FloodWait(ctx, err); waitErr != nil {
			if flood {
				// FloodWait helper already slept required amount.
				if ctxErr := ctx.Err(); ctxErr != nil {
					return zero, ctxErr
				}
				retryAttempt++
				if onRetry != nil {
					onRetry(retryAttempt, waitErr)
				}
				continue
			}
			if isRetryable(ctx, waitErr) {
				// Timeout can happen on unstable proxy links, a closed
				// connection under load; retry with bounded attempts to
				// avoid infinite tight loops.
				timeoutRetries++
				if timeoutRetries >= maxRetryAttempts {
					// Not retried: the error is reported by release of the
					// request, so it is not reported here.
					return zero, retryLimitErr(ctx, op, timeoutRetries, waitErr)
				}
				reportBackoff(ctx, waitErr)
				if isConnError(waitErr) {
					if err := retryConn(ctx, op, timeoutRetries, waitErr); err != nil {
						return zero, err
					}
				}
				retryAttempt++
				if onRetry != nil {
					onRetry(retryAttempt, waitErr)
				}
				continue
			}
			return zero, waitErr
		}

		return result, nil
	}
}
