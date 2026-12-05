// Package blackbox keeps the last events of a client in memory, like a
// flight recorder: requests by method with their duration and error,
// connection states and dead connections. When the account loses its
// authorization or gets restricted, the record tells what it did before.
//
// Nothing of the content is kept: no request or response bodies, no peers,
// no error texts, only method names, RPC error types and timings. A recorder
// is a fixed ring of entries (256 by default, about 30 KB), so one per
// account is affordable for thousands of accounts.
//
//	rec := blackbox.New(blackbox.Options{
//		OnDump: func(d blackbox.Dump) { _ = d.WriteJSON(file) },
//	})
//	opts := telegram.Options{}
//	rec.Apply(&opts)
//	client := telegram.NewClient(appID, appHash, opts)
//
// OnDump is called when a request fails because the authorization is lost
// or the account is frozen or banned. Recorder.Dump takes the record at any
// other moment, e.g. from an alert handler or OnChannelGap.
package blackbox

import (
	"context"
	"encoding/json"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Kind is the kind of an Entry.
type Kind uint8

// Entry kinds.
const (
	// Request is a finished request: Method, Took, and on failure Error,
	// Code and Wait.
	Request Kind = iota + 1
	// Connection is a state change of the primary connection: State, DC.
	Connection
	// ConnDead is a dead connection: State is its kind ("primary", "pool",
	// "cdn"), DC, Error.
	ConnDead
	// Note is an entry of the application: Note.
	Note
)

// String implements fmt.Stringer.
func (k Kind) String() string {
	switch k {
	case Request:
		return "request"
	case Connection:
		return "connection"
	case ConnDead:
		return "conn_dead"
	case Note:
		return "note"
	default:
		return "unknown"
	}
}

// Entry is one recorded event.
type Entry struct {
	// Time is when the event happened; for a request, when it started.
	Time time.Time
	Kind Kind
	// Method is the TL name of the method of a request.
	Method string
	// Took is the duration of a request.
	Took time.Duration
	// Error is the RPC error type ("FLOOD_WAIT", "PEER_ID_INVALID"), or
	// "timeout", "canceled" or "error" for other failures. Empty on success.
	Error string
	// Code is the RPC error code.
	Code int
	// Wait is the delay of a FLOOD_WAIT.
	Wait time.Duration
	// DC of a connection event.
	DC int
	// State of a connection, or the kind of a dead one.
	State string
	// Note of the application.
	Note string
}

type entryJSON struct {
	Time   string  `json:"time"`
	Kind   string  `json:"kind"`
	Method string  `json:"method,omitempty"`
	Took   float64 `json:"took,omitempty"`
	Error  string  `json:"error,omitempty"`
	Code   int     `json:"code,omitempty"`
	Wait   float64 `json:"wait,omitempty"`
	DC     int     `json:"dc,omitempty"`
	State  string  `json:"state,omitempty"`
	Note   string  `json:"note,omitempty"`
}

// MarshalJSON implements json.Marshaler: durations are in seconds.
func (e Entry) MarshalJSON() ([]byte, error) {
	return json.Marshal(entryJSON{
		Time:   e.Time.UTC().Format(time.RFC3339Nano),
		Kind:   e.Kind.String(),
		Method: e.Method,
		Took:   e.Took.Seconds(),
		Error:  e.Error,
		Code:   e.Code,
		Wait:   e.Wait.Seconds(),
		DC:     e.DC,
		State:  e.State,
		Note:   e.Note,
	})
}

// Dump reasons of the recorder itself.
const (
	// ReasonAuthLost: a request failed because the authorization is lost
	// (telegram.IsAuthLost).
	ReasonAuthLost = "auth_lost"
	// ReasonRestricted: a request failed because the account is frozen or
	// the phone number is banned.
	ReasonRestricted = "restricted"
)

// Dump is the record at a moment.
type Dump struct {
	// Reason is ReasonAuthLost, ReasonRestricted or what Recorder.Dump got.
	Reason string
	Time   time.Time
	// Entries are the recorded events, oldest first.
	Entries []Entry
}

// WriteJSON writes the dump as JSON lines: a header with the reason and the
// summary, then an entry per line.
func (d Dump) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	if err := enc.Encode(struct {
		Reason  string    `json:"reason"`
		Time    time.Time `json:"time"`
		Summary Summary   `json:"summary"`
	}{d.Reason, d.Time.UTC(), d.Summary()}); err != nil {
		return errors.Wrap(err, "encode header")
	}
	for _, e := range d.Entries {
		if err := enc.Encode(e); err != nil {
			return errors.Wrap(err, "encode entry")
		}
	}
	return nil
}

