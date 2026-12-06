package telegram

import (
	"context"
	"sync/atomic"

	"github.com/go-faster/errors"

	"github.com/gotd/log"

	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/internal/manager"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/transport"
)

// CloseInvoker is a closeable tg.Invoker.
type CloseInvoker interface {
	tg.Invoker
	Close() error
}

func (c *Client) createPool(dc int, max int64, perConn int, creator func() pool.Conn) (*pool.DC, error) {
	select {
	case <-c.ctx.Done():
		return nil, errors.Wrap(c.ctx.Err(), "client already closed")
	default:
	}

	p := pool.NewDC(c.ctx, dc, creator, pool.DCOptions{
		Logger:             c.log.Named("pool").With(log.Int("dc_id", dc)).Logger(),
		MaxOpenConnections: max,
		MaxConnRequests:    perConn,
	})

	return p, nil
}

// Pool creates new multi-connection invoker to current DC.
func (c *Client) Pool(max int64) (CloseInvoker, error) {
	if max < 0 {
		return nil, errors.Errorf("invalid max value %d", max)
	}

	return c.primaryPool(c.session.Load().DC, max, nil)
}

// primaryPool creates data pool that shares primary session (auth key) of
// the client, so no authorization transfer is needed.
//
// If dialer is nil, primary DC dialer is used.
func (c *Client) primaryPool(dc int, max int64, dialer mtproto.Dialer) (*pool.DC, error) {
	return c.createPool(dc, max, 1, func() pool.Conn {
		return c.primaryConn(dialer)
	})
}

// primaryConn creates data connection on primary session.
//
// If dialer is nil, primary DC dialer is used.
func (c *Client) primaryConn(dialer mtproto.Dialer) pool.Conn {
	id := c.connsCounter.Add(1)
	conn, _ := c.createConnWith(id, manager.ConnModeData, dialer, nil, func(dc int, err error) {
		// Primary pool connections share persisted primary session state.
		c.handlePrimaryConnDead(err)
		c.notifyConnDead(ConnDeadEvent{DC: dc, Kind: ConnKindData, Err: err})
	})
	return conn
}

func (c *Client) dc(
	ctx context.Context,
	dcID int,
	max int64,
	dialer mtproto.Dialer,
	mode manager.ConnMode,
	perConn int,
) (*pool.DC, error) {
	if max < 0 {
		return nil, errors.Errorf("invalid max value %d", max)
	}

	// isHome reports whether dcID is the DC of the primary session.
	//
	// The home DC accepts the primary auth key, and Telegram rejects
	// authorization transfer to it with DC_ID_INVALID. The home DC may change
	// during the pool lifetime (migration), so it is checked for each new
	// connection, not only once.
	isHome := func() bool {
		return mode != manager.ConnModeCDN && c.session.Load().DC == dcID
	}
	home := isHome()
	if home {
		c.log.Debug(ctx, "Creating pool on primary session",
			log.Int("dc_id", dcID),
			log.Int64("max", max),
		)
	} else {
		dcList := dcs.FindDCs(c.cfg.Load().DCOptions, dcID, false)
		if len(dcList) < 1 {
			return nil, errors.Errorf("unknown DC %d", dcID)
		}
		c.log.Debug(ctx, "Creating pool",
			log.Int("dc_id", dcID),
			log.Int64("max", max),
			log.Int("candidates", len(dcList)),
		)
	}

	opts := c.opts
	if mode == manager.ConnModeCDN {
		// CDN datacenters reject auth.bindTempAuthKey with CDN_METHOD_INVALID:
		// a CDN connection must authenticate with a permanent key only, without
		// PFS. The official clients do the same, forcing perm-key-only on CDN
		// DCs regardless of the global PFS setting. opts is a local copy of
		// c.opts, so this disables PFS for the CDN pool only and leaves it
		// intact for the primary and data connections.
		opts.EnablePFS = false

		// TDesktop-compatible gate: CDN connection is allowed only when keyset
		// for requested CDN DC is present (or can be fetched).
		cdnKeys, set := c.cachedCDNKeysForDC(dcID)
		if !set || len(cdnKeys) == 0 {
			fetched, err := c.fetchCDNKeysForDC(ctx, dcID)
			if err != nil {
				return nil, errors.Wrapf(err, "fetch CDN public keys for DC %d", dcID)
			}
			cdnKeys = fetched
		}
		if len(cdnKeys) == 0 {
			return nil, errors.Errorf("no CDN public keys available for CDN DC %d", dcID)
		}
		// Keep CDN keys first and extend with bundled keys for fingerprint
		// compatibility fallback, matching TDesktop key lookup behavior.
		opts.PublicKeys = mergePublicKeys(cdnKeys, opts.PublicKeys)
	}
	// suppressSetup temporarily disables per-connection transfer hook while
	// explicit first transfer below is running, avoiding duplicate import.
	var suppressSetup atomic.Bool
	p, err := c.createPool(dcID, max, perConn, func() pool.Conn {
		if isHome() {
			return c.primaryConn(dialer)
		}
		id := c.connsCounter.Add(1)

		c.sessionsMux.Lock()
		sessions := c.sessions
		if mode == manager.ConnModeCDN {
			// Keep CDN auth key lifecycle separated from regular DC sessions.
			sessions = c.cdnSessions
		}
		session, ok := sessions[dcID]
		if !ok {
			session = pool.NewSyncSession(pool.Session{DC: dcID})
			sessions[dcID] = session
		}
		c.sessionsMux.Unlock()

		options, data := session.Options(opts)
		if mode != manager.ConnModeCDN {
			options.SessionState = c.acquireSessionState(dcID)
		}
		setup := manager.SetupCallback(nil)
		handler := c.asHandler()
		if mode != manager.ConnModeCDN &&
			data.AuthKey.Zero() &&
			c.session.Load().DC != dcID &&
			!suppressSetup.Load() {
			// Non-main DC key must be authorized via auth.export/import after
			// local key generation.
			setup = c.dcTransferSetup(dcID)
		}
		if mode == manager.ConnModeCDN {
			// CDN pools do not process updates and use dedicated session store.
			handler = c.asCDNHandler()
		}
		options.Logger = c.log.Named("conn").With(
			log.Int64("conn_id", id),
			log.Int("dc_id", dcID),
		).Logger()
		return c.create(
			dialer, mode, c.appID,
			options, manager.ConnOptions{
				DC:      dcID,
				Test:    c.testDC,
				Layer:   c.layer,
				Device:  c.device,
				Handler: handler,
				Setup:   setup,
				OnDead: func(err error) {
					if mode == manager.ConnModeCDN {
						// CDN dead handler also manages CDN key invalidation.
						c.handleCDNConnDead(dcID, err)
						return
					}
					c.handleDCConnDead(dcID, err)
				},
			},
		)
	})
	if err != nil {
		return nil, errors.Wrap(err, "create pool")
	}

	if mode == manager.ConnModeCDN || home {
		// No auth transfer for CDN mode: CDN API uses file tokens and does not
		// require auth.export/import bootstrap. Home DC connections use the
		// primary session, which is already authorized.
		return p, nil
	}

	if c.dcKeyAuthorized(dcID) {
		// The stored key of this DC (e.g. restored from the session) already
		// has the authorization: no export/import, like TDLib's DcAuthManager.
		// If it turns out to be unauthorized, cached pools are evicted on 401
		// and the mark is cleared, so the next pool transfers again.
		c.log.Debug(ctx, "DC key is authorized, skipping transfer", log.Int("dc_id", dcID))
		return p, nil
	}

	// First transfer is done explicitly to preserve old behavior: return
	// transfer errors from DC pool creation. Setup callback remains enabled for
	// future reconnections when keys are re-generated inside the pool.
	suppressSetup.Store(true)
	_, err = c.transfer(ctx, tg.NewClient(p), dcID)
	suppressSetup.Store(false)
	if err != nil {
		// Ignore case then we are not authorized.
		if auth.IsUnauthorized(err) {
			return p, nil
		}

		// Kill pool if we got error.
		_ = p.Close()
		return nil, errors.Wrap(err, "transfer")
	}
	c.setDCAuthorized(ctx, dcID, true)

	return p, nil
}

