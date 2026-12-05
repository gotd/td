package headroom

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// server answers FLOOD_WAIT to the requests past limit in a minute, with
// the time until the oldest of them leaves the minute.
type server struct {
	now   *time.Time
	limit int
	times []time.Time
}

func (s *server) Invoke(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
	var recent []time.Time
	for _, t := range s.times {
		if s.now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	s.times = append(recent, *s.now)
	if len(s.times) > s.limit {
		wait := time.Minute - s.now.Sub(s.times[0])
		return tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", int(wait.Seconds())))
	}
	return nil
}

func invoker(t *testing.T, r *Recorder, s *server) tg.Invoker {
	t.Helper()
	var opt telegram.Options
	r.Apply(&opt)
	require.Len(t, opt.Middlewares, 1)
	return opt.Middlewares[0].Handle(s)
}

func TestRecorder(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_000_000, 0)
	reader := sdkmetric.NewManualReader()
	model := NewModel()
	r, err := New(Options{
		Model:         model,
		Windows:       []time.Duration{10 * time.Second, time.Minute},
		Now:           func() time.Time { return now },
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	srv := &server{now: &now, limit: 20}
	inv := invoker(t, r, srv)
	send := func() error {
		return inv.Invoke(ctx, &tg.MessagesGetDialogsRequest{}, nil)
	}

	// No flood wait yet: nothing is known.
	for i := 0; i < 5; i++ {
		require.NoError(t, send())
		now = now.Add(time.Second)
	}
	_, ok := r.Headroom("messages.getDialogs")
	require.False(t, ok)
	require.Empty(t, r.Headrooms())

	// One a second: the 21st in a minute gets a flood wait.
	var floods int
	for i := 0; i < 30; i++ {
		if _, ok := tgerr.AsFloodWait(send()); ok {
			floods++
			break
		}
		now = now.Add(time.Second)
	}
	require.Equal(t, 1, floods)
	h, ok := r.Headroom("messages.getDialogs")
	require.True(t, ok)
	require.Equal(t, time.Minute, h.Ceiling.Window)
	require.Equal(t, 20, h.Ceiling.Count)
	require.Equal(t, 21, h.Count)
	require.InDelta(t, -0.05, h.Left, 1e-9)
	require.Equal(t, 40*time.Second, h.Ceiling.Wait, "until the first of the minute leaves it")
	require.Equal(t, 1, h.Ceiling.FloodWaits)
	require.Len(t, model.Ceilings(), 1, "a 40 s wait is not of the 10 s window")

	// Ten at once: half of the minute.
	now = now.Add(2 * time.Minute)
	srv.times = nil
	for i := 0; i < 10; i++ {
		require.NoError(t, send())
	}
	h, ok = r.Headroom("messages.getDialogs")
	require.True(t, ok)
	require.InDelta(t, 0.5, h.Left, 1e-9)

	// A ceiling taught wrong goes up when more pass.
	model.Load([]Ceiling{{Class: "messages.getDialogs", Window: 10 * time.Second, Count: 5}})
	require.NoError(t, send())
	for _, c := range model.Ceilings() {
		if c.Window == 10*time.Second {
			require.Equal(t, 11, c.Count)
		}
	}
	srv.times = nil

	// The minute goes by: idle again.
	now = now.Add(time.Minute)
	h, _ = r.Headroom("messages.getDialogs")
	require.Equal(t, 1.0, h.Left)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	var points int
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			require.Equal(t, "gotd.client.headroom", m.Name)
			for _, p := range m.Data.(metricdata.Gauge[float64]).DataPoints {
				class, _ := p.Attributes.Value("class")
				require.Equal(t, "messages.getDialogs", class.AsString())
				require.Equal(t, 1.0, p.Value)
				points++
			}
		}
	}
	require.Equal(t, 1, points)
}

// A model shared by two clients: the flood wait of one tells the other.
func TestSharedModel(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_000_000, 0)
	model := NewModel()
	opt := Options{
		Model:   model,
		Windows: []time.Duration{time.Minute},
		Now:     func() time.Time { return now },
		// Messages share a limit.
		Class: func(method string) string {
			if method == "messages.sendMessage" || method == "messages.sendMedia" {
				return "send"
			}
			return method
		},
	}
	a, err := New(opt)
	require.NoError(t, err)
	b, err := New(opt)
	require.NoError(t, err)

	invA := invoker(t, a, &server{now: &now, limit: 3})
	for i := 0; i < 3; i++ {
		require.NoError(t, invA.Invoke(ctx, &tg.MessagesSendMessageRequest{}, nil))
	}
	_, ok := tgerr.AsFloodWait(invA.Invoke(ctx, &tg.MessagesSendMediaRequest{}, nil))
	require.True(t, ok)

	invB := invoker(t, b, &server{now: &now, limit: 3})
	require.NoError(t, invB.Invoke(ctx, &tg.MessagesSendMediaRequest{}, nil))
	h, ok := b.Headroom("send")
	require.True(t, ok, "learned from a")
	require.Equal(t, 3, h.Ceiling.Count)
	require.InDelta(t, 2.0/3, h.Left, 1e-9)

	// Known limits, and saving what was learned.
	model.Set("messages.forwardMessages", time.Minute, 30)
	saved := model.Ceilings()
	require.Len(t, saved, 2)
	loaded := NewModel()
	loaded.Load(saved)
	require.Equal(t, saved, loaded.Ceilings())
	require.True(t, saved[0].Known)
	require.Equal(t, "messages.forwardMessages", saved[0].Class)
}

func TestCounter(t *testing.T) {
	c := newCounter(10 * time.Second)
	at := time.Unix(100, 0)
	for i := 0; i < 10; i++ {
		c.add(at.Add(time.Duration(i) * time.Second))
	}
	require.Equal(t, 10, c.count(at.Add(9*time.Second)))
	require.Equal(t, 5, c.count(at.Add(14*time.Second)))
	require.Equal(t, 0, c.count(at.Add(time.Minute)))
	require.Equal(t, 1, c.add(at.Add(time.Hour)), "old buckets reused")
}

func BenchmarkMiddleware(b *testing.B) {
	r, err := New(Options{})
	require.NoError(b, err)
	r.Model().Set("messages.getDialogs", time.Minute, 30)
	var opt telegram.Options
	r.Apply(&opt)
	inv := opt.Middlewares[0].Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return nil
	}))
	req := &tg.MessagesGetDialogsRequest{}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = inv.Invoke(ctx, req, nil)
	}
}
