package fleet

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/blackbox"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

// testAccount is an account with the options of its client, to play the
// client's part.
type testAccount struct {
	*Account
	opts telegram.Options
}

func newTestAccount(f *Fleet, name string) *testAccount {
	a := &testAccount{Account: f.Account(name)}
	a.Apply(&a.opts)
	return a
}

// invoke sends a request through the middlewares; the server answers err.
func (a *testAccount) invoke(req bin.Encoder, err error) error {
	var next tg.Invoker = telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return err
	})
	for i := len(a.opts.Middlewares) - 1; i >= 0; i-- {
		next = a.opts.Middlewares[i].Handle(next)
	}
	return next.Invoke(context.Background(), req, nil)
}

func (a *testAccount) connect(state telegram.ConnectionState) {
	a.opts.OnConnectionStateEvent(telegram.ConnectionStateEvent{DC: 2, State: state})
}

func newTestFleet(t *testing.T, opt Options) (*Fleet, *fakeClock, *[]Event) {
	c := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var events []Event
	opt.Now = c.Now
	opt.OnEvent = func(e Event) { events = append(events, e) }
	f, err := New(opt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	return f, c, &events
}

func transitions(events []Event) []string {
	var out []string
	for _, e := range events {
		s := e.From.String() + ">" + e.To.String()
		if e.Reason != "" {
			s += " " + e.Reason
		}
		out = append(out, s)
	}
	return out
}

var send = &tg.MessagesSendMessageRequest{}

func TestAccountStates(t *testing.T) {
	f, c, events := newTestFleet(t, Options{})
	a := newTestAccount(f, "alice")
	require.Same(t, a.Account, f.Account("alice"))
	require.Equal(t, StateIdle, a.Status().State)

	a.connect(telegram.ConnectionStateConnecting)
	a.connect(telegram.ConnectionStateReady)
	require.NoError(t, a.invoke(send, nil))
	require.Equal(t, Status{
		Account: "alice", State: StateReady, Since: c.now, DC: 2,
		Signals: [signalCount]float64{Requests: 1},
	}, a.Status())

	// A flood wait, and its end noticed at the next event.
	require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_30")))
	require.Equal(t, StateFloodWait, a.Status().State)
	c.now = c.now.Add(31 * time.Second)
	require.Equal(t, StateReady, a.Status().State)
	require.Equal(t, c.now, a.Status().Since)
	require.NoError(t, a.invoke(send, nil))

	// The connection drops and comes back.
	a.connect(telegram.ConnectionStateDisconnected)
	a.connect(telegram.ConnectionStateConnecting)
	a.connect(telegram.ConnectionStateReady)
	require.Equal(t, float64(1), a.Status().Signal(Disconnects))

	// Frozen: by a failed request, until told otherwise or FrozenTTL.
	require.Error(t, a.invoke(send, tgerr.New(420, "FROZEN_METHOD_INVALID")))
	require.Equal(t, StateFrozen, a.Status().State)
	c.now = c.now.Add(DefaultFrozenTTL)
	require.Equal(t, StateReady, a.Status().State)
	a.SetFrozen(true, "app config")
	a.SetFrozen(false, "")

	// The authorization is lost and got back by a sign in.
	require.Error(t, a.invoke(send, tgerr.New(401, "SESSION_REVOKED")))
	require.NoError(t, a.invoke(&tg.HelpGetConfigRequest{}, nil))
	require.Equal(t, StateAuthLost, a.Status().State, "help.getConfig needs no authorization")
	require.NoError(t, a.invoke(send, nil))

	// Banned, and the client stopped.
	require.Error(t, a.invoke(send, tgerr.New(403, "PHONE_NUMBER_BANNED")))
	a.Stopped()
	require.Equal(t, StateBanned, a.Status().State)

	require.Equal(t, []string{
		"idle>connecting", "connecting>ready",
		"ready>flood_wait FLOOD_WAIT", "flood_wait>ready",
		"ready>disconnected", "disconnected>connecting", "connecting>ready",
		"ready>frozen FROZEN_METHOD_INVALID", "frozen>ready",
		"ready>frozen app config", "frozen>ready",
		"ready>auth_lost SESSION_REVOKED", "auth_lost>ready",
		"ready>banned PHONE_NUMBER_BANNED",
	}, transitions(*events))

	// What the account did before comes with the bad news, the failed
	// request included.
	for _, e := range *events {
		if e.To < StateFrozen {
			require.Nil(t, e.Dump, "%s>%s", e.From, e.To)
			continue
		}
		require.NotNil(t, e.Dump, "%s>%s", e.From, e.To)
		require.Equal(t, e.To.String(), e.Dump.Reason)
		if e.Reason == "app config" {
			continue
		}
		last := e.Dump.Entries[len(e.Dump.Entries)-1]
		require.Equal(t, blackbox.Request, last.Kind)
		require.Equal(t, e.Reason, last.Error)
	}

	f.Remove("alice")
	require.Zero(t, f.Len())
}

// The callbacks set before Apply are kept, and OnAuthLost keeps its say.
func TestAccountApplyKeepsCallbacks(t *testing.T) {
	f, _, events := newTestFleet(t, Options{BlackboxSize: -1})
	stop := fmt.Errorf("stop")
	var called []string
	a := &testAccount{Account: f.Account("bob")}
	a.opts = telegram.Options{
		Middlewares: []telegram.Middleware{telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
			return next.Invoke
		})},
		OnConnectionStateEvent: func(telegram.ConnectionStateEvent) { called = append(called, "state") },
		OnAuthLost:             func(context.Context, error) error { called = append(called, "lost"); return stop },
		OnFrozen:               func(context.Context, telegram.FreezeState) { called = append(called, "frozen") },
		OnSelfSuccess:          func(*tg.User) { called = append(called, "self") },
	}
	a.Apply(&a.opts)
	require.Len(t, a.opts.Middlewares, 2)
	require.Nil(t, a.Blackbox())

	a.connect(telegram.ConnectionStateReady)
	require.ErrorIs(t, a.opts.OnAuthLost(context.Background(), tgerr.New(401, "USER_DEACTIVATED_BAN")), stop)
	a.opts.OnSelfSuccess(&tg.User{})
	a.opts.OnFrozen(context.Background(), telegram.FreezeState{Since: time.Unix(1, 0)})
	require.Equal(t, []string{"state", "lost", "self", "frozen"}, called)
	require.Equal(t, []string{"idle>ready", "ready>banned banned", "banned>ready", "ready>frozen"}, transitions(*events))
	require.Nil(t, (*events)[1].Dump)
}

