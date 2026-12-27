package mtproto

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/gotd/log"
	"github.com/gotd/log/logzap"
	"github.com/gotd/neo"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
)

func TestNewPFSUsesPermKey(t *testing.T) {
	a := require.New(t)
	perm := crypto.Key{7}.WithID()

	conn := New(nil, Options{
		EnablePFS: true,
		PermKey:   perm,
	})
	session := conn.session()

	// Runtime key must start empty in PFS mode until temporary key is generated.
	a.True(session.Key.Zero())
	a.Equal(perm, session.PermKey)
}

func TestTempKeyRenewalLoopReconnect(t *testing.T) {
	a := require.New(t)

	conn := Conn{
		pfs:           true,
		tempKeyTTL:    60,
		tempKeyExpiry: time.Now().Add(-time.Second).Unix(),
		clock:         clock.System,
		log:           log.For(log.Nop),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err := conn.tempKeyRenewalLoop(ctx)
	a.Error(err)
	a.ErrorIs(err, ErrPFSReconnectRequired)
}

func TestHandleAuthKeyNotFoundPFS(t *testing.T) {
	a := require.New(t)
	conn := New(nil, Options{
		EnablePFS: true,
		Logger:    log.Nop,
	})

	err := conn.handleAuthKeyNotFound(context.Background())
	a.Error(err)
	a.ErrorIs(err, ErrPFSReconnectRequired)
}

func stubPermKeyCheck(unknown bool, calls *int) func(context.Context) (bool, error) {
	return func(context.Context) (bool, error) {
		*calls++
		return unknown, nil
	}
}

func TestHandleBindEncryptedMessageInvalidDropsUnknownKey(t *testing.T) {
	a := require.New(t)
	calls := 0
	conn := Conn{
		clock:            clock.System,
		log:              log.For(log.Nop),
		authKey:          crypto.Key{1}.WithID(),
		permKey:          crypto.Key{2}.WithID(),
		permKeyCreatedAt: time.Now().Unix() - 61,
		salt:             10,
		sessionID:        11,
		tempKeyExpiry:    12,
		permKeyCheck:     stubPermKeyCheck(true, &calls),
	}

	err := conn.handleBindEncryptedMessageInvalid(context.Background(), 1)
	a.ErrorIs(err, ErrPFSDropKeysRequired)
	a.Equal(1, calls)

	// Both keys and session data are reset so reconnect starts from clean state.
	session := conn.session()
	a.True(session.Key.Zero())
	a.True(session.PermKey.Zero())
	a.Zero(session.Salt)
	a.Zero(session.ID)
}

// An old key the server still knows is kept: retry, then reconnect.
func TestHandleBindEncryptedMessageInvalidKeepsKnownKey(t *testing.T) {
	a := require.New(t)
	calls := 0
	perm := crypto.Key{2}.WithID()
	conn := Conn{
		clock:            clock.System,
		log:              log.For(log.Nop),
		authKey:          crypto.Key{1}.WithID(),
		permKey:          perm,
		permKeyCreatedAt: time.Now().Unix() - 3600,
		permKeyCheck:     stubPermKeyCheck(false, &calls),
	}
	a.NoError(conn.handleBindEncryptedMessageInvalid(context.Background(), 1))
	err := conn.handleBindEncryptedMessageInvalid(context.Background(), maxBindTempAuthKeyAttempts)
	a.ErrorIs(err, ErrPFSReconnectRequired)
	a.NotErrorIs(err, ErrPFSDropKeysRequired)
	a.Equal(perm, conn.session().PermKey)
	a.Equal(2, calls)
}

func TestHandleBindEncryptedMessageInvalidRetryFreshKey(t *testing.T) {
	a := require.New(t)
	temp := crypto.Key{3}.WithID()
	perm := crypto.Key{4}.WithID()
	calls := 0
	conn := Conn{
		clock:            clock.System,
		log:              log.For(log.Nop),
		authKey:          temp,
		permKey:          perm,
		permKeyCreatedAt: time.Now().Unix(),
		salt:             20,
		sessionID:        21,
		tempKeyExpiry:    22,
		permKeyCheck:     stubPermKeyCheck(true, &calls),
	}

	a.NoError(conn.handleBindEncryptedMessageInvalid(context.Background(), 1))
	a.Zero(calls, "a fresh key is not checked")

	session := conn.session()
	a.Equal(temp, session.Key)
	a.Equal(perm, session.PermKey)
	a.Equal(int64(20), session.Salt)
	a.Equal(int64(21), session.ID)

	// After retries: reconnect, keep the key.
	err := conn.handleBindEncryptedMessageInvalid(context.Background(), maxBindTempAuthKeyAttempts)
	a.ErrorIs(err, ErrPFSReconnectRequired)
	a.Equal(perm, conn.session().PermKey)
}

// A key older than a day that was bound within the last day is immune.
func TestHandleBindEncryptedMessageInvalidImmuneOldKey(t *testing.T) {
	a := require.New(t)
	calls := 0
	perm := crypto.Key{4}.WithID()
	state := NewSessionState()
	state.setLastBind(time.Now().Unix() - 3600)
	conn := Conn{
		clock:            clock.System,
		log:              log.For(log.Nop),
		authKey:          crypto.Key{3}.WithID(),
		permKey:          perm,
		permKeyCreatedAt: time.Now().Unix() - 2*86400,
		sessionState:     state,
		permKeyCheck:     stubPermKeyCheck(true, &calls),
	}
	a.NoError(conn.handleBindEncryptedMessageInvalid(context.Background(), 1))
	a.Zero(calls)
	a.Equal(perm, conn.session().PermKey)
}

// A restored key of unknown age is checked, not dropped blindly.
func TestHandleBindEncryptedMessageInvalidUnknownAge(t *testing.T) {
	a := require.New(t)
	temp := crypto.Key{7}.WithID()
	perm := crypto.Key{8}.WithID()
	calls := 0
	conn := Conn{
		clock:         clock.System,
		log:           log.For(log.Nop),
		authKey:       temp,
		permKey:       perm,
		salt:          30,
		sessionID:     31,
		tempKeyExpiry: 32,
		permKeyCheck:  stubPermKeyCheck(false, &calls),
	}

	a.NoError(conn.handleBindEncryptedMessageInvalid(context.Background(), 1))
	a.Equal(1, calls)
	session := conn.session()
	a.Equal(temp, session.Key)
	a.Equal(perm, session.PermKey)

	err := conn.handleBindEncryptedMessageInvalid(context.Background(), maxBindTempAuthKeyAttempts)
	a.ErrorIs(err, ErrPFSReconnectRequired)
	a.Equal(perm, conn.session().PermKey, "known key is not dropped")
}

func TestBindRetryDelay(t *testing.T) {
	require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
		[]time.Duration{bindRetryDelay(1), bindRetryDelay(2), bindRetryDelay(3)})
}

func TestHandleBindConnectionNotInitedRetriesThenReconnects(t *testing.T) {
	a := require.New(t)
	temp := crypto.Key{5}.WithID()
	perm := crypto.Key{6}.WithID()
	conn := Conn{
		clock:         clock.System,
		log:           log.For(log.Nop),
		authKey:       temp,
		permKey:       perm,
		salt:          30,
		sessionID:     31,
		tempKeyExpiry: 32,
	}

	err := conn.handleBindConnectionNotInited(1)
	a.NoError(err)

	session := conn.session()
	a.Equal(temp, session.Key)
	a.Equal(perm, session.PermKey)
	a.Equal(int64(30), session.Salt)
	a.Equal(int64(31), session.ID)

	err = conn.handleBindConnectionNotInited(maxBindTempAuthKeyAttempts)
	a.Error(err)
	// CONNECTION_NOT_INITED path should not purge persisted permanent key.
	a.NotErrorIs(err, ErrPFSDropKeysRequired)

	session = conn.session()
	a.Equal(temp, session.Key)
	a.Equal(perm, session.PermKey)
	a.Equal(int64(30), session.Salt)
	a.Equal(int64(31), session.ID)
}

func testPFSRSAKey() exchange.PrivateKey {
	return exchange.PrivateKey{RSA: testutil.RSAPrivateKey()}
}

func newObservedLogger() (*observer.ObservedLogs, log.Logger) {
	core, logs := observer.New(zapcore.DebugLevel)
	return logs, logzap.New(zap.New(core))
}

func newTestTCPTransportPair(t *testing.T) (clientConn, serverConn transport.Conn) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ln := transport.Listen(rawLn)
	t.Cleanup(func() { _ = ln.Close() })

	srvCh := make(chan transport.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, aErr := ln.Accept()
		if aErr != nil {
			errCh <- aErr
			return
		}
		srvCh <- c
	}()

	rawClient, err := net.Dial("tcp", rawLn.Addr().String())
	require.NoError(t, err)
	clientConn, err = transport.Intermediate.Handshake(rawClient)
	if err != nil {
		_ = rawClient.Close()
		require.NoError(t, err)
	}
	select {
	case serverConn = <-srvCh:
	case aErr := <-errCh:
		_ = clientConn.Close()
		require.NoError(t, aErr)
	}
	return clientConn, serverConn
}

type trackingTransportConn struct {
	transport.Conn
	closed       atomic.Bool
	inRecv       atomic.Int32
	inSend       atomic.Int32
	encSendCount atomic.Int32

	onEncryptedSend func(n int32)
}

func (c *trackingTransportConn) Send(ctx context.Context, b *bin.Buffer) error {
	c.inSend.Add(1)
	defer c.inSend.Add(-1)
	if len(b.Buf) >= 8 {
		var keyID [8]byte
		copy(keyID[:], b.Buf[:8])
		if keyID != [8]byte{} {
			n := c.encSendCount.Add(1)
			if c.onEncryptedSend != nil {
				c.onEncryptedSend(n)
			}
		}
	}
	return c.Conn.Send(ctx, b)
}

