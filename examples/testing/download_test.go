package testing

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

// A download served by a fake upload.getFile, with a FLOOD_WAIT on one
// part: the downloader waits and retries, the file comes out whole.
func TestDownloadWithFloodWait(t *testing.T) {
	file := bytes.Repeat([]byte("gotd"), 300_000) // 1.2 MB: several parts
	flooded := false
	api := tg.NewClient(tgmock.Invoker(func(req bin.Encoder) (bin.Encoder, error) {
		r, ok := req.(*tg.UploadGetFileRequest)
		if !ok {
			return nil, tgerr.New(400, "METHOD_INVALID")
		}
		if r.Offset > 0 && !flooded {
			flooded = true
			return nil, tgerr.New(420, "FLOOD_WAIT_0")
		}
		end := min(int(r.Offset)+r.Limit, len(file))
		part := []byte{}
		if int(r.Offset) < len(file) {
			part = file[r.Offset:end]
		}
		return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: part}, nil
	}))

	var out bytes.Buffer
	loc := &tg.InputDocumentFileLocation{ID: 1, AccessHash: 2, FileReference: []byte{3}}
	_, err := downloader.NewDownloader().Download(api, loc).Stream(context.Background(), &out)
	require.NoError(t, err)
	require.True(t, flooded)
	require.Equal(t, file, out.Bytes())
}
