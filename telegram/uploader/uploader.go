package uploader

import (
	"context"
	"crypto/md5" // #nosec G501
	"encoding/hex"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/telegram/uploader/source"
	"github.com/gotd/td/tg"
)

// Uploader is Telegram file uploader.
type Uploader struct {
	rpc      Client
	id       func() (int64, error)
	partSize int
	// autoPartSize enables automatic part size computation based on file size.
	// Disabled when the part size is set explicitly via WithPartSize.
	autoPartSize bool
	pool         *bin.Pool
	threads      int
	progress     Progress
	src          source.Source
}

// NewUploader creates new Uploader.
func NewUploader(rpc Client) *Uploader {
	u := &Uploader{
		rpc: rpc,
		id: func() (int64, error) {
			return crypto.RandInt64(crypto.DefaultRand())
		},
		src:          source.NewHTTPSource(),
		autoPartSize: true,
	}
	u.setPartSize(defaultPartSize)
	return u
}

// setPartSize sets part size and (re)creates the buffer pool, without
// affecting the autoPartSize flag.
func (u *Uploader) setPartSize(partSize int) {
	u.partSize = partSize
	u.pool = bin.NewPool(partSize)
}

// WithProgress sets progress callback.
func (u *Uploader) WithProgress(progress Progress) *Uploader {
	u.progress = progress
	return u
}

// WithSource sets URL resolver to use.
func (u *Uploader) WithSource(src source.Source) *Uploader {
	u.src = src
	return u
}

// WithThreads sets how many parts of an upload are sent at a time.
//
// By default, as many parts as fit into 1 MiB, the limit of one connection
// in Telegram Desktop (kMaxUploadPerSession): the speed of an upload is
// about the bytes in flight divided by the round-trip time. More on one
// connection risks transport error -429 (transport flood), which closes
// it: to send more at a time, send through several connections, e.g.
// telegram.Client.Uploader.
func (u *Uploader) WithThreads(threads int) *Uploader {
	if threads > 0 {
		u.threads = threads
	}
	return u
}

// WithIDGenerator sets id generator.
func (u *Uploader) WithIDGenerator(cb func() (int64, error)) *Uploader {
	u.id = cb
	return u
}

// WithPartSize sets part size.
// Should be divisible by 1024.
// 524288 should be divisible by partSize.
//
// Setting part size explicitly disables automatic part size computation.
//
// See https://core.telegram.org/api/files#uploading-files.
func (u *Uploader) WithPartSize(partSize int) *Uploader {
	u.autoPartSize = false
	u.setPartSize(partSize)
	return u
}

// Upload uploads data from Upload object.
func (u *Uploader) Upload(ctx context.Context, upload *Upload) (tg.InputFileClass, error) {
	// Resolve the effective part size and pool for this upload without mutating
	// shared Uploader state, so the same Uploader can be used concurrently.
	partSize, pool := u.partSize, u.pool

	// Automatically grow part size for large files to keep the number of parts
	// within the limit, unless the part size was set explicitly.
	// See https://github.com/gotd/td/issues/816.
	if u.autoPartSize {
		if grown := computePartSize(upload.totalBytes); grown != partSize {
			partSize = grown
			pool = bin.NewPool(grown)
		}
	}

	if err := checkPartSize(partSize); err != nil {
		return nil, errors.Wrap(err, "invalid part size")
	}

	if err := u.initUpload(upload, partSize, pool); err != nil {
		return nil, err
	}
	if upload.totalBytes == -1 {
		upload.big = true
		upload.totalParts = -1
	}

	if !upload.big {
		return u.uploadSmall(ctx, upload)
	}

	return u.uploadBig(ctx, upload)
}

// uploadThreads returns how many parts of the upload are sent at a time.
func (u *Uploader) uploadThreads(upload *Upload) int {
	if u.threads > 0 {
		return u.threads
	}
	threads := max(1, inFlightBudget/upload.partSize)
	if upload.totalParts > 0 {
		threads = min(threads, upload.totalParts)
	}
	return threads
}

func (u *Uploader) uploadSmall(ctx context.Context, upload *Upload) (tg.InputFileClass, error) {
	h := md5.New() // #nosec G401
	if err := u.loop(ctx, u.uploadThreads(upload), upload, h); err != nil {
		return nil, err
	}

	return &tg.InputFile{
		ID:          upload.id,
		Parts:       int(upload.sentParts.Load()),
		Name:        upload.name,
		MD5Checksum: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func (u *Uploader) uploadBig(ctx context.Context, upload *Upload) (tg.InputFileClass, error) {
	if err := u.loop(ctx, u.uploadThreads(upload), upload, nil); err != nil {
		return nil, err
	}

	return &tg.InputFileBig{
		ID:    upload.id,
		Parts: int(upload.sentParts.Load()),
		Name:  upload.name,
	}, nil
}

func (u *Uploader) callback(ctx context.Context, state ProgressState) error {
	if u.progress != nil {
		return u.progress.Chunk(ctx, state)
	}

	return nil
}