func (c *trackingTransportConn) Recv(ctx context.Context, b *bin.Buffer) error {
	c.inRecv.Add(1)
	defer c.inRecv.Add(-1)
	return c.Conn.Recv(ctx, b)
}

func (c *trackingTransportConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type failingTransportConn struct {
	sendErr   error
	sendCalls atomic.Int32
	closed    atomic.Bool
}

func (c *failingTransportConn) Send(context.Context, *bin.Buffer) error {
	c.sendCalls.Add(1)
	return c.sendErr
}

func (c *failingTransportConn) Recv(context.Context, *bin.Buffer) error {
	return io.EOF
}

func (c *failingTransportConn) Close() error {
	c.closed.Store(true)
	return nil
}

// assertConnStoppedCleanly verifies directly from observed lifecycle logs and
// transport/engine state that Conn.Run closed the transport, closed the RPC
// engine, and waited for every started LogGroup task (including readLoop and
// ackLoop) to finish before returning.
func assertConnStoppedCleanly(
	t *testing.T,
	conn *Conn,
	tracked *trackingTransportConn,
	logs *observer.ObservedLogs,
) {
	t.Helper()
	require.True(t, tracked.closed.Load(), "Conn.Run must close client transport before returning")
	require.Zero(t, tracked.inRecv.Load(), "readLoop must exit Recv before Conn.Run returns")
	require.Zero(t, tracked.inSend.Load(), "all Send calls must exit before Conn.Run returns")
	require.ErrorIs(t, conn.rpc.Do(context.Background(), rpc.Request{}), rpc.ErrEngineClosed,
		"RPC engine must be closed before Conn.Run returns")

	started := map[string]bool{}
	exited := map[string]bool{}
	readLoopDone := false
	for _, entry := range logs.All() {
		if entry.Message == "Read loop done" {
			readLoopDone = true
		}
		task, _ := entry.ContextMap()["task"].(string)
		if task == "" {
			continue
		}
		switch entry.Message {
		case "Task started":
			started[task] = true
		case "Task stopped", "Task complete":
			exited[task] = true
		}
	}
	require.True(t, started["readLoop"], "readLoop must have started")
	require.True(t, started["ackLoop"], "ackLoop must have started")
	require.True(t, readLoopDone, "readLoop must finish handlers.Wait before Conn.Run returns")
	for task := range started {
		require.True(t, exited[task], "LogGroup task %q did not exit before Conn.Run returned", task)
	}
}

type tickerNotifyClock struct {
	*neo.Time
	tickerReady chan struct{}
}

func (c *tickerNotifyClock) Ticker(d time.Duration) clock.Ticker {
	t := c.Time.Ticker(d)
	select {
	case c.tickerReady <- struct{}{}:
	default:
	}
	return t
}

type manualContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	once     sync.Once
	mu       sync.RWMutex
	err      error
}

func newManualContext() *manualContext {
	return &manualContext{
		Context: context.Background(),
		done:    make(chan struct{}),
	}
}

func (m *manualContext) Deadline() (time.Time, bool) {
	if !m.deadline.IsZero() {
		return m.deadline, true
	}
	return m.Context.Deadline()
}

func (m *manualContext) Done() <-chan struct{} { return m.done }

func (m *manualContext) Err() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.err
}

func (m *manualContext) finish(err error) {
	m.once.Do(func() {
		m.mu.Lock()
		m.err = err
		m.mu.Unlock()
		close(m.done)
	})
}

type sessionSignalHandler struct {
	sessions chan Session
}

func newSessionSignalHandler() *sessionSignalHandler {
	return &sessionSignalHandler{sessions: make(chan Session, 32)}
}

func (h *sessionSignalHandler) OnMessage(*bin.Buffer) error { return nil }

func (h *sessionSignalHandler) OnSession(s Session) error {
	select {
	case h.sessions <- s:
	default:
	}
	return nil
}

func (h *sessionSignalHandler) waitSessions(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for i := range n {
		select {
		case <-h.sessions:
		case <-deadline:
			t.Fatalf("timed out waiting for OnSession #%d of %d", i+1, n)
		}
	}
}

type pfsBindReqInfo struct {
	msgID     int64
	salt      int64
	sessionID int64
}

type pfsBindServer struct {
	conn    transport.Conn
	tempKey crypto.AuthKey
	cipher  crypto.Cipher
	msgIDs  *proto.MessageIDGen

	sendMux   sync.Mutex
	closeOnce sync.Once
	closeErr  error

	bindCh      chan pfsBindReqInfo
	bindReplied atomic.Bool
	earlyAcks   atomic.Int32

	ackMux sync.Mutex
	ackIDs []int64

	readerDone chan struct{}
	readerErr  error
}

func startPFSBindServer(
	ctx context.Context,
	srvConn transport.Conn,
	rsaKey exchange.PrivateKey,
	clk clock.Clock,
) (*pfsBindServer, error) {
	res, err := exchange.NewExchanger(srvConn, 2).
		WithClock(clk).
		WithRand(rand.Reader).
		Server(rsaKey).
		Run(ctx)
	if err != nil {
		_ = srvConn.Close()
		return nil, err
	}
	s := &pfsBindServer{
		conn:       srvConn,
		tempKey:    res.Key,
		cipher:     crypto.NewServerCipher(rand.Reader),
		msgIDs:     proto.NewMessageIDGen(clk.Now),
		bindCh:     make(chan pfsBindReqInfo, 8),
		readerDone: make(chan struct{}),
	}
	go s.readLoop(ctx)
	return s, nil
}

func (s *pfsBindServer) closeConn() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.conn.Close()
	})
	return s.closeErr
}

func (s *pfsBindServer) readLoop(ctx context.Context) {
	defer close(s.readerDone)
	defer func() { _ = s.closeConn() }()

	for {
		var in bin.Buffer
		if err := s.conn.Recv(ctx, &in); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
				return
			}
			s.readerErr = err
			return
		}
		dec, err := s.cipher.DecryptFromBuffer(s.tempKey, &in)
		if err != nil {
			s.readerErr = err
			return
		}
		body := dec.Data()
		if len(body) < 4 {
			continue
		}
		switch binary.LittleEndian.Uint32(body[:4]) {
		case mt.MsgsAckTypeID:
			if !s.bindReplied.Load() {
				s.earlyAcks.Add(1)
			}
			var ack mt.MsgsAck
			if err := ack.Decode(&bin.Buffer{Buf: body}); err != nil {
				s.readerErr = err
				return
			}
			s.ackMux.Lock()
			s.ackIDs = append(s.ackIDs, ack.MsgIDs...)
			s.ackMux.Unlock()
		case tg.AuthBindTempAuthKeyRequestTypeID:
			select {
			case s.bindCh <- pfsBindReqInfo{
				msgID:     dec.MessageID,
				salt:      dec.Salt,
				sessionID: dec.SessionID,
			}:
			default:
			}
		}
	}
}

func (s *pfsBindServer) sendEnc(
	ctx context.Context,
	salt, sessID int64,
	typ proto.MessageType,
	seqNo int32,
	msg bin.Encoder,
) (int64, error) {
	s.sendMux.Lock()
	defer s.sendMux.Unlock()

	msgID := s.msgIDs.New(typ)
	var out bin.Buffer
	if err := s.cipher.Encrypt(s.tempKey, crypto.EncryptedMessageData{
		Salt:      salt,
		SessionID: sessID,
		MessageID: msgID,
		SeqNo:     seqNo,
		Message:   msg,
	}, &out); err != nil {
		return 0, err
	}
	if err := s.conn.Send(ctx, &out); err != nil {
		return 0, err
	}
	return msgID, nil
}

func (s *pfsBindServer) sendContainer(
	ctx context.Context,
	salt, sessID int64,
	seqNo int32,
	items []proto.Message,
) (int64, error) {
	// Outer container msg_id is generated after inner items so it is strictly
	// greater than every nested msg_id per MTProto spec.
	return s.sendEnc(ctx, salt, sessID, proto.MessageFromServer, seqNo, &proto.MessageContainer{
		Messages: items,
	})
}

func (s *pfsBindServer) snapshotAcks() []int64 {
	s.ackMux.Lock()
	defer s.ackMux.Unlock()
	return append([]int64(nil), s.ackIDs...)
}

func (s *pfsBindServer) waitReader(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-s.readerDone:
	case <-time.After(timeout):
		_ = s.closeConn()
		<-s.readerDone
		t.Fatal("server reader did not exit promptly after Conn.Run returned")
	}
	require.NoError(t, s.readerErr)
}

func encodeTestMsg(t *testing.T, msg bin.Encoder) []byte {
	t.Helper()
	var b bin.Buffer
	require.NoError(t, msg.Encode(&b))
	return b.Copy()
}

