package uploader

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/telegram/uploader/source"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
)

type mockClient struct {
	err bool

	// Received parts by number.
	mux   sync.Mutex
	parts map[int][]byte
}

func newMockClient(err bool) *mockClient {
	return &mockClient{
		err:   err,
		parts: map[int][]byte{},
	}
}

var testErr = testutil.TestError()

func (m *mockClient) write(part int, data []byte) error {
	m.mux.Lock()
	defer m.mux.Unlock()
	if part < 0 || part >= partsLimit {
		return errors.Errorf("invalid part %d", part)
	}
	m.parts[part] = append([]byte(nil), data...)
	return nil
}

// Bytes returns the uploaded file: parts are sent in any order, all but the
// last one of the same size.
func (m *mockClient) Bytes() ([]byte, error) {
	m.mux.Lock()
	defer m.mux.Unlock()
	var out []byte
	for i := range len(m.parts) {
		p, ok := m.parts[i]
		if !ok {
			return nil, errors.Errorf("part %d is missing", i)
		}
		if i < len(m.parts)-1 && len(p) != len(m.parts[0]) {
			return nil, errors.Errorf("part %d has size %d, want %d", i, len(p), len(m.parts[0]))
		}
		out = append(out, p...)
	}
	return out, nil
}

func (m *mockClient) UploadSaveFilePart(ctx context.Context, request *tg.UploadSaveFilePartRequest) (bool, error) {
	if m.err {
		return false, testErr
	}

	if err := m.write(request.FilePart, request.Bytes); err != nil {
		return false, err
	}

	return true, nil
}

func (m *mockClient) UploadSaveBigFilePart(ctx context.Context, request *tg.UploadSaveBigFilePartRequest) (bool, error) {
	if m.err {
		return false, testErr
	}

	if err := m.write(request.FilePart, request.Bytes); err != nil {
		return false, err
	}

	return true, nil
}

type mockSource struct {
	name string
	data *bytes.Reader
}

func (m mockSource) Open(ctx context.Context, u *url.URL) (source.RemoteFile, error) {
	return m, nil
}

func (m mockSource) Read(p []byte) (n int, err error) {
	return m.data.Read(p)
}

func (m mockSource) Close() error {
	return nil
}

func (m mockSource) Name() string {
	return m.name
}

func (m mockSource) Size() int64 {
	return m.data.Size()
}

func TestUploaderFromReaderSize(t *testing.T) {
	for _, reader := range []io.Reader{
		bytes.NewBufferString("xab"), bytes.NewReader([]byte("xab")), strings.NewReader("xab"),
	} {
		_, err := io.CopyN(io.Discard, reader, 1)
		require.NoError(t, err)
		file, err := NewUploader(newMockClient(false)).FromReader(context.Background(), "file", reader)
		require.NoError(t, err)
		require.IsType(t, &tg.InputFile{}, file)
		require.Equal(t, "187ef4436122d1cc2f40dc2b92f0eba0", file.(*tg.InputFile).MD5Checksum)
	}

	stream := struct{ io.Reader }{strings.NewReader("ab")}
	file, err := NewUploader(newMockClient(false)).FromReader(context.Background(), "file", stream)
	require.NoError(t, err)
	require.IsType(t, &tg.InputFileBig{}, file)
}

