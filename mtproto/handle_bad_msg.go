package mtproto

import (
	"context"
	"fmt"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
)

type badMessageError struct {
	Code    int
	NewSalt int64
}

const (
	codeMessageIDTooLow     = 16
	codeMessageIDTooHigh    = 17
	codeIncorrectServerSalt = 48
)

func (c badMessageError) Error() string {
	description := map[int]string{
		codeMessageIDTooLow:     "msg_id too low",
		codeMessageIDTooHigh:    "msg_id too high",
		codeIncorrectServerSalt: "incorrect server salt",

		18: "incorrect two lower order msg_id bits",
		19: "container msg_id is the same as msg_id of a previously received message",
		20: "message too old",
		32: "msg_seqno too low",
		33: "msg_seqno too high",
		34: "even msg_seqno expected, but odd received",
		35: "odd msg_seqno expected, but even received",
	}[c.Code]
	if description == "" {
		return fmt.Sprintf("bad msg error code %d", c.Code)
	}
	return description
}

// handleBadMsg handles bad_msg_notification and bad_server_salt received in
// the message msgID.
func (c *Conn) handleBadMsg(msgID int64, b *bin.Buffer) error {
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case mt.BadMsgNotificationTypeID:
		var bad mt.BadMsgNotification
		if err := bad.Decode(b); err != nil {
			return err
		}

		if bad.ErrorCode == codeMessageIDTooHigh && c.serverTime != nil {
			// Our clock is ahead of the server's: take the server time from
			// the notification's own msg_id (not bad_msg_id, which is ours),
			// like TDLib (reset_server_time_difference) and Telegram Desktop.
			// For "too low" the offset was already raised from that msg_id
			// when it was received.
			c.serverTime.reset(proto.MessageID(msgID).Time())
		}
		if bad.ErrorCode == codeMessageIDTooHigh {
			c.log.Warn(context.Background(), "msg_id too high, starting a new session",
				log.Int64("bad_msg_id", bad.BadMsgID),
			)
			c.failSession()
		}
		c.rpc.NotifyError(bad.BadMsgID, &badMessageError{Code: bad.ErrorCode})
		return nil
	case mt.BadServerSaltTypeID:
		var bad mt.BadServerSalt
		if err := bad.Decode(b); err != nil {
			return err
		}

		// Take the new salt now, whatever the rejected message was, like
		// Telegram Desktop (session_private.cpp, bad_server_salt): a
		// request is retried by invoke, but a ping has no RPC callback, and
		// its salt would be lost with it. A pending ping is sent again on
		// the salt change (sendPing).
		c.storeSalt(bad.NewServerSalt)
		if !c.rpc.TryNotifyError(bad.BadMsgID, &badMessageError{Code: bad.ErrorCode, NewSalt: bad.NewServerSalt}) {
			// Not a request: a ping (sent again with the new salt) or an
			// ack. The salt changes about hourly, so this happens about
			// hourly on every connection.
			c.log.Debug(context.Background(), "Server salt changed on a message without callback",
				log.Int64("bad_msg_id", bad.BadMsgID),
			)
		}
		return nil
	default:
		return errors.Errorf("unknown type id %#x", id)
	}
}
