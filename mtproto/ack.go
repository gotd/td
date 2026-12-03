package mtproto

import (
	"context"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/mt"
)

func (c *Conn) ackLoop(ctx context.Context) error {
	logger := c.log.Named("ack")

	var (
		buf []int64
		// Session of buffered ids: acks are meaningful only within the
		// session the acknowledged messages were received in.
		bufSession int64
	)
	send := func() {
		defer func() { buf = buf[:0] }()
		if c.currentSessionID() != bufSession {
			logger.Debug(ctx, "Session changed, dropping pending acks", log.Any("msg_ids", buf))
			return
		}

		start := c.clock.Now()
		if err := c.writeServiceMessage(ctx, &mt.MsgsAck{MsgIDs: buf}); err != nil {
			if ctx.Err() != nil {
				// The connection is closing: the server resends what it
				// needs on the next one.
				logger.Debug(ctx, "Acks dropped: connection closed", log.Error(err), log.Int("count", len(buf)))
				return
			}
			// A failing ack write is a strong signal that the outgoing half of
			// the connection is broken while the read loop still works.
			c.log.Error(ctx, "Failed to ACK", log.Error(err), log.Any("msg_ids", buf))
			return
		}

		logger.Debug(ctx, "Ack",
			log.Any("msg_ids", buf),
			log.Duration("elapsed", c.clock.Now().Sub(start)),
		)
	}

	ticker := c.clock.Ticker(c.ackInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx.Err(), "acl")
		case <-ticker.C():
			if len(buf) > 0 {
				send()
			}
		case msgID := <-c.ackSendChan:
			if session := c.currentSessionID(); session != bufSession {
				if len(buf) > 0 {
					logger.Debug(ctx, "Session changed, dropping pending acks", log.Any("msg_ids", buf))
				}
				buf = buf[:0]
				bufSession = session
			}
			buf = append(buf, msgID)
			if len(buf) >= c.ackBatchSize {
				send()
				ticker.Reset(c.ackInterval)
			}
		}
	}
}
