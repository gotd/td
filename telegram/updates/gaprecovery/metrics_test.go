package gaprecovery

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/telegram/updates"
)

func TestMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader := sdkmetric.NewManualReader()
	results := make(chan Result, 4)
	tr := NewTracker()
	tr.Set(channelID, 300)
	r := New(historyAPI(t, 350, nil), Options{
		Tracker:       tr,
		Deliver:       func(context.Context, updates.ChannelGap, []messages.Elem) error { return nil },
		OnResult:      func(res Result) { results <- res },
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		Queue:         1,
	})
	// Two channels with a queue of one: the second is dropped.
	r.OnChannelGap(updates.ChannelGap{ChannelID: channelID, AccessHash: 1, TopMessage: 350})
	r.OnChannelGap(updates.ChannelGap{ChannelID: 11, AccessHash: 1, TopMessage: 350})
	require.True(t, (<-results).Dropped)
	go func() { _ = r.Run(ctx) }()
	require.True(t, (<-results).Complete)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					key := m.Name
					if v, ok := p.Attributes.Value("result"); ok {
						key += "/" + v.AsString()
					}
					got[key] += p.Value
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					got[m.Name] = p.Value
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					got[m.Name] += int64(p.Count)
				}
			}
		}
	}
	require.Equal(t, map[string]int64{
		"gotd.updates.gap_recovery.gaps/complete": 1,
		"gotd.updates.gap_recovery.gaps/dropped":  1,
		"gotd.updates.gap_recovery.messages":      50,
		"gotd.updates.gap_recovery.duration":      1,
		"gotd.updates.gap_recovery.queue":         0,
	}, got)
}
