package testing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"
)

// echo is the bot under test: it replies to every private text message
// with the same text.
func echo(api *tg.Client) tg.UpdateDispatcher {
	sender := message.NewSender(api)
	d := tg.NewUpdateDispatcher()
	d.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		m, ok := u.Message.(*tg.Message)
		if !ok || m.Out {
			return nil
		}
		_, err := sender.Reply(e, u).Text(ctx, m.Message)
		return err
	})
	return d
}

func TestBotEcho(t *testing.T) {
	ctx := context.Background()

	// The fake server: record what the bot sends, answer with empty
	// updates.
	var sent []*tg.MessagesSendMessageRequest
	api := tg.NewClient(tgmock.Invoker(func(req bin.Encoder) (bin.Encoder, error) {
		if r, ok := req.(*tg.MessagesSendMessageRequest); ok {
			sent = append(sent, r)
		}
		return &tg.Updates{}, nil
	}))
	bot := echo(api)

	// An incoming message from a user, as the server would push it: the
	// user comes in the entities of the update.
	user := &tg.User{ID: 10, AccessHash: 42, FirstName: "Alice"}
	msg := &tg.Message{ID: 7, PeerID: &tg.PeerUser{UserID: user.ID}, FromID: &tg.PeerUser{UserID: user.ID}, Message: "hello"}
	require.NoError(t, bot.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: msg}},
		Users:   []tg.UserClass{user},
	}))

	require.Len(t, sent, 1)
	require.Equal(t, "hello", sent[0].Message)
	require.Equal(t, &tg.InputPeerUser{UserID: 10, AccessHash: 42}, sent[0].Peer)
	reply, ok := sent[0].ReplyTo.(*tg.InputReplyToMessage)
	require.True(t, ok)
	require.Equal(t, 7, reply.ReplyToMsgID)

	// Its own messages are ignored.
	out := *msg
	out.Out = true
	require.NoError(t, bot.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &out}},
		Users:   []tg.UserClass{user},
	}))
	require.Len(t, sent, 1)
}
