package testing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/telegram/updates/gaprecovery"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"
)

// history serves messages.getHistory of a channel with messages 1..top.
func history(top int) *tg.Client {
	return tg.NewClient(tgmock.Invoker(func(req bin.Encoder) (bin.Encoder, error) {
		r := req.(*tg.MessagesGetHistoryRequest)
		from := top
		if r.OffsetID > 0 {
			from = r.OffsetID - 1
		}
		res := &tg.MessagesChannelMessages{Count: top}
		for id := from; id > r.MinID && id > 0 && len(res.Messages) < r.Limit; id-- {
			res.Messages = append(res.Messages, &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: 1}})
		}
		return res, nil
	}))
}

// When the server answers channelDifferenceTooLong, the updates manager
// reports the gap; gaprecovery reads the missing messages from the
// history. The application here knows message 900 of the channel; the gap
// ends at 1000.
func TestChannelGapRecovered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var got []int
	done := make(chan gaprecovery.Result, 1)
	rec := gaprecovery.New(history(1000), gaprecovery.Options{
		Last: func(context.Context, int64) (int, bool, error) { return 900, true, nil },
		Deliver: func(_ context.Context, _ updates.ChannelGap, page []messages.Elem) error {
			for _, e := range page {
				got = append(got, e.Msg.GetID())
			}
			return nil
		},
		OnResult: func(r gaprecovery.Result) { done <- r },
	})
	go func() { _ = rec.Run(ctx) }()

	// What updates.Config.OnChannelGap receives from the manager.
	rec.OnChannelGap(updates.ChannelGap{ChannelID: 1, AccessHash: 2, TopMessage: 1000})

	res := <-done
	require.NoError(t, res.Err)
	require.True(t, res.Complete)
	require.Equal(t, 100, res.Recovered)
	require.Equal(t, 901, got[0], "oldest first")
	require.Equal(t, 1000, got[len(got)-1])
}