func TestNormalizeBindError(t *testing.T) {
	t.Parallel()
	resultLostErr := fmt.Errorf("invoke auth.bindTempAuthKey: engine forcibly closed: %w: %w", rpc.ErrResultLost, context.Canceled)
	bareResultLostErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", rpc.ErrResultLost)
	engineClosedErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", rpc.ErrEngineClosed)
	canceledErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", context.Canceled)
	closedPipeErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", io.ErrClosedPipe)
	netClosedErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", net.ErrClosed)
	writeTimeoutErr := fmt.Errorf("invoke auth.bindTempAuthKey: write: %w", os.ErrDeadlineExceeded)
	rpcSemanticErr := fmt.Errorf("invoke auth.bindTempAuthKey: %w", tgerr.New(400, "AUTH_KEY_UNREGISTERED"))
	eofGroupErr := fmt.Errorf("task readLoop: read: %w", io.EOF)

	cases := []struct {
		name          string
		err           error
		outerErr      error
		gErr          error
		groupCanceled bool
		wantIs        error
		wantNotIs     []error
	}{
		{
			name:          "result_lost_maps_to_readloop_eof",
			err:           resultLostErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        io.EOF,
			wantNotIs:     []error{rpc.ErrResultLost, context.Canceled},
		},
		{
			name:          "bare_result_lost_maps_to_readloop_eof",
			err:           bareResultLostErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        io.EOF,
			wantNotIs:     []error{rpc.ErrResultLost},
		},
		{
			name:          "engine_closed_maps_to_readloop_eof",
			err:           engineClosedErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        io.EOF,
			wantNotIs:     []error{rpc.ErrEngineClosed},
		},
		{
			name:          "canceled_maps_to_readloop_eof",
			err:           canceledErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        io.EOF,
			wantNotIs:     []error{context.Canceled},
		},
		{
			name:          "result_lost_maps_to_outer_deadline",
			err:           resultLostErr,
			outerErr:      context.DeadlineExceeded,
			gErr:          context.Canceled,
			groupCanceled: true,
			wantIs:        context.DeadlineExceeded,
			wantNotIs:     []error{rpc.ErrResultLost, context.Canceled},
		},
		{
			name:          "engine_closed_maps_to_outer_deadline",
			err:           engineClosedErr,
			outerErr:      context.DeadlineExceeded,
			gErr:          context.Canceled,
			groupCanceled: true,
			wantIs:        context.DeadlineExceeded,
			wantNotIs:     []error{rpc.ErrEngineClosed, context.Canceled},
		},
		{
			name:          "closed_pipe_maps_to_outer_cancel",
			err:           closedPipeErr,
			outerErr:      context.Canceled,
			gErr:          context.Canceled,
			groupCanceled: true,
			wantIs:        context.Canceled,
			wantNotIs:     []error{io.ErrClosedPipe},
		},
		{
			name:          "net_closed_maps_to_outer_deadline",
			err:           netClosedErr,
			outerErr:      context.DeadlineExceeded,
			gErr:          context.Canceled,
			groupCanceled: true,
			wantIs:        context.DeadlineExceeded,
			wantNotIs:     []error{net.ErrClosed, context.Canceled},
		},
		{
			name:          "write_timeout_preserved_even_when_outer_expired",
			err:           writeTimeoutErr,
			outerErr:      context.DeadlineExceeded,
			gErr:          context.Canceled,
			groupCanceled: true,
			wantIs:        os.ErrDeadlineExceeded,
			wantNotIs:     []error{context.DeadlineExceeded, context.Canceled},
		},
		{
			name:          "write_timeout_preserved_when_outer_alive",
			err:           writeTimeoutErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        os.ErrDeadlineExceeded,
			wantNotIs:     []error{context.DeadlineExceeded, io.EOF},
		},
		{
			name:          "preserves_reconnect_sentinel_even_when_outer_expired",
			err:           ErrPFSReconnectRequired,
			outerErr:      context.DeadlineExceeded,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        ErrPFSReconnectRequired,
			wantNotIs:     []error{context.DeadlineExceeded, io.EOF},
		},
		{
			name:          "preserves_drop_keys_sentinel_even_when_group_canceled",
			err:           ErrPFSDropKeysRequired,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        ErrPFSDropKeysRequired,
			wantNotIs:     []error{io.EOF},
		},
		{
			name:          "preserves_semantic_rpc_error_when_group_canceled",
			err:           rpcSemanticErr,
			gErr:          eofGroupErr,
			groupCanceled: true,
			wantIs:        rpcSemanticErr,
			wantNotIs:     []error{io.EOF},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeBindError(tc.err, tc.outerErr, tc.gErr, tc.groupCanceled)
			require.ErrorIs(t, got, tc.wantIs)
			for _, notIs := range tc.wantNotIs {
				require.NotErrorIs(t, got, notIs)
			}
		})
	}
}

func TestRunPFS_BindTempAuthKey_DefersAckUntilBindSucceeds(t *testing.T) {
	t.Parallel()
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{13}.WithID()
	clk := neo.NewTime(testutil.Date())
	logs, logger := newObservedLogger()

	rawClient, serverConn := transport.Intermediate.Pipe()
	clientConn := &trackingTransportConn{Conn: rawClient}

	srvCtx, srvCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer srvCancel()

	srvCh := make(chan *pfsBindServer, 1)
	srvStartErrCh := make(chan error, 1)
	go func() {
		srv, err := startPFSBindServer(srvCtx, serverConn, rsaKey, clk)
		if err != nil {
			srvStartErrCh <- err
			return
		}
		srvCh <- srv
	}()

	handler := newSessionSignalHandler()
	conn := New(func(context.Context) (transport.Conn, error) {
		return clientConn, nil
	}, Options{
		DC:            2,
		EnablePFS:     true,
		PermKey:       perm,
		PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
		Clock:         clk,
		Handler:       handler,
		AckBatchSize:  1,
		AckInterval:   15 * time.Second,
		RetryInterval: time.Hour,
		Logger:        logger,
	})

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	callbackEntered := make(chan struct{})
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- conn.Run(runCtx, func(cbCtx context.Context) error {
			close(callbackEntered)
			<-cbCtx.Done()
			return cbCtx.Err()
		})
	}()

	var srv *pfsBindServer
	select {
	case srv = <-srvCh:
	case err := <-srvStartErrCh:
		t.Fatalf("server exchange failed: %v", err)
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before server exchange completed: %v", err)
	case <-srvCtx.Done():
		t.Fatalf("timed out waiting for server exchange: %v", srvCtx.Err())
	}

	var bindReq pfsBindReqInfo
	select {
	case bindReq = <-srv.bindCh:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before auth.bindTempAuthKey arrived: %v", err)
	case <-srvCtx.Done():
		t.Fatalf("timed out waiting for auth.bindTempAuthKey: %v", srvCtx.Err())
	}
	sendsAtBind := clientConn.encSendCount.Load()

	// Send unsolicited odd-seqno new_session_created notifications (including a
	// duplicate msg_id inside the container) BEFORE replying to bindTempAuthKey.
	nsID1 := srv.msgIDs.New(proto.MessageFromServer)
	nsID2 := srv.msgIDs.New(proto.MessageFromServer)
	nsBody1 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   1,
		ServerSalt: bindReq.salt,
	})
	nsBody2 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   2,
		ServerSalt: bindReq.salt,
	})
	_, err := srv.sendContainer(srvCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
		{ID: nsID1, SeqNo: 1, Bytes: len(nsBody1), Body: nsBody1},
		{ID: nsID1, SeqNo: 1, Bytes: len(nsBody1), Body: nsBody1}, // duplicate odd-seqno msg_id
		{ID: nsID2, SeqNo: 3, Bytes: len(nsBody2), Body: nsBody2},
	})
	a.NoError(err)
	handler.waitSessions(t, 2, 5*time.Second)

	// Advance clock past AckInterval (15s) while bindTempAuthKey is still
	// pending, then send another container and wait for OnSession to confirm
	// pre-bind draining stayed active after clock travel without using sleeps.
	clk.Travel(20 * time.Second)
	nsID3 := srv.msgIDs.New(proto.MessageFromServer)
	nsID4 := srv.msgIDs.New(proto.MessageFromServer)
	nsBody3 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   3,
		ServerSalt: bindReq.salt,
	})
	nsBody4 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   4,
		ServerSalt: bindReq.salt,
	})
	_, err = srv.sendContainer(srvCtx, bindReq.salt, bindReq.sessionID, 8, []proto.Message{
		{ID: nsID3, SeqNo: 5, Bytes: len(nsBody3), Body: nsBody3},
		{ID: nsID4, SeqNo: 7, Bytes: len(nsBody4), Body: nsBody4},
	})
	a.NoError(err)
	handler.waitSessions(t, 2, 5*time.Second)

	// Hard assertion 1: Send-site count and server observer both confirm zero
	// outgoing msgs_ack before bindTempAuthKey completes, even with
	// AckBatchSize=1 and elapsed > AckInterval.
	a.Equal(sendsAtBind, clientConn.encSendCount.Load(), "must not send any encrypted frame before bind completes")
	a.Zero(srv.earlyAcks.Load(), "must not emit msgs_ack before bindTempAuthKey completes")
	a.Empty(srv.snapshotAcks(), "must not emit msgs_ack before bindTempAuthKey completes")

	// Now deliver rpc_result(boolTrue) in a separate frame using MessageServerResponse.
	srv.bindReplied.Store(true)
	boolBody := encodeTestMsg(t, &tg.BoolTrue{})
	resID, err := srv.sendEnc(srvCtx, bindReq.salt, bindReq.sessionID, proto.MessageServerResponse, 9, &proto.Result{
		RequestMessageID: bindReq.msgID,
		Result:           boolBody,
	})
	a.NoError(err)

	select {
	case <-callbackEntered:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before userCallback: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for userCallback after bindTempAuthKey succeeded")
	}

	// Hard assertion 2: after bind succeeds, staged deduplicated acks plus
	// resID are flushed normally, with nsID1 sent exactly once.
	a.Eventually(func() bool {
		counts := map[int64]int{}
		for _, id := range srv.snapshotAcks() {
			counts[id]++
		}
		return counts[nsID1] >= 1 && counts[nsID2] >= 1 && counts[nsID3] >= 1 && counts[nsID4] >= 1 && counts[resID] >= 1
	}, 3*time.Second, 5*time.Millisecond, "staged acks must be sent after bindTempAuthKey succeeds")

	acks := srv.snapshotAcks()
	counts := map[int64]int{}
	for _, id := range acks {
		counts[id]++
	}
	a.Zero(srv.earlyAcks.Load(), "zero msgs_ack may arrive before bind reply")
	a.Equal(1, counts[nsID1], "duplicate pre-bind msg_id must be deduplicated, got %v", acks)
	a.Equal(1, counts[nsID2], "nsID2 must be acknowledged once, got %v", acks)
	a.Equal(1, counts[nsID3], "nsID3 must be acknowledged once, got %v", acks)
	a.Equal(1, counts[nsID4], "nsID4 must be acknowledged once, got %v", acks)
	a.Equal(1, counts[resID], "rpc_result msg_id must be acknowledged once, got %v", acks)

	runCancel()
	select {
	case err = <-runErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Conn.Run did not exit promptly after cancel")
	}
	a.ErrorIs(err, context.Canceled)
	assertConnStoppedCleanly(t, conn, clientConn, logs)
	srv.waitReader(t, 3*time.Second)
}

