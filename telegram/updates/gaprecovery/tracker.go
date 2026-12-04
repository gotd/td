package gaprecovery

import (
	"context"
	"sync"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// Tracker remembers, in memory, the ID of the last message of each channel
// that passed through the update handler, so a Recoverer knows where a gap
// starts without the application's storage. After a restart it knows
// nothing until the next message.
type Tracker struct {
	mux  sync.Mutex
	last map[int64]int
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker { return &Tracker{last: map[int64]int{}} }

// Wrap returns h that records the channel messages it handles.
func (t *Tracker) Wrap(h telegram.UpdateHandler) telegram.UpdateHandler {
	return telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		t.Observe(u)
		return h.Handle(ctx, u)
	})
}

// Observe records the channel messages in u.
func (t *Tracker) Observe(u tg.UpdatesClass) {
	var list []tg.UpdateClass
	switch u := u.(type) {
	case *tg.Updates:
		list = u.Updates
	case *tg.UpdatesCombined:
		list = u.Updates
	case *tg.UpdateShort:
		list = []tg.UpdateClass{u.Update}
	default:
		return
	}
	for _, upd := range list {
		var msg tg.MessageClass
		switch upd := upd.(type) {
		case *tg.UpdateNewChannelMessage:
			msg = upd.Message
		default:
			continue
		}
		p, ok := msg.(interface{ GetPeerID() tg.PeerClass })
		if !ok {
			continue
		}
		ch, ok := p.GetPeerID().(*tg.PeerChannel)
		if !ok {
			continue
		}
		t.Set(ch.ChannelID, msg.GetID())
	}
}

// Set records id as a message of the channel, if newer.
func (t *Tracker) Set(channelID int64, id int) {
	t.mux.Lock()
	defer t.mux.Unlock()
	if id > t.last[channelID] {
		t.last[channelID] = id
	}
}

// Last returns the ID of the last message seen in the channel.
func (t *Tracker) Last(channelID int64) (int, bool) {
	t.mux.Lock()
	defer t.mux.Unlock()
	id, ok := t.last[channelID]
	return id, ok
}
