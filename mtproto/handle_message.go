package mtproto

import (
	"context"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
)

func (c *Conn) handleMessage(ctx context.Context, received time.Time, msgID int64, b *bin.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		// Empty body.
		return errors.Wrap(err, "peek message type")
	}

	c.logWithBuffer(b).Debug(ctx, "Handle message", log.Int64("msg_id", msgID))
	switch id {
	case mt.NewSessionCreatedTypeID:
		return c.handleSessionCreated(b)
	case mt.BadMsgNotificationTypeID, mt.BadServerSaltTypeID:
		return c.handleBadMsg(msgID, b)
	case mt.FutureSaltsTypeID:
		return c.handleFutureSalts(b)
	case proto.MessageContainerTypeID:
		return c.handleContainer(ctx, received, b)
	case proto.ResultTypeID:
		return c.handleResult(b)
	case mt.PongTypeID:
		return c.handlePong(b)
	case mt.MsgsAckTypeID:
		return c.handleAck(b)
	case proto.GZIPTypeID:
		return c.handleGZIP(ctx, received, msgID, b)
	case mt.MsgDetailedInfoTypeID,
		mt.MsgNewDetailedInfoTypeID:
		return nil
	default:
		return c.handleApplication(received, msgID, b)
	}
}

// handleApplication passes a message to the handler and waits for it until the
// read loop ends.
//
// The handler may block until the client reconnects, e.g. on a request or on a
// full updates queue, and the client reconnects only after Run returns. So the
// handler is left to finish on its own then.
func (c *Conn) handleApplication(received time.Time, msgID int64, b *bin.Buffer) error {
	done := make(chan error, 1)
	go func() {
		if c.infoHandler != nil {
			done <- c.infoHandler.OnMessageInfo(MessageInfo{
				ID:               msgID,
				Received:         received,
				ServerTimeOffset: c.serverTimeOffset(),
			}, b)
			return
		}
		done <- c.handler.OnMessage(b)
	}()
	select {
	case err := <-done:
		return err
	case <-c.readDone:
		// Not an error: the rest of a container is still to be handled.
		return nil
	}
}