func TestRunPFS_BindTempAuthKey_FailureDiscardsStagedAcksAndPreservesSentinel(t *testing.T) {
	t.Parallel()
	rsaKey := testPFSRSAKey()

	cases := []struct {
		name         string
		permKeyCheck func(context.Context) (bool, error)
		wantSentinel error
		expectDrop   bool
	}{
		{
			name: "reconnect_required",
			permKeyCheck: func(context.Context) (bool, error) {
				return false, errors.New("perm key probe failed")
			},
			wantSentinel: ErrPFSReconnectRequired,
		},
		{
			name: "drop_keys_required",
			permKeyCheck: func(context.Context) (bool, error) {
				return true, nil
			},
			wantSentinel: ErrPFSDropKeysRequired,
			expectDrop:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := require.New(t)
			perm := crypto.Key{11}.WithID()
			clk := neo.NewTime(testutil.Date())
			logs, logger := newObservedLogger()

			rawClient, serverConn := transport.Intermediate.Pipe()
			clientConn := &trackingTransportConn{Conn: rawClient}

			srvCtx, srvCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer srvCancel()

			srvCh := make(chan *pfsBindServer, 1)
			srvErrCh := make(chan error, 1)
			go func() {
				srv, err := startPFSBindServer(srvCtx, serverConn, rsaKey, clk)
				if err != nil {
					srvErrCh <- err
					return
				}
				srvCh <- srv
			}()

			handler := newSessionSignalHandler()
			conn := New(func(context.Context) (transport.Conn, error) {
				return clientConn, nil
			}, Options{
				DC:            2,
				EnablePFS:     true,
				PermKey:       perm,
				PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
				Clock:         clk,
				Handler:       handler,
				AckBatchSize:  1,
				AckInterval:   15 * time.Second,
				RetryInterval: time.Hour,
				Logger:        logger,
			})
			conn.permKeyCheck = tc.permKeyCheck

			runErrCh := make(chan error, 1)
			go func() {
				runErrCh <- conn.Run(srvCtx, func(context.Context) error {
					return errors.New("unexpected callback after bind sentinel failure")
				})
			}()

			var srv *pfsBindServer
			select {
			case srv = <-srvCh:
			case err := <-srvErrCh:
				t.Fatalf("server exchange failed: %v", err)
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited early: %v", err)
			}

			var bindReq pfsBindReqInfo
			select {
			case bindReq = <-srv.bindCh:
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited before bind: %v", err)
			case <-srvCtx.Done():
				t.Fatalf("timed out waiting for bind: %v", srvCtx.Err())
			}
			sendsAtBind := clientConn.encSendCount.Load()

			// Stage odd-seqno notifications before failing the bind, advance
			// past AckInterval, then confirm pre-bind draining without sleeps.
			nsID1 := srv.msgIDs.New(proto.MessageFromServer)
			nsID2 := srv.msgIDs.New(proto.MessageFromServer)
			nsBody1 := encodeTestMsg(t, &mt.NewSessionCreated{
				FirstMsgID: bindReq.msgID,
				UniqueID:   11,
				ServerSalt: bindReq.salt,
			})
			nsBody2 := encodeTestMsg(t, &mt.NewSessionCreated{
				FirstMsgID: bindReq.msgID,
				UniqueID:   12,
				ServerSalt: bindReq.salt,
			})
			_, err := srv.sendContainer(srvCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
				{ID: nsID1, SeqNo: 1, Bytes: len(nsBody1), Body: nsBody1},
				{ID: nsID2, SeqNo: 3, Bytes: len(nsBody2), Body: nsBody2},
			})
			a.NoError(err)
			handler.waitSessions(t, 2, 5*time.Second)

			clk.Travel(20 * time.Second)
			_, err = srv.sendEnc(srvCtx, bindReq.salt, bindReq.sessionID, proto.MessageFromServer, 5, &mt.NewSessionCreated{
				FirstMsgID: bindReq.msgID,
				UniqueID:   13,
				ServerSalt: bindReq.salt,
			})
			a.NoError(err)
			handler.waitSessions(t, 1, 5*time.Second)

			a.Equal(sendsAtBind, clientConn.encSendCount.Load(), "must not send any encrypted frame before bind failure")
			a.Zero(srv.earlyAcks.Load(), "must not emit msgs_ack before bind failure")

			srv.bindReplied.Store(true)
			errBody := encodeTestMsg(t, &mt.RPCError{
				ErrorCode:    400,
				ErrorMessage: tg.ErrEncryptedMessageInvalid,
			})
			_, err = srv.sendEnc(srvCtx, bindReq.salt, bindReq.sessionID, proto.MessageServerResponse, 7, &proto.Result{
				RequestMessageID: bindReq.msgID,
				Result:           errBody,
			})
			a.NoError(err)

			var runErr error
			select {
			case runErr = <-runErrCh:
			case <-time.After(3 * time.Second):
				t.Fatal("Conn.Run did not exit promptly after bind failure")
			}

			// Conn.Run must close transport and join readLoop + ackLoop before returning.
			assertConnStoppedCleanly(t, conn, clientConn, logs)
			srv.waitReader(t, 3*time.Second)

			a.Error(runErr)
			a.ErrorIs(runErr, tc.wantSentinel)
			a.NotErrorIs(runErr, context.Canceled)
			a.Equal(sendsAtBind, clientConn.encSendCount.Load(), "failed bind must not send msgs_ack")
			a.Empty(srv.snapshotAcks(), "failed bind must discard staged acks without emitting msgs_ack")
			if tc.expectDrop {
				s := conn.session()
				a.True(s.Key.Zero())
				a.True(s.PermKey.Zero())
				a.Zero(s.ID)
			}
		})
	}
}

func TestRunPFS_BindTempAuthKey_BlockedWriteCancelReturnsPromptly(t *testing.T) {
	t.Parallel()
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{18}.WithID()
	clk := neo.NewTime(testutil.Date())
	logs, logger := newObservedLogger()

	// Unbuffered pipe: once the peer finishes key exchange and stops reading,
	// bindTempAuthKey's Write blocks synchronously until clientConn.Close().
	rawClient, serverConn := transport.Intermediate.Pipe()
	defer func() { _ = serverConn.Close() }()

	bindWriteStarted := make(chan struct{})
	var bindWriteOnce sync.Once
	clientConn := &trackingTransportConn{
		Conn: rawClient,
		onEncryptedSend: func(int32) {
			bindWriteOnce.Do(func() { close(bindWriteStarted) })
		},
	}

	exCtx, exCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer exCancel()
	exDone := make(chan error, 1)
	go func() {
		_, err := exchange.NewExchanger(serverConn, 2).
			WithClock(clk).
			WithRand(rand.Reader).
			Server(rsaKey).
			Run(exCtx)
		// Intentionally stop reading from serverConn without closing it so
		// the subsequent bindTempAuthKey Send blocks in net.Pipe Write.
		exDone <- err
	}()

	conn := New(func(context.Context) (transport.Conn, error) {
		return clientConn, nil
	}, Options{
		DC:            2,
		EnablePFS:     true,
		PermKey:       perm,
		PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
		Clock:         clk,
		RetryInterval: time.Hour,
		Logger:        logger,
	})

	// Outer context has NO deadline: cancellation alone must unblock Write.
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- conn.Run(runCtx, func(context.Context) error {
			return errors.New("unexpected callback on canceled blocked write")
		})
	}()

	select {
	case err := <-exDone:
		a.NoError(err)
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before exchange completed: %v", err)
	case <-exCtx.Done():
		t.Fatalf("timed out waiting for exchange: %v", exCtx.Err())
	}

	select {
	case <-bindWriteStarted:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before bind Write started: %v", err)
	case <-exCtx.Done():
		t.Fatalf("timed out waiting for bind Write to start: %v", exCtx.Err())
	}
	a.Equal(int32(1), clientConn.inSend.Load(), "bindTempAuthKey Send must be blocked in Write")

	runCancel()

	var runErr error
	select {
	case runErr = <-runErrCh:
	case <-time.After(3 * time.Second):
		_ = clientConn.Close()
		_ = serverConn.Close()
		t.Fatal("Conn.Run deadlocked when outer ctx canceled during blocked bindTempAuthKey Write")
	}

	a.ErrorIs(runErr, context.Canceled)
	a.NotErrorIs(runErr, io.ErrClosedPipe)
	a.NotErrorIs(runErr, net.ErrClosed)
	assertConnStoppedCleanly(t, conn, clientConn, logs)
}

