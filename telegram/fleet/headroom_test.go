package fleet

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/telegram/headroom"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// A flood wait of one account teaches the fleet the ceiling of the method;
// the headroom of each account is measured against it.
func TestFleetHeadroom(t *testing.T) {
	model := headroom.NewModel()
	f, clock, _ := newTestFleet(t, Options{Headroom: model})
	busy, calm, quiet := newTestAccount(f, "busy"), newTestAccount(f, "calm"), newTestAccount(f, "quiet")
	req := &tg.MessagesGetHistoryRequest{}

	// busy hits the limit at 11 in a minute, with a wait of the minute.
	for i := 0; i < 10; i++ {
		require.NoError(t, busy.invoke(req, nil))
		clock.now = clock.now.Add(time.Second)
	}
	_, ok := tgerr.AsFloodWait(busy.invoke(req, tgerr.New(420, "FLOOD_WAIT_50")))
	require.True(t, ok)
	// calm sends 5: half of what busy got through.
	for i := 0; i < 5; i++ {
		require.NoError(t, calm.invoke(req, nil))
	}
	require.NoError(t, quiet.invoke(&tg.HelpGetConfigRequest{}, nil))

	ceilings := model.Ceilings()
	require.Len(t, ceilings, 2, "the minute and 10 minutes, not 10 s: the wait is longer")
	for _, c := range ceilings {
		require.Equal(t, "messages.getHistory", c.Class)
		require.Equal(t, 10, c.Count)
	}

	h := calm.Headroom()
	require.Len(t, h, 1)
	require.InDelta(t, 0.5, h[0].Left, 1e-9)
	require.Equal(t, 1.0, quiet.Headroom()[0].Left, "knows the ceiling, sends none")

	got := f.Headroom()
	require.Len(t, got, 1)
	require.Equal(t, "messages.getHistory", got[0].Class)
	require.Equal(t, 2, got[0].Accounts, "quiet sends none of it")
	require.Equal(t, "busy", got[0].Worst)
	require.InDelta(t, -0.1, got[0].Min, 1e-9)
	require.InDelta(t, 0.5, got[0].Median, 1e-9)

	// Without a model there is none.
	f2, _, _ := newTestFleet(t, Options{})
	require.Nil(t, f2.Headroom())
	require.Nil(t, newTestAccount(f2, "a").Headroom())
}
