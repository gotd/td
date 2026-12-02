package uploader

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/tg"
)

// blockingClient holds part requests until want of them are in flight at
// once.
type blockingClient struct {
	*mockClient
	want int

	mux      sync.Mutex
	inFlight int
	all      chan struct{}
}

func (c *blockingClient) wait(ctx context.Context) error {
	c.mux.Lock()
	c.inFlight++
	if c.inFlight == c.want {
		close(c.all)
	}
	c.mux.Unlock()
	select {
	case <-c.all:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *blockingClient) UploadSaveFilePart(ctx context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
	if err := c.wait(ctx); err != nil {
		return false, err
	}
	return c.mockClient.UploadSaveFilePart(ctx, req)
}

func (c *blockingClient) UploadSaveBigFilePart(ctx context.Context, req *tg.UploadSaveBigFilePartRequest) (bool, error) {
	if err := c.wait(ctx); err != nil {
		return false, err
	}
	return c.mockClient.UploadSaveBigFilePart(ctx, req)
}

// Parts of a small file are sent in parallel too, and its MD5 is of the whole
// file in order.
func TestUploaderSmallFileParallel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	data := bytes.Repeat([]byte("0123456789abcdef"), 8*defaultPartSize/16)
	client := &blockingClient{mockClient: newMockClient(false), want: 8, all: make(chan struct{})}
	file, err := NewUploader(client).FromBytes(ctx, "small.bin", data)
	require.NoError(t, err, "all 8 parts must be in flight at once")

	f, ok := file.(*tg.InputFile)
	require.True(t, ok, "small file")
	require.Equal(t, 8, f.Parts)
	sum := md5.Sum(data) // #nosec G401
	require.Equal(t, hex.EncodeToString(sum[:]), f.MD5Checksum)
	uploaded, err := client.Bytes()
	require.NoError(t, err)
	require.Equal(t, data, uploaded)
}

// By default, parts are sent as many at a time as fit into inFlightBudget.
func TestUploaderDefaultThreads(t *testing.T) {
	u := NewUploader(newMockClient(false))
	require.Equal(t, 64, u.uploadThreads(&Upload{partSize: defaultPartSize, totalParts: 80}))
	require.Equal(t, 3, u.uploadThreads(&Upload{partSize: defaultPartSize, totalParts: 3}))
	require.Equal(t, 16, u.uploadThreads(&Upload{partSize: MaximumPartSize, totalParts: -1}))
	require.Equal(t, 2, u.WithThreads(2).uploadThreads(&Upload{partSize: MaximumPartSize, totalParts: 100}))
}