func TestRunPFS_BindTempAuthKey_BlockedWriteRealTimeoutReturnsDeadlineExceeded(t *testing.T) {
	// Intentionally non-parallel so DH completes uncontended even under -cpu=1
	// before the real context.WithTimeout fires during the blocked pipe Write.
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{29}.WithID()
	clk := neo.NewTime(testutil.Date())
	logs, logger := newObservedLogger()

	rawClient, serverConn := transport.Intermediate.Pipe()
	defer func() { _ = serverConn.Close() }()

	bindWriteStarted := make(chan struct{})
	var bindWriteOnce sync.Once
	clientConn := &trackingTransportConn{
		Conn: rawClient,
		onEncryptedSend: func(int32) {
			bindWriteOnce.Do(func() { close(bindWriteStarted) })
		},
	}

	exCtx, exCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer exCancel()
	exDone := make(chan error, 1)
	go func() {
		_, err := exchange.NewExchanger(serverConn, 2).
			WithClock(clk).
			WithRand(mathrand.New(mathrand.NewSource(1))).
			Server(rsaKey).
			Run(exCtx)
		// Stop reading from serverConn without closing it so bindTempAuthKey's
		// Write blocks until transport SetWriteDeadline(ctx.Deadline()) fires.
		exDone <- err
	}()

	conn := New(func(context.Context) (transport.Conn, error) {
		return clientConn, nil
	}, Options{
		DC:            2,
		EnablePFS:     true,
		PermKey:       perm,
		PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
		Clock:         clk,
		RetryInterval: time.Hour,
		Logger:        logger,
	})

	runCtx, runCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer runCancel()
	deadline, hasDeadline := runCtx.Deadline()
	a.True(hasDeadline)

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- conn.Run(runCtx, func(context.Context) error {
			return errors.New("unexpected callback on timed-out blocked write")
		})
	}()

	select {
	case err := <-exDone:
		a.NoError(err)
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before exchange completed: %v", err)
	case <-exCtx.Done():
		t.Fatalf("timed out waiting for exchange: %v", exCtx.Err())
	}

	select {
	case <-bindWriteStarted:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before bind Write started: %v", err)
	case <-exCtx.Done():
		t.Fatalf("timed out waiting for bind Write to start: %v", exCtx.Err())
	}
	a.NoError(runCtx.Err(), "bindTempAuthKey Write must start before runCtx deadline")
	a.Equal(int32(1), clientConn.encSendCount.Load())

	var runErr error
	waitBudget := time.Until(deadline) + 3*time.Second
	if waitBudget < 3*time.Second {
		waitBudget = 3 * time.Second
	}
	select {
	case runErr = <-runErrCh:
	case <-time.After(waitBudget):
		_ = clientConn.Close()
		_ = serverConn.Close()
		t.Fatal("Conn.Run did not exit promptly after real timeout during blocked bind Write")
	}

	a.ErrorIs(runErr, context.DeadlineExceeded)
	a.NotErrorIs(runErr, context.Canceled)
	a.NotErrorIs(runErr, os.ErrDeadlineExceeded)
	a.NotErrorIs(runErr, io.ErrClosedPipe)
	a.NotErrorIs(runErr, net.ErrClosed)
	assertConnStoppedCleanly(t, conn, clientConn, logs)
}

type injectEncSendErrSlowCloseConn struct {
	transport.Conn
	encErr  error
	onClose func()
}

func (c *injectEncSendErrSlowCloseConn) Send(ctx context.Context, b *bin.Buffer) error {
	if len(b.Buf) >= 8 {
		var keyID [8]byte
		copy(keyID[:], b.Buf[:8])
		if keyID != [8]byte{} {
			return c.encErr
		}
	}
	return c.Conn.Send(ctx, b)
}

func (c *injectEncSendErrSlowCloseConn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.Conn.Close()
}

func TestRunPFS_BindTempAuthKey_IndependentWriteTimeoutPreservedAcrossSlowClose(t *testing.T) {
	t.Parallel()
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{31}.WithID()
	clk := neo.NewTime(testutil.Date())
	logs, logger := newObservedLogger()

	rawClient, serverConn := transport.Intermediate.Pipe()
	defer func() { _ = serverConn.Close() }()

	// Outer context has a future deadline and is alive when the independent
	// transport write timeout occurs, then expires while Close() is running.
	runCtx := newManualContext()
	runCtx.deadline = time.Now().Add(time.Hour)
	defer runCtx.finish(context.Canceled)

	var closeHookOnce sync.Once
	wrappedClient := &injectEncSendErrSlowCloseConn{
		Conn:   rawClient,
		encErr: fmt.Errorf("write: %w", os.ErrDeadlineExceeded),
		onClose: func() {
			closeHookOnce.Do(func() {
				runCtx.finish(context.DeadlineExceeded)
			})
		},
	}
	clientConn := &trackingTransportConn{Conn: wrappedClient}

	exCtx, exCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer exCancel()
	exDone := make(chan error, 1)
	go func() {
		_, err := exchange.NewExchanger(serverConn, 2).
			WithClock(clk).
			WithRand(mathrand.New(mathrand.NewSource(1))).
			Server(rsaKey).
			Run(exCtx)
		exDone <- err
	}()

	conn := New(func(context.Context) (transport.Conn, error) {
		return clientConn, nil
	}, Options{
		DC:            2,
		EnablePFS:     true,
		PermKey:       perm,
		PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
		Clock:         clk,
		RetryInterval: time.Hour,
		Logger:        logger,
	})

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- conn.Run(runCtx, func(context.Context) error {
			return errors.New("unexpected callback on independent write timeout")
		})
	}()

	select {
	case err := <-exDone:
		a.NoError(err)
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before exchange completed: %v", err)
	case <-exCtx.Done():
		t.Fatalf("timed out waiting for exchange: %v", exCtx.Err())
	}

	var runErr error
	select {
	case runErr = <-runErrCh:
	case <-time.After(3 * time.Second):
		_ = clientConn.Close()
		_ = serverConn.Close()
		t.Fatal("Conn.Run did not exit promptly after independent write timeout")
	}

	a.ErrorIs(runCtx.Err(), context.DeadlineExceeded, "slow Close must have expired outer ctx during teardown")
	a.ErrorIs(runErr, os.ErrDeadlineExceeded, "independent transport write timeout must be preserved")
	a.NotErrorIs(runErr, context.DeadlineExceeded, "slow Close expiring outer ctx must not rewrite independent write timeout")
	assertConnStoppedCleanly(t, conn, clientConn, logs)
}

func TestRunPFS_BindTempAuthKey_RPCErrorBeforeEOFPreservesSemanticError(t *testing.T) {
	t.Parallel()
	rsaKey := testPFSRSAKey()

	cases := []struct {
		name         string
		rpcErrMsg    string
		permKeyCheck func(context.Context) (bool, error)
		assertErr    func(t *testing.T, err error)
	}{
		{
			name:      "rpc_error_then_fin",
			rpcErrMsg: "AUTH_KEY_UNREGISTERED",
			assertErr: func(t *testing.T, err error) {
				require.True(t, tgerr.Is(err, "AUTH_KEY_UNREGISTERED"), "want AUTH_KEY_UNREGISTERED, got %v", err)
			},
		},
		{
			name:      "drop_keys_sentinel_then_fin",
			rpcErrMsg: tg.ErrEncryptedMessageInvalid,
			permKeyCheck: func(context.Context) (bool, error) {
				return true, nil
			},
			assertErr: func(t *testing.T, err error) {
				require.ErrorIs(t, err, ErrPFSDropKeysRequired)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for iter := range 3 {
				a := require.New(t)
				perm := crypto.Key{byte(30 + iter)}.WithID()
				clk := neo.NewTime(testutil.Date())
				logs, logger := newObservedLogger()

				rawClient, serverConn := newTestTCPTransportPair(t)
				clientConn := &trackingTransportConn{Conn: rawClient}

				setupCtx, setupCancel := context.WithTimeout(context.Background(), 60*time.Second)

				srvCh := make(chan *pfsBindServer, 1)
				srvErrCh := make(chan error, 1)
				go func() {
					srv, err := startPFSBindServer(setupCtx, serverConn, rsaKey, clk)
					if err != nil {
						srvErrCh <- err
						return
					}
					srvCh <- srv
				}()

				conn := New(func(context.Context) (transport.Conn, error) {
					return clientConn, nil
				}, Options{
					DC:            2,
					EnablePFS:     true,
					PermKey:       perm,
					PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
					Clock:         clk,
					RetryInterval: time.Hour,
					Logger:        logger,
				})
				conn.permKeyCheck = tc.permKeyCheck

				runErrCh := make(chan error, 1)
				go func() {
					runErrCh <- conn.Run(setupCtx, func(context.Context) error {
						return errors.New("unexpected callback after bind RPC error")
					})
				}()

				var srv *pfsBindServer
				select {
				case srv = <-srvCh:
				case err := <-srvErrCh:
					setupCancel()
					t.Fatalf("iter %d: server exchange failed: %v", iter, err)
				case err := <-runErrCh:
					setupCancel()
					t.Fatalf("iter %d: Conn.Run exited early: %v", iter, err)
				}

				var bindReq pfsBindReqInfo
				select {
				case bindReq = <-srv.bindCh:
				case err := <-runErrCh:
					setupCancel()
					t.Fatalf("iter %d: Conn.Run exited before bind: %v", iter, err)
				case <-setupCtx.Done():
					setupCancel()
					t.Fatalf("iter %d: timed out waiting for bind: %v", iter, setupCtx.Err())
				}

				// Deliver msgs_ack + RPC error result and immediately send TCP FIN.
				srv.bindReplied.Store(true)
				nsBody := encodeTestMsg(t, &mt.NewSessionCreated{
					FirstMsgID: bindReq.msgID,
					UniqueID:   int64(40 + iter),
					ServerSalt: bindReq.salt,
				})
				ackBody := encodeTestMsg(t, &mt.MsgsAck{MsgIDs: []int64{bindReq.msgID}})
				errBody := encodeTestMsg(t, &mt.RPCError{
					ErrorCode:    400,
					ErrorMessage: tc.rpcErrMsg,
				})
				resBody := encodeTestMsg(t, &proto.Result{
					RequestMessageID: bindReq.msgID,
					Result:           errBody,
				})
				_, err := srv.sendContainer(setupCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 1, Bytes: len(nsBody), Body: nsBody},
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 2, Bytes: len(ackBody), Body: ackBody},
					{ID: srv.msgIDs.New(proto.MessageServerResponse), SeqNo: 3, Bytes: len(resBody), Body: resBody},
				})
				a.NoError(err)
				a.NoError(srv.closeConn())

				var runErr error
				select {
				case runErr = <-runErrCh:
				case <-time.After(3 * time.Second):
					setupCancel()
					t.Fatalf("iter %d: Conn.Run did not exit promptly after RPC error + FIN", iter)
				}
				setupCancel()

				assertConnStoppedCleanly(t, conn, clientConn, logs)
				srv.waitReader(t, 3*time.Second)

				tc.assertErr(t, runErr)
				a.NotErrorIs(runErr, io.EOF, "iter %d: already-arrived RPC error must not be overwritten by FIN io.EOF", iter)
				a.NotErrorIs(runErr, context.Canceled)
			}
		})
	}
}

