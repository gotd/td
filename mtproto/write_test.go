package mtproto

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/stretchr/testify/require"

	"github.com/gotd/neo"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

func benchWrite(payloadSize int) func(b *testing.B) {
	return func(b *testing.B) {
		a := require.New(b)
		logger := log.For(log.Nop)
		random := rand.Reader
		c := neo.NewTime(time.Now())

		var key crypto.Key
		_, err := io.ReadFull(random, key[:])
		a.NoError(err)
		authKey := key.WithID()

		payload := make([]byte, payloadSize)
		_, err = io.ReadFull(random, payload)
		a.NoError(err)
		data := &testPayload{Data: payload}

		conn := Conn{
			conn:              &constantConn{},
			clock:             c,
			rand:              random,
			cipher:            crypto.NewClientCipher(random),
			log:               logger,
			authKey:           authKey,
			compressThreshold: -1,
		}
		b.ResetTimer()
		b.ReportAllocs()
		b.SetBytes(int64(payloadSize))

		for i := 0; i < b.N; i++ {
			_ = conn.write(context.Background(), false, 1, 1, data)
		}
	}
}

func BenchmarkWrite(b *testing.B) {
	testutil.RunPayloads(b, benchWrite)
}

type sendErrTransportConn struct {
	err error
}

func (c *sendErrTransportConn) Send(context.Context, *bin.Buffer) error { return c.err }
func (c *sendErrTransportConn) Recv(context.Context, *bin.Buffer) error { return io.EOF }
func (c *sendErrTransportConn) Close() error                            { return nil }

type stubNetTimeoutErr struct{}

func (stubNetTimeoutErr) Error() string   { return "stub network i/o timeout" }
func (stubNetTimeoutErr) Timeout() bool   { return true }
func (stubNetTimeoutErr) Temporary() bool { return true }

func TestConnWrite_TimeoutNormalization(t *testing.T) {
	newConn := func(t *testing.T, tc transport.Conn) *Conn {
		t.Helper()
		var key crypto.Key
		_, err := io.ReadFull(rand.Reader, key[:])
		require.NoError(t, err)
		return &Conn{
			conn:              tc,
			clock:             neo.NewTime(testutil.Date()),
			rand:              rand.Reader,
			cipher:            crypto.NewClientCipher(rand.Reader),
			log:               log.For(log.Nop),
			authKey:           key.WithID(),
			compressThreshold: -1,
		}
	}

	t.Run("real_context_timeout_on_blocked_pipe", func(t *testing.T) {
		for range 5 {
			clientConn, serverConn := transport.Intermediate.Pipe()
			conn := newConn(t, clientConn)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			err := conn.write(ctx, false, 1, 1, &testPayload{Data: []byte("ping")})
			cancel()
			_ = clientConn.Close()
			_ = serverConn.Close()

			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
		}
	})

	t.Run("independent_os_timeout_with_live_context_preserved", func(t *testing.T) {
		conn := newConn(t, &sendErrTransportConn{err: os.ErrDeadlineExceeded})
		err := conn.write(context.Background(), false, 1, 1, &testPayload{Data: []byte("ping")})
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("independent_net_timeout_with_live_context_preserved", func(t *testing.T) {
		want := stubNetTimeoutErr{}
		conn := newConn(t, &sendErrTransportConn{err: want})
		err := conn.write(context.Background(), false, 1, 1, &testPayload{Data: []byte("ping")})
		require.ErrorIs(t, err, want)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("independent_timeout_before_context_deadline_preserved", func(t *testing.T) {
		conn := newConn(t, &sendErrTransportConn{err: os.ErrDeadlineExceeded})
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		err := conn.write(ctx, false, 1, 1, &testPayload{Data: []byte("ping")})
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})
}

type countingSendConn struct {
	sendCalls atomic.Int32
}

func (c *countingSendConn) Send(context.Context, *bin.Buffer) error {
	c.sendCalls.Add(1)
	return nil
}

func (c *countingSendConn) Recv(context.Context, *bin.Buffer) error { return io.EOF }
func (c *countingSendConn) Close() error                            { return nil }

type blockingErrEncoder struct {
	entered chan struct{}
	unblock chan struct{}
	err     error
}

func (e *blockingErrEncoder) Encode(*bin.Buffer) error {
	close(e.entered)
	<-e.unblock
	return e.err
}

func TestConnInvoke_PreSendEncodeErrorNotRewrittenAfterForceClose(t *testing.T) {
	cases := []struct {
		name       string
		wrappedErr error
	}{
		{name: "wraps_io_eof", wrappedErr: io.EOF},
		{name: "wraps_net_err_closed", wrappedErr: net.ErrClosed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var key crypto.Key
			_, err := io.ReadFull(rand.Reader, key[:])
			require.NoError(t, err)

			spy := &countingSendConn{}
			conn := New(nil, Options{
				Clock:             neo.NewTime(testutil.Date()),
				Random:            rand.Reader,
				Logger:            log.Nop,
				Key:               key.WithID(),
				RetryInterval:     time.Hour,
				CompressThreshold: -1,
			})
			conn.conn = spy
			conn.sessionID = 42
			conn.salt = 7

			localErr := fmt.Errorf("local encode failure: %w", tc.wrappedErr)
			enc := &blockingErrEncoder{
				entered: make(chan struct{}),
				unblock: make(chan struct{}),
				err:     localErr,
			}

			resCh := make(chan error, 1)
			go func() {
				resCh <- conn.Invoke(context.Background(), enc, &tg.BoolBox{})
			}()

			<-enc.entered
			conn.rpc.StartForceClose()
			close(enc.unblock)
			conn.rpc.ForceClose()

			invokeErr := <-resCh
			require.Zero(t, spy.sendCalls.Load(), "transport.Send must not be invoked when Encode fails")
			require.ErrorIs(t, invokeErr, tc.wrappedErr)
			require.NotErrorIs(t, invokeErr, rpc.ErrEngineClosed)
			require.NotErrorIs(t, invokeErr, rpc.ErrResultLost)
		})
	}
}
