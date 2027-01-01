package telegram

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"

	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/oteltg"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/session"
	"github.com/gotd/td/tdsync"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/internal/manager"
	"github.com/gotd/td/telegram/internal/version"
	"github.com/gotd/td/tg"
)

// UpdateHandler will be called on received updates from Telegram.
type UpdateHandler interface {
	Handle(ctx context.Context, u tg.UpdatesClass) error
}

// UpdateHandlerFunc type is an adapter to allow the use of
// ordinary function as update handler.
//
// UpdateHandlerFunc(f) is an UpdateHandler that calls f.
type UpdateHandlerFunc func(ctx context.Context, u tg.UpdatesClass) error

// Handle calls f(ctx, u)
func (f UpdateHandlerFunc) Handle(ctx context.Context, u tg.UpdatesClass) error {
	return f(ctx, u)
}

type clientStorage interface {
	Load(ctx context.Context) (*session.Data, error)
	Save(ctx context.Context, data *session.Data) error
}

type clientConn interface {
	Run(ctx context.Context) error
	Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error
	Ping(ctx context.Context) error
}

// Client represents a MTProto client to Telegram.
type Client struct {
	// Put migration in the header of the structure to ensure 64-bit alignment,
	// otherwise it will cause the atomic operation of connsCounter to panic.
	// DO NOT change the order of members arbitrarily.
	// Ref: https://pkg.go.dev/sync/atomic#pkg-note-BUG

	// Connection factory fields.
	connsCounter   atomic.Int64
	create         connConstructor        // immutable
	resolver       dcs.Resolver           // immutable
	onDead         func(error)            // immutable
	newConnBackoff func() backoff.BackOff // immutable
	defaultMode    manager.ConnMode       // immutable
	// onConnectionState is called on primary connection state change.
	onConnectionState func(ConnectionState) // immutable
	// connDC is the DC of conn, set by createPrimaryConn. Guarded by connMux.
	connDC int
	// onConnectionStateEvent is onConnectionState with the DC ID.
	onConnectionStateEvent func(ConnectionStateEvent) // immutable
	// onConnDead is onDead with the DC ID and connection kind.
	onConnDead func(ConnDeadEvent) // immutable

	// Migration state.
	migrationTimeout time.Duration // immutable
	filePoolSize     int64         // immutable
	fileConnRequests int           // immutable
	uploadPoolSize   int64         // immutable
	fileRegularOnly  bool          // immutable
	// requestTimeout returns response deadline of request, may be nil.
	requestTimeout func(input bin.Encoder) time.Duration // immutable
	// restartSem serializes restarts on request timeout, a 1-slot semaphore
	// that waiters can leave when their context is done.
	restartSem chan struct{}
	migration  chan struct{}

	// tg provides RPC calls via Client. Uses invoker below.
	tg *tg.Client // immutable
	// invoker implements tg.Invoker on top of Client and mw.
	invoker tg.Invoker // immutable
	// mw is list of middlewares used in invoker, can be blank.
	mw []Middleware // immutable

	// Telegram device information.
	device DeviceConfig // immutable

	// Schema layer requested via invokeWithLayer.
	layer int // immutable

	// MTProto options.
	opts mtproto.Options // immutable
	// serverTime is the server time offset shared by all connections.
	serverTime *mtproto.ServerTime // immutable
	// serverTimeSet reports whether Options.ServerTimeOffset was set, so the
	// persisted offset doesn't override it.
	serverTimeSet bool // immutable

	// DCList state.
	// Domain list (for websocket)
	domains map[int]string // immutable
	// Denotes to use Test DCs.
	testDC bool // immutable

	// Connection state. Guarded by connMux.
	session *pool.SyncSession
	cfg     *manager.AtomicConfig
	conn    clientConn
	// connChanged is closed and re-created on every primary connection
	// replacement, letting invokeConn wait for reconnect and retry.
	connChanged chan struct{}
	connBackoff atomic.Pointer[backoff.BackOff]
	connMux     sync.Mutex

	// Restart signal channel.
	restart chan struct{} // immutable

	// auth tracks authorization for OnAuthLost.
	auth       authState
	onAuthLost func(ctx context.Context, err error) error // immutable
	// authLost receives error to stop Run on lost authorization.
	authLost chan error

	// onFrozen is called when a frozen error is confirmed by app config.
	onFrozen func(ctx context.Context, state FreezeState) // immutable
	// frozenLogged is the freeze state last logged at Warn.
	frozenLogged atomic.Pointer[FreezeState]
	// freezeChecked is when the freeze state was last checked after a
	// frozen error, guarded by freezeMux.
	freezeChecked time.Time
	freezeMux     sync.Mutex

	// Connections to non-primary DC.
	// subConns are pools for *_MIGRATE redirects (invokeSub).
	subConns *dcPoolCache
	// filePools are pools returned by FileDC.
	filePools *dcPoolCache
	// retired are pools replaced by others, closed after a grace period.
	retired retiredPools
	// uploadPools are pools of Client.Uploader, to the regular addresses.
	uploadPools *dcPoolCache
	// fileInvokers are FileDC invokers wrapped with middlewares.
	fileInvokers    map[int]tg.Invoker
	fileInvokersMux sync.Mutex
	// Shared CDN pools and handle references.
	cdnPools cdnPoolManager
	// sessions stores regular non-primary DC sessions.
	sessions map[int]*pool.SyncSession
	// cdnSessions stores session state for CDN pools separately from regular DCs.
	cdnSessions map[int]*pool.SyncSession
	// droppedKeys holds the ids of auth keys dropped per DC after
	// ErrPFSDropKeysRequired, so that a connection still running on a dropped
	// key can't store it back (see storeDCSess). Guarded by sessionsMux.
	droppedKeys map[int][8]byte
	// dcAuthorized holds, per non-home DC, the id of the auth key the
	// authorization was transferred to, so that pools using it skip the
	// transfer and the key is persisted. Guarded by sessionsMux.
	dcAuthorized map[int][8]byte
	// dcAuthPending holds DCs whose authorization was transferred before the
	// session (key) of the new connection was reported; the mark is set when
	// it is. Guarded by sessionsMux.
	dcAuthPending map[int]bool
	// sessionStates are server session slots per DC, reused across
	// reconnects. Guarded by sessionsMux.
	sessionStates map[int][]*mtproto.SessionState
	sessionsMux   sync.Mutex
	// primarySessions counts new server sessions of the primary connection.
	primarySessions atomic.Int64
	// saveMux serializes load-modify-save of the stored session.
	saveMux sync.Mutex
	// selfID and selfBot are the authorized user, if known (selfID != 0).
	selfID  atomic.Int64
	selfBot atomic.Bool
	// CDN public keys loaded from help.getCdnConfig and cached per CDN DC.
	cdnKeys     []PublicKey
	cdnKeysByDC map[int][]PublicKey
	cdnKeysSet  bool
	// cdnKeysGen increments on cache invalidation to avoid storing stale
	// singleflight result after fingerprint miss.
	cdnKeysGen  uint64
	cdnKeysMux  sync.Mutex
	cdnKeysLoad singleflight.Group

	// Wrappers for external world, like logs or PRNG.
	rand  io.Reader   // immutable
	log   log.Helper  // immutable
	clock clock.Clock // immutable

	// life is the state of Start, Close, Done and Wait.
	life lifecycle

	// Client context. Will be canceled by Run on exit.
	ctx    context.Context
	cancel context.CancelFunc

	// Client config.
	appID   int    // immutable
	appHash string // immutable
	// allowCDN is the explicit downloader policy copied from Options.AllowCDN.
	allowCDN bool // immutable
	// downloadSchedulers are per-DC download schedulers, nil if
	// Options.DownloadScheduler is not set.
	downloadSchedulers *downloadSchedulers // immutable
	// downloader is the instrumented base of Client.Downloader, nil if the
	// client is not created by NewClient.
	downloader *downloader.Downloader // immutable
	// Session storage.
	storage clientStorage // immutable, nillable

	// Ready signal channel, sends signal when client connection is ready.
	// Resets on reconnect.
	ready *tdsync.ResetReady // immutable

	// Telegram updates handler.
	updateHandler UpdateHandler // immutable
	// handlers are running updateHandler calls, they may outlive a connection.
	handlers handlerGroup
	// Denotes that no update mode is enabled.
	noUpdatesMode bool // immutable

	// Tracing.
	tracer trace.Tracer
	// metrics are OpenTelemetry instruments, see meters.
	metrics *clientMetrics // immutable

	// onTransfer is called in transfer.
	onTransfer AuthTransferHandler

	// onSelfError is called on error calling Self().
	onSelfError func(ctx context.Context, err error) error

	// onSelfSuccess is called on success calling Self().
	onSelfSuccess func(self *tg.User)
}

