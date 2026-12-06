package telegram

import (
	"context"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/internal/manager"
)

// subConnCall is an in-flight creation of a pool to some DC.
type subConnCall struct {
	done chan struct{}
	conn CloseInvoker
	err  error
}

// dcPoolCache caches data pools per DC.
type dcPoolCache struct {
	mux     sync.Mutex
	conns   map[int]CloseInvoker
	pending map[int]*subConnCall
	// max is the pool size.
	max int64
	// perConn is the most requests in flight on one connection; 1 if zero.
	perConn int
	// kind is the pool kind for metrics and logs.
	kind string
	// media connects pools to the media-only addresses of a DC where the
	// config lists some, else to the regular ones.
	media bool
	// fallback holds DCs whose media-only addresses failed, with the time
	// they may be tried again; meanwhile their pools use the regular ones.
	fallback map[int]time.Time
	// upgrading holds DCs whose fallback pool is being replaced by one to
	// the media-only addresses.
	upgrading map[int]bool
}

const (
	// mediaOnlyRetry is how long a DC whose media-only addresses failed
	// uses the regular ones before media-only are tried again.
	mediaOnlyRetry = 5 * time.Minute
	// retiredPoolGrace is how long a replaced pool is kept open for the
	// requests in flight on it.
	retiredPoolGrace = time.Minute
)

func newDCPoolCache(max int64, kind string) *dcPoolCache {
	return &dcPoolCache{
		conns:     map[int]CloseInvoker{},
		pending:   map[int]*subConnCall{},
		max:       max,
		kind:      kind,
		fallback:  map[int]time.Time{},
		upgrading: map[int]bool{},
	}
}

// len returns the number of cached pools.
func (p *dcPoolCache) len() int {
	p.mux.Lock()
	defer p.mux.Unlock()
	return len(p.conns)
}

// drain removes and returns all cached pools.
func (p *dcPoolCache) drain() []CloseInvoker {
	p.mux.Lock()
	defer p.mux.Unlock()
	conns := make([]CloseInvoker, 0, len(p.conns))
	for _, conn := range p.conns {
		conns = append(conns, conn)
	}
	p.conns = map[int]CloseInvoker{}
	return conns
}

// evict removes conn from cache if it is still the cached pool of dc and
// closes it.
func (p *dcPoolCache) evict(dc int, conn CloseInvoker) {
	p.mux.Lock()
	cur, ok := p.conns[dc]
	if !ok || cur != conn {
		p.mux.Unlock()
		return
	}
	delete(p.conns, dc)
	p.mux.Unlock()
	_ = conn.Close()
}

// errClientNotRunning is returned when DC pool is requested before Run.
var errClientNotRunning = errors.New("client is not running")

func (c *Client) invokeSub(ctx context.Context, dc int, input bin.Encoder, output bin.Decoder) error {
	return c.invokeCachedDC(ctx, c.subConns, dc, input, output)
}

// invokeCachedDC invokes request on cached data pool of dc.
//
// If the request fails as unauthorized, the pool may be cached with a failed
// authorization transfer, e.g. created before sign in completed: it is
// dropped and the request is retried once on a new pool, which transfers
// authorization again.
func (c *Client) invokeCachedDC(
	ctx context.Context,
	cache *dcPoolCache,
	dc int,
	input bin.Encoder,
	output bin.Decoder,
) error {
	for attempt := 0; ; attempt++ {
		conn, err := c.cachedDC(ctx, cache, dc)
		if err != nil {
			return errors.Wrapf(err, "create connection to DC %d", dc)
		}
		err = conn.Invoke(ctx, input, output)
		if attempt == 0 && auth.IsUnauthorized(err) {
			c.log.Warn(ctx, "Unauthorized on cached pool, recreating it",
				log.Int("dc_id", dc),
				log.String("kind", cache.kind),
				log.Error(err),
			)
			c.meters().poolEvicted.Add(ctx, 1, dcAttrs(dc,
				attribute.String("kind", cache.kind),
				attribute.String("reason", "unauthorized"),
			))
			cache.evict(dc, conn)
			// The key of this DC is not authorized (any more): the next pool
			// must transfer the authorization.
			c.setDCAuthorized(ctx, dc, false)
			continue
		}
		return err
	}
}

