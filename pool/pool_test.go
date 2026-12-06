package pool

import (
	"context"
	"testing"
	"time"

	"github.com/go-faster/errors"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tdsync"
)

type mockConn struct {
	ready      *tdsync.Ready
	readyOnRun bool
}

func (mockConn) Ping(ctx context.Context) error {
	return errors.New("not implemented")
}

func newMockConn(readyOnRun bool) mockConn {
	return mockConn{
		ready:      tdsync.NewReady(),
		readyOnRun: readyOnRun,
	}
}

func (m mockConn) Run(ctx context.Context) error {
	if m.readyOnRun {
		m.ready.Signal()
	}

	<-ctx.Done()
	return ctx.Err()
}

func (m mockConn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return nil
}

func (m mockConn) Ready() <-chan struct{} {
	return m.ready.Ready()
}

type invokeErrConn struct {
	mockConn
	err error
}

func (m invokeErrConn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return m.err
}

func TestDC_InvokeRetryOnDeadConn(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()

	created := 0
	p := NewDC(ctx, 2, func() Conn {
		created++
		if created == 1 {
			// First connection dies before request is sent.
			return invokeErrConn{
				mockConn: newMockConn(true),
				err:      errors.Wrap(ErrConnDead, "waitSession"),
			}
		}
		return newMockConn(true)
	}, DCOptions{
		MaxOpenConnections: 1,
	})
	defer func() {
		a.NoError(p.Close())
	}()

	// Request must be transparently retried on a new connection.
	a.NoError(p.Invoke(ctx, nil, nil))
	a.Equal(2, created, "Pool must create new connection to retry invoke")
}

func TestDC_InvokeNotRetryable(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()
	testErr := errors.New("some rpc error")

	created := 0
	p := NewDC(ctx, 2, func() Conn {
		created++
		return invokeErrConn{
			mockConn: newMockConn(true),
			err:      testErr,
		}
	}, DCOptions{
		MaxOpenConnections: 1,
	})
	defer func() {
		a.NoError(p.Close())
	}()

	// Non connection-related errors must be returned as-is.
	a.ErrorIs(p.Invoke(ctx, nil, nil), testErr)
	a.Equal(1, created, "Pool must not retry on non-retryable error")
}

func TestDC_ConnectionIDs(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()
	p := NewDC(ctx, 2, func() Conn {
		return newMockConn(true)
	}, DCOptions{MaxOpenConnections: 3})
	t.Cleanup(func() {
		a.NoError(p.Close())
	})

	// Keep connections checked out so each acquire allocates a new ID.
	var connections []*poolConn
	for _, want := range []int64{1, 2, 3} {
		conn, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(conn)
		a.Equal(want, conn.id)
		connections = append(connections, conn)
	}

	p.release(connections[0])
	reused, err := p.acquire(ctx)
	a.NoError(err)
	a.NotNil(reused)
	a.Equal(int64(1), reused.id, "Reusing a connection must preserve its ID")
	p.release(reused)
}

func TestDC_acquire(t *testing.T) {
	t.Run("AcquireRelease", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		p.release(c)

		_, err = p.acquire(ctx)
		a.NoError(err)
		a.Equal(1, created, "Pool must re-use connection")

		p.release(c)
	})
	t.Run("CancelWhileWait", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		c2, err := p.acquire(canceledCtx)
		a.ErrorIs(err, context.Canceled)
		a.Nil(c2)
		a.Empty(p.freeReq.m)
	})
	t.Run("Dead", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(true)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		c, err := p.acquire(ctx)
		a.NoError(err)
		a.NotNil(c)
		a.Equal(1, created, "Pool must create new connection")

		p.release(c)
		c.dead.Signal()

		_, err = p.acquire(ctx)
		a.NoError(err)
		a.Equal(2, created, "Pool must not re-use dead connection")
	})
	t.Run("CancelWhileCreate", func(t *testing.T) {
		a := require.New(t)
		ctx := context.Background()

		created := 0
		p := NewDC(ctx, 2, func() Conn {
			created++
			return newMockConn(false)
		}, DCOptions{
			MaxOpenConnections: 1,
		})
		defer func() {
			a.NoError(p.Close())
		}()

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		c, err := p.acquire(canceledCtx)
		a.ErrorIs(err, context.Canceled)
		a.Nil(c)
	})
}

func TestDC_ConnRequests(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()
	created := 0
	p := NewDC(ctx, 2, func() Conn {
		created++
		return newMockConn(true)
	}, DCOptions{MaxOpenConnections: 2, MaxConnRequests: 3})
	t.Cleanup(func() { a.NoError(p.Close()) })

	// Three requests share the first connection, the fourth opens the
	// second one.
	var got []*poolConn
	for range 4 {
		c, err := p.acquire(ctx)
		a.NoError(err)
		got = append(got, c)
	}
	a.Equal(2, created)
	a.Equal([]int64{1, 1, 1, 2}, []int64{got[0].id, got[1].id, got[2].id, got[3].id})

	// A released slot of the full connection is used again, without a new
	// connection.
	p.release(got[0])
	c, err := p.acquire(ctx)
	a.NoError(err)
	a.Equal(2, created)
	got = append(got, c)

	// Fill the last two slots: the next request waits for a release.
	for range 2 {
		c, err := p.acquire(ctx)
		a.NoError(err)
		got = append(got, c)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = p.acquire(waitCtx)
	a.ErrorIs(err, context.DeadlineExceeded)
	for _, c := range got {
		p.release(c)
	}
	a.Equal(2, created)
}
