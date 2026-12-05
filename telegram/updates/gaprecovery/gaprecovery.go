// Package gaprecovery reads the history of a channel after a gap the
// updates manager could not fill.
//
// When the server answers updates.getChannelDifference with
// channelDifferenceTooLong, the messages between the last one the
// application saw and the latest one never reach the update handler: the
// manager reports the gap through updates.Config.OnChannelGap. A Recoverer
// takes those gaps, pages messages.getHistory from the latest message down to
// the last one the application has, and delivers what is missing, oldest
// first.
//
// Only messages are recovered: edits and deletions inside the gap are not in
// the history, and recovered messages come in their current state.
//
// Usage:
//
//	rec := gaprecovery.New(api, gaprecovery.Options{
//		Last:    lastMessageID, // or a Tracker over the update handler
//		Deliver: storeMessages,
//	})
//	cfg := updates.Config{Handler: h, OnChannelGap: rec.OnChannelGap}
//	go rec.Run(ctx)
package gaprecovery

import (
	"context"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Defaults of Options.
const (
	DefaultLimit       = 1000
	DefaultNewLimit    = 100
	DefaultConcurrency = 1
	DefaultQueue       = 1024
	batchSize          = 100
)

// Options of a Recoverer.
type Options struct {
	// Last returns the ID of the last message of the channel the
	// application has. Messages after it are recovered. Without it, or when
	// not found, Tracker is asked; without both, only the NewLimit latest
	// messages are delivered.
	Last func(ctx context.Context, channelID int64) (id int, found bool, err error)
	// Tracker remembers the last message delivered by the update handler,
	// for applications that keep no history (see Tracker.Wrap).
	Tracker *Tracker
	// Deliver receives the recovered messages of a gap, oldest first, in
	// pages. Required.
	Deliver func(ctx context.Context, gap updates.ChannelGap, page []messages.Elem) error
	// OnResult is called after each gap.
	OnResult func(Result)

	// Limit is the most messages recovered per gap; the rest is reported in
	// Result as incomplete. Default DefaultLimit.
	Limit int
	// NewLimit is the most messages delivered when the last message is
	// unknown. Default DefaultNewLimit.
	NewLimit int
	// Concurrency is how many gaps are recovered at once. Default 1.
	Concurrency int
	// Queue is how many channels may wait; a gap of a channel already
	// waiting replaces it. Default DefaultQueue.
	Queue  int
	Logger *zap.Logger
	// MeterProvider for the gotd.updates.gap_recovery.* metrics: gaps by
	// result, messages, duration and queue length. Default noop.
	MeterProvider metric.MeterProvider
}

// Result of the recovery of a gap.
type Result struct {
	Gap updates.ChannelGap
	// After is the last message the application had, zero if unknown.
	After int
	// Recovered is how many messages were delivered.
	Recovered int
	// Complete is false if Limit (or NewLimit) cut the recovery, or it
	// failed.
	Complete bool
	Took     time.Duration
	Err      error
	// Dropped is set when the queue was full and the gap was not recovered.
	Dropped bool
}

// Recoverer recovers channel gaps in the background.
type Recoverer struct {
	api  *tg.Client
	opts Options
	lg   *zap.Logger

	m       recoveryMetrics
	mux     sync.Mutex
	pending map[int64]updates.ChannelGap
	order   []int64
	wake    chan struct{}
}

// New returns a Recoverer; pass its OnChannelGap to updates.Config and call
// Run.
func New(api *tg.Client, opts Options) *Recoverer {
	if opts.Limit <= 0 {
		opts.Limit = DefaultLimit
	}
	if opts.NewLimit <= 0 {
		opts.NewLimit = DefaultNewLimit
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = DefaultConcurrency
	}
	if opts.Queue <= 0 {
		opts.Queue = DefaultQueue
	}
	lg := opts.Logger
	if lg == nil {
		lg = zap.NewNop()
	}
	r := &Recoverer{
		api:     api,
		opts:    opts,
		lg:      lg,
		pending: map[int64]updates.ChannelGap{},
		wake:    make(chan struct{}, 1),
	}
	r.m = newMetrics(opts.MeterProvider, r, lg)
	return r
}

// OnChannelGap queues the gap; it does not block. A gap of a channel already
// waiting replaces it (the newer one covers the older).
func (r *Recoverer) OnChannelGap(gap updates.ChannelGap) {
	r.mux.Lock()
	if _, ok := r.pending[gap.ChannelID]; !ok {
		if len(r.order) >= r.opts.Queue {
			r.mux.Unlock()
			r.lg.Warn("Gap recovery queue is full, gap dropped",
				zap.Int64("channel_id", gap.ChannelID), zap.Int("queue", r.opts.Queue))
			r.result(Result{Gap: gap, Err: errors.New("queue is full"), Dropped: true})
			return
		}
		r.order = append(r.order, gap.ChannelID)
	}
	r.pending[gap.ChannelID] = gap
	r.mux.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Recoverer) next() (updates.ChannelGap, bool) {
	r.mux.Lock()
	defer r.mux.Unlock()
	if len(r.order) == 0 {
		return updates.ChannelGap{}, false
	}
	id := r.order[0]
	r.order = r.order[1:]
	gap := r.pending[id]
	delete(r.pending, id)
	return gap, true
}

// Queued returns how many gaps wait.
func (r *Recoverer) Queued() int {
	r.mux.Lock()
	defer r.mux.Unlock()
	return len(r.order)
}

// Run recovers queued gaps until ctx is done.
func (r *Recoverer) Run(ctx context.Context) error {
	if r.opts.Deliver == nil {
		return errors.New("gaprecovery: Options.Deliver is required")
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := 0; i < r.opts.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				gap, ok := r.next()
				if !ok {
					select {
					case <-ctx.Done():
						return
					case <-r.wake:
						// Pass the wake-up on: there may be more gaps than
						// workers woken.
						select {
						case r.wake <- struct{}{}:
						default:
						}
						continue
					}
				}
				res := r.recover(ctx, gap)
				if ctx.Err() != nil {
					return
				}
				r.result(res)
			}
		}()
	}
	<-ctx.Done()
	return ctx.Err()
}