// MethodSummary is what a method did in a record.
type MethodSummary struct {
	Method string `json:"method"`
	// Requests is the number of finished requests, Failed of them failed.
	Requests int `json:"requests"`
	Failed   int `json:"failed,omitempty"`
	// FloodWaits is the number of FLOOD_WAIT answers, FloodWait their total
	// delay in seconds.
	FloodWaits int     `json:"flood_waits,omitempty"`
	FloodWait  float64 `json:"flood_wait,omitempty"`
}

// Summary is a record in numbers: what the account did and how often.
type Summary struct {
	// From and To are the times of the first and last entry.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Requests is the number of requests, PerSecond their rate over the
	// period.
	Requests  int     `json:"requests"`
	PerSecond float64 `json:"per_second"`
	// Methods are sorted by the number of requests, most first.
	Methods []MethodSummary `json:"methods,omitempty"`
	// Errors counts failed requests by error.
	Errors map[string]int `json:"errors,omitempty"`
	// Disconnects is the number of lost primary connections.
	Disconnects int `json:"disconnects,omitempty"`
}

// Summary returns the dump in numbers.
func (d Dump) Summary() Summary {
	var s Summary
	if len(d.Entries) == 0 {
		return s
	}
	s.From, s.To = d.Entries[0].Time, d.Entries[len(d.Entries)-1].Time
	methods := map[string]*MethodSummary{}
	for _, e := range d.Entries {
		switch e.Kind {
		case Request:
			s.Requests++
			m := methods[e.Method]
			if m == nil {
				m = &MethodSummary{Method: e.Method}
				methods[e.Method] = m
			}
			m.Requests++
			if e.Error == "" {
				continue
			}
			m.Failed++
			if s.Errors == nil {
				s.Errors = map[string]int{}
			}
			s.Errors[e.Error]++
			if e.Wait > 0 {
				m.FloodWaits++
				m.FloodWait += e.Wait.Seconds()
			}
		case Connection:
			if e.State == telegram.ConnectionStateDisconnected.String() {
				s.Disconnects++
			}
		}
	}
	if period := s.To.Sub(s.From).Seconds(); period > 0 {
		s.PerSecond = float64(s.Requests) / period
	}
	for _, m := range methods {
		s.Methods = append(s.Methods, *m)
	}
	sort.Slice(s.Methods, func(i, j int) bool {
		a, b := s.Methods[i], s.Methods[j]
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		return a.Method < b.Method
	})
	return s
}

// Defaults of Options.
const (
	DefaultSize         = 256
	DefaultDumpInterval = time.Hour
)

