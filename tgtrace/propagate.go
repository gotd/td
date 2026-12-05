package tgtrace

import (
	"context"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// DefaultPropagator carries the W3C trace context and baggage.
func DefaultPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
}

// Apply adds Middleware to opt, last: the other middlewares see the
// request itself, not the wrapper.
//
// Use it only with a server that knows invokeWithTrace, such as teled:
// Telegram's servers do not, and fail every request wrapped in it.
func Apply(opt *telegram.Options, p propagation.TextMapPropagator) {
	n := len(opt.Middlewares)
	opt.Middlewares = append(opt.Middlewares[:n:n], Middleware(p))
}

// Middleware wraps a request whose context has a span in
// invokeWithTrace#104be9ab with the trace context (traceparent, tracestate)
// and baggage of the context, so that the server continues the client's
// trace: the client's span of a call or of an update, and the server's
// handling of the request, are one trace. A request without a span is sent
// as it is. A nil propagator is DefaultPropagator. See Apply.
func Middleware(p propagation.TextMapPropagator) telegram.Middleware {
	if p == nil {
		p = DefaultPropagator()
	}
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			if !trace.SpanContextFromContext(ctx).IsValid() {
				return next.Invoke(ctx, input, output)
			}
			carrier := propagation.MapCarrier{}
			p.Inject(ctx, carrier)
			req := &InvokeWithTraceRequest{Query: object(input)}
			if v := carrier.Get("traceparent"); v != "" {
				req.SetTraceParent(v)
			}
			if v := carrier.Get("tracestate"); v != "" {
				req.SetTraceState(v)
			}
			if v := carrier.Get("baggage"); v != "" {
				req.SetBaggage(v)
			}
			return next.Invoke(ctx, req, output)
		}
	})
}

// Extract returns ctx with the trace context and baggage of a wrapped
// request, for a server: its spans of the request become children of the
// client's span.
func Extract(ctx context.Context, p propagation.TextMapPropagator, req *InvokeWithTraceRequest) context.Context {
	if p == nil {
		p = DefaultPropagator()
	}
	carrier := propagation.MapCarrier{}
	if v, ok := req.GetTraceParent(); ok {
		carrier.Set("traceparent", v)
	}
	if v, ok := req.GetTraceState(); ok {
		carrier.Set("tracestate", v)
	}
	if v, ok := req.GetBaggage(); ok {
		carrier.Set("baggage", v)
	}
	return p.Extract(ctx, carrier)
}

// encoderObject lets an Encoder be the query of the wrapper.
type encoderObject struct{ bin.Encoder }

func (encoderObject) Decode(*bin.Buffer) error { return errors.New("decode of a wrapped query") }

// TypeName of the wrapped request, for telegram.MethodName.
func (o encoderObject) TypeName() string {
	if n, ok := o.Encoder.(interface{ TypeName() string }); ok {
		return n.TypeName()
	}
	return "unknown"
}

func object(e bin.Encoder) bin.Object {
	if o, ok := e.(bin.Object); ok {
		return o
	}
	return encoderObject{e}
}
