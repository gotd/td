// Package audit checks that the updates of channels reached the
// application: it compares the recent history of a sample of channels,
// read with messages.getHistory, with the messages the application has.
//
// Gap reports (updates.Config.OnChannelGap) cover only the gaps the server
// admits to. An audit also catches what is lost without one: an update
// dropped by a bug, a handler that failed, a connection that went away at
// the wrong moment. Its "missing" count is the proof behind "no lost
// updates".
//
// Usage:
//
//	a := audit.New(api, audit.Options{
//		Channels: trackedChannels,     // the channels to sample from
//		Has:      messagesInDatabase,  // which of the ids the application has
//	})
//	go a.Run(ctx)
//
// Only messages between Settle and Window old are checked: newer ones may
// still be on their way, older ones may predate the application. Messages
// deleted after they were delivered are not in the history and don't count.
package audit

import (
	"context"
	"slices"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Defaults of Options.
const (
	DefaultSample   = 5
	DefaultInterval = 10 * time.Minute
	DefaultSettle   = 5 * time.Minute
	DefaultWindow   = time.Hour
	DefaultLimit    = 100
	DefaultConfirm  = 15 * time.Minute
)

// Channel is a channel to audit.
type Channel struct {
	ID         int64
	AccessHash int64
}

// Options of an Auditor.
type Options struct {
	// Channels returns the channels to sample from, those the application
	// receives updates of. Required.
	Channels func(ctx context.Context) ([]Channel, error)
	// Has returns which of the message ids of the channel the application
	// has. Required.
	Has func(ctx context.Context, channelID int64, ids []int) (map[int]bool, error)
	// OnResult is called with the result of each channel checked.
	OnResult func(Result)

	// Sample is how many channels a round checks, in turn, so every channel
	// is checked over len/Sample rounds. DefaultSample if zero.
	Sample int
	// Interval between rounds. DefaultInterval if zero.
	Interval time.Duration
	// Settle is the age a message must have to be checked: updates of
	// newer ones may still be on their way. DefaultSettle if zero.
	Settle time.Duration
	// Window is the age of the oldest message checked. DefaultWindow if
	// zero.
	Window time.Duration
	// Limit is the most messages checked per channel, one getHistory page:
	// at most 100. DefaultLimit if zero.
	Limit int
	// Confirm is how long a message found missing is given to arrive
	// before it counts as lost: updates caught up after a restart or a gap
	// arrive late. Rechecked at the first round after it. DefaultConfirm
	// if zero.
	Confirm time.Duration

	Logger        *zap.Logger
	MeterProvider metric.MeterProvider
	// Now is the clock, time.Now if nil.
	Now func() time.Time
}

func (o *Options) setDefaults() {
	if o.Sample <= 0 {
		o.Sample = DefaultSample
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Settle <= 0 {
		o.Settle = DefaultSettle
	}
	if o.Window <= 0 {
		o.Window = DefaultWindow
	}
	if o.Limit <= 0 || o.Limit > DefaultLimit {
		o.Limit = DefaultLimit
	}
	if o.Confirm <= 0 {
		o.Confirm = DefaultConfirm
	}
	if o.Logger == nil {
		o.Logger = zap.NewNop()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// Result of the audit of a channel.
type Result struct {
	ChannelID int64
	// Checked is how many messages of the window were compared.
	Checked int
	// Missing are the ids of the messages the application still doesn't
	// have Confirm after they were first found missing, ascending.
	Missing []int
	// Late are the ids of messages found missing that arrived within
	// Confirm, in the result of the recheck.
	Late []int
	// Recheck marks the result of a recheck of messages found missing
	// before: Checked is how many were rechecked.
	Recheck bool
	Err     error
	Took    time.Duration
}

// suspect are messages of a channel found missing, to recheck.
type suspect struct {
	channelID int64
	ids       []int
	at        time.Time
}

// Auditor audits channels in rounds.
type Auditor struct {
	api      *tg.Client
	opts     Options
	m        auditMetrics
	next     int // the first channel of the next round
	suspects []suspect
}

// New creates an Auditor.
func New(api *tg.Client, opts Options) *Auditor {
	opts.setDefaults()
	a := &Auditor{api: api, opts: opts}
	a.m = newMetrics(opts.MeterProvider, opts.Logger)
	return a
}

// Run audits a sample of channels every Interval until ctx is done.
func (a *Auditor) Run(ctx context.Context) error {
	if a.opts.Channels == nil || a.opts.Has == nil {
		return errors.New("audit: Channels and Has are required")
	}
	t := time.NewTicker(a.opts.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		if err := a.Round(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			a.opts.Logger.Warn("Audit round failed", zap.Error(err))
		}
	}
}

// Round audits the next Sample channels.
func (a *Auditor) Round(ctx context.Context) error {
	all, err := a.opts.Channels(ctx)
	if err != nil {
		return errors.Wrap(err, "channels")
	}
	if len(all) == 0 {
		return nil
	}
	a.recheck(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	n := min(a.opts.Sample, len(all))
	start := a.next % len(all)
	a.next = start + n
	for i := range n {
		ch := all[(start+i)%len(all)]
		res := a.Check(ctx, ch)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(res.Missing) > 0 {
			// Not lost yet: given Confirm to arrive.
			a.suspects = append(a.suspects, suspect{channelID: ch.ID, ids: res.Missing, at: a.opts.Now()})
			res.Checked -= len(res.Missing)
			res.Missing = nil
		}
		a.report(ctx, res)
	}
	return nil
}

// recheck asks again for the messages found missing at least Confirm ago.
func (a *Auditor) recheck(ctx context.Context) {
	now := a.opts.Now()
	keep := a.suspects[:0]
	for _, s := range a.suspects {
		if now.Sub(s.at) < a.opts.Confirm || ctx.Err() != nil {
			keep = append(keep, s)
			continue
		}
		res := Result{ChannelID: s.channelID, Checked: len(s.ids), Recheck: true}
		has, err := a.opts.Has(ctx, s.channelID, s.ids)
		if err != nil {
			res.Err = errors.Wrap(err, "has")
		}
		for _, id := range s.ids {
			if err != nil {
				break
			}
			if has[id] {
				res.Late = append(res.Late, id)
			} else {
				res.Missing = append(res.Missing, id)
			}
		}
		res.Took = a.opts.Now().Sub(now)
		a.report(ctx, res)
	}
	a.suspects = keep
}

func (a *Auditor) report(ctx context.Context, res Result) {
	a.m.record(ctx, res)
	lg := a.opts.Logger.With(zap.Int64("channel_id", res.ChannelID), zap.Int("checked", res.Checked),
		zap.Duration("took", res.Took))
	switch {
	case res.Err != nil:
		lg.Info("Audit of a channel failed", zap.Error(res.Err))
	case len(res.Missing) > 0:
		lg.Warn("Messages missing", zap.Ints("missing", res.Missing), zap.Ints("late", res.Late))
	case len(res.Late) > 0:
		lg.Info("Messages arrived late", zap.Ints("late", res.Late))
	default:
		lg.Debug("Audit of a channel")
	}
	if a.opts.OnResult != nil {
		a.opts.OnResult(res)
	}
}

// Check audits one channel now. Missing are the messages the application
// lacks at this moment; Round gives them Confirm to arrive.
func (a *Auditor) Check(ctx context.Context, ch Channel) Result {
	start := a.opts.Now()
	res := Result{ChannelID: ch.ID}
	ids, err := a.window(ctx, ch, start)
	if err == nil && len(ids) > 0 {
		var has map[int]bool
		has, err = a.opts.Has(ctx, ch.ID, ids)
		if err != nil {
			err = errors.Wrap(err, "has")
		}
		for _, id := range ids {
			if err == nil && !has[id] {
				res.Missing = append(res.Missing, id)
			}
		}
	}
	res.Checked = len(ids)
	res.Err = err
	res.Took = a.opts.Now().Sub(start)
	return res
}

// window returns the ids of the channel's messages between Settle and
// Window old, ascending.
func (a *Auditor) window(ctx context.Context, ch Channel, now time.Time) ([]int, error) {
	from := now.Add(-a.opts.Window)
	req := &tg.MessagesGetHistoryRequest{
		Peer:       &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
		OffsetDate: int(now.Add(-a.opts.Settle).Unix()),
		Limit:      a.opts.Limit,
	}
	var res tg.MessagesMessagesClass
	for {
		var err error
		res, err = a.api.MessagesGetHistory(ctx, req)
		if wait, ok := tgerr.AsFloodWait(err); ok {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait + time.Second):
			}
			continue
		}
		if err != nil {
			return nil, errors.Wrap(err, "get history")
		}
		break
	}
	modified, ok := res.AsModified()
	if !ok {
		return nil, errors.Errorf("unexpected %T", res)
	}
	var ids []int
	for _, m := range modified.GetMessages() {
		var date int
		switch m := m.(type) {
		case *tg.Message:
			date = m.Date
		case *tg.MessageService:
			date = m.Date
		default:
			continue
		}
		if int64(date) < from.Unix() {
			continue
		}
		ids = append(ids, m.GetID())
	}
	slices.Sort(ids)
	return ids, nil
}
