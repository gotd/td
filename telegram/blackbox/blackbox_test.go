package blackbox

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

// invoke passes a request through the middleware; the request takes took
// and fails with err.
func invoke(r *Recorder, c *fakeClock, req bin.Encoder, took time.Duration, err error) error {
	next := telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		c.now = c.now.Add(took)
		return err
	})
	return r.Middleware().Handle(next)(context.Background(), req, nil)
}

func TestRecorder(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	start := c.now
	r := New(Options{Now: c.Now})

	opts := telegram.Options{}
	var states int
	opts.OnConnectionStateEvent = func(telegram.ConnectionStateEvent) { states++ }
	r.Apply(&opts)
	require.Len(t, opts.Middlewares, 1)

	opts.OnConnectionStateEvent(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateReady})
	require.Equal(t, 1, states, "the callback set before is kept")
	require.NoError(t, invoke(r, c, &tg.MessagesSendMessageRequest{Message: "secret"}, 100*time.Millisecond, nil))
	flood := tgerr.New(420, "FLOOD_WAIT_7")
	require.ErrorIs(t, invoke(r, c, &tg.MessagesSendMessageRequest{}, time.Second, flood), flood)
	require.Error(t, invoke(r, c, &tg.MessagesGetHistoryRequest{}, time.Second, context.DeadlineExceeded))
	opts.OnConnDead(telegram.ConnDeadEvent{DC: 4, Kind: telegram.ConnKindPrimary, Err: context.Canceled})
	opts.OnConnectionStateEvent(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateDisconnected})
	r.Note("campaign started")

	d := r.Dump("manual")
	require.Equal(t, "manual", d.Reason)
	require.Len(t, d.Entries, 7)
	require.Equal(t, Entry{Time: start, Kind: Connection, DC: 2, State: "ready"}, d.Entries[0])
	require.Equal(t, Entry{
		Time: start, Kind: Request, Method: "messages.sendMessage", Took: 100 * time.Millisecond,
	}, d.Entries[1])
	require.Equal(t, Entry{
		Time: start.Add(100 * time.Millisecond), Kind: Request, Method: "messages.sendMessage",
		Took: time.Second, Error: "FLOOD_WAIT", Code: 420, Wait: 7 * time.Second,
	}, d.Entries[2])
	require.Equal(t, "timeout", d.Entries[3].Error)
	require.Equal(t, Entry{
		Time: c.now, Kind: ConnDead, DC: 4, State: "primary", Error: "canceled",
	}, d.Entries[4])
	require.Equal(t, "campaign started", d.Entries[6].Note)

	s := d.Summary()
	require.Equal(t, 3, s.Requests)
	require.InDelta(t, 3/2.1, s.PerSecond, 1e-9)
	require.Equal(t, []MethodSummary{
		{Method: "messages.sendMessage", Requests: 2, Failed: 1, FloodWaits: 1, FloodWait: 7},
		{Method: "messages.getHistory", Requests: 1, Failed: 1},
	}, s.Methods)
	require.Equal(t, map[string]int{"FLOOD_WAIT": 1, "timeout": 1}, s.Errors)
	require.Equal(t, 1, s.Disconnects)

	// JSON lines: a header, then the entries; nothing of the content.
	var out bytes.Buffer
	require.NoError(t, d.WriteJSON(&out))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 8)
	require.NotContains(t, out.String(), "secret")
	var header struct {
		Reason  string
		Summary Summary
	}
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &header))
	require.Equal(t, "manual", header.Reason)
	require.Equal(t, 3, header.Summary.Requests)
	require.JSONEq(t, `{"time":"2023-11-14T22:13:20.1Z","kind":"request","method":"messages.sendMessage",`+
		`"took":1,"error":"FLOOD_WAIT","code":420,"wait":7}`, lines[3])
}

// The ring keeps the last Size entries.
func TestRecorderRing(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	r := New(Options{Size: 3, Now: c.Now})
	require.Empty(t, r.Entries())
	for _, note := range []string{"1", "2", "3", "4", "5"} {
		r.Note(note)
		c.now = c.now.Add(time.Second)
	}
	var got []string
	for _, e := range r.Entries() {
		got = append(got, e.Note)
	}
	require.Equal(t, []string{"3", "4", "5"}, got)
}

// A lost authorization and a restriction dump the record, once per reason
// in DumpInterval.
func TestRecorderTriggers(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var dumps []Dump
	r := New(Options{Now: c.Now, OnDump: func(d Dump) { dumps = append(dumps, d) }})

	req := &tg.MessagesSendMessageRequest{}
	require.NoError(t, invoke(r, c, req, time.Second, nil))
	require.Error(t, invoke(r, c, req, time.Second, tgerr.New(400, "PEER_ID_INVALID")))
	require.Empty(t, dumps)

	frozen := tgerr.New(420, "FROZEN_METHOD_INVALID")
	require.Error(t, invoke(r, c, req, time.Second, frozen))
	require.Error(t, invoke(r, c, req, time.Second, frozen))
	require.Len(t, dumps, 1)
	require.Equal(t, ReasonRestricted, dumps[0].Reason)
	require.Len(t, dumps[0].Entries, 3, "with the failed request")

	require.Error(t, invoke(r, c, req, time.Second, tgerr.New(401, "AUTH_KEY_UNREGISTERED")))
	require.Len(t, dumps, 2)
	require.Equal(t, ReasonAuthLost, dumps[1].Reason)

	c.now = c.now.Add(DefaultDumpInterval)
	require.Error(t, invoke(r, c, req, time.Second, tgerr.New(403, "PHONE_NUMBER_BANNED")))
	require.Len(t, dumps, 3)
	require.Equal(t, ReasonRestricted, dumps[2].Reason)
}

func BenchmarkRecorder(b *testing.B) {
	r := New(Options{})
	h := r.Middleware().Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return nil
	}))
	req := &tg.MessagesSendMessageRequest{}
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = h(ctx, req, nil)
	}
}