// DC creates new multi-connection invoker to given DC.
func (c *Client) DC(ctx context.Context, dc int, max int64) (CloseInvoker, error) {
	return c.dc(ctx, dc, max, c.primaryDC(dc), manager.ConnModeData, 1)
}

// ErrNoMediaOnly is returned by Client.MediaOnly for a DC without media-only
// addresses in the config of the client.
var ErrNoMediaOnly = errors.New("no media-only addresses")

// MediaOnly creates new multi-connection invoker to given DC ID.
// It connects to the media-only addresses of the DC, which serve files
// (upload.getFile) without the speed limit of the regular ones; Client.FileDC
// uses them by default.
//
// Not every DC has media-only addresses, and the list depends on the account:
// if the config of the client has none for dc, an error wrapping
// ErrNoMediaOnly is returned.
func (c *Client) MediaOnly(ctx context.Context, dc int, max int64) (CloseInvoker, error) {
	if max < 0 {
		return nil, errors.Errorf("invalid max value %d", max)
	}
	if !c.hasMediaOnly(dc) {
		return nil, errors.Wrapf(ErrNoMediaOnly, "DC %d", dc)
	}
	return c.dc(ctx, dc, max, c.mediaOnlyDC(dc), manager.ConnModeData, 1)
}

// hasMediaOnly reports whether the config of the client lists a media-only
// address of dc.
func (c *Client) hasMediaOnly(dc int) bool {
	if c.cfg == nil {
		return false
	}
	for _, o := range c.cfg.Load().DCOptions {
		if o.ID == dc && o.MediaOnly && !o.CDN {
			return true
		}
	}
	return false
}

// mediaOnlyDC returns the dialer to the media-only addresses of dc.
func (c *Client) mediaOnlyDC(dc int) mtproto.Dialer {
	return func(ctx context.Context) (transport.Conn, error) {
		return c.resolver.MediaOnly(ctx, dc, c.dcList())
	}
}

// CDN creates new multi-connection invoker to given CDN DC ID.
// It connects to CDN DCs.
func (c *Client) CDN(ctx context.Context, dc int, max int64) (CloseInvoker, error) {
	if max < 0 {
		return nil, errors.Errorf("invalid max value %d", max)
	}
	need := normalizeCDNPoolMax(max)

	if cached, ok := c.cdnPools.acquire(dc, need); ok {
		// Reuse existing pool to avoid extra TCP/MTProto handshakes.
		return cached, nil
	}

	// Keep shared CDN pools per DC with max-aware reuse.
	created, err := c.dc(ctx, dc, need, func(ctx context.Context) (transport.Conn, error) {
		return c.resolver.CDN(ctx, dc, c.dcList())
	}, manager.ConnModeCDN, 1)
	if err != nil {
		return nil, err
	}

	handle, reused := c.cdnPools.publishOrAcquire(dc, need, created)
	if reused {
		// Lost race: another goroutine already published suitable pool.
		_ = created.Close()
		return handle, nil
	}
	return handle, nil
}
