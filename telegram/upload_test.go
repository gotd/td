package telegram

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/mtproto"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/telegram/internal/manager"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

func TestClientUploader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s := &subConnsTestServer{
		exports: map[int]int{},
		block:   map[int]chan struct{}{},
		fail:    map[int]int{},
	}
	var (
		mux   sync.Mutex
		parts = map[int]struct{}{}
	)
	client := newMigrationClient(t, func(id int64, dc int, body bin.Encoder) (bin.Encoder, error) {
		if r, ok := body.(*tg.UploadSaveBigFilePartRequest); ok {
			mux.Lock()
			parts[r.FilePart] = struct{}{}
			mux.Unlock()
			return &tg.BoolTrue{}, nil
		}
		return s.handle(id, dc, body)
	})
	client.onTransfer = noopOnTransfer
	var raw crypto.Key
	raw[0] = 42
	client.session.Store(pool.Session{DC: 2, AuthKey: raw.WithID()})

	var created atomic.Int64
	create := client.create
	client.create = func(
		dial mtproto.Dialer,
		mode manager.ConnMode,
		appID int,
		opts mtproto.Options,
		connOpts manager.ConnOptions,
	) pool.Conn {
		created.Add(1)
		return create(dial, mode, appID, opts, connOpts)
	}

	u := client.Uploader()
	data := make([]byte, 12*1024*1024) // a big file: saveBigFilePart
	f, err := u.Upload(ctx, uploader.NewUpload("a.bin", bytes.NewReader(data), int64(len(data))))
	require.NoError(t, err)
	big, ok := f.(*tg.InputFileBig)
	require.True(t, ok, "%T", f)

	mux.Lock()
	require.Len(t, parts, big.Parts)
	mux.Unlock()
	require.Equal(t, 1, client.uploadPools.len(), "upload pool of the home DC")
	require.Positive(t, created.Load(), "parts go through pool connections")
	require.LessOrEqual(t, created.Load(), int64(defaultUploadPoolSize))
	require.Zero(t, s.exportCount(2), "home DC: primary session, no transfer")
}

func TestClientUploaderNotRunning(t *testing.T) {
	require.NotNil(t, (&Client{}).Uploader())
}
