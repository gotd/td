package audit

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/zap"
)

const meterName = "github.com/gotd/td/telegram/updates/audit"

// Values of the "result" attribute.
const (
	resultOK        = "ok"
	resultMissing   = "missing"
	resultError     = "error"
	resultDelivered = "delivered"
	resultLate      = "late"
)

type auditMetrics struct {
	channels metric.Int64Counter
	messages metric.Int64Counter
}

func newMetrics(mp metric.MeterProvider, lg *zap.Logger) auditMetrics {
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter(meterName)
	fallback := noop.NewMeterProvider().Meter(meterName)
	counter := func(name, unit, desc string) metric.Int64Counter {
		opts := []metric.Int64CounterOption{metric.WithUnit(unit), metric.WithDescription(desc)}
		c, err := meter.Int64Counter(name, opts...)
		if err != nil {
			lg.Warn("Failed to create metric", zap.String("name", name), zap.Error(err))
			c, _ = fallback.Int64Counter(name, opts...)
		}
		return c
	}
	return auditMetrics{
		channels: counter("gotd.updates.audit.channels", "{channel}",
			"Channels audited by result: ok, missing (messages the application lacks), error; rechecks of messages found missing count too"),
		messages: counter("gotd.updates.audit.messages", "{message}",
			"Messages compared with the history by result: delivered, late (arrived within Options.Confirm of being found missing), missing (lost)"),
	}
}

func (m auditMetrics) record(ctx context.Context, res Result) {
	result := resultOK
	switch {
	case res.Err != nil:
		result = resultError
	case len(res.Missing) > 0:
		result = resultMissing
	}
	m.channels.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	if res.Err != nil {
		return
	}
	if !res.Recheck {
		m.messages.Add(ctx, int64(res.Checked-len(res.Missing)), metric.WithAttributes(attribute.String("result", resultDelivered)))
	}
	m.messages.Add(ctx, int64(len(res.Late)), metric.WithAttributes(attribute.String("result", resultLate)))
	m.messages.Add(ctx, int64(len(res.Missing)), metric.WithAttributes(attribute.String("result", resultMissing)))
}
