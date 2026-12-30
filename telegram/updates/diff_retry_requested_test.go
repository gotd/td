package updates

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// A failed difference requested while handling an update is retried like any
// other. Before, the error was only logged.
func TestRequestedDifferenceRetry(t *testing.T) {
	for _, tt := range []struct {
		name   string
		update tg.UpdatesClass
	}{
		{"too long", &tg.UpdatesTooLong{}},
		{"unknown peer", &tg.UpdateShortMessage{UserID: 555, ID: 1, Pts: 1, PtsCount: 1}},
		{"pts changed", &tg.UpdateShort{Update: &tg.UpdatePtsChanged{}, Date: 1}},
		{"pts changed with seq", &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdatePtsChanged{}}, Date: 1, Seq: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := &scriptedDiffAPI{diff: func(n int) (tg.UpdatesDifferenceClass, error) {
					if n == 2 || n == 3 {
						return nil, tgerr.New(500, "INTERNAL_SERVER_ERROR")
					}
					return &tg.UpdatesDifferenceEmpty{Date: 1}, nil
				}}
				s := newShortTestState(t, api, nopUpdateHandler())
				stop := runState(t, s)
				defer stop()

				synctest.Wait()
				require.EqualValues(t, 1, api.calls.Load(), "startup difference")
				require.NoError(t, s.Push(t.Context(), tt.update))
				synctest.Wait()
				require.EqualValues(t, 2, api.calls.Load(), "requested difference")
				time.Sleep(time.Second)
				synctest.Wait()
				require.EqualValues(t, 3, api.calls.Load(), "first retry")
				time.Sleep(2 * time.Second)
				synctest.Wait()
				require.EqualValues(t, 4, api.calls.Load(), "second retry")
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				require.EqualValues(t, 4, api.calls.Load(), "retries stop after success")
			})
		})
	}
}

// A successful requested difference clears a pending retry.
func TestRequestedDifferenceClearsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &scriptedDiffAPI{diff: func(n int) (tg.UpdatesDifferenceClass, error) {
			if n == 1 {
				return nil, tgerr.New(500, "INTERNAL_SERVER_ERROR")
			}
			return &tg.UpdatesDifferenceEmpty{Date: 1}, nil
		}}
		s := newShortTestState(t, api, nopUpdateHandler())
		stop := runState(t, s)
		defer stop()

		synctest.Wait()
		require.NoError(t, s.Push(t.Context(), &tg.UpdatesTooLong{}))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.EqualValues(t, 2, api.calls.Load())
	})
}

// A difference requested while another one is applied fails: the outer one
// fails too, and exactly one retry is made.
func TestRequestedDifferenceNestedRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &scriptedDiffAPI{diff: func(n int) (tg.UpdatesDifferenceClass, error) {
			switch n {
			case 1:
				return &tg.UpdatesDifferenceEmpty{Date: 1, Seq: 1}, nil
			case 2:
				// Closes the seq gap: the pending update is applied and
				// requests a difference itself.
				return &tg.UpdatesDifference{State: tg.UpdatesState{Date: 1, Seq: 2}}, nil
			case 3:
				return nil, tgerr.New(500, "INTERNAL_SERVER_ERROR")
			default:
				return &tg.UpdatesDifferenceEmpty{Date: 1, Seq: 3}, nil
			}
		}}
		s := newShortTestState(t, api, nopUpdateHandler())
		stop := runState(t, s)
		defer stop()

		synctest.Wait()
		require.NoError(t, s.Push(t.Context(), &tg.Updates{
			Updates: []tg.UpdateClass{&tg.UpdatePtsChanged{}}, Date: 1, Seq: 3,
		}))
		time.Sleep(fastgapTimeout)
		synctest.Wait()
		require.EqualValues(t, 3, api.calls.Load(), "gap and nested differences")
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 4, api.calls.Load(), "retry")
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.EqualValues(t, 4, api.calls.Load(), "one retry only")
	})
}

// A lost authorization reported to a requested difference stops the manager.
func TestRequestedDifferenceAuthErrorStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &scriptedDiffAPI{diff: func(n int) (tg.UpdatesDifferenceClass, error) {
			if n == 1 {
				return &tg.UpdatesDifferenceEmpty{Date: 1}, nil
			}
			return nil, tgerr.New(401, "AUTH_KEY_UNREGISTERED")
		}}
		s := newShortTestState(t, api, nopUpdateHandler())
		require.NoError(t, s.Push(t.Context(), &tg.UpdatesTooLong{}))
		require.True(t, tgerr.Is(s.Run(t.Context()), "AUTH_KEY_UNREGISTERED"))
		require.EqualValues(t, 2, api.calls.Load())
	})
}