func TestRunPFS_BindTempAuthKey_ForceCloseAfterAckHitsErrResultLost(t *testing.T) {
	t.Parallel()
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{19}.WithID()
	clk := neo.NewTime(testutil.Date())

	rawClient, serverConn := transport.Intermediate.Pipe()
	defer func() {
		_ = rawClient.Close()
		_ = serverConn.Close()
	}()

	setupCtx, setupCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer setupCancel()

	srvCh := make(chan *pfsBindServer, 1)
	srvErrCh := make(chan error, 1)
	go func() {
		srv, err := startPFSBindServer(setupCtx, serverConn, rsaKey, clk)
		if err != nil {
			srvErrCh <- err
			return
		}
		srvCh <- srv
	}()

	handler := newSessionSignalHandler()
	conn := New(func(context.Context) (transport.Conn, error) {
		return rawClient, nil
	}, Options{
		DC:            2,
		EnablePFS:     true,
		PermKey:       perm,
		PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
		Clock:         clk,
		Handler:       handler,
		RetryInterval: time.Hour,
		Logger:        log.Nop,
	})
	a.NoError(conn.connect(setupCtx))

	var srv *pfsBindServer
	select {
	case srv = <-srvCh:
	case err := <-srvErrCh:
		t.Fatalf("server exchange failed: %v", err)
	}

	loopCtx, loopCancel := context.WithCancel(setupCtx)
	defer loopCancel()
	ackReady := make(chan struct{})
	ackDone := make(chan error, 1)
	go func() { ackDone <- conn.runAckLoop(loopCtx, ackReady) }()
	readDone := make(chan error, 1)
	go func() { readDone <- conn.readLoop(loopCtx) }()

	// Run bindTempAuthKey on a non-canceled context so ForceClose after server
	// msgs_ack deterministically hits rpc.Engine's ErrResultLost path.
	bindErrCh := make(chan error, 1)
	go func() {
		bindErrCh <- conn.bindTempAuthKey(context.Background())
	}()

	var bindReq pfsBindReqInfo
	select {
	case bindReq = <-srv.bindCh:
	case err := <-bindErrCh:
		t.Fatalf("bindTempAuthKey exited early: %v", err)
	case <-setupCtx.Done():
		t.Fatalf("timed out waiting for bind request: %v", setupCtx.Err())
	}

	nsBody1 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   51,
		ServerSalt: bindReq.salt,
	})
	ackBody := encodeTestMsg(t, &mt.MsgsAck{MsgIDs: []int64{bindReq.msgID}})
	nsBody2 := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   52,
		ServerSalt: bindReq.salt,
	})
	_, err := srv.sendContainer(setupCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
		{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 1, Bytes: len(nsBody1), Body: nsBody1},
		{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 2, Bytes: len(ackBody), Body: ackBody},
		{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 3, Bytes: len(nsBody2), Body: nsBody2},
	})
	a.NoError(err)
	// Waiting for both OnSession calls guarantees NotifyAcks ran before ForceClose.
	handler.waitSessions(t, 2, 5*time.Second)

	conn.closeConn()

	var bindErr error
	select {
	case bindErr = <-bindErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("bindTempAuthKey did not exit after closeConn")
	}

	a.ErrorIs(bindErr, rpc.ErrResultLost, "must hit rpc.Engine post-ack ErrResultLost path")
	a.ErrorIs(bindErr, context.Canceled)

	// Verify real ErrResultLost normalizes cleanly to both readLoop io.EOF and
	// outer DeadlineExceeded without leaking ErrResultLost or Canceled.
	gotEOF := normalizeBindError(bindErr, nil, fmt.Errorf("task readLoop: read: %w", io.EOF), true)
	a.ErrorIs(gotEOF, io.EOF)
	a.NotErrorIs(gotEOF, rpc.ErrResultLost)
	a.NotErrorIs(gotEOF, context.Canceled)

	gotDeadline := normalizeBindError(bindErr, context.DeadlineExceeded, context.Canceled, true)
	a.ErrorIs(gotDeadline, context.DeadlineExceeded)
	a.NotErrorIs(gotDeadline, rpc.ErrResultLost)
	a.NotErrorIs(gotDeadline, context.Canceled)

	loopCancel()
	<-ackDone
	<-readDone
	srv.waitReader(t, 3*time.Second)
}

