package mtproto

import (
	"io"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/gotd/log"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tmap"
)

// Options of Conn.
type Options struct {
	// DC is datacenter ID for key exchange.
	// Defaults to 2.
	DC int

	// PublicKeys of telegram.
	//
	// If not provided, embedded public keys will be used.
	PublicKeys []exchange.PublicKey

	// Random is random source. Defaults to crypto.
	Random io.Reader
	// Logger is the structured logger. No logs by default.
	Logger log.Logger
	// Handler will be called on received message.
	Handler Handler

	// AckBatchSize is maximum ack-s to buffer.
	AckBatchSize int
	// AckInterval is maximum time to buffer ack.
	AckInterval time.Duration

	// RetryInterval is duration between retries.
	RetryInterval time.Duration
	// MaxRetries is max retry count until rpc request failure.
	MaxRetries int

	// DialTimeout is timeout of creating connection.
	DialTimeout time.Duration
	// ExchangeTimeout is timeout of every key exchange request.
	ExchangeTimeout time.Duration
	// SaltFetchInterval is the duration between get_future_salts requests.
	//
	// Zero (default) never sends get_future_salts, like Telegram Desktop:
	// the server salt is taken from new_session_created and bad_server_salt
	// (a request with an expired salt is re-sent with the new one). A
	// positive value fetches future salts every interval, the first time
	// one interval after the session starts.
	SaltFetchInterval time.Duration
	// PingTimeout is the time to wait for a pong, after which the connection
	// is considered dead if nothing was received over it meanwhile. Like
	// Telegram Desktop, a connection that keeps receiving data is alive: the
	// pong is then waited for as long as data comes, up to 45 seconds after
	// the ping (or PingInterval, if it is set and longer than PingTimeout).
	// Default is 15 seconds.
	PingTimeout time.Duration
	// PingInterval is the duration between ping_delay_disconnect requests.
	//
	// Zero (default) pings like Telegram Desktop: every 30–45 seconds (a
	// random interval in [30s, 45s]) with disconnect_delay 60. A positive
	// value pings at that fixed interval with disconnect_delay
	// PingInterval + PingTimeout.
	PingInterval time.Duration
	// RequestTimeout is function which returns request timeout for given type ID.
	RequestTimeout func(req uint32) time.Duration

	// CompressThreshold is a threshold in bytes to determine that message
	// is large enough to be compressed using GZIP.
	// If < 0, compression will be disabled.
	// If == 0, default value will be used.
	CompressThreshold int
	// MessageID is message id source. Share source between connection to
	// reduce collision probability.
	MessageID MessageIDSource
	// Clock is current time source. Defaults to system time.
	Clock clock.Clock
	// ServerTime tracks the server time offset; share it between connections
	// of a client. Defaults to a new ServerTime over Clock. Message ids of the
	// default MessageID source and the msg_id time check use it.
	ServerTime *ServerTime
	// Types map, used in verbose logging of incoming message.
	Types *tmap.Map
	// Key that can be used to restore previous connection.
	Key crypto.AuthKey
	// PermKey is permanent auth key for PFS mode.
	PermKey crypto.AuthKey
	// Salt from server that can be used to restore previous connection.
	Salt int64
	// SessionState keeps the server session (session_id and seqno) across
	// reconnects of a connection slot with the same key. Nil starts a new
	// session on every connect. Not used in PFS mode, where every connection
	// has a new temporary key.
	SessionState *SessionState
	// KeyCreatedAt is the creation time of the permanent key (Key, or PermKey
	// in PFS mode), Unix seconds; zero if unknown. It is reported back in
	// Session.KeyCreatedAt and used by the PFS key recovery policy.
	KeyCreatedAt int64

	// EnablePFS enables Perfect Forward Secrecy using temporary auth keys.
	EnablePFS bool
	// TempKeyTTL is temporary auth key lifetime in seconds.
	// Default: 86400 (24h). Minimum: 60.
	TempKeyTTL int

	// Tracer for OTEL.
	Tracer trace.Tracer

	// WireTracer observes plaintext messages and lifecycle events of the
	// connection. Nil (default) disables wire tracing.
	WireTracer WireTracer

	// Private options.

	// Cipher defines message crypto.
	Cipher Cipher
	// engine for replacing RPC engine.
	engine *rpc.Engine
}

const (
	defaultAckBatchSize = 20
	defaultAckInterval  = 15 * time.Second
	// Telegram recommends short-lived temp keys; we keep 24h as practical
	// default to balance reconnect frequency and security.
	defaultTempKeyTTL = 24 * 60 * 60
	// Prevent obviously invalid ttl values that can break renewal math.
	minTempKeyTTL = 60
)

type nopHandler struct{}

func (nopHandler) OnMessage(b *bin.Buffer) error   { return nil }
func (nopHandler) OnSession(session Session) error { return nil }

func (opt *Options) setDefaultPublicKeys() {
	// Using public keys that are included with distribution if not
	// provided.
	//
	// This should never fail and keys should be valid for recent
	// library versions.
	opt.PublicKeys = vendoredKeys()
}

func (opt *Options) setDefaults() {
	if opt.DC == 0 {
		opt.DC = 2
	}
	if opt.Random == nil {
		opt.Random = crypto.DefaultRand()
	}
	if opt.Logger == nil {
		opt.Logger = log.Nop
	}
	if opt.AckBatchSize <= 0 {
		opt.AckBatchSize = defaultAckBatchSize
	}
	if opt.AckInterval <= 0 {
		opt.AckInterval = defaultAckInterval
	}
	if opt.RetryInterval == 0 {
		opt.RetryInterval = 5 * time.Second
	}
	if opt.MaxRetries == 0 {
		opt.MaxRetries = 5
	}
	if opt.DialTimeout == 0 {
		opt.DialTimeout = 35 * time.Second
	}
	if opt.ExchangeTimeout == 0 {
		opt.ExchangeTimeout = exchange.DefaultTimeout
	}
	if opt.PingTimeout == 0 {
		opt.PingTimeout = 15 * time.Second
	}
	if opt.RequestTimeout == nil {
		opt.RequestTimeout = func(req uint32) time.Duration {
			return 15 * time.Second
		}
	}
	if opt.CompressThreshold == 0 {
		opt.CompressThreshold = 1024
	}
	if opt.Clock == nil {
		opt.Clock = clock.System
	}
	if opt.ServerTime == nil {
		opt.ServerTime = NewServerTime(opt.Clock, 0)
	}
	if opt.MessageID == nil {
		opt.MessageID = proto.NewMessageIDGen(opt.ServerTime.Now)
	}
	if opt.TempKeyTTL == 0 {
		opt.TempKeyTTL = defaultTempKeyTTL
	}
	if opt.TempKeyTTL < minTempKeyTTL {
		opt.TempKeyTTL = minTempKeyTTL
	}
	// Fallback for callers that still pass restored key via Key.
	if opt.EnablePFS && opt.PermKey.Zero() && !opt.Key.Zero() {
		opt.PermKey = opt.Key
	}
	if len(opt.PublicKeys) == 0 {
		opt.setDefaultPublicKeys()
	}
	if opt.Handler == nil {
		opt.Handler = nopHandler{}
	}
	if opt.Cipher == nil {
		opt.Cipher = crypto.NewClientCipher(opt.Random)
	}
}
