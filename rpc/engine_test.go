package rpc

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"golang.org/x/net/context"
	"golang.org/x/sync/errgroup"

	"github.com/gotd/log/logzap"
	"github.com/gotd/neo"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/testutil"
)

type request struct {
	MsgID int64
	SeqNo int32
	Input bin.Encoder
}

var defaultNow = testutil.Date()

const (
	msgID  int64 = 1
	pingID int64 = 1337
	seqNo  int32 = 1
)

func TestRPCError(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	expectedErr := errors.New("server side error")
	log := zaptest.NewLogger(t)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		log.Info("Waiting ping request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)

		log.Info("Got ping request")

		// Make sure that client calls time.After
		// before time travel
		<-observer

		log.Info("Traveling into the future for a second (simulate job)")
		clock.Travel(time.Second)

		log.Info("Sending RPC error")
		e.NotifyError(msgID, expectedErr)

		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		log := log.Named("client")

		log.Info("Sending ping request")
		err := e.Do(context.TODO(), Request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{
				PingID: pingID,
			},
		})

		log.Info("Got pong response")
		require.True(t, errors.Is(err, expectedErr), "expected error")

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 3,
		MaxRetries:    2,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestRPCResult(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		log.Info("Waiting ping request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)

		log.Info("Got ping request")
		// Make sure that engine calls time.After
		// before time travel.
		<-observer

		log.Info("Traveling into the future for 2 seconds (simulate job)")
		clock.Travel(time.Second * 2)

		var b bin.Buffer
		if err := b.Encode(&mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}); err != nil {
			return err
		}

		log.Info("Sending pong response")
		return e.NotifyResult(msgID, &b)
	}

	client := func(t *testing.T, e *Engine) error {
		log := log.Named("client")

		log.Info("Sending ping request")
		var out mt.Pong
		require.NoError(t, e.Do(context.TODO(), Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &out,
		}))

		log.Info("Got pong response")
		require.Equal(t, mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}, out)

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 4,
		MaxRetries:    2,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestRPCAckThenResult(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		log.Info("Waiting ping request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)

		// Make sure that client calls time.After
		// before time travel.
		<-observer

		log.Info("Traveling into the future for 2 seconds (simulate job)")
		clock.Travel(time.Second * 2)

		log.Info("Sending ACK")
		e.NotifyAcks([]int64{msgID})

		log.Info("Traveling into the future for 6 seconds (simulate request processing)")
		clock.Travel(time.Second * 6)

		var b bin.Buffer
		if err := b.Encode(&mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}); err != nil {
			return err
		}

		log.Info("Sending response")
		return e.NotifyResult(msgID, &b)
	}

	client := func(t *testing.T, e *Engine) error {
		log := log.Named("client")

		log.Info("Sending ping request")
		var out mt.Pong
		require.NoError(t, e.Do(context.TODO(), Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &out,
		}))

		log.Info("Got pong response")
		require.Equal(t, mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}, out)

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 4,
		MaxRetries:    2,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestRPCWithRetryResult(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		log.Info("Waiting ping request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)
		log.Info("Got ping request")

		// Make sure that client calls time.After
		// before time travel.
		<-observer

		log.Info("Traveling into the future for 6 seconds (simulate request loss)")
		clock.Travel(time.Second * 6)

		log.Info("Waiting re-sending request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)
		log.Info("Got ping request")

		var b bin.Buffer
		if err := b.Encode(&mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}); err != nil {
			return err
		}

		log.Info("Send pong response")
		return e.NotifyResult(msgID, &b)
	}

	client := func(t *testing.T, e *Engine) error {
		log := log.Named("client")

		log.Info("Sending ping request")
		var out mt.Pong
		require.NoError(t, e.Do(context.TODO(), Request{
			MsgID:  1,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &out,
		}))

		log.Info("Got pong response")
		require.Equal(t, mt.Pong{
			MsgID:  msgID,
			PingID: pingID,
		}, out)

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 4,
		MaxRetries:    5,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestEngineGracefulShutdown(t *testing.T) {
	var (
		log             = zaptest.NewLogger(t)
		expectedErr     = errors.New("server side error")
		requestsCount   = 10
		serverRecv      sync.WaitGroup
		canSendResponse sync.Mutex
	)

	serverRecv.Add(requestsCount)
	canSendResponse.Lock()

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		var batch []request
		for i := 0; i < requestsCount; i++ {
			batch = append(batch, <-incoming)
			serverRecv.Done()
		}
		e.log.Info(context.Background(), "Got all requests")

		canSendResponse.Lock()
		e.log.Info(context.Background(), "Sending responses")
		for _, req := range batch {
			log.Info("send response")
			e.NotifyError(req.MsgID, expectedErr)
		}
		canSendResponse.Unlock()

		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		var currMsgID int64

		for i := 0; i < requestsCount; i++ {
			go func(t *testing.T, msgID int64) {
				var out mt.Pong
				require.Equal(t, e.Do(context.TODO(), Request{
					MsgID:  msgID,
					SeqNo:  seqNo,
					Input:  &mt.PingRequest{PingID: pingID},
					Output: &out,
				}), expectedErr)
			}(t, currMsgID)

			currMsgID++
		}

		// wait until server receive all requests
		serverRecv.Wait()
		// allow server to send responses
		canSendResponse.Unlock()
		// close the engine
		e.Close()

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 5,
		MaxRetries:    5,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestDropRPC(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	log := zaptest.NewLogger(t)
	serverRecvRequest := make(chan struct{})
	clientCancelledCtx := make(chan struct{})
	dropChan := make(chan Request)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		log := log.Named("server")

		log.Info("Waiting ping request")
		require.Equal(t, request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}, <-incoming)

		close(serverRecvRequest)
		<-clientCancelledCtx

		log.Info("Waiting drop request")
		require.Equal(t, msgID, (<-dropChan).MsgID)
		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		log := log.Named("client")

		log.Info("Sending ping request")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		go func() {
			<-serverRecvRequest
			log.Info("Canceling request context")
			cancel()
			close(clientCancelledCtx)
		}()

		require.ErrorIs(t, e.Do(ctx, Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &mt.Pong{},
		}), context.Canceled)

		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 4,
		MaxRetries:    2,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
		DropHandler:   func(req Request) error { dropChan <- req; return nil },
	}, server, client)
}