func TestRunAckLoop_PreBindDeduplicationAndCap(t *testing.T) {
	t.Parallel()
	t.Run("dedup_and_cap_flush", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		clk := neo.NewTime(testutil.Date())
		key := crypto.Key{21}.WithID()
		rawClient, serverConn := transport.Intermediate.Pipe()
		clientConn := &trackingTransportConn{Conn: rawClient}
		defer func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		}()

		const batchSize = 256
		c := &Conn{
			conn:         clientConn,
			clock:        clk,
			rand:         rand.Reader,
			cipher:       crypto.NewClientCipher(rand.Reader),
			log:          log.For(log.Nop),
			messageID:    proto.NewMessageIDGen(clk.Now),
			authKey:      key,
			sessionID:    42,
			salt:         7,
			ackSendChan:  make(chan int64),
			ackBatchSize: batchSize,
			ackInterval:  time.Hour,
		}

		srvCipher := crypto.NewServerCipher(rand.Reader)
		var (
			ackMux sync.Mutex
			ackIDs []int64
		)
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			for {
				var in bin.Buffer
				if err := serverConn.Recv(context.Background(), &in); err != nil {
					return
				}
				dec, err := srvCipher.DecryptFromBuffer(key, &in)
				if err != nil {
					return
				}
				var ack mt.MsgsAck
				if err := ack.Decode(&bin.Buffer{Buf: dec.Data()}); err != nil {
					return
				}
				ackMux.Lock()
				ackIDs = append(ackIDs, ack.MsgIDs...)
				ackMux.Unlock()
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sendReady := make(chan struct{})
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.runAckLoop(ctx, sendReady)
		}()

		const totalUnique = maxPendingBindAcks + 128
		want := make([]int64, 0, maxPendingBindAcks)
		sendOne := func(id int64) {
			select {
			case c.ackSendChan <- id:
			case <-time.After(time.Second):
				t.Fatalf("ackSendChan blocked at id=%d while pre-bind draining", id)
			}
		}
		for i := range totalUnique {
			id := int64((i+1)*4 + 3)
			sendOne(id)
			if i < maxPendingBindAcks {
				want = append(want, id)
			}
			// Inject duplicates both before and after hitting the cap.
			if i%16 == 0 {
				sendOne(id)
			}
		}

		// Zero writes before sendReady closes, even though ackBatchSize was exceeded.
		a.Zero(clientConn.encSendCount.Load(), "must not flush staged acks before sendReady")

		close(sendReady)

		a.Eventually(func() bool {
			ackMux.Lock()
			defer ackMux.Unlock()
			return len(ackIDs) == maxPendingBindAcks
		}, 3*time.Second, 5*time.Millisecond)

		ackMux.Lock()
		got := append([]int64(nil), ackIDs...)
		ackMux.Unlock()
		a.Equal(want, got, "must flush exact deduplicated pre-bind ids up to cap in order")

		cancel()
		select {
		case err := <-loopDone:
			a.ErrorIs(err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("runAckLoop did not exit after cancel")
		}
		_ = clientConn.Close()
		<-srvDone
	})

	t.Run("flush_on_interval_after_bind", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		baseClk := neo.NewTime(testutil.Date())
		tickerReady := make(chan struct{}, 1)
		clk := &tickerNotifyClock{Time: baseClk, tickerReady: tickerReady}
		key := crypto.Key{24}.WithID()
		rawClient, serverConn := transport.Intermediate.Pipe()
		clientConn := &trackingTransportConn{Conn: rawClient}
		defer func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		}()

		c := &Conn{
			conn:         clientConn,
			clock:        clk,
			rand:         rand.Reader,
			cipher:       crypto.NewClientCipher(rand.Reader),
			log:          log.For(log.Nop),
			messageID:    proto.NewMessageIDGen(clk.Now),
			authKey:      key,
			sessionID:    43,
			salt:         9,
			ackSendChan:  make(chan int64),
			ackBatchSize: 20,
			ackInterval:  15 * time.Second,
		}

		srvCipher := crypto.NewServerCipher(rand.Reader)
		var (
			ackMux sync.Mutex
			ackIDs []int64
		)
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			for {
				var in bin.Buffer
				if err := serverConn.Recv(context.Background(), &in); err != nil {
					return
				}
				dec, err := srvCipher.DecryptFromBuffer(key, &in)
				if err != nil {
					return
				}
				var ack mt.MsgsAck
				if err := ack.Decode(&bin.Buffer{Buf: dec.Data()}); err != nil {
					return
				}
				ackMux.Lock()
				ackIDs = append(ackIDs, ack.MsgIDs...)
				ackMux.Unlock()
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sendReady := make(chan struct{})
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.runAckLoop(ctx, sendReady)
		}()

		id1 := int64(103)
		id2 := int64(107)
		c.ackSendChan <- id1
		c.ackSendChan <- id1 // duplicate
		c.ackSendChan <- id2

		// Advancing clock past AckInterval during pre-bind must not send.
		baseClk.Travel(20 * time.Second)
		a.Zero(clientConn.encSendCount.Load(), "must not flush on interval before sendReady")

		// Below ackBatchSize (2 < 20): opening sendReady arms the interval
		// ticker without an immediate wire write (preserves handshake wire).
		close(sendReady)
		select {
		case <-tickerReady:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ackLoop ticker")
		}

		a.Zero(clientConn.encSendCount.Load(), "below batch size must wait for ackInterval after sendReady")

		baseClk.Travel(15 * time.Second)
		a.Eventually(func() bool {
			ackMux.Lock()
			defer ackMux.Unlock()
			return len(ackIDs) == 2
		}, 3*time.Second, 5*time.Millisecond)

		ackMux.Lock()
		got := append([]int64(nil), ackIDs...)
		ackMux.Unlock()
		a.Equal([]int64{id1, id2}, got)

		cancel()
		select {
		case err := <-loopDone:
			a.ErrorIs(err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("runAckLoop did not exit after cancel")
		}
		_ = clientConn.Close()
		<-srvDone
	})

	t.Run("pfs_staged_flush_write_error_stops_immediately", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		clk := neo.NewTime(testutil.Date())
		errBroken := errors.New("broken write pipe")
		failConn := &failingTransportConn{sendErr: errBroken}

		c := &Conn{
			conn:         failConn,
			clock:        clk,
			rand:         rand.Reader,
			cipher:       crypto.NewClientCipher(rand.Reader),
			log:          log.For(log.Nop),
			messageID:    proto.NewMessageIDGen(clk.Now),
			authKey:      crypto.Key{25}.WithID(),
			sessionID:    44,
			salt:         10,
			ackSendChan:  make(chan int64),
			ackBatchSize: 2,
			ackInterval:  time.Hour,
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sendReady := make(chan struct{})
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.runAckLoop(ctx, sendReady)
		}()

		// Stage 3 full batches (6 unique IDs) before bind completes.
		for i := range 6 {
			c.ackSendChan <- int64((i+1)*4 + 3)
		}
		close(sendReady)

		select {
		case err := <-loopDone:
			a.ErrorIs(err, errBroken, "PFS staged flush write error must propagate to group")
		case <-time.After(3 * time.Second):
			t.Fatal("runAckLoop did not return on PFS staged flush write error")
		}
		a.Equal(int32(1), failConn.sendCalls.Load(), "must stop after first failed batch without sending remaining batches")
	})

	t.Run("non_pfs_write_error_keeps_legacy_behavior", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		clk := neo.NewTime(testutil.Date())
		failConn := &failingTransportConn{sendErr: errors.New("transient write failure")}

		c := &Conn{
			conn:         failConn,
			clock:        clk,
			rand:         rand.Reader,
			cipher:       crypto.NewClientCipher(rand.Reader),
			log:          log.For(log.Nop),
			messageID:    proto.NewMessageIDGen(clk.Now),
			authKey:      crypto.Key{26}.WithID(),
			sessionID:    45,
			salt:         11,
			ackSendChan:  make(chan int64),
			ackBatchSize: 1,
			ackInterval:  time.Hour,
		}

		ctx, cancel := context.WithCancel(context.Background())
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.ackLoop(ctx)
		}()

		// Send two batches; non-PFS mode logs and keeps running until ctx cancel.
		c.ackSendChan <- 103
		c.ackSendChan <- 107
		a.Eventually(func() bool {
			return failConn.sendCalls.Load() == 2
		}, 3*time.Second, 5*time.Millisecond)

		cancel()
		select {
		case err := <-loopDone:
			a.ErrorIs(err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("non-PFS ackLoop did not exit on cancel")
		}
	})

	t.Run("negative_ack_settings_fallback_to_defaults", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		baseClk := neo.NewTime(testutil.Date())
		tickerReady := make(chan struct{}, 1)
		clk := &tickerNotifyClock{Time: baseClk, tickerReady: tickerReady}
		key := crypto.Key{27}.WithID()
		rawClient, serverConn := transport.Intermediate.Pipe()
		clientConn := &trackingTransportConn{Conn: rawClient}
		defer func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		}()

		c := &Conn{
			conn:         clientConn,
			clock:        clk,
			rand:         rand.Reader,
			cipher:       crypto.NewClientCipher(rand.Reader),
			log:          log.For(log.Nop),
			messageID:    proto.NewMessageIDGen(clk.Now),
			authKey:      key,
			sessionID:    46,
			salt:         12,
			ackSendChan:  make(chan int64),
			ackBatchSize: -3,
			ackInterval:  -time.Second,
		}

		srvCipher := crypto.NewServerCipher(rand.Reader)
		var (
			ackMux sync.Mutex
			ackIDs []int64
		)
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			for {
				var in bin.Buffer
				if err := serverConn.Recv(context.Background(), &in); err != nil {
					return
				}
				dec, err := srvCipher.DecryptFromBuffer(key, &in)
				if err != nil {
					return
				}
				var ack mt.MsgsAck
				if err := ack.Decode(&bin.Buffer{Buf: dec.Data()}); err != nil {
					return
				}
				ackMux.Lock()
				ackIDs = append(ackIDs, ack.MsgIDs...)
				ackMux.Unlock()
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sendReady := make(chan struct{})
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.runAckLoop(ctx, sendReady)
		}()

		c.ackSendChan <- 203
		c.ackSendChan <- 207
		close(sendReady)

		select {
		case <-tickerReady:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for fallback default ticker")
		}
		// Fallback defaultAckBatchSize=20 means 2 IDs wait for defaultAckInterval=15s.
		a.Zero(clientConn.encSendCount.Load(), "negative batch size must fall back to default 20")

		baseClk.Travel(defaultAckInterval)
		a.Eventually(func() bool {
			ackMux.Lock()
			defer ackMux.Unlock()
			return len(ackIDs) == 2
		}, 3*time.Second, 5*time.Millisecond)

		cancel()
		select {
		case err := <-loopDone:
			a.ErrorIs(err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("runAckLoop did not exit after cancel")
		}
		_ = clientConn.Close()
		<-srvDone
	})

	t.Run("discard_on_cancel_no_session_race", func(t *testing.T) {
		t.Parallel()
		a := require.New(t)
		clk := neo.NewTime(testutil.Date())
		c := &Conn{
			clock:        clk,
			log:          log.For(log.Nop),
			authKey:      crypto.Key{22}.WithID(),
			permKey:      crypto.Key{23}.WithID(),
			sessionID:    99,
			salt:         8,
			ackSendChan:  make(chan int64),
			ackBatchSize: 1,
			ackInterval:  time.Millisecond,
		}

		ctx, cancel := context.WithCancel(context.Background())
		sendReady := make(chan struct{})
		loopDone := make(chan error, 1)
		go func() {
			loopDone <- c.runAckLoop(ctx, sendReady)
		}()

		for i := range 64 {
			select {
			case c.ackSendChan <- int64((i%16+1)*4 + 3):
			case <-time.After(time.Second):
				t.Fatal("ackSendChan blocked during pre-bind")
			}
		}

		// Concurrent dropPFSKeys + cancel without closing sendReady must not
		// race on session state or touch transport (c.conn is nil).
		c.dropPFSKeys()
		cancel()

		select {
		case err := <-loopDone:
			a.ErrorIs(err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Fatal("runAckLoop did not exit on cancel")
		}
	})
}

func TestRunPFS_BindTempAuthKey_ContainerWithOddSeqnoDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	a := require.New(t)
	rsaKey := testPFSRSAKey()
	perm := crypto.Key{9}.WithID()
	clk := neo.NewTime(testutil.Date())
	logs, logger := newObservedLogger()

	rawClient, serverConn := transport.Intermediate.Pipe()
	clientConn := &trackingTransportConn{Conn: rawClient}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	srvCh := make(chan *pfsBindServer, 1)
	srvErrCh := make(chan error, 1)
	go func() {
		srv, err := startPFSBindServer(ctx, serverConn, rsaKey, clk)
		if err != nil {
			srvErrCh <- err
			return
		}
		srvCh <- srv
	}()

	conn := New(func(context.Context) (transport.Conn, error) {
		return clientConn, nil
	}, Options{
		DC:         2,
		EnablePFS:  true,
		PermKey:    perm,
		PublicKeys: []exchange.PublicKey{rsaKey.Public()},
		Clock:      clk,
		Logger:     logger,
	})

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	callbackRan := make(chan struct{})
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- conn.Run(runCtx, func(context.Context) error {
			close(callbackRan)
			runCancel()
			return nil
		})
	}()

	var srv *pfsBindServer
	select {
	case srv = <-srvCh:
	case err := <-srvErrCh:
		t.Fatalf("server exchange failed: %v", err)
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before exchange: %v", err)
	}

	var bindReq pfsBindReqInfo
	select {
	case bindReq = <-srv.bindCh:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before bind: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for bind: %v", ctx.Err())
	}

	srv.bindReplied.Store(true)
	nsBody := encodeTestMsg(t, &mt.NewSessionCreated{
		FirstMsgID: bindReq.msgID,
		UniqueID:   1,
		ServerSalt: bindReq.salt,
	})
	boolBody := encodeTestMsg(t, &tg.BoolTrue{})
	resBody := encodeTestMsg(t, &proto.Result{
		RequestMessageID: bindReq.msgID,
		Result:           boolBody,
	})
	_, err := srv.sendContainer(ctx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
		{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 1, Bytes: len(nsBody), Body: nsBody},
		{ID: srv.msgIDs.New(proto.MessageServerResponse), SeqNo: 3, Bytes: len(resBody), Body: resBody},
	})
	a.NoError(err)

	select {
	case <-callbackRan:
	case err := <-runErrCh:
		t.Fatalf("Conn.Run exited before userCallback: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("bindTempAuthKey deadlocked on odd-seqno container")
	}

	var runErr error
	select {
	case runErr = <-runErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Conn.Run did not exit promptly after callback")
	}

	assertConnStoppedCleanly(t, conn, clientConn, logs)
	srv.waitReader(t, 3*time.Second)
	a.Empty(srv.snapshotAcks(), "normal default-threshold handshake must not emit premature msgs_ack")
	if runErr != nil {
		a.ErrorIs(runErr, context.Canceled)
	}
}

