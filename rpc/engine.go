package rpc

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
)

// Engine handles RPC requests.
type Engine struct {
	send Send
	drop DropHandler

	mux sync.Mutex
	rpc map[int64]func(*bin.Buffer, error) error
	ack map[int64]chan struct{}
	// firstMsgID is the msg_id of the first request of the engine: a result
	// for an older one answers a request of a previous connection of the
	// session, which the server delivers to the new one.
	firstMsgID int64
	// abandoned are msg_ids of requests that returned without a result,
	// e.g. on a canceled context, whose results may still arrive.
	abandoned map[int64]struct{}

	clock         clock.Clock
	log           log.Helper
	retryInterval time.Duration
	maxRetries    int
	backlog       func() time.Duration

	// Canceling pending requests in ForceClose.
	reqCtx    context.Context
	reqCancel context.CancelCauseFunc

	wg sync.WaitGroup
	// closed is guarded by mux: it must be set and observed atomically with
	// respect to wg.Add in Do, otherwise Close may observe a zero WaitGroup
	// counter and return from Wait concurrently with a new Add.
	closed bool
}

// New creates new rpc Engine.
func New(send Send, cfg Options) *Engine {
	cfg.setDefaults()

	logger := log.For(cfg.Logger)
	logger.Info(context.Background(), "Initialized",
		log.Duration("retry_interval", cfg.RetryInterval),
		log.Int("max_retries", cfg.MaxRetries),
	)

	reqCtx, reqCancel := context.WithCancelCause(context.Background())
	return &Engine{
		rpc: map[int64]func(*bin.Buffer, error) error{},
		ack: map[int64]chan struct{}{},

		send: send,
		drop: cfg.DropHandler,

		log:           logger,
		maxRetries:    cfg.MaxRetries,
		retryInterval: cfg.RetryInterval,
		backlog:       cfg.Backlog,
		clock:         cfg.Clock,

		reqCtx:    reqCtx,
		reqCancel: reqCancel,
	}
}

// Request represents client RPC request.
type Request struct {
	MsgID  int64
	SeqNo  int32
	Input  bin.Encoder
	Output bin.Decoder
}

