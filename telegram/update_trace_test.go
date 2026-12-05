package telegram

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/gotd/neo"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/tg"
)

type spanHandler struct {
	tracer trace.Tracer
	err    error
}

// Handle starts a span as a request of the handler would.
func (h spanHandler) Handle(ctx context.Context, _ tg.UpdatesClass) error {
	_, span := h.tracer.Start(ctx, "request")
	span.End()
	return h.err
}

// A pushed update starts a trace that the handler's spans belong to.
func TestClientUpdateTrace(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	msgID, created := testServerMsgID(time.Unix(1_700_000_000, 0))
	received := created.Add(40 * time.Millisecond)

	c := newTestClient(nil)
	c.clock = neo.NewTime(received)
	c.tracer = tp.Tracer("test")
	c.updateHandler = spanHandler{tracer: c.tracer}

	var b bin.Buffer
	require.NoError(t, b.Encode(&tg.UpdatesTooLong{}))
	require.NoError(t, c.handleUpdatesInfo(mtproto.MessageInfo{ID: msgID, Received: received}, &b))

	spans := rec.Ended()
	require.Len(t, spans, 2)
	request, root := spans[0], spans[1]
	require.Equal(t, "Updates: updatesTooLong", root.Name())
	require.Equal(t, trace.SpanKindConsumer, root.SpanKind())
	require.False(t, root.Parent().IsValid())
	require.Equal(t, received, root.StartTime())
	require.Equal(t, root.SpanContext().SpanID(), request.Parent().SpanID())
	var delay float64
	for _, a := range root.Attributes() {
		if a.Key == "gotd.updates.delivery_delay" {
			delay = a.Value.AsFloat64()
		}
	}
	require.InDelta(t, 0.04, delay, 1e-6)

	// A failed handler marks the span.
	c.updateHandler = spanHandler{tracer: c.tracer, err: context.Canceled}
	b.Reset()
	require.NoError(t, b.Encode(&tg.UpdatesTooLong{}))
	require.Error(t, c.handleUpdatesInfo(mtproto.MessageInfo{ID: msgID, Received: received}, &b))
	spans = rec.Ended()
	require.Equal(t, codes.Error, spans[len(spans)-1].Status().Code)
}
