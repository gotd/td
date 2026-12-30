package mtproto

import (
	"context"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/mt"
)

// maxPendingBindAcks bounds the number of unique message IDs staged while
// initial PFS temporary key binding is in flight, preventing unbounded memory
// growth if a peer floods odd-seqno messages before binding completes.
const maxPendingBindAcks = 1024

func (c *Conn) ackLoop(ctx context.Context) error {
	return c.runAckLoop(ctx, nil)
}

func (c *Conn) runAckLoop(ctx context.Context, sendReady <-chan struct{}) error {
	logger := c.log.Named("ack")
	pfsMode := sendReady != nil

	batchSize := c.ackBatchSize
	if batchSize <= 0 {
		batchSize = defaultAckBatchSize
	}
	ackInterval := c.ackInterval
	if ackInterval <= 0 {
		ackInterval = defaultAckInterval
	}

	var (
		buf []int64
		// Session of buffered ids: acks are meaningful only within the
		// session the acknowledged messages were received in.
		bufSession int64
	)
	if pfsMode {
		// In PFS mode, drain ackSendChan before bindTempAuthKey succeeds so
		// readLoop/handleContainer never block, while deferring outgoing
		// msgs_ack until the temporary key is bound. Avoid touching session
		// state or transport writes here so failed binds (including
		// dropPFSKeys) discard staged IDs without racing or emitting early
		// acks.
		limit := max(maxPendingBindAcks, batchSize)
		seen := make(map[int64]struct{})
		dropped := 0
	preBind:
		for {
			select {
			case <-ctx.Done():
				return errors.Wrap(ctx.Err(), "acl")
			case <-sendReady:
				break preBind
			case msgID := <-c.ackSendChan:
				if _, dup := seen[msgID]; dup {
					continue
				}
				if len(buf) >= limit {
					dropped++
					continue
				}
				seen[msgID] = struct{}{}
				buf = append(buf, msgID)
			}
		}
		if ctx.Err() != nil {
			return errors.Wrap(ctx.Err(), "acl")
		}
		if dropped > 0 {
			logger.Warn(ctx, "Dropped pending acks above pre-bind limit",
				log.Int("dropped", dropped),
				log.Int("limit", limit),
			)
		}
	}

	send := func(ids []int64) error {
		if c.currentSessionID() != bufSession {
			logger.Debug(ctx, "Session changed, dropping pending acks", log.Any("msg_ids", ids))
			return nil
		}

		start := c.clock.Now()
		if err := c.writeServiceMessage(ctx, &mt.MsgsAck{MsgIDs: ids}); err != nil {
			if ctx.Err() != nil {
				// The connection is closing: the server resends what it
				// needs on the next one.
				logger.Debug(ctx, "Acks dropped: connection closed", log.Error(err), log.Int("count", len(ids)))
				return ctx.Err()
			}
			// A failing ack write is a strong signal that the outgoing half of
			// the connection is broken while the read loop still works.
			c.log.Error(ctx, "Failed to ACK", log.Error(err), log.Any("msg_ids", ids))
			return err
		}

		logger.Debug(ctx, "Ack",
			log.Any("msg_ids", ids),
			log.Duration("elapsed", c.clock.Now().Sub(start)),
		)
		return nil
	}

	if len(buf) > 0 {
		bufSession = c.currentSessionID()
		if len(buf) >= batchSize {
			pending := buf
			for len(pending) >= batchSize {
				if ctx.Err() != nil {
					return errors.Wrap(ctx.Err(), "acl")
				}
				if err := send(pending[:batchSize]); err != nil {
					if ctx.Err() != nil {
						return errors.Wrap(ctx.Err(), "acl")
					}
					// In PFS mode stop flushing further staged batches and fail
					// the group so the connection can reconnect cleanly.
					return errors.Wrap(err, "flush staged acks")
				}
				pending = pending[batchSize:]
			}
			if len(pending) == 0 {
				buf = nil
			} else {
				buf = append(buf[:0], pending...)
			}
		}
	}

	ticker := c.clock.Ticker(ackInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx.Err(), "acl")
		case <-ticker.C():
			if len(buf) > 0 {
				err := send(buf)
				buf = buf[:0]
				// Keep legacy log-and-continue behavior in non-PFS mode; in PFS
				// mode propagate non-cancellation write failures to the group.
				if pfsMode && err != nil {
					if ctx.Err() != nil {
						return errors.Wrap(ctx.Err(), "acl")
					}
					return errors.Wrap(err, "send ack")
				}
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
			if len(buf) >= batchSize {
				err := send(buf)
				buf = buf[:0]
				if pfsMode && err != nil {
					if ctx.Err() != nil {
						return errors.Wrap(ctx.Err(), "acl")
					}
					return errors.Wrap(err, "send ack")
				}
				ticker.Reset(ackInterval)
			}
		}
	}
}
