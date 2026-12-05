package fleet

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

// Limit is a budget shared by the clients of a group of accounts (a proxy,
// an IP address) or by all the accounts of a Manager. A zero rate is no
// limit.
//
// Connects spreads the connections of the clients over time: at start, and
// when a proxy or a network comes back and every client of it reconnects at
// once. Requests keeps the requests of a group under what its address is
// allowed, so that one busy account does not get the flood waits of the
// others.
type Limit struct {
	// Connects is how many connections per second the clients open, at most
	// ConnectBurst at once (1 if not set).
	Connects     float64 `json:"connects,omitempty"`
	ConnectBurst int     `json:"connect_burst,omitempty"`
	// Requests is how many requests per second the clients send, at most
	// RequestBurst at once (1 if not set).
	Requests     float64 `json:"requests,omitempty"`
	RequestBurst int     `json:"request_burst,omitempty"`
}

// Limit kinds, the "kind" attribute of gotd.fleet.limit.wait.
const (
	limitConnect = "connect"
	limitRequest = "request"
)

type limiter struct {
	connect *rate.Limiter // nil for no limit
	request *rate.Limiter
}

func newRateLimiter(perSecond float64, burst int) *rate.Limiter {
	if perSecond <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	return rate.NewLimiter(rate.Limit(perSecond), burst)
}

func newLimiter(l Limit) *limiter {
	return &limiter{
		connect: newRateLimiter(l.Connects, l.ConnectBurst),
		request: newRateLimiter(l.Requests, l.RequestBurst),
	}
}

// limits are the limiters of the groups of a Manager and of all of them.
type limits struct {
	of    func(group string) Limit
	total *limiter
	fleet *Fleet

	mux    sync.Mutex
	groups map[string]*limiter
}

func newLimits(total Limit, of func(group string) Limit, f *Fleet) *limits {
	return &limits{of: of, total: newLimiter(total), fleet: f, groups: map[string]*limiter{}}
}

// group returns the limiter of a group, nil for accounts without a group.
func (l *limits) group(name string) *limiter {
	if name == "" || l.of == nil {
		return nil
	}
	l.mux.Lock()
	defer l.mux.Unlock()
	g, ok := l.groups[name]
	if !ok {
		g = newLimiter(l.of(name))
		l.groups[name] = g
	}
	return g
}

// wait waits for the group's and then the total budget of a kind.
func (l *limits) wait(ctx context.Context, group, kind string) error {
	pick := func(lim *limiter) *rate.Limiter {
		if lim == nil {
			return nil
		}
		if kind == limitConnect {
			return lim.connect
		}
		return lim.request
	}
	var waited time.Duration
	for _, r := range []*rate.Limiter{pick(l.group(group)), pick(l.total)} {
		d, err := reserve(ctx, r)
		waited += d
		if err != nil {
			return err
		}
	}
	if waited > 0 {
		l.fleet.metrics.limitWait(ctx, group, kind, waited)
	}
	return nil
}

// reserve takes a token of r, waiting for it, and returns how long it
// waited.
func reserve(ctx context.Context, r *rate.Limiter) (time.Duration, error) {
	if r == nil {
		return 0, nil
	}
	res := r.Reserve()
	d := res.Delay()
	if d == 0 {
		return 0, nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		res.Cancel()
		return 0, context.DeadlineExceeded
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return d, nil
	case <-ctx.Done():
		res.Cancel()
		return 0, ctx.Err()
	}
}

// apply makes the client of opt wait for the budgets of its group: its
// connections through the resolver, its requests through a middleware
// added before the others, so that they do not count the wait.
func (l *limits) apply(opt *telegram.Options, group string) {
	if opt.Resolver == nil {
		opt.Resolver = dcs.DefaultResolver()
	}
	opt.Resolver = pacedResolver{next: opt.Resolver, wait: func(ctx context.Context) error {
		return l.wait(ctx, group, limitConnect)
	}}
	mw := telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			if err := l.wait(ctx, group, limitRequest); err != nil {
				return err
			}
			return next.Invoke(ctx, input, output)
		}
	})
	opt.Middlewares = append([]telegram.Middleware{mw}, opt.Middlewares...)
}

// pacedResolver waits before each connection.
type pacedResolver struct {
	next dcs.Resolver
	wait func(ctx context.Context) error
}

func (r pacedResolver) Primary(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	return r.next.Primary(ctx, dc, list)
}

func (r pacedResolver) MediaOnly(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	return r.next.MediaOnly(ctx, dc, list)
}

func (r pacedResolver) CDN(ctx context.Context, dc int, list dcs.List) (transport.Conn, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	return r.next.CDN(ctx, dc, list)
}
