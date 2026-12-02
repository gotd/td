package mtproto

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/neo"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/testutil"
)

// sentPings returns the ping_delay_disconnect requests traced so far.
func sentPings(t *testing.T, rec *wireRecorder) []mt.PingDelayDisconnectRequest {
	t.Helper()
	rec.mux.Lock()
	defer rec.mux.Unlock()
	var out []mt.PingDelayDisconnectRequest
	for _, m := range rec.msgs {
		if m.m.Direction != WireOut || len(m.body) < 4 ||
			binary.LittleEndian.Uint32(m.body) != mt.PingDelayDisconnectRequestTypeID {
			continue
		}
		var req mt.PingDelayDisconnectRequest
		require.NoError(t, req.Decode(&bin.Buffer{Buf: append([]byte(nil), m.body...)}))
		out = append(out, req)
	}
	return out
}

func runPingLoop(t *testing.T, interval, timeout time.Duration) (*neo.Time, *Conn, *wireRecorder, func()) {
	t.Helper()
	clk, c, rec, _, stop := runPingLoopErr(t, interval, timeout)
	return clk, c, rec, stop
}

// runPingLoopErr is runPingLoop that also returns the result of the loop.
func runPingLoopErr(t *testing.T, interval, timeout time.Duration) (*neo.Time, *Conn, *wireRecorder, <-chan error, func()) {
	t.Helper()
	rec := &wireRecorder{}
	c := newWireTestConn(t, rec, -1)
	clk := neo.NewTime(testutil.Date())
	c.clock = clk
	c.conn = &constantConn{}
	c.ping = map[int64]chan struct{}{}
	c.messageID = proto.NewMessageIDGen(clk.Now)
	c.pingInterval = interval
	c.pingTimeout = timeout

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	result := make(chan error, 1)
	armed := clk.Observe()
	go func() {
		defer close(done)
		result <- c.pingLoop(ctx)
	}()
	<-armed // first ping timer is set
	return clk, c, rec, result, func() { cancel(); <-done }
}

// pong answers the ping and waits until the loop sets the next ping timer.
func pong(t *testing.T, clk *neo.Time, c *Conn, req mt.PingDelayDisconnectRequest) {
	t.Helper()
	rearmed := clk.Observe()
	var b bin.Buffer
	require.NoError(t, (&mt.Pong{PingID: req.PingID}).Encode(&b))
	require.NoError(t, c.handlePong(&b))
	<-rearmed
}

func waitPings(t *testing.T, rec *wireRecorder, n int) []mt.PingDelayDisconnectRequest {
	t.Helper()
	var pings []mt.PingDelayDisconnectRequest
	require.Eventually(t, func() bool {
		pings = sentPings(t, rec)
		return len(pings) >= n
	}, 5*time.Second, time.Millisecond)
	return pings
}

// The default cadence is Telegram Desktop's: ping_delay_disconnect(60) at
// least 30 s (kPingSendAfter) after the previous ping.
func TestPingLoopDefaultCadence(t *testing.T) {
	clk, c, rec, stop := runPingLoop(t, 0, 15*time.Second)
	defer stop()

	// Zero random source: the interval is exactly pingSendAfter.
	clk.Travel(pingSendAfter - time.Second)
	time.Sleep(10 * time.Millisecond)
	require.Empty(t, sentPings(t, rec), "no ping before 30 s")

	clk.Travel(time.Second)
	pings := waitPings(t, rec, 1)
	require.Equal(t, pingDelayDisconnect, pings[0].DisconnectDelay)
	pong(t, clk, c, pings[0])

	clk.Travel(pingSendAfter)
	pings = waitPings(t, rec, 2)
	require.Equal(t, 60, pings[1].DisconnectDelay)
}