// Signals are summed over the window and leave it.
func TestAccountWindow(t *testing.T) {
	f, c, _ := newTestFleet(t, Options{Window: time.Hour})
	a := newTestAccount(f, "alice")
	for i := 0; i < 6; i++ {
		require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_10")))
		c.now = c.now.Add(10 * time.Minute)
	}
	// An hour later the first bucket is being reused.
	s := a.Status()
	require.Equal(t, float64(5), s.Signal(Requests))
	require.Equal(t, float64(5), s.Signal(Errors))
	require.Equal(t, float64(50), s.Signal(FloodWait))

	c.now = c.now.Add(30 * time.Minute)
	require.Equal(t, float64(20), a.Status().Signal(FloodWait))
	c.now = c.now.Add(24 * time.Hour)
	require.Zero(t, a.Status().Signal(Requests))
}

// An account stands out when it has several times the median of the fleet
// and more than the floor.
func TestFleetOutliers(t *testing.T) {
	f, _, _ := newTestFleet(t, Options{Top: 2})
	for i := 0; i < 20; i++ {
		a := newTestAccount(f, fmt.Sprintf("acc%02d", i))
		a.connect(telegram.ConnectionStateReady)
		require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_20")))
		switch i {
		case 3: // Six times the median of 20 seconds.
			require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_100")))
		case 7: // Three times: not an outlier, but the second worst.
			require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_40")))
		case 9: // Many errors, the others have one.
			for j := 0; j < 11; j++ {
				require.Error(t, a.invoke(send, tgerr.New(400, "PEER_ID_INVALID")))
			}
		}
	}
	names := func(statuses []Status) (out []string) {
		for _, s := range statuses {
			out = append(out, s.Account)
		}
		return out
	}
	require.Equal(t, []string{"acc03"}, names(f.Outliers(FloodWait)))
	require.Equal(t, []string{"acc09"}, names(f.Outliers(Errors)))
	require.Empty(t, f.Outliers(Disconnects))
	require.Empty(t, f.Outliers(Requests), "requests have no floor")
	require.Equal(t, []string{"acc03", "acc07"}, names(f.Worst(FloodWait, 2)))
	require.Equal(t, map[State]int{StateFloodWait: 20}, f.Counts())
}

func TestFleetMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	f, _, _ := newTestFleet(t, Options{
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		Top:           1,
	})
	for i := 0; i < 5; i++ {
		a := newTestAccount(f, fmt.Sprintf("acc%d", i))
		a.connect(telegram.ConnectionStateReady)
		require.NoError(t, a.invoke(send, nil))
		if i == 4 {
			for j := 0; j < 12; j++ {
				require.Error(t, a.invoke(send, tgerr.New(400, "PEER_ID_INVALID")))
			}
			require.Error(t, a.invoke(send, tgerr.New(401, "AUTH_KEY_UNREGISTERED")))
		}
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	got := map[string]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					got[m.Name+key(p.Attributes.ToSlice())] = float64(p.Value)
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					got[m.Name+key(p.Attributes.ToSlice())] = p.Value
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					got[m.Name+key(p.Attributes.ToSlice())] = float64(p.Value)
				}
			}
		}
	}
	for name, want := range map[string]float64{
		"gotd.fleet.accounts{state=ready}":                4,
		"gotd.fleet.accounts{state=auth_lost}":            1,
		"gotd.fleet.accounts{state=banned}":               0,
		"gotd.fleet.transitions{from=idle,to=ready}":      5,
		"gotd.fleet.transitions{from=ready,to=auth_lost}": 1,
		"gotd.fleet.outliers{signal=errors}":              1,
		"gotd.fleet.outliers{signal=flood_wait}":          0,
		"gotd.fleet.signal.median{signal=requests}":       1,
		"gotd.fleet.worst{account=acc4,signal=errors}":    13,
	} {
		v, ok := got[name]
		require.True(t, ok, "%s is missing in %v", name, got)
		require.Equal(t, want, v, name)
	}
	require.NotContains(t, got, "gotd.fleet.outliers{signal=requests}")
	for name := range got {
		if name != "gotd.fleet.worst{account=acc4,signal=errors}" {
			require.NotContains(t, name, "account=", "only gotd.fleet.worst names accounts")
		}
	}
}

// Ten thousand accounts: what a collection of the metrics costs.
func BenchmarkFleetCollect(b *testing.B) {
	reader := sdkmetric.NewManualReader()
	f, err := New(Options{MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))})
	require.NoError(b, err)
	for i := 0; i < 10_000; i++ {
		a := &testAccount{Account: f.Account(fmt.Sprintf("acc%d", i))}
		a.Apply(&a.opts)
		a.connect(telegram.ConnectionStateReady)
		_ = a.invoke(send, tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", i%50)))
	}
	var rm metricdata.ResourceMetrics
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		require.NoError(b, reader.Collect(context.Background(), &rm))
	}
}

func BenchmarkAccountRequest(b *testing.B) {
	f, err := New(Options{})
	require.NoError(b, err)
	a := &testAccount{Account: f.Account("alice")}
	a.Apply(&a.opts)
	var next tg.Invoker = telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error { return nil })
	for i := len(a.opts.Middlewares) - 1; i >= 0; i-- {
		next = a.opts.Middlewares[i].Handle(next)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = next.Invoke(ctx, send, nil)
	}
}

func key(attrs []attribute.KeyValue) string {
	s := "{"
	for i, a := range attrs {
		if i > 0 {
			s += ","
		}
		s += string(a.Key) + "=" + a.Value.Emit()
	}
	return s + "}"
}
