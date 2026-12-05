package gaprecovery

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

const channelID = 10

// historyAPI serves messages.getHistory of a channel with messages 1..top.
func historyAPI(t *testing.T, top int, calls *int) *tg.Client {
	return tg.NewClient(tgmock.Invoker(func(body bin.Encoder) (bin.Encoder, error) {
		req, ok := body.(*tg.MessagesGetHistoryRequest)
		if !ok {
			return nil, errors.Errorf("unexpected %T", body)
		}
		if calls != nil {
			*calls++
			if *calls == 2 {
				return nil, tgerr.New(420, "FLOOD_WAIT_0")
			}
		}
		from := top
		if req.OffsetID > 0 {
			from = req.OffsetID - 1
		}
		var out []tg.MessageClass
		for id := from; id > req.MinID && id > 0 && len(out) < req.Limit; id-- {
			out = append(out, &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: channelID}})
		}
		return &tg.MessagesChannelMessages{Messages: out, Count: top,
			Chats: []tg.ChatClass{&tg.Channel{ID: channelID, AccessHash: 1, Photo: &tg.ChatPhotoEmpty{}}}}, nil
	}))
}

func ids(page []messages.Elem) []int {
	var out []int
	for _, e := range page {
		out = append(out, e.Msg.GetID())
	}
	return out
}

func seq(from, to int) []int {
	var out []int
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

func TestCollect(t *testing.T) {
	ctx := context.Background()
	gap := updates.ChannelGap{ChannelID: channelID, AccessHash: 1, TopMessage: 350}
	api := historyAPI(t, 350, nil)

	got, complete, err := Collect(ctx, api, gap, 120, 1000)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, seq(121, 350), ids(got), "oldest first, after the last known")

	got, complete, err = Collect(ctx, api, gap, 120, 50)
	require.NoError(t, err)
	require.False(t, complete)
	require.Equal(t, seq(301, 350), ids(got), "the latest within the limit")

	got, complete, err = Collect(ctx, api, gap, 350, 1000)
	require.NoError(t, err)
	require.True(t, complete)
	require.Empty(t, got)
}

func TestRecoverer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tr := NewTracker()
	tr.Observe(&tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{
		Message: &tg.Message{ID: 200, PeerID: &tg.PeerChannel{ChannelID: channelID}},
	}}})

	var (
		mux       sync.Mutex
		delivered []int
		results   = make(chan Result, 4)
	)
	r := New(historyAPI(t, 450, nil), Options{
		Tracker: tr,
		Deliver: func(_ context.Context, _ updates.ChannelGap, page []messages.Elem) error {
			mux.Lock()
			defer mux.Unlock()
			delivered = append(delivered, ids(page)...)
			return nil
		},
		OnResult: func(res Result) { results <- res },
	})
	go func() { _ = r.Run(ctx) }()

	r.OnChannelGap(updates.ChannelGap{ChannelID: channelID, AccessHash: 1, TopMessage: 450})
	res := <-results
	require.NoError(t, res.Err)
	require.True(t, res.Complete)
	require.Equal(t, 200, res.After)
	require.Equal(t, 250, res.Recovered)
	mux.Lock()
	require.Equal(t, seq(201, 450), delivered)
	mux.Unlock()
	last, _ := tr.Last(channelID)
	require.Equal(t, 450, last, "recovered messages move the tracker")

	// Unknown channel: only the latest NewLimit, reported incomplete.
	r.OnChannelGap(updates.ChannelGap{ChannelID: 11, AccessHash: 1, TopMessage: 450})
	res = <-results
	require.NoError(t, res.Err)
	require.False(t, res.Complete)
	require.Equal(t, DefaultNewLimit, res.Recovered)
}

func TestRecovererCoalesce(t *testing.T) {
	r := New(historyAPI(t, 1, nil), Options{Queue: 1})
	var dropped []Result
	r.opts.OnResult = func(res Result) { dropped = append(dropped, res) }
	r.OnChannelGap(updates.ChannelGap{ChannelID: 1, TopMessage: 5})
	r.OnChannelGap(updates.ChannelGap{ChannelID: 1, TopMessage: 9})
	r.OnChannelGap(updates.ChannelGap{ChannelID: 2, TopMessage: 9})
	require.Equal(t, 1, r.Queued())
	gap, ok := r.next()
	require.True(t, ok)
	require.Equal(t, 9, gap.TopMessage, "the newer gap replaces the queued one")
	require.Len(t, dropped, 1)
	require.Error(t, dropped[0].Err)
}

func TestRunRequiresDeliver(t *testing.T) {
	require.Error(t, New(historyAPI(t, 1, nil), Options{}).Run(context.Background()))
}

func TestCollectFloodWait(t *testing.T) {
	calls := 0
	api := historyAPI(t, 350, &calls)
	gap := updates.ChannelGap{ChannelID: channelID, AccessHash: 1, TopMessage: 350}
	got, complete, err := Collect(context.Background(), api, gap, 0, 1000)
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, seq(1, 350), ids(got), "resumed after the wait without duplicates")
	require.Greater(t, calls, 2)
}
