package fleet

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/blackbox"
	"github.com/gotd/td/telegram/headroom"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// buckets is the number of parts the window of the signals is kept in: a
// sum covers from 5/6 of the window to the whole of it.
const buckets = 6

// Account is one account of a Fleet.
type Account struct {
	fleet *Fleet
	name  string
	group atomic.Pointer[string]
	box   *blackbox.Recorder
	room  *headroom.Recorder // nil without Options.Headroom

	mux        sync.Mutex
	state      State
	since      time.Time
	conn       telegram.ConnectionState
	connected  bool // conn is known
	dc         int
	authLost   bool
	banned     bool
	frozenAt   time.Time
	floodUntil time.Time
	health     Health

	// Signals by bucket of the window; bucket is the index of the current
	// one and epoch its number since the zero time.
	signals [buckets][signalCount]float64
	epoch   int64
}

// Name returns the name of the account.
func (a *Account) Name() string { return a.name }

// Group returns the group of the account, e.g. its proxy.
func (a *Account) Group() string {
	if g := a.group.Load(); g != nil {
		return *g
	}
	return ""
}

// SetGroup sets the group of the account; a Manager sets it from the Spec.
func (a *Account) SetGroup(group string) { a.group.Store(&group) }

// Headroom returns the headroom of the account to the server's limits by
// class of requests, the least first; nil without Options.Headroom.
func (a *Account) Headroom() []headroom.Headroom {
	if a.room == nil {
		return nil
	}
	return a.room.Headrooms()
}

// Blackbox returns the record of the account, nil if Options.BlackboxSize
// is negative.
func (a *Account) Blackbox() *blackbox.Recorder { return a.box }

// Apply makes the client of opt report to the fleet: it adds middlewares
// last in the chain, next to the client, to see every request sent to the
// server, and wraps OnConnectionStateEvent, OnConnDead, OnAuthLost, OnFrozen
// and OnSelfSuccess, keeping the callbacks set before. Call it after the
// other middlewares of opt are set.
func (a *Account) Apply(opt *telegram.Options) {
	n := len(opt.Middlewares)
	opt.Middlewares = append(opt.Middlewares[:n:n], a.middleware())
	if a.room != nil {
		a.room.Apply(opt)
	}
	if a.box != nil {
		// Inside the fleet's middleware: a failed request is in the record
		// by the time the fleet dumps it.
		a.box.Apply(opt)
	}

	onState := opt.OnConnectionStateEvent
	opt.OnConnectionStateEvent = func(e telegram.ConnectionStateEvent) {
		a.connection(e)
		if onState != nil {
			onState(e)
		}
	}
	onAuthLost := opt.OnAuthLost
	opt.OnAuthLost = func(ctx context.Context, err error) error {
		a.lostAuth(err)
		if onAuthLost != nil {
			return onAuthLost(ctx, err)
		}
		return nil
	}
	onFrozen := opt.OnFrozen
	opt.OnFrozen = func(ctx context.Context, state telegram.FreezeState) {
		a.SetFrozen(state.Frozen(), "")
		if onFrozen != nil {
			onFrozen(ctx, state)
		}
	}
	onSelf := opt.OnSelfSuccess
	opt.OnSelfSuccess = func(self *tg.User) {
		a.authorized()
		if onSelf != nil {
			onSelf(self)
		}
	}
}

func (a *Account) middleware() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			err := next.Invoke(ctx, input, output)
			a.request(input, err)
			if err != nil {
				a.hooks(input, err)
			}
			return err
		}
	})
}

// hooks calls OnFloodWait and OnTimeout of the fleet for a failed request.
func (a *Account) hooks(input bin.Encoder, err error) {
	opt := &a.fleet.opt
	if opt.OnFloodWait == nil && opt.OnTimeout == nil {
		return
	}
	req := func() Request {
		return Request{Time: opt.Now(), Account: a.name, Group: a.Group(), Method: telegram.MethodName(input), Err: err}
	}
	if d, ok := tgerr.AsFloodWait(err); ok && opt.OnFloodWait != nil {
		r := req()
		r.Wait = d
		opt.OnFloodWait(r)
	}
	if errors.Is(err, context.DeadlineExceeded) && opt.OnTimeout != nil {
		opt.OnTimeout(req())
	}
}

// needsAuth reports whether a successful request of the method proves that
// the account is authorized.
func needsAuth(method string) bool {
	for _, prefix := range []string{"auth.", "help.", "langpack."} {
		if strings.HasPrefix(method, prefix) {
			return false
		}
	}
	return method != "unknown"
}

func (a *Account) request(input bin.Encoder, err error) {
	now := a.fleet.opt.Now()
	var reason string
	a.update(now, &reason, func() {
		a.add(now, Requests, 1)
		if err == nil {
			if (a.authLost || a.banned) && needsAuth(telegram.MethodName(input)) {
				a.authLost, a.banned = false, false
			}
			return
		}
		a.add(now, Errors, 1)
		if rpcErr, ok := tgerr.As(err); ok {
			reason = rpcErr.Type
		}
		if d, ok := tgerr.AsFloodWait(err); ok {
			a.add(now, FloodWait, d.Seconds())
			if until := now.Add(d); until.After(a.floodUntil) {
				a.floodUntil = until
			}
		}
		switch {
		case tgerr.Is(err, tg.ErrPhoneNumberBanned), telegram.IsAccountBanned(err):
			a.banned = true
		case telegram.IsAuthLost(err):
			a.authLost = true
		case telegram.IsFrozen(err):
			a.frozenAt = now
		}
	})
}