func TestNextPingDefaultRange(t *testing.T) {
	c := newWireTestConn(t, nil, -1)
	d, delay := c.nextPing()
	require.Equal(t, pingSendAfter, d, "zero random source")
	require.Equal(t, 60, delay)

	c.rand = testutil.Rand([]byte{1})
	seen := map[bool]bool{}
	for i := 0; i < 100; i++ {
		d, delay := c.nextPing()
		require.GreaterOrEqual(t, d, pingSendAfter)
		require.LessOrEqual(t, d, pingSendAfterForce)
		require.Equal(t, 60, delay)
		seen[d > pingSendAfter+7*time.Second] = true
	}
	require.Len(t, seen, 2, "interval is jittered over the range")
}

// An explicit PingInterval keeps a fixed interval with
// disconnect_delay = PingInterval + PingTimeout.
func TestPingLoopFixedInterval(t *testing.T) {
	clk, c, rec, stop := runPingLoop(t, 10*time.Second, 5*time.Second)
	defer stop()

	clk.Travel(10 * time.Second)
	pings := waitPings(t, rec, 1)
	require.Equal(t, 15, pings[0].DisconnectDelay)
	pong(t, clk, c, pings[0])

	clk.Travel(10 * time.Second)
	pings = waitPings(t, rec, 2)
	require.Equal(t, 15, pings[1].DisconnectDelay)
}

// A ping rejected by bad_server_salt (the salt expired, about hourly) is sent
// again with the new salt, like Telegram Desktop's resendAll: a ping has no
// RPC callback, and before the fix the salt was dropped with it, the pong
// never came and the connection was taken for dead after PingTimeout.
func TestPingResentAfterBadServerSalt(t *testing.T) {
	clk, c, rec, stop := runPingLoop(t, 0, 15*time.Second)
	defer stop()
	c.rpc = rpc.New(rpc.NopSend, rpc.Options{RetryInterval: time.Minute, Clock: clk})

	clk.Travel(pingSendAfter)
	pings := waitPings(t, rec, 1)

	var b bin.Buffer
	require.NoError(t, (&mt.BadServerSalt{BadMsgID: 1, BadMsgSeqno: 0, ErrorCode: codeIncorrectServerSalt, NewServerSalt: 99}).Encode(&b))
	require.NoError(t, c.handleBadMsg(0, &b))

	c.sessionMux.RLock()
	salt := c.salt
	c.sessionMux.RUnlock()
	require.Equal(t, int64(99), salt, "the new salt is taken although no RPC waits for it")
	pings = waitPings(t, rec, 2)
	require.Equal(t, pings[0].PingID, pings[1].PingID, "the same ping is sent again")

	// Its pong keeps the connection alive: the loop sets the next ping.
	pong(t, clk, c, pings[1])
}

// received simulates data read from the connection by the read loop.
func received(clk *neo.Time, c *Conn) {
	c.lastReceived.Store(clk.Now().UnixNano())
}

// travel moves the clock and waits until the ping wait sets its next timer,
// or until the loop stops.
func travel(clk *neo.Time, d time.Duration) {
	armed := clk.Observe()
	clk.Travel(d)
	select {
	case <-armed:
	case <-time.After(time.Second):
	}
}

func requirePongMissed(t *testing.T, result <-chan error, msg string) {
	t.Helper()
	select {
	case err := <-result:
		require.ErrorIs(t, err, errPongMissed)
		require.ErrorContains(t, err, msg)
	case <-time.After(5 * time.Second):
		t.Fatal("ping loop did not stop")
	}
}