func TestRunPFS_BindTempAuthKey_OddSeqnoNewSessionThenEOFReturnsPromptly(t *testing.T) {
	t.Parallel()
	rsaKey := testPFSRSAKey()

	cases := []struct {
		name     string
		withAck  bool
		permSeed byte
	}{
		{name: "b1_eof_without_server_ack", withAck: false, permSeed: 10},
		{name: "b2_eof_after_server_ack_and_new_session", withAck: true, permSeed: 14},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := require.New(t)
			perm := crypto.Key{tc.permSeed}.WithID()
			clk := neo.NewTime(testutil.Date())
			logs, logger := newObservedLogger()

			// Use a real loopback TCP pair rather than net.Pipe so peer close
			// delivers a genuine TCP FIN (io.EOF) instead of ErrClosedPipe.
			rawClient, serverConn := newTestTCPTransportPair(t)
			clientConn := &trackingTransportConn{Conn: rawClient}

			// Separate generous setup/exchange budget (for -race -cpu=1 DH
			// contention) from the strict 3s post-FIN exit assertion below.
			setupCtx, setupCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer setupCancel()

			srvCh := make(chan *pfsBindServer, 1)
			srvErrCh := make(chan error, 1)
			go func() {
				srv, err := startPFSBindServer(setupCtx, serverConn, rsaKey, clk)
				if err != nil {
					srvErrCh <- err
					return
				}
				srvCh <- srv
			}()

			handler := newSessionSignalHandler()
			conn := New(func(context.Context) (transport.Conn, error) {
				return clientConn, nil
			}, Options{
				DC:            2,
				EnablePFS:     true,
				PermKey:       perm,
				PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
				Clock:         clk,
				Handler:       handler,
				RetryInterval: time.Hour,
				Logger:        logger,
			})

			runErrCh := make(chan error, 1)
			go func() {
				runErrCh <- conn.Run(setupCtx, func(context.Context) error {
					return errors.New("unexpected callback after EOF during bind")
				})
			}()

			var srv *pfsBindServer
			select {
			case srv = <-srvCh:
			case err := <-srvErrCh:
				t.Fatalf("server exchange failed: %v", err)
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited before exchange: %v", err)
			}

			var bindReq pfsBindReqInfo
			select {
			case bindReq = <-srv.bindCh:
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited before bind: %v", err)
			case <-setupCtx.Done():
				t.Fatalf("timed out waiting for bind: %v", setupCtx.Err())
			}

			if !tc.withAck {
				_, err := srv.sendEnc(setupCtx, bindReq.salt, bindReq.sessionID, proto.MessageFromServer, 1, &mt.NewSessionCreated{
					FirstMsgID: bindReq.msgID,
					UniqueID:   2,
					ServerSalt: bindReq.salt,
				})
				a.NoError(err)
			} else {
				// Deliver new_session_created (odd) + server msgs_ack for the
				// bind request + trailing new_session_created (odd) in one
				// sequential container; waiting for the second OnSession proves
				// NotifyAcks ran before TCP FIN arrives.
				nsBody1 := encodeTestMsg(t, &mt.NewSessionCreated{
					FirstMsgID: bindReq.msgID,
					UniqueID:   21,
					ServerSalt: bindReq.salt,
				})
				ackBody := encodeTestMsg(t, &mt.MsgsAck{
					MsgIDs: []int64{bindReq.msgID},
				})
				nsBody2 := encodeTestMsg(t, &mt.NewSessionCreated{
					FirstMsgID: bindReq.msgID,
					UniqueID:   22,
					ServerSalt: bindReq.salt,
				})
				_, err := srv.sendContainer(setupCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 1, Bytes: len(nsBody1), Body: nsBody1},
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 2, Bytes: len(ackBody), Body: ackBody},
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 3, Bytes: len(nsBody2), Body: nsBody2},
				})
				a.NoError(err)
				handler.waitSessions(t, 2, 5*time.Second)
			}

			a.NoError(srv.closeConn())

			var runErr error
			select {
			case runErr = <-runErrCh:
			case <-time.After(3 * time.Second):
				t.Fatal("Conn.Run deadlocked after TCP FIN during bindTempAuthKey")
			}

			assertConnStoppedCleanly(t, conn, clientConn, logs)
			srv.waitReader(t, 3*time.Second)

			a.Error(runErr)
			a.NotErrorIs(runErr, context.DeadlineExceeded, "TCP EOF during bind must fail promptly")
			a.NotErrorIs(runErr, context.Canceled, "must surface readLoop underlying error rather than spurious context.Canceled")
			a.NotErrorIs(runErr, rpc.ErrEngineClosed, "must surface readLoop underlying error rather than rpc.ErrEngineClosed")
			a.NotErrorIs(runErr, rpc.ErrResultLost, "must surface readLoop underlying error rather than rpc.ErrResultLost")
			a.ErrorIs(runErr, io.EOF, "must preserve underlying io.EOF from readLoop")
			a.Empty(srv.snapshotAcks(), "failed bind must not emit msgs_ack")
		})
	}
}

func TestRunPFS_BindTempAuthKey_OuterContextDoneReturnsPromptly(t *testing.T) {
	t.Parallel()
	rsaKey := testPFSRSAKey()

	cases := []struct {
		name      string
		finishErr error
		withAck   bool
		permSeed  byte
	}{
		{name: "cancel_before_server_ack", finishErr: context.Canceled, withAck: false, permSeed: 12},
		{name: "cancel_after_server_ack", finishErr: context.Canceled, withAck: true, permSeed: 15},
		{name: "deadline_before_server_ack", finishErr: context.DeadlineExceeded, withAck: false, permSeed: 16},
		{name: "deadline_after_server_ack", finishErr: context.DeadlineExceeded, withAck: true, permSeed: 17},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := require.New(t)
			perm := crypto.Key{tc.permSeed}.WithID()
			clk := neo.NewTime(testutil.Date())
			logs, logger := newObservedLogger()

			rawClient, serverConn := transport.Intermediate.Pipe()
			clientConn := &trackingTransportConn{Conn: rawClient}

			srvCtx, srvCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer srvCancel()

			srvCh := make(chan *pfsBindServer, 1)
			srvErrCh := make(chan error, 1)
			go func() {
				srv, err := startPFSBindServer(srvCtx, serverConn, rsaKey, clk)
				if err != nil {
					srvErrCh <- err
					return
				}
				srvCh <- srv
			}()

			handler := newSessionSignalHandler()
			conn := New(func(context.Context) (transport.Conn, error) {
				return clientConn, nil
			}, Options{
				DC:            2,
				EnablePFS:     true,
				PermKey:       perm,
				PublicKeys:    []exchange.PublicKey{rsaKey.Public()},
				Clock:         clk,
				Handler:       handler,
				RetryInterval: time.Hour,
				Logger:        logger,
			})

			runCtx := newManualContext()
			defer runCtx.finish(context.Canceled)

			runErrCh := make(chan error, 1)
			go func() {
				runErrCh <- conn.Run(runCtx, func(context.Context) error {
					return errors.New("unexpected callback after outer context done during bind")
				})
			}()

			var srv *pfsBindServer
			select {
			case srv = <-srvCh:
			case err := <-srvErrCh:
				t.Fatalf("server exchange failed: %v", err)
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited before exchange: %v", err)
			}

			var bindReq pfsBindReqInfo
			select {
			case bindReq = <-srv.bindCh:
			case err := <-runErrCh:
				t.Fatalf("Conn.Run exited before auth.bindTempAuthKey arrived: %v", err)
			case <-srvCtx.Done():
				t.Fatalf("timed out waiting for auth.bindTempAuthKey: %v", srvCtx.Err())
			}

			if tc.withAck {
				// Deliver server msgs_ack + new_session_created in a sequential
				// container so NotifyAcks runs before triggering outer ctx done.
				ackBody := encodeTestMsg(t, &mt.MsgsAck{MsgIDs: []int64{bindReq.msgID}})
				nsBody := encodeTestMsg(t, &mt.NewSessionCreated{
					FirstMsgID: bindReq.msgID,
					UniqueID:   31,
					ServerSalt: bindReq.salt,
				})
				_, err := srv.sendContainer(srvCtx, bindReq.salt, bindReq.sessionID, 4, []proto.Message{
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 2, Bytes: len(ackBody), Body: ackBody},
					{ID: srv.msgIDs.New(proto.MessageFromServer), SeqNo: 1, Bytes: len(nsBody), Body: nsBody},
				})
				a.NoError(err)
				handler.waitSessions(t, 1, 5*time.Second)
			}

			runCtx.finish(tc.finishErr)

			var runErr error
			select {
			case runErr = <-runErrCh:
			case <-time.After(3 * time.Second):
				_ = clientConn.Close()
				_ = serverConn.Close()
				t.Fatal("Conn.Run deadlocked after outer context done during bindTempAuthKey")
			}

			assertConnStoppedCleanly(t, conn, clientConn, logs)
			srv.waitReader(t, 3*time.Second)

			a.ErrorIs(runErr, tc.finishErr)
			if errors.Is(tc.finishErr, context.DeadlineExceeded) {
				a.NotErrorIs(runErr, context.Canceled)
			}
			a.NotErrorIs(runErr, rpc.ErrEngineClosed)
			a.NotErrorIs(runErr, rpc.ErrResultLost)
			a.Empty(srv.snapshotAcks())
		})
	}
}