func (a *Account) connection(e telegram.ConnectionStateEvent) {
	now := a.fleet.opt.Now()
	a.update(now, nil, func() {
		if e.State == telegram.ConnectionStateDisconnected && a.connected &&
			a.conn != telegram.ConnectionStateDisconnected {
			a.add(now, Disconnects, 1)
		}
		a.conn, a.connected, a.dc = e.State, true, e.DC
	})
}

func (a *Account) lostAuth(err error) {
	now := a.fleet.opt.Now()
	reason := telegram.AuthLostKindOf(err).String()
	a.update(now, &reason, func() {
		if telegram.IsAccountBanned(err) {
			a.banned = true
			return
		}
		a.authLost = true
	})
}

func (a *Account) authorized() {
	a.update(a.fleet.opt.Now(), nil, func() {
		a.authLost, a.banned = false, false
	})
}

// SetFrozen tells the fleet that the account is frozen or not anymore, e.g.
// from Client.FreezeState at start. The fleet learns of a freeze itself
// from failed requests and OnFrozen, but not of its end: an account leaves
// StateFrozen by this call or Options.FrozenTTL after the last sign.
func (a *Account) SetFrozen(frozen bool, reason string) {
	now := a.fleet.opt.Now()
	a.update(now, &reason, func() {
		if frozen {
			a.frozenAt = now
		} else {
			a.frozenAt = time.Time{}
		}
	})
}

// Stopped tells the fleet that the client of the account is not running
// anymore: the account goes to StateIdle until it connects again, unless
// it is restricted or without authorization.
func (a *Account) Stopped() {
	a.update(a.fleet.opt.Now(), nil, func() {
		a.connected = false
	})
}

func (a *Account) setHealth(h Health) {
	a.mux.Lock()
	a.health = h
	a.mux.Unlock()
}

// Status returns the account now.
func (a *Account) Status() Status {
	return a.status(a.fleet.opt.Now())
}

func (a *Account) status(now time.Time) Status {
	a.mux.Lock()
	defer a.mux.Unlock()
	a.rotate(now)
	s := Status{Account: a.name, Group: a.Group(), State: a.derive(now), Since: a.since, DC: a.dc, Health: a.health}
	if s.State != a.state {
		// A flood wait or a freeze ran out: nothing happened at that
		// moment to notice it by.
		s.Since = now
	}
	for _, b := range a.signals {
		for i, v := range b {
			s.Signals[i] += v
		}
	}
	return s
}

// derive returns the state from what is known. Called with mux held.
func (a *Account) derive(now time.Time) State {
	switch {
	case a.banned:
		return StateBanned
	case a.authLost:
		return StateAuthLost
	case !a.frozenAt.IsZero() && now.Sub(a.frozenAt) < a.fleet.opt.FrozenTTL:
		return StateFrozen
	case !a.connected:
		return StateIdle
	case a.conn == telegram.ConnectionStateDisconnected:
		return StateDisconnected
	case a.conn == telegram.ConnectionStateConnecting:
		return StateConnecting
	case now.Before(a.floodUntil):
		return StateFloodWait
	default:
		return StateReady
	}
}

// update changes what is known about the account with fn and reports the
// state changes: the one that time alone made since the last event, e.g.
// the end of a flood wait, and the one that fn made, with the reason.
func (a *Account) update(now time.Time, reason *string, fn func()) {
	a.mux.Lock()
	start := a.state
	settled := a.derive(now)
	fn()
	to := a.derive(now)
	if to != start {
		a.state, a.since = to, now
	}
	a.mux.Unlock()

	if settled != start && settled != to {
		a.fleet.emit(context.Background(), Event{Time: now, Account: a.name, Group: a.Group(), From: start, To: settled})
		start = settled
	}
	if start == to {
		return
	}
	e := Event{Time: now, Account: a.name, Group: a.Group(), From: start, To: to}
	if reason != nil && to > start {
		e.Reason = *reason
	}
	if to >= StateFrozen && to > start && a.box != nil {
		d := a.box.Dump(to.String())
		e.Dump = &d
	}
	a.fleet.emit(context.Background(), e)
}

// rotate drops the buckets that left the window. Called with mux held.
func (a *Account) rotate(now time.Time) {
	epoch := now.UnixNano() / int64(a.fleet.opt.Window/buckets)
	if d := epoch - a.epoch; d >= buckets || d < 0 {
		a.signals = [buckets][signalCount]float64{}
	} else {
		for e := a.epoch + 1; e <= epoch; e++ {
			a.signals[e%buckets] = [signalCount]float64{}
		}
	}
	a.epoch = epoch
}

// add adds to a signal. Called with mux held.
func (a *Account) add(now time.Time, sig Signal, v float64) {
	a.rotate(now)
	a.signals[a.epoch%buckets][sig] += v
}
