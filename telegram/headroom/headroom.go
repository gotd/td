// Package headroom tells how close a client is to the server's limits per
// method, rather than how many FLOOD_WAIT errors it got.
//
// Telegram does not publish its limits for user accounts, and a flood wait
// only says that one was hit. A Recorder counts the requests of a client by
// class (a method by default) over sliding windows; its Model learns the
// ceiling of each class and window from the flood waits, and raises it when
// more requests go through without one. The headroom of a class is
// 1 - count/ceiling at the tightest window: 1 is idle, 0 is at the last
// count that got a flood wait, below 0 is past it.
//
// A flood wait does not say which window was hit. It teaches the windows
// at least as long as the wait (a shorter one would be waited out sooner),
// and a ceiling taught wrong is raised as soon as more requests pass.
//
// For a fleet, give all clients one Model: accounts have the same limits,
// so the first flood wait teaches all of them. Save Model.Ceilings and Load
// them at start to keep what was learned.
//
// The headroom is to stay below the limits, as Telegram asks clients to do;
// it does not hide an account from the server's anti-abuse.
package headroom

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// DefaultWindows are the windows of Options.Windows by default.
var DefaultWindows = []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute}

// Options of a Recorder.
type Options struct {
	// Model of the ceilings, shared by the clients of a fleet. Defaults to
	// a new Model of this Recorder alone.
	Model *Model
	// Windows to count requests over. Defaults to DefaultWindows.
	Windows []time.Duration
	// Class returns the class of a method: methods that share a limit, e.g.
	// the senders of messages. Defaults to the method itself.
	Class func(method string) string
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
	// MeterProvider for gotd.client.headroom. Its values are of one client:
	// give each client its own provider or attributes, or none in a fleet.
	MeterProvider metric.MeterProvider
}

func (o *Options) setDefaults() {
	if o.Model == nil {
		o.Model = NewModel()
	}
	if len(o.Windows) == 0 {
		o.Windows = DefaultWindows
	}
	if o.Class == nil {
		o.Class = func(method string) string { return method }
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MeterProvider == nil {
		o.MeterProvider = noop.NewMeterProvider()
	}
}

// Headroom of a class of requests of a client.
type Headroom struct {
	Class string `json:"class"`
	// Left is 1 - Count/Ceiling.Count at the tightest window: 1 is idle, 0
	// is at the ceiling, below 0 past it.
	Left float64 `json:"left"`
	// Count is the requests of the class in Ceiling.Window, this one
	// included.
	Count   int     `json:"count"`
	Ceiling Ceiling `json:"ceiling"`
}

// Recorder counts the requests of a client and tells their headroom. Safe
// for concurrent use.
type Recorder struct {
	opt Options

	mux     sync.Mutex
	classes map[string][]counter // by class, one counter per window

	reg metric.Registration
}

// New creates a Recorder and registers its metric. Close unregisters it.
func New(opt Options) (*Recorder, error) {
	opt.setDefaults()
	r := &Recorder{opt: opt, classes: map[string][]counter{}}
	meter := opt.MeterProvider.Meter("github.com/gotd/td/telegram/headroom")
	gauge, err := meter.Float64ObservableGauge("gotd.client.headroom",
		metric.WithUnit("1"),
		metric.WithDescription("Headroom of a class of requests (a method by default) to the server's limit: "+
			"1 - requests/ceiling at the tightest window, where the ceiling is the count that got a FLOOD_WAIT. "+
			"1 is idle, 0 at the ceiling, below 0 past it. Only for classes with a ceiling."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "gauge")
	}
	r.reg, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, h := range r.Headrooms() {
			o.ObserveFloat64(gauge, h.Left, metric.WithAttributes(
				attribute.String("class", h.Class),
				attribute.String("window", h.Ceiling.Window.String()),
			))
		}
		return nil
	}, gauge)
	if err != nil {
		return nil, errors.Wrap(err, "register callback")
	}
	return r, nil
}

// Close unregisters the metric.
func (r *Recorder) Close() error {
	return r.reg.Unregister()
}

// Model returns the model of the ceilings.
func (r *Recorder) Model() *Model { return r.opt.Model }

// Apply adds the middleware of the Recorder to opt, last: next to the
// client, it counts what is sent, after other middlewares retried or
// waited.
func (r *Recorder) Apply(opt *telegram.Options) {
	n := len(opt.Middlewares)
	opt.Middlewares = append(opt.Middlewares[:n:n], r.Middleware())
}

// Middleware counts requests and learns from their flood waits.
func (r *Recorder) Middleware() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			class := r.opt.Class(telegram.MethodName(input))
			counts := r.count(class)
			err := next.Invoke(ctx, input, output)
			r.learn(class, counts, err)
			return err
		}
	})
}

// count counts a request of class and returns the counts per window.
func (r *Recorder) count(class string) []int {
	now := r.opt.Now()
	r.mux.Lock()
	defer r.mux.Unlock()
	cs, ok := r.classes[class]
	if !ok {
		cs = make([]counter, len(r.opt.Windows))
		for i, w := range r.opt.Windows {
			cs[i] = newCounter(w)
		}
		r.classes[class] = cs
	}
	out := make([]int, len(cs))
	for i := range cs {
		out[i] = cs[i].add(now)
	}
	return out
}

func (r *Recorder) learn(class string, counts []int, err error) {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		now := r.opt.Now()
		for i, w := range r.opt.Windows {
			if w < wait {
				// Waiting a window out would do: the limit is of a longer one.
				continue
			}
			r.opt.Model.flood(class, w, counts[i], wait, now)
		}
		return
	}
	if err != nil {
		// Not an answer about the limit.
		return
	}
	for i, w := range r.opt.Windows {
		r.opt.Model.passed(class, w, counts[i])
	}
}

// Headroom returns the headroom of a class, false if it has no ceiling yet.
func (r *Recorder) Headroom(class string) (Headroom, bool) {
	now := r.opt.Now()
	r.mux.Lock()
	cs := r.classes[class]
	counts := make([]int, len(cs))
	for i := range cs {
		counts[i] = cs[i].count(now)
	}
	r.mux.Unlock()

	var (
		best Headroom
		ok   bool
	)
	for i, w := range r.opt.Windows {
		c, has := r.opt.Model.ceiling(class, w)
		if !has || c.Count <= 0 {
			continue
		}
		var count int
		if i < len(counts) {
			count = counts[i]
		}
		h := Headroom{Class: class, Left: 1 - float64(count)/float64(c.Count), Count: count, Ceiling: c}
		if !ok || h.Left < best.Left {
			best, ok = h, true
		}
	}
	return best, ok
}

// Headrooms returns the headroom of every class with a ceiling, the least
// first.
func (r *Recorder) Headrooms() []Headroom {
	seen := map[string]bool{}
	var out []Headroom
	for _, c := range r.opt.Model.Ceilings() {
		if seen[c.Class] {
			continue
		}
		seen[c.Class] = true
		if h, ok := r.Headroom(c.Class); ok {
			out = append(out, h)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Left < out[j].Left })
	return out
}
