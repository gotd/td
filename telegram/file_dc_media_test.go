package telegram

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/neo"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/internal/manager"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
)

// dialRecorder is a dcs.Resolver that records which kind of address each
// dial asked for.
type dialRecorder struct {
	mux   sync.Mutex
	kinds map[int][]string
}

func (r *dialRecorder) record(kind string, dc int) (transport.Conn, error) {
	r.mux.Lock()
	defer r.mux.Unlock()
	r.kinds[dc] = append(r.kinds[dc], kind)
	return nil, errors.New("not dialed in tests")
}

func (r *dialRecorder) Primary(_ context.Context, dc int, _ dcs.List) (transport.Conn, error) {
	return r.record("primary", dc)
}

func (r *dialRecorder) MediaOnly(_ context.Context, dc int, _ dcs.List) (transport.Conn, error) {
	return r.record("media", dc)
}

func (r *dialRecorder) CDN(_ context.Context, dc int, _ dcs.List) (transport.Conn, error) {
	return r.record("cdn", dc)
}

func (r *dialRecorder) of(dc int) []string {
	r.mux.Lock()
	defer r.mux.Unlock()
	return append([]string(nil), r.kinds[dc]...)
}

// newMediaTestClient returns a test client whose connections dial once
// through the dialer they were built with, so the resolver sees which
// addresses each pool uses.
//
// With fileDC set, upload.getFile on any other DC fails with FILE_MIGRATE to
// it; each DC answers getFile with its id.
func newMediaTestClient(t *testing.T, regularOnly bool, fileDC int) (*Client, *dialRecorder) {
	s := &subConnsTestServer{
		exports: map[int]int{},
		block:   map[int]chan struct{}{},
		fail:    map[int]int{},
	}
	client := newMigrationClient(t, func(id int64, dc int, body bin.Encoder) (bin.Encoder, error) {
		switch body.(type) {
		case *tg.UploadSaveFilePartRequest, *tg.UploadSaveBigFilePartRequest:
			return &tg.BoolTrue{}, nil
		}
		if _, ok := body.(*tg.UploadGetFileRequest); ok {
			if fileDC != 0 && dc != fileDC {
				return nil, tgerr.New(303, fmt.Sprintf("FILE_MIGRATE_%d", fileDC))
			}
			return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: []byte{byte(dc)}}, nil
		}
		return s.handle(id, dc, body)
	})
	client.onTransfer = noopOnTransfer
	rec := &dialRecorder{kinds: map[int][]string{}}
	client.resolver = rec
	create := client.create
	client.create = func(
		dial mtproto.Dialer,
		mode manager.ConnMode,
		appID int,
		opts mtproto.Options,
		connOpts manager.ConnOptions,
	) pool.Conn {
		if dial != nil {
			_, _ = dial(context.Background())
		}
		conn := create(dial, mode, appID, opts, connOpts)
		if c, ok := conn.(*migrateTestConn); ok {
			// Test connections store their config on init: keep the
			// addresses listed below.
			c.cfg = client.cfg.Load()
		}
		return conn
	}
	client.filePools.media = !regularOnly
	client.uploadPools.media = !regularOnly

	cfg := client.cfg.Load()
	cfg.DCOptions = append(cfg.DCOptions,
		tg.DCOption{ID: 3, IPAddress: "3"},
		tg.DCOption{ID: 4, IPAddress: "4"},
		tg.DCOption{ID: 4, IPAddress: "4m", MediaOnly: true},
		// A CDN DC with the media flag is not a media-only address of DC 5.
		tg.DCOption{ID: 5, IPAddress: "5"},
		tg.DCOption{ID: 5, IPAddress: "5c", MediaOnly: true, CDN: true},
	)
	client.cfg.Store(cfg)
	return client, rec
}

func getFileVia(ctx context.Context, t *testing.T, client *Client, dc int) {
	t.Helper()
	inv, err := client.FileDC(ctx, dc)
	require.NoError(t, err)
	r, err := tg.NewClient(inv).UploadGetFile(ctx, &tg.UploadGetFileRequest{
		Location: &tg.InputDocumentFileLocation{ID: 1},
		Limit:    1024,
	})
	require.NoError(t, err)
	require.Equal(t, byte(dc), r.(*tg.UploadFile).Bytes[0])
}

func TestClientFileDCMediaOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, rec := newMediaTestClient(t, false, 0)
	for _, dc := range []int{3, 4, 5} {
		getFileVia(ctx, t, client, dc)
	}
	require.Equal(t, []string{"media"}, rec.of(4), "DC 4 has a media-only address")
	require.Equal(t, []string{"primary"}, rec.of(3), "DC 3 has none")
	require.Equal(t, []string{"primary"}, rec.of(5), "a CDN address is not media-only")
}

func TestClientFileDCRegularOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, rec := newMediaTestClient(t, true, 0)
	getFileVia(ctx, t, client, 4)
	require.Equal(t, []string{"primary"}, rec.of(4))
}

func TestClientMediaOnlyNoAddresses(t *testing.T) {
	client, _ := newMediaTestClient(t, false, 0)

	_, err := client.MediaOnly(context.Background(), 3, 1)
	require.ErrorIs(t, err, ErrNoMediaOnly)

	inv, err := client.MediaOnly(context.Background(), 4, 1)
	require.NoError(t, err)
	require.NoError(t, inv.Close())
}