// NewClient creates new unstarted client.
func NewClient(appID int, appHash string, opt Options) *Client {
	opt.setDefaults()

	mode := manager.ConnModeUpdates
	if opt.NoUpdates {
		mode = manager.ConnModeData
	}
	client := &Client{
		rand:               opt.Random,
		log:                log.For(opt.Logger),
		appID:              appID,
		appHash:            appHash,
		allowCDN:           opt.AllowCDN,
		downloadSchedulers: newDownloadSchedulers(opt.DownloadScheduler, opt.MeterProvider),
		updateHandler:      opt.UpdateHandler,
		session: pool.NewSyncSession(pool.Session{
			DC: opt.DC,
		}),
		domains: opt.DCList.Domains,
		testDC:  opt.DCList.Test,
		cfg: manager.NewAtomicConfig(tg.Config{
			DCOptions: opt.DCList.Options,
		}),
		create:                 defaultConstructor(),
		resolver:               opt.Resolver,
		defaultMode:            mode,
		newConnBackoff:         opt.ReconnectionBackoff,
		onDead:                 opt.OnDead,
		onConnectionState:      opt.OnConnectionState,
		onConnectionStateEvent: opt.OnConnectionStateEvent,
		onConnDead:             opt.OnConnDead,
		clock:                  opt.Clock,
		device:                 opt.Device,
		layer:                  opt.Layer,
		migrationTimeout:       opt.MigrationTimeout,
		filePoolSize:           opt.FilePoolSize,
		fileConnRequests:       opt.FileConnRequests,
		uploadPoolSize:         opt.UploadPoolSize,
		fileRegularOnly:        opt.FileDCRegularOnly,
		requestTimeout:         opt.RequestTimeout,
		noUpdatesMode:          opt.NoUpdates,
		mw:                     opt.Middlewares,
		onTransfer:             opt.OnTransfer,
		onSelfError:            opt.OnSelfError,
		onSelfSuccess:          opt.OnSelfSuccess,
		onAuthLost:             opt.OnAuthLost,
		onFrozen:               opt.OnFrozen,
	}
	if opt.TracerProvider != nil {
		client.tracer = opt.TracerProvider.Tracer(oteltg.Name)
	}
	m, err := newClientMetrics(opt.MeterProvider)
	if err != nil {
		client.log.Warn(context.Background(), "Create metrics, metrics are disabled", log.Error(err))
		m = noopClientMetrics()
	}
	client.metrics = m
	client.downloader = newClientDownloader(client.allowCDN, opt.MeterProvider, opt.Logger)
	client.init()

	// Including version into client logger to help with debugging.
	if v := version.GetVersion(); v != "" {
		client.log = client.log.With(log.String("v", v))
	}

	if opt.SessionStorage != nil {
		client.storage = &session.Loader{
			Storage: opt.SessionStorage,
		}
	}

	client.serverTime = mtproto.NewServerTime(opt.Clock, opt.ServerTimeOffset)
	client.serverTimeSet = opt.ServerTimeOffset != 0
	if opt.MessageID == nil {
		opt.MessageID = proto.NewMessageIDGen(client.serverTime.Now)
	}
	client.opts = mtproto.Options{
		PublicKeys:        opt.PublicKeys,
		Random:            opt.Random,
		Logger:            opt.Logger,
		AckBatchSize:      opt.AckBatchSize,
		AckInterval:       opt.AckInterval,
		RetryInterval:     opt.RetryInterval,
		MaxRetries:        opt.MaxRetries,
		CompressThreshold: opt.CompressThreshold,
		MessageID:         opt.MessageID,
		ExchangeTimeout:   opt.ExchangeTimeout,
		DialTimeout:       opt.DialTimeout,
		PingInterval:      opt.PingInterval,
		PingTimeout:       opt.PingTimeout,
		// Forward PFS toggles into low-level mtproto connection.
		EnablePFS:  opt.EnablePFS,
		TempKeyTTL: opt.TempKeyTTL,
		Clock:      opt.Clock,
		ServerTime: client.serverTime,

		Types: getTypesMapping(),

		Tracer:     client.tracer,
		WireTracer: opt.WireTracer,
	}
	client.conn = client.createPrimaryConn(nil)

	return client
}

