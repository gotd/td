package rpc

import (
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