// Do sends request to server and blocks until response is received, performing
// multiple retries if needed.
func (e *Engine) Do(ctx context.Context, req Request) error {
	// Register the request under the mutex so Close cannot observe a zero
	// WaitGroup counter and return from Wait while we are about to Add.
	e.mux.Lock()
	if e.closed {
		e.mux.Unlock()
		return ErrEngineClosed
	}
	e.wg.Add(1)
	e.mux.Unlock()
	defer e.wg.Done()

	retryCtx, retryClose := context.WithCancel(ctx)
	defer retryClose()

	logger := e.log.With(log.Int64("msg_id", req.MsgID))
	logger.Debug(ctx, "Do called")

	done := make(chan struct{})

	var (
		// Handler result.
		resultErr error
		// Needed to prevent multiple handler calls.
		handlerCalled uint32
	)

	handler := func(rpcBuff *bin.Buffer, rpcErr error) error {
		logger.Debug(ctx, "Handler called")

		if ok := atomic.CompareAndSwapUint32(&handlerCalled, 0, 1); !ok {
			logger.Warn(ctx, "Handler already called")

			return errors.New("handler already called")
		}

		defer retryClose()
		defer close(done)

		if rpcErr != nil {
			resultErr = rpcErr
			return nil
		}

		resultErr = req.Output.Decode(rpcBuff)
		return resultErr
	}

	// Setting callback that will be called if message is received.
	e.mux.Lock()
	e.rpc[req.MsgID] = handler
	if e.firstMsgID == 0 || req.MsgID < e.firstMsgID {
		e.firstMsgID = req.MsgID
	}
	e.mux.Unlock()

	defer func() {
		// Ensuring that callback can't be called after function return.
		e.mux.Lock()
		delete(e.rpc, req.MsgID)
		if atomic.LoadUint32(&handlerCalled) == 0 {
			if e.abandoned == nil || len(e.abandoned) >= maxAbandoned {
				e.abandoned = map[int64]struct{}{}
			}
			e.abandoned[req.MsgID] = struct{}{}
		}
		e.mux.Unlock()
	}()

	// Start retrying.
	sent, err := e.retryUntilAck(ctx, retryCtx, done, req)
	select {
	case <-done:
		// Result arrived concurrently with retry exit (e.g. peer close or
		// cancellation immediately after replying), prefer it.
		logger.Debug(ctx, "Result received", log.Error(resultErr))
		return resultErr
	default:
	}
	var limitErr *RetryLimitReachedErr
	switch {
	case errors.As(err, &limitErr):
		// The server did not acknowledge the request after all resends, but
		// the connection is alive (a dead one is closed by pings and closes
		// the engine). The server may still be processing it: a slow
		// updates.getChannelDifference was answered 30–60 s later in
		// production. Like TDLib and Telegram Desktop, stop resending and
		// keep waiting for the result, bounded by ctx and engine close,
		// instead of failing a request the server answers.
		logger.Warn(ctx, "Request not acknowledged after retries, waiting for the result",
			log.Int("retries", limitErr.Retries),
		)
		sent = true
	case err != nil && ctx.Err() != nil && errors.Is(err, retryCtx.Err()):
		// Caller canceled ctx before the request was acknowledged (the
		// handler-cancel case closed done first and returned above). Handle
		// caller cancellation directly instead of entering the post-ack select,
		// where a concurrent e.reqCtx close could misreport an unacknowledged
		// call as ErrResultLost.
		logger.Debug(ctx, "Context done before ack", log.Bool("sent", sent), log.Error(ctx.Err()))
		if !sent {
			return ctx.Err()
		}
		if e.reqCtx.Err() == nil {
			e.mux.Lock()
			e.rpc[req.MsgID] = func(b *bin.Buffer, e error) error { return nil }
			e.mux.Unlock()

			if dropErr := e.drop(req); dropErr != nil {
				logger.Info(ctx, "Failed to drop request", log.Error(dropErr))
			} else {
				logger.Debug(ctx, "Request dropped")
			}
		}
		return ctx.Err()
	case err != nil && !errors.Is(err, retryCtx.Err()):
		// If the retryCtx was canceled, then one of two things happened:
		//   1. User canceled the parent context.
		//   2. The RPC result came and callback canceled retryCtx.
		//
		// If this is not a Context’s error, we could not write data to the
		// connection, so we return an error.
		return errors.Wrap(err, "retryUntilAck")
	}

	logger.Debug(ctx, "Acknowledged, waiting for result", log.Bool("sent", sent))

	select {
	case <-ctx.Done():
		select {
		case <-done:
			// Result arrived concurrently with cancellation, prefer it.
			return resultErr
		default:
		}
		logger.Debug(ctx, "Context done before result", log.Bool("sent", sent), log.Error(ctx.Err()))
		if !sent {
			return ctx.Err()
		}

		// Set nop callback because server will respond with 'RpcDropAnswer' instead of expected result.
		//
		// NOTE(ccln): We can decode 'RpcDropAnswer' here but I see no reason to do this
		// because it will also come as a response to 'RPCDropAnswerRequest'.
		//
		// https://core.telegram.org/mtproto/service_messages#cancellation-of-an-rpc-query
		e.mux.Lock()
		e.rpc[req.MsgID] = func(b *bin.Buffer, e error) error { return nil }
		e.mux.Unlock()

		if err := e.drop(req); err != nil {
			logger.Info(ctx, "Failed to drop request", log.Error(err))
			return ctx.Err()
		}

		logger.Debug(ctx, "Request dropped")
		return ctx.Err()
	case <-e.reqCtx.Done():
		select {
		case <-done:
			// Result arrived concurrently with close, prefer it.
			return resultErr
		default:
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Caller canceled concurrently with close (including after reaching
			// the retry limit): report caller cancellation instead of
			// ErrResultLost, and skip drop because the engine is already closing.
			logger.Debug(ctx, "Context done concurrently with engine close", log.Bool("sent", sent), log.Error(ctxErr))
			return ctxErr
		}
		// Request was acknowledged by the server, but the response was not
		// received before close: the server may have already processed it,
		// so resending is not safe. Report plain context error, callers
		// should not retry transparently.
		logger.Debug(ctx, "Engine closed while waiting for result")
		return fmt.Errorf("engine forcibly closed: %w: %w", ErrResultLost, e.reqCtx.Err())
	case <-done:
		logger.Debug(ctx, "Result received", log.Error(resultErr))
		return resultErr
	}
}

// preSendErr marks local errors produced before calling the underlying
// transport send (e.g. request encoding/encryption), so they are never
// misclassified as transport close errors even if they wrap io.EOF or
// net.ErrClosed.
type preSendErr interface {
	IsPreSend() bool
}

// isTransportCloseErr reports whether err is a transport close/cancellation
// error (as opposed to an encoding or application error) that should be
// classified as ErrEngineClosed / ErrResultLost after ForceClose.
func isTransportCloseErr(err error) bool {
	var pre preSendErr
	if errors.As(err, &pre) && pre.IsPreSend() {
		return false
	}
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// retryUntilAck resends the request to the server until request is
// acknowledged.
//
// Returns nil if acknowledge was received or error otherwise.
func (e *Engine) retryUntilAck(
	callerCtx context.Context,
	ctx context.Context,
	done <-chan struct{},
	req Request,
) (sent bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		ackChan = e.waitAck(req.MsgID)
		retries = 0
		logger  = e.log.Named("retry").With(log.Int64("msg_id", req.MsgID))
	)

	defer e.removeAck(req.MsgID)

	// classifySendErr normalizes send errors shared by the initial attempt and
	// retries:
	//   1. Prefer an already-arrived result/error over any send error.
	//   2. Prefer caller context cancellation/deadline over teardown noise.
	//   3. On force-close with a transport close/cancel error, return nil if
	//      the server already acknowledged the request (so Do reports
	//      ErrResultLost instead of retryable ErrEngineClosed), or
	//      ErrEngineClosed if unacknowledged.
	//   4. Preserve unrelated errors (e.g. encoding failures) untouched.
	classifySendErr := func(sendErr error, alreadySent bool, wrapSend bool) (bool, error) {
		select {
		case <-done:
			return true, nil
		default:
		}
		if callerErr := callerCtx.Err(); callerErr != nil {
			return alreadySent, callerErr
		}
		if e.reqCtx.Err() != nil && isTransportCloseErr(sendErr) {
			select {
			case <-ackChan:
				logger.Debug(ctx, "Acknowledged")
				return true, nil
			default:
				return alreadySent, errors.Wrap(context.Cause(e.reqCtx), "engine forcibly closed")
			}
		}
		if wrapSend {
			return alreadySent, errors.Wrap(sendErr, "send")
		}
		logger.Error(ctx, "Retry failed", log.Error(sendErr))
		return alreadySent, sendErr
	}

	// Encoding request.
	if err := e.send(ctx, req.MsgID, req.SeqNo, req.Input); err != nil {
		return classifySendErr(err, false, true)
	}
	sentAt := e.clock.Now()

	loop := func() error {
		timer := e.clock.Timer(e.retryInterval)
		defer clock.StopTimer(timer)

		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-e.reqCtx.Done():
				select {
				case <-done:
					// Result arrived concurrently with close, prefer it.
					return nil
				default:
				}
				if callerErr := callerCtx.Err(); callerErr != nil {
					return callerErr
				}
				select {
				case <-ackChan:
					// Acknowledge arrived concurrently with close, prefer it.
					logger.Debug(ctx, "Acknowledged")
					return nil
				default:
				}
				// Request was sent, but not yet acknowledged: per MTProto it is
				// safe to resend it on a new connection, so report ErrEngineClosed
				// (the cancellation cause) to let callers retry.
				return errors.Wrap(context.Cause(e.reqCtx), "engine forcibly closed")
			case <-ackChan:
				logger.Debug(ctx, "Acknowledged")
				return nil
			case <-timer.C():
				// The ack may wait behind data written before: on a slow link,
				// resending a big request, such as a file part, only adds to
				// the queue. Look again in retryInterval, as data is answered
				// and the backlog goes down.
				if left := e.retryInterval + e.backlog() - e.clock.Now().Sub(sentAt); left > 0 {
					timer.Reset(min(left, e.retryInterval))
					continue
				}
				timer.Reset(e.retryInterval)

				logger.Debug(ctx, "Acknowledge timed out, performing retry")
				if err := e.send(ctx, req.MsgID, req.SeqNo, req.Input); err != nil {
					_, classified := classifySendErr(err, true, false)
					return classified
				}

				sentAt = e.clock.Now()
				retries++
				if retries >= e.maxRetries {
					logger.Debug(ctx, "Retry limit reached")
					return &RetryLimitReachedErr{
						Retries: retries,
					}
				}
			}
		}
	}

	return true, loop()
}

