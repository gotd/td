package mtproto

import (
	"sync"
	"sync/atomic"
	"time"
)

// unanswered counts the bytes of requests written over the connection that
// have no result yet. The server reads a connection in order, so a pong may
// wait behind them: for example, a ping sent after 8 MiB of file parts is
// read only after these parts.
//
// The zero value is ready to use.
type unanswered struct {
	mux   sync.Mutex
	size  map[int64]int64 // by msg_id, of requests in flight
	total atomic.Int64
}

// start registers a request before it is written, so a write that comes
// after done is not counted.
func (u *unanswered) start(msgID int64) {
	u.mux.Lock()
	defer u.mux.Unlock()
	if u.size == nil {
		u.size = map[int64]int64{}
	}
	u.size[msgID] = 0
}

// sent records that a request of n bytes was written, replacing the size
// of its previous write.
func (u *unanswered) sent(msgID int64, n int) {
	u.mux.Lock()
	defer u.mux.Unlock()
	prev, ok := u.size[msgID]
	if !ok {
		return
	}
	u.size[msgID] = int64(n)
	u.total.Add(int64(n) - prev)
}

// done removes a request that got a result or was abandoned.
func (u *unanswered) done(msgID int64) {
	u.mux.Lock()
	defer u.mux.Unlock()
	if n, ok := u.size[msgID]; ok {
		delete(u.size, msgID)
		u.total.Add(-n)
	}
}

// Bytes returns the bytes of requests in flight.
func (u *unanswered) Bytes() int64 {
	return u.total.Load()
}

// Like Telegram Desktop (onSentSome in mtproto/session_private.cpp), a reply
// that waits behind requests in flight is given time for them at a slow
// link rate, and silence is tolerated up to maxReceiveWait.
const (
	slowLinkRate   = 8 * 1024 // bytes per second
	maxReceiveWait = 64 * time.Second
)

// sendTime returns how long n bytes take at slowLinkRate.
func sendTime(n int64) time.Duration {
	return time.Duration(n) * time.Second / slowLinkRate
}