// cachedDC returns cached data pool to given DC or creates new one.
//
// Creation (dial, key exchange and authorization transfer) is done once per DC
// without holding cache lock, so other DCs and calls to already created pools
// are not blocked. Creation is bounded by migration timeout and is not
// canceled when the caller that started it gives up. Failed creation is not
// cached.
func (c *Client) cachedDC(ctx context.Context, cache *dcPoolCache, dc int) (CloseInvoker, error) {
	if c.ctx == nil {
		// Pools are bound to client context, which is set by Run.
		return nil, errClientNotRunning
	}
	cache.mux.Lock()
	if conn, ok := cache.conns[dc]; ok {
		if retry, ok := cache.fallback[dc]; ok && !c.now().Before(retry) && !cache.upgrading[dc] {
			cache.upgrading[dc] = true
			go c.upgradeCachedDC(ctx, cache, dc, conn)
		}
		cache.mux.Unlock()
		return conn, nil
	}
	call, ok := cache.pending[dc]
	if !ok {
		call = &subConnCall{done: make(chan struct{})}
		cache.pending[dc] = call
		go c.createCachedDC(ctx, cache, dc, call)
	}
	cache.mux.Unlock()

	select {
	case <-call.done:
		return call.conn, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// dialCachedDC creates a pool of cache to dc, to its media-only addresses if
// media is set, else to the regular ones.
func (c *Client) dialCachedDC(ctx context.Context, cache *dcPoolCache, dc int, media bool) (CloseInvoker, error) {
	// Keep caller values (tracing, logging), but not its cancellation:
	// creation is shared by all callers waiting for this DC.
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	if c.migrationTimeout > 0 {
		var cancelTimeout context.CancelFunc
		cctx, cancelTimeout = context.WithTimeout(cctx, c.migrationTimeout)
		defer cancelTimeout()
	}
	dialer := c.primaryDC(dc)
	if media {
		dialer = c.mediaOnlyDC(dc)
	}
	conn, err := c.dc(cctx, dc, cache.max, dialer, manager.ConnModeData, cache.perConn)
	if err != nil {
		// Not a typed nil in the interface.
		return nil, err
	}
	return conn, nil
}

// upgradeCachedDC replaces old, the pool of dc to the regular addresses
// after its media-only ones failed, by a pool to the media-only addresses,
// or puts the next attempt off by mediaOnlyRetry. The old pool is closed
// after retiredPoolGrace, for the requests in flight on it.
func (c *Client) upgradeCachedDC(ctx context.Context, cache *dcPoolCache, dc int, old CloseInvoker) {
	conn, err := c.dialCachedDC(ctx, cache, dc, true)
	cache.mux.Lock()
	delete(cache.upgrading, dc)
	replaced := err == nil && c.ctx.Err() == nil && cache.conns[dc] == old
	switch {
	case replaced:
		cache.conns[dc] = conn
		delete(cache.fallback, dc)
	case err != nil:
		cache.fallback[dc] = c.now().Add(mediaOnlyRetry)
	}
	cache.mux.Unlock()

	result := "ok"
	switch {
	case err != nil:
		result = "error"
	case !replaced:
		result = "canceled"
	}
	c.meters().poolCreated.Add(ctx, 1, dcAttrs(dc,
		attribute.String("kind", cache.kind),
		attribute.String("result", result),
		attribute.Bool("media_only", true),
	))
	switch {
	case err != nil:
		if c.ctx.Err() == nil {
			c.log.Warn(ctx, "Media-only addresses still fail, keeping regular ones",
				log.Int("dc_id", dc),
				log.String("kind", cache.kind),
				log.Duration("retry_in", mediaOnlyRetry),
				log.Error(err),
			)
		}
	case !replaced:
		// The pool was evicted or the client is closing meanwhile.
		_ = conn.Close()
	default:
		c.log.Info(ctx, "Back to media-only addresses",
			log.Int("dc_id", dc),
			log.String("kind", cache.kind),
		)
		c.retirePool(old)
	}
}

// retirePool closes conn after retiredPoolGrace, or with the other pools
// when Run returns.
func (c *Client) retirePool(conn CloseInvoker) {
	if !c.retired.add(c.ctx, conn, retiredPoolGrace) {
		// The client stopped meanwhile.
		_ = conn.Close()
	}
}

// retiredPools are pools replaced by others, kept open for the requests in
// flight on them.
type retiredPools struct {
	mux   sync.Mutex
	conns map[CloseInvoker]*time.Timer
}

// add closes conn after grace, unless drain takes it first. It returns false
// if ctx, the context of the client, is done: the caller closes conn.
func (r *retiredPools) add(ctx context.Context, conn CloseInvoker, grace time.Duration) bool {
	r.mux.Lock()
	defer r.mux.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if r.conns == nil {
		r.conns = map[CloseInvoker]*time.Timer{}
	}
	r.conns[conn] = time.AfterFunc(grace, func() {
		r.mux.Lock()
		_, ok := r.conns[conn]
		delete(r.conns, conn)
		r.mux.Unlock()
		if ok {
			_ = conn.Close()
		}
	})
	return true
}

// drain returns the pools not closed yet, for the caller to close.
func (r *retiredPools) drain() []CloseInvoker {
	r.mux.Lock()
	defer r.mux.Unlock()
	out := make([]CloseInvoker, 0, len(r.conns))
	for conn, timer := range r.conns {
		timer.Stop()
		out = append(out, conn)
	}
	r.conns = nil
	return out
}

func (c *Client) createCachedDC(ctx context.Context, cache *dcPoolCache, dc int, call *subConnCall) {
	clientCtx := c.ctx
	start := c.now()
	cache.mux.Lock()
	retry, inFallback := cache.fallback[dc]
	cache.mux.Unlock()
	// Within mediaOnlyRetry of a failure, don't wait for media-only again.
	media := cache.media && c.hasMediaOnly(dc) && (!inFallback || !start.Before(retry))
	conn, err := c.dialCachedDC(ctx, cache, dc, media)
	if err != nil && media && clientCtx.Err() == nil {
		c.log.Warn(ctx, "Media-only pool creation failed, using regular addresses",
			log.Int("dc_id", dc),
			log.String("kind", cache.kind),
			log.Duration("retry_in", mediaOnlyRetry),
			log.Error(err),
		)
		cache.mux.Lock()
		cache.fallback[dc] = c.now().Add(mediaOnlyRetry)
		cache.mux.Unlock()
		media = false
		conn, err = c.dialCachedDC(ctx, cache, dc, false)
	}
	if err == nil && media {
		cache.mux.Lock()
		delete(cache.fallback, dc)
		cache.mux.Unlock()
	}
	if err != nil && clientCtx.Err() != nil {
		err = errors.Wrap(clientCtx.Err(), "client closed")
	}

	cache.mux.Lock()
	delete(cache.pending, dc)
	if err == nil {
		if clientCtx.Err() != nil {
			// Client is closing (or closed) and has already drained the cache.
			err = errors.Wrap(clientCtx.Err(), "client closed")
		} else {
			cache.conns[dc] = conn
		}
	}
	call.conn, call.err = conn, err
	if err != nil {
		call.conn = nil
	}
	cache.mux.Unlock()
	// Waiters are released only after the result is recorded and logged, so
	// they observe it, and nothing of this call outlives them.
	defer close(call.done)

	// Creation is detached from the caller's context: only client shutdown
	// cancels it, which is not a failure of the DC.
	canceled := err != nil && clientCtx.Err() != nil
	result := "ok"
	switch {
	case canceled:
		result = "canceled"
	case err != nil:
		result = "error"
	}
	elapsed := c.now().Sub(start)
	m := c.meters()
	m.poolCreated.Add(ctx, 1, dcAttrs(dc,
		attribute.String("kind", cache.kind),
		attribute.String("result", result),
		attribute.Bool("media_only", media),
	))
	m.poolDuration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
		attribute.String("kind", cache.kind),
		attribute.String("result", result),
	))

	if err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		logFailure := c.log.Warn
		if canceled {
			logFailure = c.log.Debug
		}
		logFailure(ctx, "Pool creation failed",
			log.Int("dc_id", dc),
			log.String("kind", cache.kind),
			log.Int64("max", cache.max),
			log.Duration("duration", elapsed),
			log.Error(err),
		)
		return
	}
	c.log.Debug(ctx, "Pool created",
		log.Int("dc_id", dc),
		log.String("kind", cache.kind),
		log.Int64("max", cache.max),
		log.Bool("media_only", media),
		log.Duration("duration", elapsed),
	)
}
