package telegram

import (
	"context"
	"fmt"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/telegram/internal/upconv"
	"github.com/gotd/td/tg"
)

func (c *Client) updateInterceptor(updates ...tg.UpdateClass) {
	for _, update := range updates {
		switch u := update.(type) {
		case *tg.UpdateConfig, *tg.UpdateDCOptions:
			c.fetchConfig(c.ctx)
		case *tg.UpdateServiceNotification:
			c.handleServiceNotification(u)
		}
	}
}

func (c *Client) processUpdates(ctx context.Context, updates tg.UpdatesClass) error {
	switch u := updates.(type) {
	case *tg.Updates:
		c.updateInterceptor(u.Updates...)
		return c.updateHandler.Handle(ctx, u)
	case *tg.UpdatesCombined:
		c.updateInterceptor(u.Updates...)
		return c.updateHandler.Handle(ctx, u)
	case *tg.UpdateShort:
		c.updateInterceptor(u.Update)
		return c.updateHandler.Handle(ctx, u)
	case *tg.UpdateShortMessage:
		return c.updateHandler.Handle(ctx, upconv.ShortMessage(u))
	case *tg.UpdateShortChatMessage:
		return c.updateHandler.Handle(ctx, upconv.ShortChatMessage(u))
	case *tg.UpdateShortSentMessage:
		return c.updateHandler.Handle(ctx, upconv.ShortSentMessage(u))
	case *tg.UpdatesTooLong:
		return c.updateHandler.Handle(ctx, u)
	default:
		c.log.Warn(c.ctx, "Ignoring update", log.String("update_type", fmt.Sprintf("%T", u)))
	}
	return nil
}

func (c *Client) handleUpdates(b *bin.Buffer) error {
	return c.handleUpdatesInfo(mtproto.MessageInfo{}, b)
}

// handleUpdatesInfo handles updates pushed by the server and records their
// timings, see updateTiming.
func (c *Client) handleUpdatesInfo(info mtproto.MessageInfo, b *bin.Buffer) error {
	updates, err := tg.DecodeUpdates(b)
	if err != nil {
		return errors.Wrap(err, "decode updates")
	}
	if info.Received.IsZero() {
		// Not from a connection (tests).
		return c.processUpdates(c.ctx, updates)
	}

	start := c.now()
	ctx, span := c.updatesSpan(info, updates)
	err = c.processUpdates(ctx, updates)
	if span != nil {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "update handler failed")
		}
		span.End()
	}
	c.meters().updateTiming(c.ctx, c.log, updateTiming{
		created:  proto.MessageID(info.ID).Time(),
		received: info.Received,
		offset:   info.ServerTimeOffset,
		start:    start,
		done:     c.now(),
		failed:   err != nil,
	}, updates)
	return err
}

// updatesSpan starts the root span of a pushed update: the updates engine and
// the handler continue it, so the requests the handler makes are in the same
// trace. The span is nil without Options.TracerProvider.
func (c *Client) updatesSpan(info mtproto.MessageInfo, updates tg.UpdatesClass) (context.Context, trace.Span) {
	if c.tracer == nil {
		return c.ctx, nil
	}
	// How late the update reached the client, by the server's clock, as
	// gotd.client.updates.receive.delay.
	delay := info.Received.Add(info.ServerTimeOffset).Sub(proto.MessageID(info.ID).Time())
	return c.tracer.Start(c.ctx, "Updates: "+updates.TypeName(),
		trace.WithNewRoot(),
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithTimestamp(info.Received),
		trace.WithAttributes(
			attribute.String("tg.updates.type", updates.TypeName()),
			attribute.Float64("gotd.updates.delivery_delay", delay.Seconds()),
		),
	)
}