func TestUploader_autoPartSize(t *testing.T) {
	ctx := context.Background()
	const mb = 1024 * 1024

	// tinyData stands in for a large file: the negotiated part size and parts
	// count are derived from the declared total size, not from the bytes read,
	// so we can exercise the part-size logic without allocating gigabytes.
	tinyData := []byte{1, 2, 3}

	t.Run("GrowsForLargeFile", func(t *testing.T) {
		u := NewUploader(newMockClient(false))
		// ~1.5 GB would need >3999 parts at the default 128 KB part size and
		// previously failed with FILE_PARTS_INVALID.
		up := NewUpload("big.bin", bytes.NewReader(tinyData), 1536*mb)

		_, err := u.Upload(ctx, up)
		require.NoError(t, err)
		require.Equal(t, MaximumPartSize, up.partSize, "part size must grow")
		require.Equal(t, defaultPartSize, u.partSize, "shared uploader part size must not change")
		require.LessOrEqual(t, up.totalParts, partsLimit, "parts must stay within limit")
	})

	t.Run("KeepsDefaultForSmallFile", func(t *testing.T) {
		u := NewUploader(newMockClient(false))
		up := NewUpload("small.bin", bytes.NewReader(tinyData), int64(len(tinyData)))
		_, err := u.Upload(ctx, up)
		require.NoError(t, err)
		require.Equal(t, defaultPartSize, up.partSize)
		require.Equal(t, defaultPartSize, u.partSize)
	})

	t.Run("RespectsExplicitPartSize", func(t *testing.T) {
		u := NewUploader(newMockClient(false)).WithPartSize(defaultPartSize)
		// Even for a large declared size, explicit part size must be kept.
		up := NewUpload("big.bin", bytes.NewReader(tinyData), 1536*mb)

		_, err := u.Upload(ctx, up)
		require.NoError(t, err)
		require.Equal(t, defaultPartSize, up.partSize, "explicit part size must not change")
		require.Equal(t, defaultPartSize, u.partSize, "explicit part size must not change")
	})

	t.Run("UnaffectedForStream", func(t *testing.T) {
		u := NewUploader(newMockClient(false))
		// Unknown size (streamed upload): cannot compute, default is kept.
		_, err := u.FromReader(ctx, "stream.bin", struct{ io.Reader }{bytes.NewReader(tinyData)})
		require.NoError(t, err)
		require.Equal(t, defaultPartSize, u.partSize)
	})

	t.Run("ConcurrentReuseKeepsConsistentPartSize", func(t *testing.T) {
		// The same Uploader must be usable concurrently: one upload growing its
		// part size must not affect another upload in flight.
		u := NewUploader(newMockClient(false))

		small := NewUpload("small.bin", bytes.NewReader(tinyData), int64(len(tinyData)))
		big := NewUpload("big.bin", bytes.NewReader(tinyData), 1536*mb)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := u.Upload(ctx, small)
			require.NoError(t, err)
		}()
		go func() {
			defer wg.Done()
			_, err := u.Upload(ctx, big)
			require.NoError(t, err)
		}()
		wg.Wait()

		require.Equal(t, defaultPartSize, small.partSize)
		require.Equal(t, MaximumPartSize, big.partSize)
		require.Equal(t, defaultPartSize, u.partSize, "shared uploader part size must not change")
	})
}

func TestUploader(t *testing.T) {
	ctx := context.Background()

	testData := make([]byte, 15*1024*1024)
	if _, err := io.ReadFull(rand.Reader, testData); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		data []byte
		err  bool
	}{
		{"5b", []byte{1, 2, 3, 4, 5}, false},
		{strconv.Itoa(defaultPartSize) + "b", bytes.Repeat([]byte{1}, defaultPartSize), false},
		{strconv.Itoa(len(testData)) + "b", testData, false},
		{"Error", []byte{1, 2, 3, 4, 5}, true},
	}

	ways := []struct {
		name   string
		action func(b *Uploader, data []byte) error
	}{
		{"FromReader", func(b *Uploader, data []byte) error {
			if len(data) == len(testData) {
				b = b.WithPartSize(16384)
			}
			_, err := b.FromReader(ctx, "10.jpg", bytes.NewReader(data))
			return err
		}},
		{"FromBytes", func(b *Uploader, data []byte) error {
			if len(data) == len(testData) {
				b = b.WithPartSize(MaximumPartSize)
			}

			_, err := b.FromBytes(ctx, "10.jpg", data)
			return err
		}},
		{"FromFS", func(b *Uploader, data []byte) error {
			if len(data) == len(testData) {
				b = b.WithPartSize(MaximumPartSize)
			}

			_, err := b.FromFS(ctx, fstest.MapFS{
				"10.jpg": &fstest.MapFile{
					Data: data,
				},
			}, "10.jpg")
			return err
		}},
		{"FromURL", func(b *Uploader, data []byte) error {
			if len(data) == len(testData) {
				b = b.WithPartSize(MaximumPartSize)
			}
			b = b.WithSource(mockSource{
				name: "img.jpg",
				data: bytes.NewReader(data),
			})

			_, err := b.FromURL(ctx, "http://example.com")
			return err
		}},
	}

	options := []struct {
		name   string
		action func(b *Uploader) *Uploader
	}{
		{"Default", func(b *Uploader) *Uploader {
			return b
		}},
		{"OneThread", func(b *Uploader) *Uploader {
			return b.WithThreads(1)
		}},
		{"ManyThread", func(b *Uploader) *Uploader {
			return b.WithThreads(runtime.GOMAXPROCS(0))
		}},
	}

	for _, way := range ways {
		t.Run(way.name, func(t *testing.T) {
			for _, option := range options {
				t.Run(option.name, func(t *testing.T) {
					for _, test := range tests {
						t.Run(test.name, func(t *testing.T) {
							client := newMockClient(test.err)
							u := NewUploader(client)

							err := way.action(option.action(u), test.data)
							if test.err {
								require.Error(t, err)
								return
							}

							require.NoError(t, err)
							uploaded, err := client.Bytes()
							require.NoError(t, err)
							require.Truef(
								t, bytes.Equal(test.data, uploaded),
								"expected uploaded and given equal",
							)
						})
					}
				})
			}
		})
	}
}