// downloadVia downloads a one-byte file with client.Download and returns it.
func downloadVia(ctx context.Context, t *testing.T, client *Client) []byte {
	t.Helper()
	var raw crypto.Key
	raw[0] = 42
	client.session.Store(pool.Session{DC: 2, AuthKey: raw.WithID()})

	var buf bytes.Buffer
	_, err := client.Download(&tg.InputDocumentFileLocation{ID: 1}).Stream(ctx, &buf)
	require.NoError(t, err)
	return buf.Bytes()
}

// withHomeMedia lists a media-only address of the home DC 2.
func withHomeMedia(client *Client) {
	cfg := client.cfg.Load()
	cfg.DCOptions = append(cfg.DCOptions, tg.DCOption{ID: 2, IPAddress: "2m", MediaOnly: true})
	client.cfg.Store(cfg)
}

func TestClientDownloadMediaOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("Home", func(t *testing.T) {
		client, rec := newMediaTestClient(t, false, 0)
		withHomeMedia(client)
		require.Equal(t, []byte{2}, downloadVia(ctx, t, client))
		require.Equal(t, []string{"media"}, rec.of(2))
	})
	t.Run("Migrate", func(t *testing.T) {
		client, rec := newMediaTestClient(t, false, 4)
		withHomeMedia(client)
		require.Equal(t, []byte{4}, downloadVia(ctx, t, client))
		require.Equal(t, []string{"media"}, rec.of(4), "FILE_MIGRATE to a DC with media-only addresses")
	})
	t.Run("RegularOnly", func(t *testing.T) {
		client, rec := newMediaTestClient(t, true, 0)
		client.fileRegularOnly = true
		withHomeMedia(client)
		require.Equal(t, []byte{2}, downloadVia(ctx, t, client))
		require.Empty(t, rec.of(2), "primary connection, no file pool")
	})
}

// failRunConn is a connection that fails at once, as one to unreachable
// addresses.
type failRunConn struct{ *migrateTestConn }

func (failRunConn) Run(context.Context) error { return errors.New("unreachable") }

func (failRunConn) Invoke(context.Context, bin.Encoder, bin.Decoder) error {
	return errors.New("unreachable")
}

// After the media-only addresses of a DC fail, its pool uses the regular
// ones; once mediaOnlyRetry has passed, media-only are tried again and the
// pool is replaced when they work.
func TestClientFileDCMediaRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, rec := newMediaTestClient(t, false, 0)
	client.migrationTimeout = time.Second
	now := time.Unix(1000, 0)
	clk := neo.NewTime(now)
	client.clock = clk

	var mediaDown atomic.Bool
	mediaDown.Store(true)
	create := client.create
	client.create = func(
		dial mtproto.Dialer,
		mode manager.ConnMode,
		appID int,
		opts mtproto.Options,
		connOpts manager.ConnOptions,
	) pool.Conn {
		conn := create(dial, mode, appID, opts, connOpts)
		kinds := rec.of(4)
		if c, ok := conn.(*migrateTestConn); ok && mediaDown.Load() &&
			len(kinds) > 0 && kinds[len(kinds)-1] == "media" && c.dc == 4 {
			return failRunConn{c}
		}
		return conn
	}

	getFileVia(ctx, t, client, 4)
	require.Equal(t, []string{"media", "primary"}, rec.of(4), "falls back to regular addresses")

	// Within mediaOnlyRetry: the fallback pool is used, no new dial.
	clk.Travel(mediaOnlyRetry / 2)
	getFileVia(ctx, t, client, 4)
	require.Equal(t, []string{"media", "primary"}, rec.of(4))

	// Media-only still down after mediaOnlyRetry: tried again in the
	// background, the fallback pool is kept.
	clk.Travel(mediaOnlyRetry)
	getFileVia(ctx, t, client, 4)
	require.Eventually(t, func() bool {
		client.filePools.mux.Lock()
		defer client.filePools.mux.Unlock()
		return !client.filePools.upgrading[4]
	}, 5*time.Second, 10*time.Millisecond)
	// The failing media-only pool may dial more than once before it closes.
	retried := rec.of(4)
	require.Equal(t, []string{"media", "primary", "media"}, retried[:3])
	for _, k := range retried[3:] {
		require.Equal(t, "media", k, "no new regular pool")
	}
	getFileVia(ctx, t, client, 4)

	// Media-only back: the pool is replaced by a media-only one.
	mediaDown.Store(false)
	clk.Travel(mediaOnlyRetry)
	client.filePools.mux.Lock()
	old := client.filePools.conns[4]
	client.filePools.mux.Unlock()
	getFileVia(ctx, t, client, 4)
	require.Eventually(t, func() bool {
		client.filePools.mux.Lock()
		defer client.filePools.mux.Unlock()
		_, fallback := client.filePools.fallback[4]
		return client.filePools.conns[4] != old && !fallback
	}, 5*time.Second, 10*time.Millisecond)
	final := rec.of(4)
	require.Equal(t, append(retried, "media"), final, "one media-only pool replaces the fallback")
	getFileVia(ctx, t, client, 4)
}

// Client.Uploader sends parts through the media-only addresses of the home
// DC, unless FileDCRegularOnly.
func TestClientUploaderMediaOnly(t *testing.T) {
	for _, regularOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("RegularOnly=%v", regularOnly), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			client, rec := newMediaTestClient(t, regularOnly, 0)
			withHomeMedia(client)
			data := make([]byte, 3*1024*1024)
			_, err := client.Uploader().Upload(ctx,
				uploader.NewUpload("a.bin", bytes.NewReader(data), int64(len(data))))
			require.NoError(t, err)
			want := "media"
			if regularOnly {
				want = "primary"
			}
			kinds := rec.of(2)
			require.NotEmpty(t, kinds)
			for _, k := range kinds {
				require.Equal(t, want, k)
			}
		})
	}
}
