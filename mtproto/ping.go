package mtproto

import (
	"context"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mt"
)

// errPongMissed means the connection is taken for dead: a pong did not
// come in time.
var errPongMissed = errors.New("pong missed")

// Ping sends ping request to server and waits until pong is received or
// context is canceled.
func (c *Conn) Ping(ctx context.Context) error {
	// Generating random id.
	// Probably we should check for collisions here.
	pingID, err := crypto.RandInt64(c.rand)
	if err != nil {
		return err
	}

	return c.sendPing(ctx, pingID, &mt.PingRequest{PingID: pingID}, 0, 0)
}

// sendPing sends a ping and waits for its pong. The server drops a message
// with an expired salt (bad_server_salt), and a ping has no RPC callback to
// retry it: the ping is sent again when the salt changes, as Telegram
// Desktop resends everything (resendAll), instead of the pong never coming
// and the connection being taken for dead.
//
// A positive timeout bounds the wait with errPongMissed, but only while
// nothing is received: like Telegram Desktop (onReceivedSome resets
// _waitForReceivedTimer), any data received over the connection means it is
// alive, so the pong may be late behind other traffic. Then the pong is
// waited for while something is received every timeout, up to maxWait after
// the ping (Telegram Desktop restarts the connection if the previous ping is
// not answered when the next one is due by kPingSendAfterForce).
//
// The server reads the connection in order, so the pong also waits behind
// requests in flight, such as file parts of an upload. Like Telegram Desktop
// (onSentSome), both limits grow by the time these requests take at
// slowLinkRate, the silence one up to maxReceiveWait.
func (c *Conn) sendPing(ctx context.Context, pingID int64, req bin.Encoder, timeout, maxWait time.Duration) error {
	pong := c.pong(pingID)
	defer c.removePong(pingID)

	sent := c.clock.Now()
	var expired <-chan time.Time
	var timer clock.Timer
	if timeout > 0 {
		timer = c.clock.Timer(timeout)
		defer func() { clock.StopTimer(timer) }()
		expired = timer.C()
	}

send:
	for {
		salt := c.onSaltChange()
		if err := c.writeServiceMessage(ctx, req); err != nil {
			return errors.Wrap(err, "write")
		}
		for {
			select {
			case <-pong:
				return nil
			case <-salt:
				c.log.Debug(ctx, "Salt changed, sending the ping again", log.Int64("ping_id", pingID))
				c.traceEvent(WireEvent{Type: WireRequestResend, Reason: "ping: bad_server_salt"})
				continue send
			case <-expired:
				now := c.clock.Now()
				waited := now.Sub(sent)
				silent := now.Sub(time.Unix(0, c.lastReceived.Load()))
				behind := c.unanswered.Bytes()
				silentLimit := max(timeout, min(sendTime(behind), maxReceiveWait))
				waitLimit := maxWait + sendTime(behind)
				if silent >= silentLimit {
					return errors.Wrapf(errPongMissed, "nothing received in %s", silent)
				}
				if waited >= waitLimit {
					return errors.Wrapf(errPongMissed, "no pong in %s", waited)
				}
				c.log.Debug(ctx, "Pong is late, but the connection receives data",
					log.Int64("ping_id", pingID),
					log.Duration("waited", waited),
					log.Int64("unanswered_bytes", behind),
				)
				// Expire when a limit is reached, or in timeout to see the
				// requests in flight again: when they are answered, the
				// limits go down.
				timer = c.clock.Timer(min(silentLimit-silent, waitLimit-waited, timeout))
				expired = timer.C()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (c *Conn) handlePong(b *bin.Buffer) error {
	var pong mt.Pong
	if err := pong.Decode(b); err != nil {
		return errors.Errorf("decode: %x", err)
	}
	c.log.Debug(context.Background(), "Pong")

	c.pingMux.Lock()
	ch, ok := c.ping[pong.PingID]
	if ok {
		close(ch)
		delete(c.ping, pong.PingID)
	}
	c.pingMux.Unlock()

	return nil
}

func (c *Conn) pingDelayDisconnect(ctx context.Context, delay int) error {
	// Generating random id.
	// Probably we should check for collisions here.
	pingID, err := crypto.RandInt64(c.rand)
	if err != nil {
		return err
	}

	return c.sendPing(ctx, pingID, &mt.PingDelayDisconnectRequest{
		PingID:          pingID,
		DisconnectDelay: delay,
	}, c.pingTimeout, c.pongMaxWait())
}

// pongMaxWait returns how long a pong is waited for while the connection
// receives data. It is less than disconnect_delay, so the server does not
// close the connection before the next ping.
func (c *Conn) pongMaxWait() time.Duration {
	if c.pingInterval > 0 {
		// disconnect_delay is pingInterval + pingTimeout.
		return max(c.pingInterval, c.pingTimeout)
	}
	// Telegram Desktop sends the next ping by kPingSendAfterForce and
	// restarts the connection if the previous one is still not answered.
	return pingSendAfterForce
}

func (c *Conn) pong(pingID int64) chan struct{} {
	ch := make(chan struct{})
	c.pingMux.Lock()
	c.ping[pingID] = ch
	c.pingMux.Unlock()
	return ch
}

func (c *Conn) removePong(pingID int64) {
	c.pingMux.Lock()
	delete(c.ping, pingID)
	c.pingMux.Unlock()
}

// Ping cadence of Telegram Desktop (mtproto/session_private.cpp): the next
// ping is due kPingSendAfter after the last one and is forced at
// kPingSendAfterForce; ping_delay_disconnect always asks for 60 seconds.
const (
	pingSendAfter       = 30 * time.Second
	pingSendAfterForce  = 45 * time.Second
	pingDelayDisconnect = 60
)

// nextPing returns the time until the next ping and its disconnect_delay.
//
// With the default (zero) pingInterval, the interval is random in
// [pingSendAfter, pingSendAfterForce]: Telegram Desktop sends a ping at the
// first send after pingSendAfter or by timer at pingSendAfterForce, which
// gives 30–45 s on the wire.
func (c *Conn) nextPing() (time.Duration, int) {
	if c.pingInterval > 0 {
		// If the client sends these pings once every 60 seconds,
		// for example, it may set disconnect_delay equal to 75 seconds.
		return c.pingInterval, int((c.pingInterval + c.pingTimeout).Seconds())
	}
	jitter := pingSendAfterForce - pingSendAfter
	n, err := crypto.RandInt64n(c.rand, int64(jitter)+1)
	if err != nil {
		n = int64(jitter / 2)
	}
	return pingSendAfter + time.Duration(n), pingDelayDisconnect
}

func (c *Conn) pingLoop(ctx context.Context) error {
	logger := c.log.Named("ping")
	interval, delay := c.nextPing()
	timer := c.clock.Timer(interval)
	defer func() { clock.StopTimer(timer) }()

	for {
		select {
		case <-ctx.Done():
			return errors.Wrap(ctx.Err(), "ping loop")
		case <-timer.C():
			start := c.clock.Now()
			logger.Debug(ctx, "Sending ping", log.Duration("timeout", c.pingTimeout))
			if err := c.pingDelayDisconnect(ctx, delay); err != nil {
				if ctx.Err() != nil {
					return errors.Wrap(ctx.Err(), "ping loop")
				}
				// A missed pong means the connection is half-open: nothing
				// comes over it, or the server is not answering pings for too
				// long. This should trigger a reconnect.
				logger.Warn(ctx, "Ping failed, connection considered dead",
					log.Error(err),
					log.Duration("elapsed", c.clock.Now().Sub(start)),
				)
				return errors.Wrap(err, "disconnect (pong missed)")
			}
			elapsed := c.clock.Now().Sub(start)
			logger.Debug(ctx, "Ping acknowledged", log.Duration("elapsed", elapsed))

			// The next ping is due interval after this one was sent.
			interval, delay = c.nextPing()
			clock.StopTimer(timer)
			timer = c.clock.Timer(max(interval-elapsed, 0))
		}
	}
}