func TestEngineForceCloseNotAcked(t *testing.T) {
	log := zaptest.NewLogger(t)
	gotRequest := make(chan struct{})
	result := make(chan error, 1)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		// Server receives the request, but never acknowledges it.
		<-incoming
		close(gotRequest)
		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		go func() {
			result <- e.Do(context.TODO(), Request{
				MsgID:  msgID,
				SeqNo:  seqNo,
				Input:  &mt.PingRequest{PingID: pingID},
				Output: &mt.Pong{},
			})
		}()
		<-gotRequest
		e.ForceClose()

		// Sent but not acknowledged request is safe to resend, so the error
		// must be retryable (ErrEngineClosed) and not a plain cancellation.
		err := <-result
		require.ErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, context.Canceled)
		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Minute,
		MaxRetries:    2,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func TestEngineForceCloseAcked(t *testing.T) {
	log := zaptest.NewLogger(t)
	acked := make(chan struct{})
	result := make(chan error, 1)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		// Server acknowledges the request, but never responds.
		req := <-incoming
		e.NotifyAcks([]int64{req.MsgID})
		close(acked)
		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		go func() {
			result <- e.Do(context.TODO(), Request{
				MsgID:  msgID,
				SeqNo:  seqNo,
				Input:  &mt.PingRequest{PingID: pingID},
				Output: &mt.Pong{},
			})
		}()
		<-acked
		e.ForceClose()

		// Acknowledged request may be already processed by server, so
		// transparent resend is not safe: cancellation marked as a lost
		// result is expected, for callers of idempotent requests.
		err := <-result
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, ErrResultLost)
		require.NotErrorIs(t, err, ErrEngineClosed)
		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Minute,
		MaxRetries:    2,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

func runTest(
	t *testing.T,
	cfg Options,
	server func(t *testing.T, e *Engine, incoming <-chan request) error,
	client func(t *testing.T, e *Engine) error,
) {
	t.Helper()

	// Channel of client requests sent to the server.
	requests := make(chan request)
	defer close(requests)

	e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
		req := request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: in,
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case requests <- req:
			return nil
		}
	}, cfg)

	var g errgroup.Group
	g.Go(func() error { return server(t, e, requests) })
	g.Go(func() error { return client(t, e) })

	require.NoError(t, g.Wait())
	e.Close()
}