// A state rejected by the server for a requested difference is reset by the
// retry.
func TestRequestedDifferencePersistentTimestampReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &scriptedDiffAPI{
			diff: func(n int) (tg.UpdatesDifferenceClass, error) {
				if n == 1 {
					return &tg.UpdatesDifferenceEmpty{Date: 1}, nil
				}
				return nil, tgerr.New(400, "PERSISTENT_TIMESTAMP_INVALID")
			},
			state: func() (*tg.UpdatesState, error) {
				return &tg.UpdatesState{Pts: 100, Date: 50}, nil
			},
		}
		s := newShortTestState(t, api, nopUpdateHandler())
		var tooLong atomic.Int64
		s.onCommonTooLong = func() { tooLong.Add(1) }
		stop := runState(t, s)

		require.NoError(t, s.Push(t.Context(), &tg.UpdatesTooLong{}))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		stop()
		require.EqualValues(t, 3, api.calls.Load(), "one retry, none after the reset")
		require.EqualValues(t, 1, tooLong.Load())
		require.Equal(t, 100, s.pts.State())
	})
}

// A failed difference requested by updateChannelTooLong is retried; lost
// access still stops the worker.
func TestChannelTooLongDifferenceRetry(t *testing.T) {
	for _, tt := range []struct {
		name  string
		err   error
		calls int
		stops bool
	}{
		{name: "server error", err: tgerr.New(500, "INTERNAL_SERVER_ERROR"), calls: 3},
		{name: "lost authorization", err: tgerr.New(401, "AUTH_KEY_UNREGISTERED"), calls: 2},
		{name: "inaccessible", err: tgerr.New(400, "CHANNEL_PRIVATE"), calls: 2, stops: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var calls int
				api := channelDifferenceFunc{call: func(context.Context, *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
					calls++
					if calls == 2 {
						return nil, tt.err
					}
					return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 10}, nil
				}}
				st := newShortTestState(t, api, nopUpdateHandler())
				st.onChannelInaccessible = func(int64) {}
				s := st.newChannelState(42, 1, 10)
				done := make(chan error, 1)
				go func() { done <- s.Run(ctx) }()

				require.NoError(t, s.Push(ctx, channelUpdate{update: &tg.UpdateChannelTooLong{ChannelID: 42}}))
				synctest.Wait()
				require.Equal(t, 2, calls, "subscribe and requested differences")
				time.Sleep(time.Second)
				synctest.Wait()
				require.Equal(t, tt.calls, calls)
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				require.Equal(t, tt.calls, calls, "no more retries")
				if tt.stops {
					require.NoError(t, <-done, "worker stops")
					return
				}
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

// A requested difference that fails while a retry is pending keeps that retry:
// a burst of failures does not push it away, and a pending FLOOD_WAIT is
// waited out. Only a FLOOD_WAIT that ends later moves it.
func TestRequestedDifferenceKeepsPendingRetry(t *testing.T) {
	serverErr := tgerr.New(500, "INTERNAL_SERVER_ERROR")
	for _, tt := range []struct {
		name     string
		startup  error // schedules the retry
		requests int   // failed requests while it is pending
		every    time.Duration
		err      error
		retryAt  time.Duration
	}{
		{"burst", serverErr, 8, 100 * time.Millisecond, serverErr, time.Second},
		{"during flood wait", tgerr.New(420, "FLOOD_WAIT_300"), 1, 10 * time.Second, serverErr, 300 * time.Second},
		{"shorter flood wait", tgerr.New(420, "FLOOD_WAIT_300"), 1, 10 * time.Second, tgerr.New(420, "FLOOD_WAIT_20"), 300 * time.Second},
		{"longer flood wait", serverErr, 1, 500 * time.Millisecond, tgerr.New(420, "FLOOD_WAIT_30"), 30*time.Second + 500*time.Millisecond},
	} {
		failed := tt.requests + 1
		fail := func(n int) error {
			switch {
			case n == 1:
				return tt.startup
			case n <= failed:
				return tt.err
			default:
				return nil
			}
		}
		check := func(t *testing.T, request func(), calls func() int) {
			started := time.Now()
			for range tt.requests {
				time.Sleep(tt.every)
				request()
			}
			synctest.Wait()
			require.Equal(t, failed, calls())
			time.Sleep(tt.retryAt - time.Since(started) - time.Millisecond)
			synctest.Wait()
			require.Equal(t, failed, calls(), "too early")
			time.Sleep(time.Millisecond)
			synctest.Wait()
			require.Equal(t, failed+1, calls(), "retry")
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			require.Equal(t, failed+1, calls(), "one retry only")
		}
		t.Run("common/"+tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := &scriptedDiffAPI{diff: func(n int) (tg.UpdatesDifferenceClass, error) {
					return &tg.UpdatesDifferenceEmpty{Date: 1}, fail(n)
				}}
				s := newShortTestState(t, api, nopUpdateHandler())
				stop := runState(t, s)
				defer stop()

				check(t, func() {
					require.NoError(t, s.Push(t.Context(), &tg.UpdatesTooLong{}))
				}, func() int { return int(api.calls.Load()) })
			})
		})
		t.Run("channel/"+tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var calls int
				api := channelDifferenceFunc{call: func(context.Context, *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
					calls++
					return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 10}, fail(calls)
				}}
				s := newShortTestState(t, api, nopUpdateHandler()).newChannelState(42, 1, 10)
				done := make(chan error, 1)
				go func() { done <- s.Run(ctx) }()
				defer func() {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				}()

				check(t, func() {
					require.NoError(t, s.Push(ctx, channelUpdate{update: &tg.UpdateChannelTooLong{ChannelID: 42}}))
				}, func() int { return calls })
			})
		})
	}
}
