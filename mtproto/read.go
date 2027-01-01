package mtproto

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/proto/codec"
)

// https://core.telegram.org/mtproto/description#message-identifier-msg-id
// A message is rejected over 300 seconds after it is created or 30 seconds
// before it is created (this is needed to protect from replay attacks).
const (
	maxPast   = time.Second * 300
	maxFuture = time.Second * 30
)

// errRejected is returned on invalid message that should not be processed.
var errRejected = errors.New("message rejected")

func checkMessageID(now time.Time, rawID int64) error {
	if err := checkMessageType(rawID); err != nil {
		return err
	}

	created := proto.MessageID(rawID).Time()
	if created.Before(now) && now.Sub(created) > maxPast {
		return errors.Wrap(errRejected, "created too far in past")
	}
	if created.Sub(now) > maxFuture {
		return errors.Wrap(errRejected, "created too far in future")
	}

	return nil
}

// checkMessageType checks that message is from server.
func checkMessageType(rawID int64) error {
	switch id := proto.MessageID(rawID); id.Type() {
	case proto.MessageFromServer, proto.MessageServerResponse:
		return nil
	default:
		return errors.Wrapf(errRejected, "unexpected type %s", id.Type())
	}
}

// serverNow returns the current server time, or local time if the connection
// has no ServerTime.
func (c *Conn) serverNow() time.Time {
	if c.serverTime == nil {
		return c.clock.Now()
	}
	return c.serverTime.Now()
}

// observeServerTime updates the server time offset from the time encoded in
// a received msg_id.
func (c *Conn) observeServerTime(rawID int64) {
	if c.serverTime == nil {
		return
	}
	if c.serverTime.observe(proto.MessageID(rawID).Time()) {
		c.log.Debug(context.Background(), "Server time offset updated",
			log.Duration("offset", c.serverTime.Offset()),
		)
	}
}

func (c *Conn) decryptMessage(b *bin.Buffer) (*crypto.EncryptedMessageData, error) {
	session := c.session()
	msg, err := c.cipher.DecryptFromBuffer(session.Key, b)
	if err != nil {
		c.traceEvent(WireEvent{Type: WireDecryptFailed, Err: err})
		return nil, errors.Wrap(err, "decrypt")
	}
	if c.wire != nil {
		c.traceMessage(WireIn, session.Key, msg.Salt, msg.SessionID, msg.MessageID, msg.SeqNo, msg.Data())
	}

	// Validating message. This protects from replay attacks.
	if msg.SessionID != session.ID {
		c.traceRejected(msg.MessageID, "bad_session")
		return nil, errors.Wrapf(errRejected, "invalid session (got %d, expected %d)", msg.SessionID, session.ID)
	}
	// Like TDLib (AuthData::check_packet), update the server time offset from
	// the msg_id first and only then check its time window, so that a skewed
	// local clock doesn't make every message, including the server's
	// bad_msg_notification about our msg_ids, look too old or too new.
	if err := checkMessageType(msg.MessageID); err != nil {
		c.traceRejected(msg.MessageID, "bad_msg_id")
		return nil, errors.Wrapf(err, "bad message id %d", msg.MessageID)
	}
	c.observeServerTime(msg.MessageID)
	if err := checkMessageID(c.serverNow(), msg.MessageID); err != nil {
		c.traceRejected(msg.MessageID, "bad_msg_id")
		return nil, errors.Wrapf(err, "bad message id %d", msg.MessageID)
	}
	if !c.messageIDBuf.Consume(msg.MessageID) {
		c.traceRejected(msg.MessageID, "bad_msg_id")
		return nil, errors.Wrapf(errRejected, "duplicate or too low message id %d", msg.MessageID)
	}

	return msg, nil
}

func (c *Conn) consumeMessage(ctx context.Context, received time.Time, buf *bin.Buffer) error {
	msg, err := c.decryptMessage(buf)
	if errors.Is(err, errRejected) {
		c.log.Warn(ctx, "Ignoring rejected message", log.Error(err))
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "consume message")
	}

	if err := c.handleMessage(ctx, received, msg.MessageID, &bin.Buffer{Buf: msg.Data()}); err != nil {
		// Probably we can return here, but this will shutdown whole
		// connection which can be unexpected.
		c.log.Warn(ctx, "Error while handling message", log.Error(err))
		// Sending acknowledge even on error. Client should restore
		// from missing updates via explicit pts check and getDiff call.
	}

	if needAck(int(msg.SeqNo)) {
		if err := c.enqueueAck(ctx, msg.MessageID); err != nil {
			return err
		}
	}

	return nil
}

// needAck reports whether a message with the given seqno is content-related
// and must be acknowledged.
//
// https://core.telegram.org/mtproto/description#message-sequence-number-msg-seqno
func needAck(seqNo int) bool {
	return seqNo&0x01 != 0
}