// maxAbandoned bounds the msg_ids of abandoned requests that are kept.
const maxAbandoned = 1024

// NotifyResult notifies engine about received RPC response.
func (e *Engine) NotifyResult(msgID int64, b *bin.Buffer) error {
	e.mux.Lock()
	fn, ok := e.rpc[msgID]
	pending := len(e.rpc)
	_, abandoned := e.abandoned[msgID]
	delete(e.abandoned, msgID)
	previous := e.firstMsgID == 0 || msgID < e.firstMsgID
	e.mux.Unlock()
	if !ok {
		fields := []log.Attr{log.Int64("msg_id", msgID), log.Int("pending", pending)}
		switch {
		case abandoned:
			// The caller stopped waiting, e.g. its context was canceled.
			e.log.Debug(context.Background(), "Result for an abandoned request", fields...)
		case previous:
			// Sent on a previous connection of the session, which the
			// server answers on this one; the caller got an error there.
			e.log.Debug(context.Background(), "Result for a request of a previous connection", fields...)
		default:
			e.log.Warn(context.Background(), "rpc callback not set (result for unknown/expired request)", fields...)
		}
		return nil
	}

	return fn(b, nil)
}

// NotifyErrorAll notifies every pending request about rpcErr, e.g. when the
// session they were sent in is gone and they must be sent again in a new one.
func (e *Engine) NotifyErrorAll(rpcErr error) {
	e.mux.Lock()
	handlers := make([]func(*bin.Buffer, error) error, 0, len(e.rpc))
	for _, fn := range e.rpc {
		handlers = append(handlers, fn)
	}
	e.mux.Unlock()

	for _, fn := range handlers {
		// Callback with rpcError always return nil.
		_ = fn(nil, rpcErr)
	}
}

