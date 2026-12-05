// Package fleet observes many clients as one fleet: hundreds or thousands
// of accounts in a process.
//
// A metric labelled by account does not scale: a thousand accounts times
// methods, DCs and histogram buckets is millions of series, and a line per
// account on a dashboard tells nothing. A fleet is watched differently:
//
//   - how many accounts are in each state (ready, connecting, in a flood
//     wait, frozen, without authorization) and how they move between them;
//   - which accounts stand out from the others: a flood wait, error or
//     disconnect rate several times the median of the fleet;
//   - the few worst accounts by name;
//   - an event when an account loses its authorization or gets restricted,
//     with the record of what it did before (package blackbox).
//
// The metrics of the clients themselves (gotd.client.*) stay as they are:
// give all clients of a fleet one MeterProvider with no account attribute,
// and they sum over the fleet.
//
//	f, err := fleet.New(fleet.Options{
//		MeterProvider: meterProvider,
//		OnEvent: func(e fleet.Event) {
//			log.Info("account", zap.String("name", e.Account), zap.Stringer("state", e.To))
//			if e.Dump != nil { // what it did before auth_lost, frozen or banned
//				_ = e.Dump.WriteJSON(file(e.Account))
//			}
//		},
//	})
//	for _, name := range accounts {
//		opts := telegram.Options{MeterProvider: meterProvider}
//		f.Account(name).Apply(&opts) // after the middlewares of opts are set
//		clients[name] = telegram.NewClient(appID, appHash, opts)
//	}
//
// A Manager runs the clients too: it keeps the accounts and their sessions
// in a Store, starts them, restarts them after errors with a backoff, stops
// those that lost their authorization or are banned, and pauses and resumes
// them at the operator's request:
//
//	m, err := fleet.NewManager(fleet.ManagerOptions{
//		Store:   fleet.DirStore{Dir: "accounts"},
//		AppID:   appID,
//		AppHash: appHash,
//		Options: func(s fleet.Spec) (telegram.Options, error) {
//			return telegram.Options{Resolver: proxies[s.Group]}, nil
//		},
//		Run: func(ctx context.Context, m *fleet.Member) error {
//			return work(ctx, m.Telegram().API())
//		},
//	})
//	go m.Run(ctx)
//	err = m.Add(ctx, fleet.Spec{Name: "alice", Group: "proxy-1"})
package fleet

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/gotd/td/telegram/blackbox"
	"github.com/gotd/td/telegram/headroom"
)

// State is the state of an account, the worst of what is known about it.
type State uint8

// States, from the best to the worst.
const (
	// StateIdle: the client did not connect yet, or was stopped.
	StateIdle State = iota
	// StateReady: connected, nothing wrong.
	StateReady
	// StateFloodWait: connected, waiting out a FLOOD_WAIT.
	StateFloodWait
	// StateConnecting: the primary connection is being established.
	StateConnecting
	// StateDisconnected: the primary connection is lost.
	StateDisconnected
	// StateFrozen: the account is frozen, it can read but most methods fail.
	StateFrozen
	// StateAuthLost: the authorization is lost, the account must sign in.
	StateAuthLost
	// StateBanned: the phone number is banned or the account is deleted.
	StateBanned

	stateCount = int(StateBanned) + 1
)

// String implements fmt.Stringer.
func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateReady:
		return "ready"
	case StateFloodWait:
		return "flood_wait"
	case StateConnecting:
		return "connecting"
	case StateDisconnected:
		return "disconnected"
	case StateFrozen:
		return "frozen"
	case StateAuthLost:
		return "auth_lost"
	case StateBanned:
		return "banned"
	default:
		return "unknown"
	}
}

// Signal is what accounts are compared by, over Options.Window.
type Signal uint8

// Signals.
const (
	// Requests sent to the server.
	Requests Signal = iota
	// Errors: failed requests, FLOOD_WAIT included.
	Errors
	// FloodWait: seconds of FLOOD_WAIT answered by the server.
	FloodWait
	// Disconnects: lost primary connections.
	Disconnects

	signalCount = int(Disconnects) + 1
)

// String implements fmt.Stringer.
func (s Signal) String() string {
	switch s {
	case Requests:
		return "requests"
	case Errors:
		return "errors"
	case FloodWait:
		return "flood_wait"
	case Disconnects:
		return "disconnects"
	default:
		return "unknown"
	}
}

