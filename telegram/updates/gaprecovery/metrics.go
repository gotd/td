package gaprecovery

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/zap"
)

const meterName = "github.com/gotd/td/telegram/updates/gaprecovery"

// Values of the "result" attribute.
const (
	resultComplete   = "complete"
	resultIncomplete = "incomplete"
	resultError      = "error"
	resultDropped    = "dropped"
)

type recoveryMetrics struct {
	gaps     metric.Int64Counter
	messages metric.Int64Counter
	duration metric.Float64Histogram
}

func newMetrics(mp metric.MeterProvider, r *Recoverer, lg *zap.Logger) recoveryMetrics {
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter(meterName)
	fallback := noop.NewMeterProvider().Meter(meterName)
	warn := func(name string, err error) {
		lg.Warn("Failed to create metric", zap.String("name", name), zap.Error(err))
	}
	counter := func(name, unit, desc string) metric.Int64Counter {
		opts := []metric.Int64CounterOption{metric.WithUnit(unit), metric.WithDescription(desc)}
		c, err := meter.Int64Counter(name, opts...)
		if err != nil {
			warn(name, err)
			c, _ = fallback.Int64Counter(name, opts...)
		}
		return c
	}
	m := recoveryMetrics{
		gaps: counter("gotd.updates.gap_recovery.gaps", "{gap}",
			"Channel gaps by result: complete, incomplete (limit or unknown start), error, dropped (queue full)"),
		messages: counter("gotd.updates.gap_recovery.messages", "{message}",
			"Messages recovered and delivered"),
	}
	{
		name := "gotd.updates.gap_recovery.duration"
		opts := []metric.Float64HistogramOption{
			metric.WithUnit("s"),
			metric.WithDescription("Duration of the recovery of a gap"),
			metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300),
		}
		h, err := meter.Float64Histogram(name, opts...)
		if err != nil {
			warn(name, err)
			h, _ = fallback.Float64Histogram(name, opts...)
		}
		m.duration = h
	}
	{
		name := "gotd.updates.gap_recovery.queue"
		_, err := meter.Int64ObservableGauge(name,
			metric.WithUnit("{gap}"),
			metric.WithDescription("Gaps waiting for recovery"),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				o.Observe(int64(r.Queued()))
				return nil
			}),
		)
		if err != nil {
			warn(name, err)
		}
	}
	return m
}

func (m recoveryMetrics) record(res Result) {
	ctx := context.Background()
	result := resultComplete
	switch {
	case res.Dropped:
		result = resultDropped
	case res.Err != nil:
		result = resultError
	case !res.Complete:
		result = resultIncomplete
	}
	m.gaps.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	if res.Recovered > 0 {
		m.messages.Add(ctx, int64(res.Recovered))
	}
	if result != resultDropped {
		m.duration.Record(ctx, res.Took.Seconds())
	}
}