// NotifyErrorBefore notifies pending requests with msg_id less than msgID
// about rpcErr, e.g. requests sent in a server session that was replaced
// (new_session_created with first_msg_id).
func (e *Engine) NotifyErrorBefore(msgID int64, rpcErr error) {
	e.mux.Lock()
	var handlers []func(*bin.Buffer, error) error
	for id, fn := range e.rpc {
		if id < msgID {
			handlers = append(handlers, fn)
		}
	}
	e.mux.Unlock()

	for _, fn := range handlers {
		// Callback with rpcError always return nil.
		_ = fn(nil, rpcErr)
	}
}

// NotifyError notifies engine about received RPC error.
func (e *Engine) NotifyError(msgID int64, rpcErr error) {
	if !e.TryNotifyError(msgID, rpcErr) {
		e.log.Warn(context.Background(), "rpc callback not set",
			log.Int64("msg_id", msgID),
			log.Error(rpcErr),
		)
	}
}

// TryNotifyError is NotifyError for a message that may be no request, e.g.
// a ping rejected by bad_server_salt: it reports whether a request waited
// for msgID, and logs nothing if none did.
func (e *Engine) TryNotifyError(msgID int64, rpcErr error) bool {
	e.mux.Lock()
	fn, ok := e.rpc[msgID]
	e.mux.Unlock()
	if !ok {
		return false
	}

	// Callback with rpcError always return nil.
	_ = fn(nil, rpcErr)
	return true
}

// Close gracefully closes the engine.
// All pending requests will be awaited.
// All Do method calls of closed engine will return ErrEngineClosed error.
func (e *Engine) Close() {
	e.mux.Lock()
	e.closed = true
	e.mux.Unlock()
	e.log.Info(context.Background(), "Close called")
	e.wg.Wait()
}

// StartForceClose rejects new Do calls and cancels all pending waits without
// blocking on in-flight send calls. Call Close or ForceClose afterwards once
// the underlying transport has been closed to wait for all Do calls to finish.
func (e *Engine) StartForceClose() {
	e.mux.Lock()
	e.closed = true
	e.mux.Unlock()
	e.reqCancel(ErrEngineClosed)
}

// ForceClose forcibly closes the engine.
// All pending requests will be canceled.
// All Do method calls of closed engine will return ErrEngineClosed error.
func (e *Engine) ForceClose() {
	e.StartForceClose()
	e.Close()
}
