package updates

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// The handler runs in a span of the update's trace, so its requests are
// children of it.
func TestHandleTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	ctx, root := tracer.Start(context.Background(), "root")

	var failed error
	h := telegram.UpdateHandlerFunc(func(ctx context.Context, _ tg.UpdatesClass) error {
		_, span := tracer.Start(ctx, "request")
		span.End()
		return failed
	})
	u := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{}, &tg.UpdateNewMessage{}}}
	require.NoError(t, handleTraced(withDifferenceSource(ctx), tracer, h, u))
	root.End()

	spans := rec.Ended()
	require.Len(t, spans, 3)
	request, handler := spans[0], spans[1]
	require.Equal(t, "updates.handler", handler.Name())
	require.Equal(t, root.SpanContext().SpanID(), handler.Parent().SpanID())
	require.Equal(t, handler.SpanContext().SpanID(), request.Parent().SpanID())
	attrs := map[string]string{}
	for _, a := range handler.Attributes() {
		attrs[string(a.Key)] = a.Value.Emit()
	}
	require.Equal(t, updateSource(withDifferenceSource(ctx)), attrs["gotd.updates.source"])
	require.Equal(t, "2", attrs["gotd.updates.count"])

	failed = context.Canceled
	require.Error(t, handleTraced(ctx, tracer, h, u))
	spans = rec.Ended()
	require.Equal(t, codes.Error, spans[len(spans)-1].Status().Code)
}