// The server neither acks nor answers within all resends but answers later:
// Do must keep waiting and return the result, not a retry limit error.
func TestRPCResultAfterRetryLimit(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	const maxRetries = 2
	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		// First send and maxRetries resends, none acknowledged.
		for i := 0; i <= maxRetries; i++ {
			require.Equal(t, request{
				MsgID: msgID,
				SeqNo: seqNo,
				Input: &mt.PingRequest{PingID: pingID},
			}, <-incoming)
			<-observer
			clock.Travel(time.Second * 4)
		}

		var b bin.Buffer
		if err := b.Encode(&mt.Pong{MsgID: msgID, PingID: pingID}); err != nil {
			return err
		}
		return e.NotifyResult(msgID, &b)
	}

	client := func(t *testing.T, e *Engine) error {
		var out mt.Pong
		require.NoError(t, e.Do(context.TODO(), Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &out,
		}))
		require.Equal(t, mt.Pong{MsgID: msgID, PingID: pingID}, out)
		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 3,
		MaxRetries:    maxRetries,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
	}, server, client)
}

// After the retry limit the wait is bounded by the caller's context, and the
// request is dropped on the server.
func TestRPCRetryLimitContextDone(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	const maxRetries = 2
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dropped := make(chan int64, 1)

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		for i := 0; i <= maxRetries; i++ {
			<-incoming
			<-observer
			clock.Travel(time.Second * 4)
		}
		cancel()
		return nil
	}

	client := func(t *testing.T, e *Engine) error {
		err := e.Do(ctx, Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &mt.Pong{},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, msgID, <-dropped)
		return nil
	}

	runTest(t, Options{
		RetryInterval: time.Second * 3,
		MaxRetries:    maxRetries,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
		DropHandler: func(req Request) error {
			dropped <- req.MsgID
			return nil
		},
	}, server, client)
}

// A resend waits for the backlog of the connection: the ack can't come
// before the data written ahead of the request reaches the server.
func TestRPCRetryWaitsForBacklog(t *testing.T) {
	clock := neo.NewTime(defaultNow)
	observer := clock.Observe()
	log := zaptest.NewLogger(t)

	var backlog atomic.Int64
	backlog.Store(int64(10 * time.Second))

	server := func(t *testing.T, e *Engine, incoming <-chan request) error {
		want := request{
			MsgID: msgID,
			SeqNo: seqNo,
			Input: &mt.PingRequest{PingID: pingID},
		}
		require.Equal(t, want, <-incoming)
		<-observer

		// The backlog postpones the resend.
		// neo does not report a timer reset, so wait for the engine to
		// handle the expiry before moving the clock again.
		for i := 0; i < 2; i++ {
			clock.Travel(time.Second * 3)
			select {
			case r := <-incoming:
				e.ForceClose()
				return errors.Errorf("resent behind the backlog: %+v", r)
			case <-time.After(50 * time.Millisecond):
			}
		}

		// The backlog is answered: the request is resent.
		backlog.Store(0)
		clock.Travel(time.Second * 3)
		require.Equal(t, want, <-incoming)

		var b bin.Buffer
		if err := b.Encode(&mt.Pong{MsgID: msgID, PingID: pingID}); err != nil {
			return err
		}
		return e.NotifyResult(msgID, &b)
	}

	client := func(t *testing.T, e *Engine) error {
		var out mt.Pong
		return e.Do(context.TODO(), Request{
			MsgID:  msgID,
			SeqNo:  seqNo,
			Input:  &mt.PingRequest{PingID: pingID},
			Output: &out,
		})
	}

	runTest(t, Options{
		RetryInterval: time.Second * 3,
		MaxRetries:    5,
		Clock:         clock,
		Logger:        logzap.New(log.Named("rpc")),
		Backlog:       func() time.Duration { return time.Duration(backlog.Load()) },
	}, server, client)
}

