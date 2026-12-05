package fleet

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

// dialTimes records when the clients connect.
type dialTimes struct {
	mux   sync.Mutex
	times []time.Time
}

func (d *dialTimes) conn() (transport.Conn, error) {
	d.mux.Lock()
	d.times = append(d.times, time.Now())
	d.mux.Unlock()
	return nil, nil
}

func (d *dialTimes) Primary(context.Context, int, dcs.List) (transport.Conn, error)   { return d.conn() }
func (d *dialTimes) MediaOnly(context.Context, int, dcs.List) (transport.Conn, error) { return d.conn() }
func (d *dialTimes) CDN(context.Context, int, dcs.List) (transport.Conn, error)       { return d.conn() }

func (d *dialTimes) spread() time.Duration {
	d.mux.Lock()
	defer d.mux.Unlock()
	sort.Slice(d.times, func(i, j int) bool { return d.times[i].Before(d.times[j]) })
	return d.times[len(d.times)-1].Sub(d.times[0])
}

func (d *dialTimes) len() int {
	d.mux.Lock()
	defer d.mux.Unlock()
	return len(d.times)
}

// The clients of a group connect one after another at the rate of its
// budget; other groups do not wait for it.
func TestManagerConnectLimit(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	const n = 5
	for i := 0; i < n; i++ {
		require.NoError(t, store.Save(ctx, Spec{Name: "slow-" + string(rune('a'+i)), Group: "slow"}))
		require.NoError(t, store.Save(ctx, Spec{Name: "fast-" + string(rune('a'+i)), Group: "fast"}))
	}
	tm := newTestManager(t, store)
	tm.clients.dial = true
	slow, fast := &dialTimes{}, &dialTimes{}
	tm.opt.Options = func(s Spec) (telegram.Options, error) {
		if s.Group == "slow" {
			return telegram.Options{Resolver: slow}, nil
		}
		return telegram.Options{Resolver: fast}, nil
	}
	tm.limits = newLimits(Limit{}, func(group string) Limit {
		if group == "slow" {
			return Limit{Connects: 20}
		}
		return Limit{}
	}, tm.Fleet())
	tm.start(t)
	require.Eventually(t, func() bool { return slow.len() == n && fast.len() == n }, 5*time.Second, time.Millisecond)
	require.GreaterOrEqual(t, slow.spread(), 150*time.Millisecond, "4 waits of 50 ms")
	require.Less(t, fast.spread(), 150*time.Millisecond)
}

func TestLimitRequests(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	f, err := New(Options{MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))})
	require.NoError(t, err)
	l := newLimits(Limit{Requests: 1000, RequestBurst: 10}, func(group string) Limit {
		return Limit{Requests: 50, RequestBurst: 2}
	}, f)

	var calls int
	invoker := func(group string) tg.Invoker {
		var opt telegram.Options
		opt.Resolver = &dialTimes{}
		l.apply(&opt, group)
		require.Len(t, opt.Middlewares, 1)
		return opt.Middlewares[0].Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			calls++
			return nil
		}))
	}
	g, other := invoker("g"), invoker("g")
	ctx := context.Background()
	start := time.Now()
	for i := 0; i < 3; i++ {
		require.NoError(t, g.Invoke(ctx, nil, nil))
		require.NoError(t, other.Invoke(ctx, nil, nil))
	}
	// Burst of 2, then 4 waits of 20 ms: the clients of a group share it.
	require.GreaterOrEqual(t, time.Since(start), 70*time.Millisecond)
	require.Equal(t, 6, calls)

	// No group: only the total, which is not reached.
	start = time.Now()
	none := invoker("")
	for i := 0; i < 5; i++ {
		require.NoError(t, none.Invoke(ctx, nil, nil))
	}
	require.Less(t, time.Since(start), 20*time.Millisecond)

	// A context that ends before the budget comes back fails at once.
	time.Sleep(50 * time.Millisecond)
	tctx, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	require.NoError(t, g.Invoke(tctx, nil, nil), "burst is back")
	require.NoError(t, g.Invoke(tctx, nil, nil))
	require.ErrorIs(t, g.Invoke(tctx, nil, nil), context.DeadlineExceeded)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var waits uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "gotd.fleet.limit.wait" {
				continue
			}
			for _, p := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				kind, _ := p.Attributes.Value("kind")
				group, _ := p.Attributes.Value("group")
				require.Equal(t, "request", kind.AsString())
				require.Equal(t, "g", group.AsString())
				waits += p.Count
			}
		}
	}
	require.GreaterOrEqual(t, waits, uint64(4))
}
