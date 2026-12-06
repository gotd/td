package downloader

import (
	"bytes"
	"context"
	"sort"
	"sync"

	"github.com/go-faster/errors"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrHashMismatch means that download hash verification was failed.
var ErrHashMismatch = errors.New("file hash mismatch")

type verifier struct {
	client schema

	// hashes is ordered queue consumed by reader.
	hashes []tg.FileHash
	// offset points to next hash window to request from server.
	offset int64
	// skip is the offset to start from: hash windows before it are skipped.
	skip int64
	// fetched is set once the server returned hashes, so the location is
	// valid and VOLUME_LOC_NOT_FOUND at offset means the end of the file.
	fetched bool
	mux     sync.Mutex
}

func newVerifier(client schema, hashes ...tg.FileHash) *verifier {
	r := make([]tg.FileHash, len(hashes))

	copy(r, hashes)
	sort.SliceStable(r, func(i, j int) bool {
		return r[i].Offset < r[j].Offset
	})
	var nextOffset int64
	for _, hash := range r {
		if hash.Limit <= 0 {
			continue
		}
		end := hash.Offset + int64(hash.Limit)
		if end > nextOffset {
			nextOffset = end
		}
	}

	return &verifier{
		client: client,
		hashes: r,
		offset: nextOffset,
	}
}

// start makes verifier skip hashes before offset, i.e. start download from
// offset.
func (v *verifier) start(offset int64) {
	v.mux.Lock()
	defer v.mux.Unlock()
	if offset <= 0 {
		return
	}
	v.skip = offset
	if v.offset < offset {
		v.offset = offset
	}
}

func (v *verifier) pop() (tg.FileHash, bool) {
	for len(v.hashes) > 0 && v.hashes[0].Offset+int64(v.hashes[0].Limit) <= v.skip {
		// Hash window is before start offset.
		v.hashes = v.hashes[1:]
	}

	if len(v.hashes) < 1 {
		return tg.FileHash{}, false
	}

	// Pop and move.
	hash := v.hashes[0]
	copy(v.hashes, v.hashes[1:])
	v.hashes[len(v.hashes)-1] = tg.FileHash{}
	v.hashes = v.hashes[:len(v.hashes)-1]

	return hash, true
}

func (v *verifier) update(hashes ...tg.FileHash) (tg.FileHash, bool) {
	// If result is empty and queue is empty, so we can't return next hash.
	if len(hashes) < 1 {
		return tg.FileHash{}, false
	}

	// Sort hashes by offset.
	// Usually Telegram server returns sorted parts, but...
	// you never known what can they do.
	sort.SliceStable(hashes, func(i, j int) bool {
		return hashes[i].Offset < hashes[j].Offset
	})

	last := hashes[len(hashes)-1]
	// Check if we have reached the end.
	// If current state offset is equal the last offset + limit (right border)
	// then we got all hashes.
	if last.Offset == v.offset-int64(last.Limit) {
		return tg.FileHash{}, false
	}

	// Otherwise, we update current offset and add hashes to the end of queue.
	v.offset = last.Offset + int64(last.Limit)
	v.hashes = append(v.hashes, hashes...)
	return v.pop()
}

func (v *verifier) next(ctx context.Context) (tg.FileHash, bool, error) {
	v.mux.Lock()
	defer v.mux.Unlock()

	hash, ok := v.pop()
	if ok {
		return hash, ok, nil
	}

	retryAttempt := 0
	for {
		hashes, err := v.client.Hashes(ctx, v.offset)
		if flood, err := tgerr.FloodWait(ctx, err); err != nil {
			if flood || isRetryable(ctx, err) {
				// Keep retrying transient server throttling/timeouts and
				// closed connections.
				retryAttempt++
				reportSchemaRetry(v.client, RetryOperationReaderHashes, retryAttempt, err)
				continue
			}
			if v.fetched && tgerr.Is(err, "VOLUME_LOC_NOT_FOUND") {
				// Telegram answers past the end of the file with
				// VOLUME_LOC_NOT_FOUND, e.g. after the last hash window of
				// a file that ends on a window border.
				return tg.FileHash{}, false, nil
			}
			return tg.FileHash{}, false, errors.Wrap(err, "get hashes")
		}
		if len(hashes) > 0 {
			v.fetched = true
		}

		hash, ok = v.update(hashes...)
		return hash, ok, nil
	}
}

func (v *verifier) verify(hash tg.FileHash, data []byte) bool {
	return bytes.Equal(crypto.SHA256(data), hash.Hash)
}