func TestEngineTryNotifyError(t *testing.T) {
	sent := make(chan int64, 1)
	e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
		sent <- msgID
		return nil
	}, Options{RetryInterval: time.Hour})
	defer e.ForceClose()

	errNotRequest := errors.New("not a request")
	require.False(t, e.TryNotifyError(1, errNotRequest), "no request waits for msg 1")

	done := make(chan error, 1)
	go func() {
		var out mt.Pong
		done <- e.Do(context.Background(), Request{MsgID: 2, Input: &mt.PingRequest{PingID: 1}, Output: &out})
	}()
	require.Equal(t, int64(2), <-sent)
	errRejected := errors.New("rejected")
	require.True(t, e.TryNotifyError(2, errRejected))
	require.ErrorIs(t, <-done, errRejected)
}

func TestEnginePreferResultOverConcurrentCancel(t *testing.T) {
	t.Run("after_ack", func(t *testing.T) {
		expectedErr := errors.New("rpc semantic error")
		for i := range 50 {
			sent := make(chan int64, 1)
			e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
				sent <- msgID
				return nil
			}, Options{RetryInterval: time.Hour})

			ctx, cancel := context.WithCancel(context.Background())
			resCh := make(chan error, 1)
			id := int64(100 + i)
			go func() {
				resCh <- e.Do(ctx, Request{MsgID: id, SeqNo: 1, Input: &mt.PingRequest{PingID: id}, Output: &mt.Pong{}})
			}()

			require.Equal(t, id, <-sent)
			e.NotifyAcks([]int64{id})
			e.NotifyError(id, expectedErr)
			cancel()

			err := <-resCh
			e.ForceClose()
			require.ErrorIs(t, err, expectedErr, "iteration %d: already-arrived RPC error must win over concurrent cancel", i)
		}
	})

	t.Run("without_ack_and_force_close", func(t *testing.T) {
		expectedErr := errors.New("rpc semantic error")
		for i := range 50 {
			sent := make(chan int64, 1)
			e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
				sent <- msgID
				return nil
			}, Options{RetryInterval: time.Hour})

			ctx, cancel := context.WithCancel(context.Background())
			resCh := make(chan error, 1)
			id := int64(200 + i)
			go func() {
				resCh <- e.Do(ctx, Request{MsgID: id, SeqNo: 1, Input: &mt.PingRequest{PingID: id}, Output: &mt.Pong{}})
			}()

			require.Equal(t, id, <-sent)
			e.NotifyError(id, expectedErr)
			e.StartForceClose()
			cancel()

			err := <-resCh
			e.ForceClose()
			require.ErrorIs(t, err, expectedErr, "iteration %d: already-arrived RPC error must win over concurrent close", i)
		}
	})

	t.Run("start_force_close_unblocks_blocked_send", func(t *testing.T) {
		sendEntered := make(chan struct{})
		unblockSend := make(chan struct{})
		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			close(sendEntered)
			<-unblockSend
			return net.ErrClosed
		}, Options{RetryInterval: time.Hour})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{MsgID: 300, SeqNo: 1, Input: &mt.PingRequest{PingID: 1}, Output: &mt.Pong{}})
		}()

		<-sendEntered
		e.StartForceClose()
		// New Do calls must be rejected immediately once StartForceClose ran.
		require.ErrorIs(t, e.Do(context.Background(), Request{MsgID: 301}), ErrEngineClosed)
		// Simulating transport.Close() unblocking Send.
		close(unblockSend)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, ErrResultLost)
	})
}

