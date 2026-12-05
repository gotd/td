package tgtrace

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestMiddleware(t *testing.T) {
	tracer := sdktrace.NewTracerProvider().Tracer("test")

	// The server decodes what was sent and continues the trace.
	var (
		got    trace.SpanContext
		bag    baggage.Baggage
		method string
		sent   *tg.HelpGetConfigRequest
	)
	server := telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, _ bin.Decoder) error {
		method = telegram.MethodName(input)
		var b bin.Buffer
		require.NoError(t, input.Encode(&b))
		id, err := b.PeekID()
		require.NoError(t, err)
		if id != InvokeWithTraceRequestTypeID {
			got = trace.SpanContext{}
			return nil
		}
		sent = &tg.HelpGetConfigRequest{}
		req := &InvokeWithTraceRequest{Query: sent}
		require.NoError(t, req.Decode(&b))
		sctx := Extract(context.Background(), nil, req)
		got = trace.SpanContextFromContext(sctx)
		bag = baggage.FromContext(sctx)
		return nil
	})
	var opt telegram.Options
	Apply(&opt, nil)
	inv := opt.Middlewares[0].Handle(server)

	member, err := baggage.NewMember("account", "acc-1")
	require.NoError(t, err)
	b, err := baggage.New(member)
	require.NoError(t, err)
	ctx, span := tracer.Start(baggage.ContextWithBaggage(context.Background(), b), "client")
	require.NoError(t, inv.Invoke(ctx, &tg.HelpGetConfigRequest{}, nil))
	span.End()

	require.Equal(t, "help.getConfig", method, "seen through the wrapper")
	require.NotNil(t, sent)
	require.Equal(t, span.SpanContext().TraceID(), got.TraceID())
	require.Equal(t, span.SpanContext().SpanID(), got.SpanID())
	require.True(t, got.IsRemote())
	require.Equal(t, "acc-1", bag.Member("account").Value())

	// No span: sent as it is.
	require.NoError(t, inv.Invoke(context.Background(), &tg.HelpGetConfigRequest{}, nil))
	require.False(t, got.IsValid())
}