// Options of a Recorder.
type Options struct {
	// Size is the number of entries kept. Defaults to DefaultSize.
	Size int
	// OnDump is called with the record when a request fails because the
	// authorization is lost or the account is restricted, at most once per
	// reason in DumpInterval. Called on the goroutine of the failed request:
	// it must not block for long.
	OnDump func(Dump)
	// DumpInterval bounds the dumps of one reason, as a restricted account
	// fails every request. Defaults to DefaultDumpInterval.
	DumpInterval time.Duration
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// Recorder records the last events of one client. Safe for concurrent use.
type Recorder struct {
	opt Options

	mux    sync.Mutex
	ring   []Entry
	next   int
	full   bool
	dumped map[string]time.Time
}

// New creates a Recorder.
func New(opt Options) *Recorder {
	if opt.Size <= 0 {
		opt.Size = DefaultSize
	}
	if opt.DumpInterval <= 0 {
		opt.DumpInterval = DefaultDumpInterval
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Recorder{
		opt:    opt,
		ring:   make([]Entry, opt.Size),
		dumped: map[string]time.Time{},
	}
}

// Apply makes the client of opt record to r: it adds the middleware last in
// the chain, next to the client, so every request sent to the server is
// recorded, also the retries and the FLOOD_WAIT answers that a middleware
// before it handles, and wraps OnConnectionStateEvent and OnConnDead, keeping
// the callbacks set before. Call it after the other middlewares are set.
func (r *Recorder) Apply(opt *telegram.Options) {
	opt.Middlewares = append(opt.Middlewares[:len(opt.Middlewares):len(opt.Middlewares)], r.Middleware())

	onState := opt.OnConnectionStateEvent
	opt.OnConnectionStateEvent = func(e telegram.ConnectionStateEvent) {
		r.add(Entry{Kind: Connection, DC: e.DC, State: e.State.String()})
		if onState != nil {
			onState(e)
		}
	}
	onDead := opt.OnConnDead
	opt.OnConnDead = func(e telegram.ConnDeadEvent) {
		r.add(Entry{Kind: ConnDead, DC: e.DC, State: e.Kind.String(), Error: errorName(e.Err)})
		if onDead != nil {
			onDead(e)
		}
	}
}

// Middleware returns the middleware that records requests. Recorder.Apply
// installs it; use it directly to choose its place in the chain.
func (r *Recorder) Middleware() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			start := r.opt.Now()
			err := next.Invoke(ctx, input, output)
			e := Entry{
				Time:   start,
				Kind:   Request,
				Method: telegram.MethodName(input),
				Took:   r.opt.Now().Sub(start),
			}
			if err == nil {
				r.add(e)
				return nil
			}
			e.Error = errorName(err)
			if rpcErr, ok := tgerr.As(err); ok {
				e.Code = rpcErr.Code
			}
			if d, ok := tgerr.AsFloodWait(err); ok {
				e.Wait = d
			}
			r.add(e)
			switch {
			case telegram.IsAuthLost(err):
				r.trigger(ReasonAuthLost)
			case telegram.IsFrozen(err), tgerr.Is(err, tg.ErrPhoneNumberBanned):
				r.trigger(ReasonRestricted)
			}
			return err
		}
	})
}

// errorName is the RPC error type or the class of another error: never its
// text, which may carry data of the account.
func errorName(err error) string {
	if err == nil {
		return ""
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return rpcErr.Type
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}

// Note records an entry of the application, e.g. "campaign started".
func (r *Recorder) Note(note string) {
	r.add(Entry{Kind: Note, Note: note})
}

func (r *Recorder) add(e Entry) {
	if e.Time.IsZero() {
		e.Time = r.opt.Now()
	}
	r.mux.Lock()
	r.ring[r.next] = e
	r.next++
	if r.next == len(r.ring) {
		r.next, r.full = 0, true
	}
	r.mux.Unlock()
}

// Entries returns the recorded events, ordered by time.
func (r *Recorder) Entries() []Entry {
	r.mux.Lock()
	var out []Entry
	if r.full {
		out = make([]Entry, 0, len(r.ring))
		out = append(out, r.ring[r.next:]...)
		out = append(out, r.ring[:r.next]...)
	} else {
		out = append(out, r.ring[:r.next]...)
	}
	r.mux.Unlock()
	// Requests are recorded when they finish with the time they started.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

// Dump returns the record now, for a reason of the application. It does not
// call OnDump.
func (r *Recorder) Dump(reason string) Dump {
	return Dump{Reason: reason, Time: r.opt.Now(), Entries: r.Entries()}
}

func (r *Recorder) trigger(reason string) {
	if r.opt.OnDump == nil {
		return
	}
	now := r.opt.Now()
	r.mux.Lock()
	last, ok := r.dumped[reason]
	if ok && now.Sub(last) < r.opt.DumpInterval {
		r.mux.Unlock()
		return
	}
	r.dumped[reason] = now
	r.mux.Unlock()
	r.opt.OnDump(r.Dump(reason))
}