func (r *Recoverer) result(res Result) {
	r.m.record(res)
	if r.opts.OnResult != nil {
		r.opts.OnResult(res)
	}
}

func (r *Recoverer) last(ctx context.Context, channelID int64) (int, bool, error) {
	if r.opts.Last != nil {
		id, found, err := r.opts.Last(ctx, channelID)
		if err != nil || found {
			return id, found, err
		}
	}
	if r.opts.Tracker != nil {
		id, found := r.opts.Tracker.Last(channelID)
		return id, found, nil
	}
	return 0, false, nil
}

func (r *Recoverer) recover(ctx context.Context, gap updates.ChannelGap) Result {
	start := time.Now()
	res := Result{Gap: gap}
	lg := r.lg.With(zap.Int64("channel_id", gap.ChannelID), zap.Int("top_message", gap.TopMessage))

	after, found, err := r.last(ctx, gap.ChannelID)
	if err != nil {
		res.Err = errors.Wrap(err, "last message")
		res.Took = time.Since(start)
		lg.Warn("Gap recovery failed", zap.Error(res.Err))
		return res
	}
	limit := r.opts.Limit
	if !found {
		after, limit = 0, r.opts.NewLimit
	}
	res.After = after

	msgs, complete, err := Collect(ctx, r.api, gap, after, limit)
	if err == nil {
		for i := 0; i < len(msgs) && err == nil; i += batchSize {
			end := min(i+batchSize, len(msgs))
			if err = r.opts.Deliver(ctx, gap, msgs[i:end]); err == nil {
				res.Recovered = end
				if r.opts.Tracker != nil {
					r.opts.Tracker.Set(gap.ChannelID, msgs[end-1].Msg.GetID())
				}
			}
		}
		if err != nil {
			err = errors.Wrap(err, "deliver")
		}
	}
	res.Err = err
	res.Complete = complete && err == nil && found
	res.Took = time.Since(start)
	fields := []zap.Field{
		zap.Int("after", after), zap.Int("recovered", res.Recovered),
		zap.Bool("complete", res.Complete), zap.Duration("took", res.Took),
	}
	if err != nil {
		lg.Warn("Gap recovery failed", append(fields, zap.Error(err))...)
	} else {
		lg.Info("Gap recovered", fields...)
	}
	return res
}

// Collect reads the messages of the gap's channel after the message after
// (all from the latest when after is zero), at most limit, and returns them
// oldest first. complete is false if limit cut them.
func Collect(ctx context.Context, api *tg.Client, gap updates.ChannelGap, after, limit int) (
	_ []messages.Elem, complete bool, _ error,
) {
	peer := &tg.InputPeerChannel{ChannelID: gap.ChannelID, AccessHash: gap.AccessHash}
	var out []messages.Elem
	complete = true
	offset := 0
	for {
		q := messages.NewQueryBuilder(api).GetHistory(peer).BatchSize(min(batchSize, limit+1))
		if after > 0 {
			q = q.MinID(after)
		}
		if offset > 0 {
			q = q.OffsetID(offset)
		}
		iter := q.Iter()
		done := false
		for iter.Next(ctx) {
			e := iter.Value()
			id := e.Msg.GetID()
			if id <= after {
				done = true
				break
			}
			if len(out) == limit {
				complete, done = false, true
				break
			}
			out = append(out, e)
			offset = id
		}
		err := iter.Err()
		if wait, ok := tgerr.AsFloodWait(err); ok && !done {
			// Resume below the last message read after the wait.
			select {
			case <-ctx.Done():
				return nil, false, ctx.Err()
			case <-time.After(wait + time.Second):
			}
			continue
		}
		if err != nil && !done {
			return nil, false, errors.Wrap(err, "get history")
		}
		break
	}
	// History comes newest first.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, complete, nil
}