// enqueueAck enqueues message id for acknowledgement by ackLoop.
func (c *Conn) enqueueAck(ctx context.Context, msgID int64) error {
	// This can block if the ack loop is stuck (e.g. writing acks over a
	// half-open connection), which would stall message consumption. Trace
	// slow enqueues to surface it.
	start := c.clock.Now()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.ackSendChan <- msgID:
		if waited := c.clock.Now().Sub(start); waited > slowWriteThreshold {
			c.log.Warn(ctx, "Slow ack enqueue (ack loop may be stalled)",
				log.Int64("msg_id", msgID),
				log.Duration("waited", waited),
			)
		}
		return nil
	}
}

func (c *Conn) noUpdates(err error) bool {
	// Checking for read timeout.
	var syscall *net.OpError
	if errors.As(err, &syscall) && syscall.Timeout() {
		// We call SetReadDeadline so such error is expected.
		c.log.Debug(context.Background(), "No updates")
		return true
	}
	return false
}

func (c *Conn) handleAuthKeyNotFound(ctx context.Context) error {
	if c.session().ID == 0 {
		// The 404 error can also be caused by zero session id.
		// See https://github.com/gotd/td/issues/107
		//
		// We should recover from this in createAuthKey, but in general
		// this code branch should be unreachable.
		c.log.Warn(ctx, "BUG: zero session id found")
	}
	if c.pfs {
		// In PFS mode 404 most likely means lost temporary key, so caller should
		// recreate transport and re-bind, not regenerate permanent key in-place.
		return errors.Wrap(ErrPFSReconnectRequired, "temporary auth key not found in pfs mode")
	}
	// The server dropped the key: e.g. the session was terminated or the
	// account deleted or banned. A new key is not authorized, so requests
	// that need authorization fail with AUTH_KEY_UNREGISTERED, which the
	// client reports as lost authorization.
	c.log.Warn(ctx, "Re-generating keys (server not found key that we provided), "+
		"authorization of this key is lost if it had one")
	if err := c.createAuthKey(ctx); err != nil {
		return errors.Wrap(err, "unable to create auth key")
	}
	c.log.Info(ctx, "Re-created auth keys")
	if c.wire != nil {
		c.traceKey(WireKeySet, c.session().Key, false)
	}
	// Pending requests were notified by resetSession and are sent again
	// in the new session.
	return nil
}

func (c *Conn) readLoop(ctx context.Context) (err error) {
	logger := c.log.Named("read")
	logger.Debug(ctx, "Read loop started")
	defer func() {
		l := logger
		if err != nil {
			l = logger.With(log.NamedError("reason", err))
		}
		l.Debug(ctx, "Read loop done")
	}()

	var (
		// Last error encountered by consumeMessage.
		lastErr atomic.Value
		// To wait all spawned goroutines
		handlers sync.WaitGroup
	)
	defer handlers.Wait()
	// Closed before Wait, see handleApplication.
	c.readDone = make(chan struct{})
	defer close(c.readDone)

	for {
		// We've tried multiple ways to reduce allocations via reusing buffer,
		// but naive implementation induces high idle memory waste.
		//
		// Proper optimization will probably require total rework of bin.Buffer
		// with sharded (by payload size?) pool that can be used after message
		// size read (after readLen).
		//
		// Such optimization can introduce additional complexity overhead and
		// is probably not worth it.
		buf := &bin.Buffer{}

		// Halting if consumeMessage encountered error.
		// Should be something critical with crypto.
		if err, ok := lastErr.Load().(error); ok && err != nil {
			return errors.Wrap(err, "halting")
		}

		if err := c.conn.Recv(ctx, buf); err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
				if c.noUpdates(err) {
					continue
				}
			}

			var protoErr *codec.ProtocolErr
			if errors.As(err, &protoErr) && protoErr.Code == codec.CodeAuthKeyNotFound {
				if err := c.handleAuthKeyNotFound(ctx); err != nil {
					return errors.Wrap(err, "auth key not found")
				}

				continue
			}

			select {
			case <-ctx.Done():
				return errors.Wrap(ctx.Err(), "read loop")
			default:
				return errors.Wrap(err, "read")
			}
		}

		// Taken before decryption and scheduling of the handler goroutine,
		// so handlers can measure how long the message waited in the client.
		received := c.clock.Now()
		c.lastReceived.Store(received.UnixNano())

		handlers.Add(1)
		go func() {
			defer handlers.Done()

			// Spawning goroutine per incoming message to utilize as much
			// resources as possible while keeping idle utilization low.
			//
			// The "worker" model was replaced by this due to idle utilization
			// overhead, especially on multi-CPU systems with multiple running
			// clients.
			if err := c.consumeMessage(ctx, received, buf); err != nil {
				logger.Error(ctx, "Failed to process message", log.Error(err))
				lastErr.Store(errors.Wrap(err, "consume"))
			}
		}()
	}
}