func requireRunning(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("ping loop stopped: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
}

// A connection that receives nothing after a ping is dead after PingTimeout.
func TestPingLoopSilentConnectionDead(t *testing.T) {
	clk, _, rec, result, stop := runPingLoopErr(t, 0, 15*time.Second)
	defer stop()

	clk.Travel(pingSendAfter)
	waitPings(t, rec, 1)
	clk.Travel(14 * time.Second)
	requireRunning(t, result)
	clk.Travel(time.Second)
	requirePongMissed(t, result, "nothing received")
}

// Like Telegram Desktop, any data received means the connection is alive:
// a late pong is waited for while data keeps coming, and the connection is
// dead once it is silent for PingTimeout.
func TestPingLoopLatePongWhileReceiving(t *testing.T) {
	clk, c, rec, result, stop := runPingLoopErr(t, 0, 15*time.Second)
	defer stop()

	clk.Travel(pingSendAfter)
	pings := waitPings(t, rec, 1)

	clk.Travel(10 * time.Second)
	received(clk, c)
	// PingTimeout after the ping: data came 5 s ago.
	travel(clk, 5*time.Second)
	requireRunning(t, result)

	// The pong comes late: the connection stays, the next ping is due
	// pingSendAfter after this one was sent.
	pong(t, clk, c, pings[0])
	clk.Travel(pingSendAfter - 15*time.Second)
	pings = waitPings(t, rec, 2)

	// Data, then silence for PingTimeout.
	clk.Travel(5 * time.Second)
	received(clk, c)
	travel(clk, 10*time.Second)
	requireRunning(t, result)
	clk.Travel(5 * time.Second)
	requirePongMissed(t, result, "nothing received")
}

// Data keeps coming, but the pong does not: the connection is dead when the
// next ping is due by kPingSendAfterForce, before the server closes it by
// disconnect_delay.
func TestPingLoopNoPongWhileReceiving(t *testing.T) {
	clk, c, rec, result, stop := runPingLoopErr(t, 0, 15*time.Second)
	defer stop()

	clk.Travel(pingSendAfter)
	waitPings(t, rec, 1)
	// Data every 10 s; the wait expires 15, 25, 35 and 45 s after the ping.
	clk.Travel(10 * time.Second)
	received(clk, c)
	travel(clk, 5*time.Second)
	requireRunning(t, result)
	for i := 0; i < 2; i++ {
		clk.Travel(5 * time.Second)
		received(clk, c)
		travel(clk, 5*time.Second)
		requireRunning(t, result)
	}
	clk.Travel(5 * time.Second)
	received(clk, c)
	clk.Travel(5 * time.Second)
	requirePongMissed(t, result, "no pong")
}

// The pong waits behind file parts that the server reads first: while the
// parts are in flight and data comes, the connection stays past
// kPingSendAfterForce. Once they are answered, the pong is due.
func TestPingLoopPongBehindUpload(t *testing.T) {
	clk, c, rec, result, stop := runPingLoopErr(t, 0, 15*time.Second)
	defer stop()

	const msgID = 1
	c.unanswered.start(msgID)
	c.unanswered.sent(msgID, 8<<20)

	clk.Travel(pingSendAfter)
	waitPings(t, rec, 1)
	// Results of other parts every 15 s, for 90 s.
	for i := 0; i < 6; i++ {
		clk.Travel(10 * time.Second)
		received(clk, c)
		travel(clk, 5*time.Second)
		requireRunning(t, result)
	}

	c.unanswered.done(msgID)
	clk.Travel(10 * time.Second)
	received(clk, c)
	clk.Travel(5 * time.Second)
	requirePongMissed(t, result, "no pong")
}

// A big request in flight may keep the connection silent longer than
// PingTimeout, up to maxReceiveWait.
func TestPingLoopSilentBehindBigRequest(t *testing.T) {
	clk, c, rec, result, stop := runPingLoopErr(t, 0, 15*time.Second)
	defer stop()

	const msgID = 1
	c.unanswered.start(msgID)
	c.unanswered.sent(msgID, 512<<10) // 64 s at slowLinkRate

	clk.Travel(pingSendAfter)
	waitPings(t, rec, 1)
	received(clk, c)
	for i := 0; i < 4; i++ {
		travel(clk, 15*time.Second)
		requireRunning(t, result)
	}
	clk.Travel(4 * time.Second)
	requirePongMissed(t, result, "nothing received")
}
