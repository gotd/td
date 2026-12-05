package fleet

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
)

func TestHooks(t *testing.T) {
	var (
		lost    []Event
		floods  []Request
		timeout []Request
	)
	f, _, _ := newTestFleet(t, Options{})
	f.opt.OnLost = func(e Event) { lost = append(lost, e) }
	f.opt.OnFloodWait = func(r Request) { floods = append(floods, r) }
	f.opt.OnTimeout = func(r Request) { timeout = append(timeout, r) }

	a := newTestAccount(f, "alice")
	a.SetGroup("proxy-1")
	a.connect(telegram.ConnectionStateReady)
	require.Error(t, a.invoke(send, tgerr.New(420, "FLOOD_WAIT_12")))
	require.Error(t, a.invoke(send, errors.Errorf("no response in 10s: %w", context.DeadlineExceeded)))
	require.Error(t, a.invoke(send, tgerr.New(400, "PEER_ID_INVALID")))
	require.Error(t, a.invoke(send, tgerr.New(401, "SESSION_REVOKED")))
	require.Error(t, a.invoke(send, tgerr.New(401, "SESSION_REVOKED")))

	require.Len(t, floods, 1)
	require.Equal(t, "alice", floods[0].Account)
	require.Equal(t, "proxy-1", floods[0].Group)
	require.Equal(t, "messages.sendMessage", floods[0].Method)
	require.Equal(t, 12*time.Second, floods[0].Wait)
	require.Len(t, timeout, 1)
	require.Len(t, lost, 1, "once: the state did not change again")
	require.Equal(t, StateAuthLost, lost[0].To)
	require.Equal(t, "proxy-1", lost[0].Group)
	require.NotNil(t, lost[0].Dump)
}

func TestOutlierHook(t *testing.T) {
	f, c, _ := newTestFleet(t, Options{})
	var got []Outlier
	f.opt.OnOutlier = func(o Outlier) { got = append(got, o) }
	known := map[Signal]map[string]bool{}

	accs := map[string]*testAccount{}
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("acc%d", i)
		accs[name] = newTestAccount(f, name)
		require.Error(t, accs[name].invoke(send, tgerr.New(420, "FLOOD_WAIT_20")))
	}
	f.findOutliers(known)
	require.Empty(t, got)

	require.Error(t, accs["acc3"].invoke(send, tgerr.New(420, "FLOOD_WAIT_200")))
	f.findOutliers(known)
	f.findOutliers(known)
	require.Len(t, got, 1, "once while it stays an outlier")
	require.Equal(t, "acc3", got[0].Status.Account)
	require.Equal(t, FloodWait, got[0].Signal)
	require.Equal(t, float64(220), got[0].Value)
	require.Equal(t, float64(20), got[0].Median)

	// It leaves the window, and comes back.
	c.now = c.now.Add(DefaultWindow + time.Minute)
	f.findOutliers(known)
	for name, a := range accs {
		wait := 20
		if name == "acc3" {
			wait = 500
		}
		require.Error(t, a.invoke(send, tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", wait))))
	}
	f.findOutliers(known)
	require.Len(t, got, 2)

	// Run without OnOutlier returns at once.
	f.opt.OnOutlier = nil
	require.NoError(t, f.Run(context.Background()))
}

func TestGroups(t *testing.T) {
	f, _, _ := newTestFleet(t, Options{})
	for i := 0; i < 6; i++ {
		a := newTestAccount(f, fmt.Sprintf("acc%d", i))
		state := telegram.ConnectionStateReady
		if i < 3 {
			a.SetGroup("proxy-1")
			state = telegram.ConnectionStateDisconnected
		} else if i < 5 {
			a.SetGroup("proxy-2")
		} else {
			continue // idle, no group
		}
		a.connect(state)
	}
	groups := f.Groups()
	require.Len(t, groups, 3)
	require.Equal(t, GroupStatus{Group: "", Accounts: 1, States: map[State]int{StateIdle: 1}}, groups[0])
	require.Equal(t, "proxy-1", groups[1].Group)
	require.Zero(t, groups[1].Connected(), "the proxy is down")
	require.Equal(t, float64(1), groups[2].Connected())
	require.Zero(t, groups[0].Connected())
}