func TestEngineClassifySendErr(t *testing.T) {
	t.Run("initial_send_acked_then_force_close_returns_result_lost", func(t *testing.T) {
		sendEntered := make(chan int64, 1)
		unblockSend := make(chan struct{})
		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			sendEntered <- msgID
			<-unblockSend
			return net.ErrClosed
		}, Options{RetryInterval: time.Hour})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  401,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 1},
				Output: &mt.Pong{},
			})
		}()

		id := <-sendEntered
		e.NotifyAcks([]int64{id})
		e.StartForceClose()
		close(unblockSend)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, ErrResultLost)
		require.NotErrorIs(t, err, ErrEngineClosed)
	})

	t.Run("retry_send_blocked_force_close_unacked_returns_engine_closed", func(t *testing.T) {
		clk := neo.NewTime(defaultNow)
		observer := clk.Observe()
		firstSent := make(chan int64, 1)
		retryEntered := make(chan int64, 1)
		unblockRetry := make(chan struct{})
		var calls atomic.Int32

		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			if calls.Add(1) == 1 {
				firstSent <- msgID
				return nil
			}
			retryEntered <- msgID
			<-unblockRetry
			return io.ErrClosedPipe
		}, Options{
			RetryInterval: time.Second,
			MaxRetries:    3,
			Clock:         clk,
		})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  402,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 2},
				Output: &mt.Pong{},
			})
		}()

		require.Equal(t, int64(402), <-firstSent)
		<-observer
		clk.Travel(2 * time.Second)
		require.Equal(t, int64(402), <-retryEntered)

		e.StartForceClose()
		close(unblockRetry)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, ErrResultLost)
		require.NotErrorIs(t, err, io.ErrClosedPipe)
	})

	t.Run("retry_send_blocked_force_close_late_ack_returns_result_lost", func(t *testing.T) {
		clk := neo.NewTime(defaultNow)
		observer := clk.Observe()
		firstSent := make(chan int64, 1)
		retryEntered := make(chan int64, 1)
		unblockRetry := make(chan struct{})
		var calls atomic.Int32

		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			if calls.Add(1) == 1 {
				firstSent <- msgID
				return nil
			}
			retryEntered <- msgID
			<-unblockRetry
			return io.ErrClosedPipe
		}, Options{
			RetryInterval: time.Second,
			MaxRetries:    3,
			Clock:         clk,
		})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  403,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 3},
				Output: &mt.Pong{},
			})
		}()

		require.Equal(t, int64(403), <-firstSent)
		<-observer
		clk.Travel(2 * time.Second)
		id := <-retryEntered

		e.NotifyAcks([]int64{id})
		e.StartForceClose()
		close(unblockRetry)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, ErrResultLost)
		require.NotErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, io.ErrClosedPipe)
	})

	t.Run("initial_send_non_close_error_after_force_close_preserved", func(t *testing.T) {
		errEncode := errors.New("encode failed")
		sendEntered := make(chan struct{})
		unblockSend := make(chan struct{})
		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			close(sendEntered)
			<-unblockSend
			return errEncode
		}, Options{RetryInterval: time.Hour})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  404,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 4},
				Output: &mt.Pong{},
			})
		}()

		<-sendEntered
		e.StartForceClose()
		close(unblockSend)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, errEncode)
		require.NotErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, ErrResultLost)
	})

	t.Run("retry_send_non_close_error_after_force_close_preserved", func(t *testing.T) {
		errEncode := errors.New("retry encode failed")
		clk := neo.NewTime(defaultNow)
		observer := clk.Observe()
		firstSent := make(chan int64, 1)
		retryEntered := make(chan int64, 1)
		unblockRetry := make(chan struct{})
		var calls atomic.Int32

		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			if calls.Add(1) == 1 {
				firstSent <- msgID
				return nil
			}
			retryEntered <- msgID
			<-unblockRetry
			return errEncode
		}, Options{
			RetryInterval: time.Second,
			MaxRetries:    3,
			Clock:         clk,
		})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  405,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 5},
				Output: &mt.Pong{},
			})
		}()

		require.Equal(t, int64(405), <-firstSent)
		<-observer
		clk.Travel(2 * time.Second)
		require.Equal(t, int64(405), <-retryEntered)

		e.StartForceClose()
		close(unblockRetry)
		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, errEncode)
		require.NotErrorIs(t, err, ErrEngineClosed)
		require.NotErrorIs(t, err, ErrResultLost)
	})

	t.Run("initial_send_caller_cancel_with_force_close_returns_caller_err", func(t *testing.T) {
		for i := range 20 {
			sendEntered := make(chan struct{})
			unblockSend := make(chan struct{})
			e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
				close(sendEntered)
				<-unblockSend
				return net.ErrClosed
			}, Options{RetryInterval: time.Hour})

			ctx, cancel := context.WithCancel(context.Background())
			resCh := make(chan error, 1)
			go func() {
				resCh <- e.Do(ctx, Request{
					MsgID:  int64(500 + i),
					SeqNo:  1,
					Input:  &mt.PingRequest{PingID: int64(i)},
					Output: &mt.Pong{},
				})
			}()

			<-sendEntered
			cancel()
			e.StartForceClose()
			close(unblockSend)
			e.ForceClose()

			err := <-resCh
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, ErrResultLost)
		}
	})
}

