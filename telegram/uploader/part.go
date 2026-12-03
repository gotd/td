package uploader

import (
	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/constant"
)

// https://core.telegram.org/api/files#uploading-files
const (
	// Use upload.saveBigFilePart in case the full size of the file is more than 10 MB
	// and upload.saveFilePart for smaller files.
	bigFileLimit = constant.UploadMaxSmallSize

	// Each part should have a sequence number, file_part, with a value ranging from 0 to 3,999.
	partsLimit = constant.UploadMaxParts

	defaultPartSize = 128 * 1024 // 128 KB
	// inFlightBudget is how many bytes of parts are sent at a time by
	// default, as kMaxUploadPerSession of Telegram Desktop: it is the limit
	// of one connection. With 4 MiB or more in flight on one connection
	// Telegram may close it with transport error -429 (transport flood);
	// Telegram Desktop and Android spread more over several upload
	// connections, as telegram.Client.Uploader does.
	inFlightBudget = 1024 * 1024
	// The file’s binary content is then split into parts. All parts must have the same size (part_size)
	// and the following conditions must be met:

	// `part_size % 1024 = 0` (divisible by 1KB)
	paddingPartSize = constant.UploadPadding

	// MaximumPartSize is maximum size of single part.
	MaximumPartSize = constant.UploadMaxPartSize
)

func checkPartSize(partSize int) error {
	switch {
	case partSize == 0:
		return errors.New("is equal to zero")
	case partSize%paddingPartSize != 0:
		return errors.Errorf("%d is not divisible by %d", partSize, paddingPartSize)
	case MaximumPartSize%partSize != 0:
		return errors.Errorf("%d is not divisible by %d", MaximumPartSize, partSize)
	}

	return nil
}

func computeParts(partSize int, total int64) int {
	if total <= 0 {
		return 0
	}

	size := int64(partSize)
	parts := total / size
	if total%size != 0 {
		parts++
	}
	return int(parts)
}

// computePartSize returns the automatic part size for the given total size:
// MaximumPartSize for a big file or a stream of unknown (negative) size, as
// Telegram for Android (minUploadChunkSizeBig: each part costs about the same
// time on the server), which also keeps any file up to the size limit within
// partsLimit parts; defaultPartSize for a small one, which has at most 80
// parts of it.
//
// See https://core.telegram.org/api/files#uploading-files.
func computePartSize(total int64) int {
	if total < 0 || total > bigFileLimit {
		return MaximumPartSize
	}
	return defaultPartSize
}

func (u *Uploader) initUpload(upload *Upload, partSize int, pool *bin.Pool) error {
	big := upload.totalBytes > bigFileLimit
	totalParts := computeParts(partSize, upload.totalBytes)
	if !big && totalParts > partsLimit {
		return errors.Errorf(
			"part size is too small: total size = %d, part size = %d, %d / %d > %d",
			upload.totalBytes, partSize, upload.totalBytes, partSize, partsLimit,
		)
	}

	if upload.id == 0 {
		id, err := u.id()
		if err != nil {
			return errors.Wrap(err, "id generation")
		}

		upload.id = id
		upload.partSize = partSize
	} else if upload.partSize != partSize {
		return errors.Errorf(
			"previous upload has part size %d, but uploader size is %d",
			upload.partSize, partSize,
		)
	}

	upload.pool = pool
	upload.big = big
	upload.totalParts = totalParts
	return nil
}
