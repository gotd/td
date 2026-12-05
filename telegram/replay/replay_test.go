package replay

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// bot answers every new message with its text in upper case.
type bot struct{ api *tg.Client }

func (b bot) Handle(ctx context.Context, u tg.UpdatesClass) error {
	short, ok := u.(*tg.UpdateShortMessage)
	if !ok {
		return nil
	}
	_, err := b.api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{
		Peer:     &tg.InputPeerUser{UserID: short.UserID},
		Message:  strings.ToUpper(short.Message),
		RandomID: time.Now().UnixNano(),
	})
	return err
}

// server plays Telegram for the recording.
func server(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	var out bin.Encoder
	switch req := input.(type) {
	case *tg.UsersGetUsersRequest:
		out = &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, FirstName: "Bot", Self: true}}}
	case *tg.MessagesSendMessageRequest:
		if req.Message == "" {
			return tgerr.New(400, "MESSAGE_EMPTY")
		}
		out = &tg.UpdatesBox{Updates: &tg.UpdateShortSentMessage{ID: 7, Date: 1}}
	default:
		return errors.Errorf("unexpected %T", input)
	}
	var b bin.Buffer
	if err := out.Encode(&b); err != nil {
		return err
	}
	return output.Decode(&b)
}

func TestRecordAndPlay(t *testing.T) {
	ctx := context.Background()

	// Record: the bot gets two messages, one of them empty.
	var record bytes.Buffer
	rec := NewRecorder(&record, RecorderOptions{})
	var opts telegram.Options
	var b bot
	opts.UpdateHandler = telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		return b.Handle(ctx, u)
	})
	rec.Apply(&opts)
	require.Len(t, opts.Middlewares, 1)
	b.api = tg.NewClient(opts.Middlewares[0].Handle(telegram.InvokeFunc(server)))

	self, err := b.api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
	require.NoError(t, err)
	require.Len(t, self, 1)
	require.NoError(t, opts.UpdateHandler.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 10, Message: "hi"}))
	err = opts.UpdateHandler.Handle(ctx, &tg.UpdateShortMessage{ID: 2, UserID: 10, Message: ""})
	require.True(t, tgerr.Is(err, "MESSAGE_EMPTY"))
	require.NoError(t, rec.Err())

	// Play it to the same bot, with no server.
	p, err := Load(bytes.NewReader(record.Bytes()), PlayerOptions{})
	require.NoError(t, err)
	kinds := make([]string, 0, len(p.Entries()))
	for _, e := range p.Entries() {
		kinds = append(kinds, e.Kind+" "+e.Method)
	}
	require.Equal(t, []string{
		"call users.getUsers",
		"update ",
		"call messages.sendMessage",
		"update ",
		"call messages.sendMessage",
	}, kinds)

	played := bot{api: tg.NewClient(p)}
	var errs []error
	handler := telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		if err := played.Handle(ctx, u); err != nil {
			errs = append(errs, err)
		}
		return nil
	})
	require.NoError(t, p.Run(ctx, handler, func(ctx context.Context) error {
		users, err := played.api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
		if err != nil {
			return err
		}
		require.Equal(t, int64(42), users[0].(*tg.User).ID)
		return nil
	}))
	// Run returned with f: the updates are delivered as the calls before
	// them are made; wait for the rest.
	require.NoError(t, p.Run(ctx, handler, nil))
	require.Len(t, errs, 1)
	require.True(t, tgerr.Is(errs[0], "MESSAGE_EMPTY"), "the recorded error")
	require.NoError(t, p.Left())

	// A call that is not in the record.
	_, err = played.api.HelpGetConfig(ctx)
	require.ErrorIs(t, err, ErrNoMatch)
}

func TestPlayerStrictAndLeft(t *testing.T) {
	ctx := context.Background()
	var record bytes.Buffer
	rec := NewRecorder(&record, RecorderOptions{Skip: func(m string) bool { return m == "help.getConfig" }})
	inv := rec.Middleware().Handle(telegram.InvokeFunc(server))
	api := tg.NewClient(inv)
	_, err := api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "a"})
	require.NoError(t, err)
	_, err = api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "b"})
	require.NoError(t, err)
	_, err = api.HelpGetConfig(ctx)
	require.Error(t, err, "the server does not know it, skipped")

	p, err := Load(&record, PlayerOptions{Strict: true})
	require.NoError(t, err)
	require.Len(t, p.Entries(), 2)
	papi := tg.NewClient(p)
	_, err = papi.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "c"})
	require.ErrorIs(t, err, ErrNoMatch, "strict: another request")
	_, err = papi.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "b"})
	require.NoError(t, err, "out of order is fine")
	require.EqualError(t, p.Left(), "1 recorded calls not made: messages.sendMessage")
}