func TestEngineCallerCancelWinsOverConcurrentForceClose(t *testing.T) {
	t.Run("retry_limit_reached_send_returns_nil_after_cancel_and_force_close", func(t *testing.T) {
		for i := range 60 {
			clk := neo.NewTime(defaultNow)
			observer := clk.Observe()
			firstSent := make(chan struct{}, 1)
			retryEntered := make(chan struct{}, 1)
			unblockRetry := make(chan struct{})
			var calls atomic.Int32

			e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
				if calls.Add(1) == 1 {
					firstSent <- struct{}{}
					return nil
				}
				retryEntered <- struct{}{}
				<-unblockRetry
				return nil
			}, Options{
				RetryInterval: time.Second,
				MaxRetries:    1,
				Clock:         clk,
			})

			ctx, cancel := context.WithCancel(context.Background())
			resCh := make(chan error, 1)
			id := int64(600 + i)
			go func() {
				resCh <- e.Do(ctx, Request{
					MsgID:  id,
					SeqNo:  1,
					Input:  &mt.PingRequest{PingID: id},
					Output: &mt.Pong{},
				})
			}()

			<-firstSent
			<-observer
			clk.Travel(2 * time.Second)
			<-retryEntered

			cancel()
			e.StartForceClose()
			close(unblockRetry)
			e.ForceClose()

			err := <-resCh
			require.ErrorIs(t, err, context.Canceled, "iteration %d: caller cancel must win after retry limit", i)
			require.NotErrorIs(t, err, ErrResultLost, "iteration %d: must not misreport ErrResultLost", i)
			require.NotErrorIs(t, err, ErrEngineClosed, "iteration %d: must not misreport ErrEngineClosed", i)
		}
	})

	t.Run("initial_send_returns_nil_after_cancel_and_force_close", func(t *testing.T) {
		for i := range 60 {
			sendEntered := make(chan struct{})
			unblockSend := make(chan struct{})
			e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
				close(sendEntered)
				<-unblockSend
				return nil
			}, Options{RetryInterval: time.Hour})

			ctx, cancel := context.WithCancel(context.Background())
			resCh := make(chan error, 1)
			id := int64(700 + i)
			go func() {
				resCh <- e.Do(ctx, Request{
					MsgID:  id,
					SeqNo:  1,
					Input:  &mt.PingRequest{PingID: id},
					Output: &mt.Pong{},
				})
			}()

			<-sendEntered
			cancel()
			e.StartForceClose()
			close(unblockSend)
			e.ForceClose()

			err := <-resCh
			require.ErrorIs(t, err, context.Canceled, "iteration %d: caller cancel must win over concurrent force close", i)
			require.NotErrorIs(t, err, ErrResultLost, "iteration %d: must not misreport ErrResultLost", i)
			require.NotErrorIs(t, err, ErrEngineClosed, "iteration %d: must not misreport ErrEngineClosed", i)
		}
	})

	t.Run("retry_limit_reached_with_live_caller_and_force_close_returns_result_lost", func(t *testing.T) {
		clk := neo.NewTime(defaultNow)
		observer := clk.Observe()
		firstSent := make(chan struct{}, 1)
		retryDone := make(chan struct{}, 1)
		var calls atomic.Int32

		e := New(func(ctx context.Context, msgID int64, seqNo int32, in bin.Encoder) error {
			if calls.Add(1) == 1 {
				firstSent <- struct{}{}
				return nil
			}
			retryDone <- struct{}{}
			return nil
		}, Options{
			RetryInterval: time.Second,
			MaxRetries:    1,
			Clock:         clk,
		})

		resCh := make(chan error, 1)
		go func() {
			resCh <- e.Do(context.Background(), Request{
				MsgID:  800,
				SeqNo:  1,
				Input:  &mt.PingRequest{PingID: 800},
				Output: &mt.Pong{},
			})
		}()

		<-firstSent
		<-observer
		clk.Travel(2 * time.Second)
		<-retryDone

		e.ForceClose()

		err := <-resCh
		require.ErrorIs(t, err, ErrResultLost)
		require.NotErrorIs(t, err, ErrEngineClosed)
	})
}
