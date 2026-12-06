package audit

import (
	"context"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// historyAPI serves messages.getHistory of channels whose message i was
// sent i minutes before now, ids 1..90, answering the first call with a
// flood wait.
func historyAPI(t *testing.T, asked *[]int64) *tg.Client {
	t.Helper()
	calls := 0
	return tg.NewClient(tgmock.Invoker(func(body bin.Encoder) (bin.Encoder, error) {
		req, ok := body.(*tg.MessagesGetHistoryRequest)
		if !ok {
			return nil, errors.Errorf("unexpected %T", body)
		}
		calls++
		if calls == 1 {
			return nil, tgerr.New(420, "FLOOD_WAIT_0")
		}
		peer := req.Peer.(*tg.InputPeerChannel)
		*asked = append(*asked, peer.ChannelID)
		var out []tg.MessageClass
		// Newest first, from the offset date down.
		for id := 1; id <= 90 && len(out) < req.Limit; id++ {
			date := int(now.Add(-time.Duration(id) * time.Minute).Unix())
			if date >= req.OffsetDate {
				continue
			}
			if id == 50 {
				out = append(out, &tg.MessageService{ID: 1000 - id, Date: date, PeerID: &tg.PeerChannel{ChannelID: peer.ChannelID},
					Action: &tg.MessageActionPinMessage{}})
				continue
			}
			out = append(out, &tg.Message{ID: 1000 - id, Date: date, PeerID: &tg.PeerChannel{ChannelID: peer.ChannelID}})
		}
		out = append(out, &tg.MessageEmpty{ID: 1})
		return &tg.MessagesChannelMessages{Messages: out}, nil
	}))
}

func TestCheck(t *testing.T) {
	var asked []int64
	var results []Result
	clock := now
	arrived := false
	a := New(historyAPI(t, &asked), Options{
		Channels: func(context.Context) ([]Channel, error) {
			return []Channel{{ID: 1}, {ID: 2}, {ID: 3}}, nil
		},
		Has: func(_ context.Context, channelID int64, ids []int) (map[int]bool, error) {
			has := map[int]bool{}
			for _, id := range ids {
				// Channel 2 lacks two messages; 990 arrives later.
				has[id] = channelID != 2 || (id != 950 && (id != 990 || arrived))
			}
			return has, nil
		},
		OnResult: func(r Result) { results = append(results, r) },
		Sample:   2,
		Now:      func() time.Time { return clock },
	})
	ctx := context.Background()
	require.NoError(t, a.Round(ctx))
	require.NoError(t, a.Round(ctx))
	// In turn: 1, 2, then 3, 1.
	require.Equal(t, []int64{1, 2, 3, 1}, asked)
	require.Len(t, results, 4)
	for _, r := range results {
		require.NoError(t, r.Err)
		// Not lost before Confirm.
		require.Empty(t, r.Missing)
	}
	// Messages over 5 and up to 60 minutes old: ids 940..994, two of
	// channel 2 waiting.
	require.Equal(t, 55, results[0].Checked)
	require.Equal(t, 53, results[1].Checked)

	// Confirm later: 990 arrived, 950 is lost.
	arrived = true
	clock = clock.Add(DefaultConfirm)
	results = nil
	require.NoError(t, a.Round(ctx))
	require.Len(t, results, 3)
	recheck := results[0]
	require.True(t, recheck.Recheck)
	require.Equal(t, int64(2), recheck.ChannelID)
	require.Equal(t, []int{950}, recheck.Missing)
	require.Equal(t, []int{990}, recheck.Late)
	require.Empty(t, a.suspects)
}

func TestRunRequires(t *testing.T) {
	a := New(tg.NewClient(tgmock.Invoker(nil)), Options{})
	require.Error(t, a.Run(context.Background()))
}