// replaceConn replaces primary connection and notifies invokers waiting for
// reconnection (see invokeConn).
//
// Caller must hold connMux.
func (c *Client) replaceConn(conn clientConn) {
	c.conn = conn
	close(c.connChanged)
	c.connChanged = make(chan struct{})
}

// init sets fields which needs explicit initialization, like maps or channels.
func (c *Client) init() {
	if c.domains == nil {
		c.domains = map[int]string{}
	}
	if c.cfg == nil {
		c.cfg = manager.NewAtomicConfig(tg.Config{})
	}
	c.ready = tdsync.NewResetReady()
	c.connChanged = make(chan struct{})
	c.restart = make(chan struct{})
	c.authLost = make(chan error, 1)
	c.restartSem = make(chan struct{}, 1)
	c.migration = make(chan struct{}, 1)
	c.sessions = map[int]*pool.SyncSession{}
	c.cdnSessions = map[int]*pool.SyncSession{}
	c.droppedKeys = map[int][8]byte{}
	c.dcAuthorized = map[int][8]byte{}
	c.dcAuthPending = map[int]bool{}
	c.sessionStates = map[int][]*mtproto.SessionState{}
	c.subConns = newDCPoolCache(1, poolKindMigrate)
	if c.filePoolSize <= 0 {
		c.filePoolSize = defaultFilePoolSize
	}
	if c.fileConnRequests <= 0 {
		c.fileConnRequests = defaultFileConnRequests
	}
	c.filePools = newDCPoolCache(c.filePoolSize, poolKindFile)
	c.filePools.perConn = c.fileConnRequests
	c.filePools.media = !c.fileRegularOnly
	if c.uploadPoolSize <= 0 {
		c.uploadPoolSize = defaultUploadPoolSize
	}
	c.uploadPools = newDCPoolCache(c.uploadPoolSize, poolKindUpload)
	c.uploadPools.media = !c.fileRegularOnly
	c.fileInvokers = map[int]tg.Invoker{}
	c.cdnPools = newCDNPoolManager()
	// CDN key cache is cold-started and filled lazily on first CDN pool create.
	c.cdnKeys = nil
	c.cdnKeysByDC = nil
	c.cdnKeysSet = false
	c.cdnKeysGen = 0
	c.cdnKeysLoad = singleflight.Group{}
	c.invoker = measuredInvoker{
		client: c,
		next:   chainMiddlewares(InvokeFunc(c.invokeDirect), c.mw...),
	}
	c.tg = tg.NewClient(c.invoker)
}

// ServerTimeOffset returns the server time minus local time observed by the
// client, to be passed as Options.ServerTimeOffset on the next start. It is
// zero until the first connection to the server.
func (c *Client) ServerTimeOffset() time.Duration {
	return c.serverTime.Offset()
}