// Event is a state change of an account.
type Event struct {
	Time    time.Time
	Account string
	Group   string
	From    State
	To      State
	// Reason is the RPC error type or the kind of the lost authorization
	// that caused the change, if any.
	Reason string
	// Dump is the record of the account before it got to StateAuthLost,
	// StateFrozen or StateBanned.
	Dump *blackbox.Dump
}

// Defaults of Options.
const (
	DefaultWindow        = 10 * time.Minute
	DefaultFrozenTTL     = 2 * time.Hour
	DefaultOutlierFactor = 5
	DefaultTop           = 5
	// DefaultBlackboxSize is smaller than the default of package blackbox:
	// 64 entries are about 8 KB an account.
	DefaultBlackboxSize = 64
)

// Options of a Fleet.
type Options struct {
	// MeterProvider for the gotd.fleet.* metrics.
	MeterProvider metric.MeterProvider
	// OnEvent is called on every state change of an account, on the
	// goroutine that caused it (a request, a connection): it must not block.
	OnEvent func(Event)
	// OnLost is called when an account gets to StateFrozen, StateAuthLost
	// or StateBanned, with the record of what it did before. Same goroutine
	// and constraints as OnEvent, after it.
	OnLost func(Event)
	// OnFloodWait is called for every FLOOD_WAIT answered to an account,
	// on the goroutine of the request: it must not block.
	OnFloodWait func(Request)
	// OnTimeout is called for every request of an account that failed
	// without an answer in time (context.DeadlineExceeded): the client's
	// RequestTimeout or the caller's deadline. Same constraints.
	OnTimeout func(Request)
	// OnOutlier is called when an account becomes an outlier by a signal
	// (see Fleet.Outliers), once until it is not one anymore. Called from
	// Fleet.Run, which a Manager runs.
	OnOutlier func(Outlier)
	// Window is the period the signals of an account are summed over, to
	// compare accounts. Defaults to DefaultWindow.
	Window time.Duration
	// OutlierFactor: an account is an outlier by a signal when it has more
	// than OutlierFactor times the median of the fleet, and more than the
	// signal's floor (OutlierMin). Defaults to DefaultOutlierFactor.
	OutlierFactor float64
	// OutlierMin are the floors of the signals, below which an account is
	// not an outlier whatever the median is: by default 10 errors, 60
	// seconds of flood wait, 5 disconnects; requests are not checked.
	OutlierMin map[Signal]float64
	// Top is the number of the worst accounts reported by name in
	// gotd.fleet.worst, per signal. Defaults to DefaultTop; negative
	// disables the metric.
	Top int
	// FrozenTTL is how long an account stays in StateFrozen after the last
	// sign of it: the client checks a freeze at most once an hour.
	// Defaults to DefaultFrozenTTL.
	FrozenTTL time.Duration
	// BlackboxSize is the number of events recorded per account. Defaults
	// to DefaultBlackboxSize; negative disables the records.
	BlackboxSize int
	// Headroom is the model of the server's limits shared by the accounts:
	// each account counts its requests against it (package headroom), and
	// a flood wait of one teaches all. Optional: nil disables the headroom.
	Headroom *headroom.Model
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

func (o *Options) setDefaults() {
	if o.MeterProvider == nil {
		o.MeterProvider = noop.NewMeterProvider()
	}
	if o.Window <= 0 {
		o.Window = DefaultWindow
	}
	if o.OutlierFactor <= 0 {
		o.OutlierFactor = DefaultOutlierFactor
	}
	floors := map[Signal]float64{Errors: 10, FloodWait: 60, Disconnects: 5}
	for s, v := range o.OutlierMin {
		floors[s] = v
	}
	o.OutlierMin = floors
	if o.Top == 0 {
		o.Top = DefaultTop
	}
	if o.FrozenTTL <= 0 {
		o.FrozenTTL = DefaultFrozenTTL
	}
	if o.BlackboxSize == 0 {
		o.BlackboxSize = DefaultBlackboxSize
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// Fleet observes the accounts of a process. Safe for concurrent use.
type Fleet struct {
	opt     Options
	metrics *metrics

	mux      sync.RWMutex
	accounts map[string]*Account
}

// New creates a Fleet and registers its metrics. Close unregisters them.
func New(opt Options) (*Fleet, error) {
	opt.setDefaults()
	f := &Fleet{opt: opt, accounts: map[string]*Account{}}
	m, err := newMetrics(opt.MeterProvider, f)
	if err != nil {
		return nil, errors.Wrap(err, "metrics")
	}
	f.metrics = m
	return f, nil
}

// Close unregisters the metrics of the fleet.
func (f *Fleet) Close() error {
	return f.metrics.close()
}

// Account returns the account of the name, adding it to the fleet if it is
// new. The name is reported in events, statuses and gotd.fleet.worst.
func (f *Fleet) Account(name string) *Account {
	f.mux.Lock()
	defer f.mux.Unlock()
	if a, ok := f.accounts[name]; ok {
		return a
	}
	a := &Account{fleet: f, name: name, since: f.opt.Now()}
	if f.opt.BlackboxSize > 0 {
		a.box = blackbox.New(blackbox.Options{Size: f.opt.BlackboxSize, Now: f.opt.Now})
	}
	if f.opt.Headroom != nil {
		// No metric of its own: the fleet's gotd.fleet.headroom sums up.
		a.room, _ = headroom.New(headroom.Options{Model: f.opt.Headroom, Now: f.opt.Now})
	}
	f.accounts[name] = a
	return a
}

// Lookup returns the account of the name if the fleet has it.
func (f *Fleet) Lookup(name string) (*Account, bool) {
	f.mux.RLock()
	defer f.mux.RUnlock()
	a, ok := f.accounts[name]
	return a, ok
}

// Remove takes the account out of the fleet, e.g. when it is deleted from
// the application. Its client may go on; it is not observed anymore.
func (f *Fleet) Remove(name string) {
	f.mux.Lock()
	delete(f.accounts, name)
	f.mux.Unlock()
}

// Len returns the number of accounts.
func (f *Fleet) Len() int {
	f.mux.RLock()
	defer f.mux.RUnlock()
	return len(f.accounts)
}

// Request is a request of an account, for OnFloodWait and OnTimeout.
type Request struct {
	Time    time.Time
	Account string
	Group   string
	// Method is the TL name of the method.
	Method string
	// Wait is the delay of a FLOOD_WAIT.
	Wait time.Duration
	Err  error
}

// Outlier is an account that stands out from the fleet by a signal.
type Outlier struct {
	Time   time.Time
	Status Status
	Signal Signal
	// Value is the account's, Median the fleet's.
	Value, Median float64
}

// Status is an account at a moment.
type Status struct {
	Account string
	Group   string
	State   State
	// Since is when the account got to the state.
	Since time.Time
	// DC of the primary connection, 0 if unknown.
	DC int
	// Signals are summed over Options.Window, indexed by Signal.
	Signals [signalCount]float64
	// Health is the last health check, of a Manager.
	Health Health
}

// Signal returns the value of a signal.
func (s Status) Signal(sig Signal) float64 { return s.Signals[sig] }

// Statuses returns all accounts, sorted by name.
func (f *Fleet) Statuses() []Status {
	now := f.opt.Now()
	f.mux.RLock()
	out := make([]Status, 0, len(f.accounts))
	for _, a := range f.accounts {
		out = append(out, a.status(now))
	}
	f.mux.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	return out
}

// Counts returns the number of accounts by state.
func (f *Fleet) Counts() map[State]int {
	out := make(map[State]int, stateCount)
	for _, s := range f.Statuses() {
		out[s.State]++
	}
	return out
}

// Worst returns up to n accounts with the most of a signal over the window,
// most first, without those that have none.
func (f *Fleet) Worst(sig Signal, n int) []Status {
	return worst(f.Statuses(), sig, n)
}

func worst(all []Status, sig Signal, n int) []Status {
	var out []Status
	for _, s := range all {
		if s.Signals[sig] > 0 {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Signals[sig] > out[j].Signals[sig] })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Outliers returns the accounts that have more of a signal than
// Options.OutlierFactor times the median of the fleet and more than the
// floor of the signal, most first.
func (f *Fleet) Outliers(sig Signal) []Status {
	return f.outliers(f.Statuses(), sig)
}

func (f *Fleet) outliers(all []Status, sig Signal) []Status {
	floor, ok := f.opt.OutlierMin[sig]
	if !ok || len(all) == 0 {
		return nil
	}
	threshold := medianOf(all, sig) * f.opt.OutlierFactor
	if threshold < floor {
		threshold = floor
	}
	var out []Status
	for _, s := range all {
		if s.Signals[sig] > threshold {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Signals[sig] > out[j].Signals[sig] })
	return out
}

func medianOf(all []Status, sig Signal) float64 {
	if len(all) == 0 {
		return 0
	}
	values := make([]float64, len(all))
	for i, s := range all {
		values[i] = s.Signals[sig]
	}
	sort.Float64s(values)
	return values[len(values)/2]
}

func (f *Fleet) emit(ctx context.Context, e Event) {
	f.metrics.transition(ctx, e.From, e.To)
	if f.opt.OnEvent != nil {
		f.opt.OnEvent(e)
	}
	if f.opt.OnLost != nil && e.To >= StateFrozen && e.To > e.From {
		f.opt.OnLost(e)
	}
}

// Run finds outliers every sixth of Options.Window and calls OnOutlier for
// the new ones, until ctx is done. Without OnOutlier it returns at once.
func (f *Fleet) Run(ctx context.Context) error {
	if f.opt.OnOutlier == nil {
		return nil
	}
	t := time.NewTicker(f.opt.Window / buckets)
	defer t.Stop()
	// Accounts that are outliers now, by signal.
	known := map[Signal]map[string]bool{}
	for {
		f.findOutliers(known)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (f *Fleet) findOutliers(known map[Signal]map[string]bool) {
	all := f.Statuses()
	now := f.opt.Now()
	for i := 0; i < signalCount; i++ {
		sig := Signal(i)
		if _, ok := f.opt.OutlierMin[sig]; !ok {
			continue
		}
		median := medianOf(all, sig)
		current := map[string]bool{}
		for _, s := range f.outliers(all, sig) {
			current[s.Account] = true
			if known[sig][s.Account] {
				continue
			}
			f.opt.OnOutlier(Outlier{Time: now, Status: s, Signal: sig, Value: s.Signals[sig], Median: median})
		}
		known[sig] = current
	}
}

// GroupStatus is a group of accounts at a moment.
type GroupStatus struct {
	Group    string
	Accounts int
	// States counts the accounts by state.
	States map[State]int
}

// Connected returns the share of the accounts of the group that are
// connected (ready or in a flood wait), of those not idle.
func (g GroupStatus) Connected() float64 {
	active := g.Accounts - g.States[StateIdle]
	if active <= 0 {
		return 0
	}
	return float64(g.States[StateReady]+g.States[StateFloodWait]) / float64(active)
}

// Groups returns the accounts by group, sorted by group; accounts without
// a group are in the group "". A group whose accounts are all disconnected
// at once points to their proxy or network rather than to the accounts.
func (f *Fleet) Groups() []GroupStatus {
	by := map[string]*GroupStatus{}
	for _, s := range f.Statuses() {
		g := by[s.Group]
		if g == nil {
			g = &GroupStatus{Group: s.Group, States: map[State]int{}}
			by[s.Group] = g
		}
		g.Accounts++
		g.States[s.State]++
	}
	out := make([]GroupStatus, 0, len(by))
	for _, g := range by {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

// ClassHeadroom is the headroom of a class of requests over the accounts.
type ClassHeadroom struct {
	Class string
	// Accounts that sent requests of the class.
	Accounts int
	// Min and Median of the headroom of those accounts; Worst is the
	// account with the least.
	Min, Median float64
	Worst       string
}

// Headroom returns the headroom of each class with a ceiling over the
// accounts, the least first; nil without Options.Headroom.
func (f *Fleet) Headroom() []ClassHeadroom {
	if f.opt.Headroom == nil {
		return nil
	}
	f.mux.RLock()
	accounts := make([]*Account, 0, len(f.accounts))
	for _, a := range f.accounts {
		accounts = append(accounts, a)
	}
	f.mux.RUnlock()

	type left struct {
		account string
		left    float64
	}
	byClass := map[string][]left{}
	for _, a := range accounts {
		for _, h := range a.room.Headrooms() {
			if h.Count == 0 {
				// Not used by the account now.
				continue
			}
			byClass[h.Class] = append(byClass[h.Class], left{a.name, h.Left})
		}
	}
	out := make([]ClassHeadroom, 0, len(byClass))
	for class, list := range byClass {
		sort.Slice(list, func(i, j int) bool { return list[i].left < list[j].left })
		out = append(out, ClassHeadroom{
			Class:    class,
			Accounts: len(list),
			Min:      list[0].left,
			Median:   list[len(list)/2].left,
			Worst:    list[0].account,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Min < out[j].Min })
	return out
}
