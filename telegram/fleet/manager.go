package fleet

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-faster/errors"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
)

// Client is what a Manager runs for an account: *telegram.Client.
type Client interface {
	Run(ctx context.Context, f func(ctx context.Context) error) error
}

// Member is a running account of a Manager.
type Member struct {
	Spec    Spec
	Account *Account
	Client  Client
}

// Telegram returns the client of the member, nil if
// ManagerOptions.NewClient made something else.
func (m *Member) Telegram() *telegram.Client {
	c, _ := m.Client.(*telegram.Client)
	return c
}

// ManagerOptions of a Manager.
type ManagerOptions struct {
	// Store keeps the accounts and their sessions. Required.
	Store Store
	// Fleet observes the accounts. Defaults to a new Fleet with default
	// options.
	Fleet *Fleet
	// AppID and AppHash of the clients.
	AppID   int
	AppHash string
	// Options returns the client options of an account, e.g. the proxy of
	// its group, middlewares, a logger with its name. SessionStorage is set
	// by the Manager from the Store. Optional.
	Options func(s Spec) (telegram.Options, error)
	// NewClient creates the client of an account. Defaults to
	// telegram.NewClient with AppID and AppHash; tests replace it.
	NewClient func(s Spec, opts telegram.Options) Client
	// Run is the work of an account while its client runs: return nil to
	// stop the account, an error to restart it. Defaults to waiting until the
	// account is stopped.
	Run func(ctx context.Context, m *Member) error
	// Backoff returns the delays between restarts of an account. Defaults to
	// exponential from 1 s to 5 min.
	Backoff func() backoff.BackOff
	// Check is the health check of a running account. Defaults to
	// DefaultCheck.
	Check Check
	// CheckInterval is how often a running account is checked. Defaults to
	// 15 minutes; negative disables the periodic checks.
	CheckInterval time.Duration
	// CheckTimeout bounds a check. Defaults to 30 s.
	CheckTimeout time.Duration
	// IdleTimeout is how long a lazy account (Spec.Lazy) runs after the
	// last call of Manager.Do. Defaults to 5 minutes.
	IdleTimeout time.Duration
	// Total is the budget of all the clients: connections and requests per
	// second. Zero is no limit.
	Total Limit
	// Limits returns the budget of a group (Spec.Group), shared by its
	// clients; it is called once per group. Accounts without a group have
	// only the Total. Optional.
	Limits func(group string) Limit
	// OnStop is called when an account stops for good: err is nil when it
	// was stopped or Run returned nil, the reason otherwise (a lost
	// authorization or a ban, see IsFinal).
	OnStop func(s Spec, err error)
}

func (o *ManagerOptions) setDefaults() error {
	if o.Store == nil {
		return errors.New("Store is required")
	}
	if o.Fleet == nil {
		f, err := New(Options{})
		if err != nil {
			return err
		}
		o.Fleet = f
	}
	if o.Options == nil {
		o.Options = func(Spec) (telegram.Options, error) { return telegram.Options{}, nil }
	}
	if o.NewClient == nil {
		appID, appHash := o.AppID, o.AppHash
		o.NewClient = func(_ Spec, opts telegram.Options) Client {
			return telegram.NewClient(appID, appHash, opts)
		}
	}
	if o.Run == nil {
		o.Run = func(ctx context.Context, _ *Member) error {
			<-ctx.Done()
			return nil
		}
	}
	if o.Check == nil {
		o.Check = DefaultCheck
	}
	if o.CheckInterval == 0 {
		o.CheckInterval = 15 * time.Minute
	}
	if o.CheckTimeout <= 0 {
		o.CheckTimeout = 30 * time.Second
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 5 * time.Minute
	}
	if o.Backoff == nil {
		o.Backoff = func() backoff.BackOff {
			b := backoff.NewExponentialBackOff()
			b.InitialInterval = time.Second
			b.MaxInterval = 5 * time.Minute
			b.MaxElapsedTime = 0
			return b
		}
	}
	return nil
}

// errAuthLost stops a client whose authorization is lost, when the options
// of the account have no OnAuthLost of their own.
var errAuthLost = errors.New("authorization lost")

// ErrNotRunning is returned by Manager.Do for an account that does not run
// and is not lazy, or is paused, or when the Manager does not run.
var ErrNotRunning = errors.New("account not running")

// errIdle stops a lazy account that was not used for a while.
var errIdle = errors.New("idle")

// IsFinal reports whether an account stopped for a reason that a restart
// does not fix: its authorization is lost or it is banned.
func IsFinal(err error) bool {
	var lost *telegram.AuthLostError
	return errors.As(err, &lost) || errors.Is(err, errAuthLost) ||
		telegram.IsAuthLost(err) || telegram.IsAccountBanned(err)
}

// Manager runs the accounts of a Store: it starts them, restarts them after
// an error, stops those that lost their authorization, and reports them to
// a Fleet. Safe for concurrent use.
type Manager struct {
	opt    ManagerOptions
	limits *limits

	mux     sync.Mutex
	ctx     context.Context // of Run, nil before
	running map[string]*runner
	wg      sync.WaitGroup
}

type runner struct {
	cancel context.CancelFunc
	done   chan struct{}
	member *Member

	// Guarded by Manager.mux.
	ready    chan struct{} // closed when the client of the member is up
	isReady  bool
	inflight int       // calls of Do
	used     time.Time // when Do last returned
	closing  bool      // stops as idle, Do waits for done
}

// NewManager creates a Manager. Call Run to start the accounts.
func NewManager(opt ManagerOptions) (*Manager, error) {
	if err := opt.setDefaults(); err != nil {
		return nil, err
	}
	return &Manager{
		opt:     opt,
		limits:  newLimits(opt.Total, opt.Limits, opt.Fleet),
		running: map[string]*runner{},
	}, nil
}

// Fleet returns the fleet the accounts are reported to.
func (m *Manager) Fleet() *Fleet { return m.opt.Fleet }

// Store returns the store of the accounts.
func (m *Manager) Store() Store { return m.opt.Store }

// Run starts the accounts of the Store that are not paused and runs them
// until ctx is done, then stops them all and waits.
func (m *Manager) Run(ctx context.Context) error {
	specs, err := m.opt.Store.Accounts(ctx)
	if err != nil {
		return errors.Wrap(err, "accounts")
	}
	m.mux.Lock()
	if m.ctx != nil {
		m.mux.Unlock()
		return errors.New("already running")
	}
	m.ctx = ctx
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		_ = m.opt.Fleet.Run(ctx)
	}()
	for _, s := range specs {
		m.opt.Fleet.Account(s.Name).SetGroup(s.Group)
		if !s.Paused && !s.Lazy {
			m.startLocked(s)
		}
	}
	m.mux.Unlock()

	<-ctx.Done()
	m.wg.Wait()
	return nil
}

// Add saves a new account and starts it, unless it is paused or lazy or
// the Manager is not running yet.
func (m *Manager) Add(ctx context.Context, s Spec) error {
	if _, err := m.opt.Store.Account(ctx, s.Name); err == nil {
		return errors.Wrapf(ErrExists, "account %q", s.Name)
	} else if !errors.Is(err, ErrNotFound) {
		return errors.Wrap(err, "check")
	}
	if err := m.opt.Store.Save(ctx, s); err != nil {
		return errors.Wrap(err, "save")
	}
	m.opt.Fleet.Account(s.Name).SetGroup(s.Group)
	if !s.Paused && !s.Lazy {
		m.mux.Lock()
		m.startLocked(s)
		m.mux.Unlock()
	}
	return nil
}

// Import adds an account with a session from elsewhere: Telegram Desktop
// (session.TDesktopSession), Telethon, Pyrogram, GramJS or gogram strings
// (session.StringSession). The session is stored before the account is
// saved and started; the client signs in with it, with no code.
func (m *Manager) Import(ctx context.Context, s Spec, data *session.Data) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if data == nil || len(data.AuthKey) != 256 {
		return errors.New("session without an auth key")
	}
	if _, err := m.opt.Store.Account(ctx, s.Name); err == nil {
		return errors.Wrapf(ErrExists, "account %q", s.Name)
	} else if !errors.Is(err, ErrNotFound) {
		return errors.Wrap(err, "check")
	}
	loader := session.Loader{Storage: m.opt.Store.Session(s.Name)}
	if err := loader.Save(ctx, data); err != nil {
		return errors.Wrap(err, "save session")
	}
	return m.Add(ctx, s)
}

// Remove stops an account and deletes it with its session from the Store.
func (m *Manager) Remove(ctx context.Context, name string) error {
	m.Stop(name)
	if err := m.opt.Store.Delete(ctx, name); err != nil {
		return errors.Wrap(err, "delete")
	}
	m.opt.Fleet.Remove(name)
	return nil
}

// Start starts a stopped account, e.g. after it signed in again. It does
// nothing for a running or paused account. A lazy account stops again after
// ManagerOptions.IdleTimeout.
func (m *Manager) Start(ctx context.Context, name string) error {
	s, err := m.opt.Store.Account(ctx, name)
	if err != nil {
		return err
	}
	if s.Paused {
		return nil
	}
	m.mux.Lock()
	m.startLocked(s)
	m.mux.Unlock()
	return nil
}

// Stop stops an account and waits for its client to finish. It stays in
// the Store and starts again with the next Run or Start.
func (m *Manager) Stop(name string) {
	m.mux.Lock()
	r, ok := m.running[name]
	m.mux.Unlock()
	if !ok {
		return
	}
	r.cancel()
	<-r.done
}

// Restart stops a running account and starts it again, e.g. after its
// options changed.
func (m *Manager) Restart(ctx context.Context, name string) error {
	m.Stop(name)
	return m.Start(ctx, name)
}

// Update changes the group and labels of an account and restarts it if it
// runs, so that ManagerOptions.Options sees the new spec. Its pause is
// kept: use Pause and Resume for that.
func (m *Manager) Update(ctx context.Context, s Spec) error {
	old, err := m.opt.Store.Account(ctx, s.Name)
	if err != nil {
		return err
	}
	s.Paused, s.PauseReason = old.Paused, old.PauseReason
	if err := m.opt.Store.Save(ctx, s); err != nil {
		return errors.Wrap(err, "save")
	}
	m.opt.Fleet.Account(s.Name).SetGroup(s.Group)
	if _, ok := m.Member(s.Name); ok {
		return m.Restart(ctx, s.Name)
	}
	return nil
}

// Pause stops an account and keeps it stopped, across restarts of the
// process, until Resume.
func (m *Manager) Pause(ctx context.Context, name, reason string) error {
	if err := m.update(ctx, name, func(s *Spec) { s.Paused, s.PauseReason = true, reason }); err != nil {
		return err
	}
	m.Stop(name)
	return nil
}

// Resume starts a paused account; a lazy one waits for Do.
func (m *Manager) Resume(ctx context.Context, name string) error {
	var lazy bool
	if err := m.update(ctx, name, func(s *Spec) { s.Paused, s.PauseReason, lazy = false, "", s.Lazy }); err != nil {
		return err
	}
	if lazy {
		return nil
	}
	return m.Start(ctx, name)
}

func (m *Manager) update(ctx context.Context, name string, fn func(s *Spec)) error {
	s, err := m.opt.Store.Account(ctx, name)
	if err != nil {
		return err
	}
	fn(&s)
	return m.opt.Store.Save(ctx, s)
}

// Running returns the names of the running accounts, sorted.
func (m *Manager) Running() []string {
	m.mux.Lock()
	out := make([]string, 0, len(m.running))
	for name := range m.running {
		out = append(out, name)
	}
	m.mux.Unlock()
	sort.Strings(out)
	return out
}

// Member returns the running account of the name.
func (m *Manager) Member(name string) (*Member, bool) {
	m.mux.Lock()
	defer m.mux.Unlock()
	r, ok := m.running[name]
	if !ok || r.member == nil {
		return nil, false
	}
	return r.member, true
}

// startLocked starts the account if the Manager runs and the account does
// not. Called with mux held.
func (m *Manager) startLocked(s Spec) {
	if m.ctx == nil || m.ctx.Err() != nil {
		return
	}
	if _, ok := m.running[s.Name]; ok {
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	r := &runner{cancel: cancel, done: make(chan struct{}), ready: make(chan struct{}), used: time.Now()}
	m.running[s.Name] = r
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(r.done)
		err := m.loop(ctx, s, r)
		cancel()
		m.mux.Lock()
		delete(m.running, s.Name)
		m.mux.Unlock()
		m.opt.Fleet.Account(s.Name).Stopped()
		if errors.Is(err, errIdle) {
			// Not for good: Do starts it again.
			return
		}
		if m.opt.OnStop != nil {
			m.opt.OnStop(s, err)
		}
	}()
}

// loop runs the client of an account until it is stopped, Run returns nil
// or the error is final; other errors restart it after a delay.
func (m *Manager) loop(ctx context.Context, s Spec, r *runner) error {
	b := m.opt.Backoff()
	for {
		start := time.Now()
		err := m.runOnce(ctx, s, r)
		switch {
		case ctx.Err() != nil:
			return nil
		case err == nil:
			return nil
		case IsFinal(err), errors.Is(err, errIdle):
			return err
		}
		// A client that ran for a while starts the delays anew.
		if time.Since(start) > 10*time.Minute {
			b.Reset()
		}
		delay := b.NextBackOff()
		if delay == backoff.Stop {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
}

func (m *Manager) runOnce(ctx context.Context, s Spec, r *runner) error {
	opts, err := m.opt.Options(s)
	if err != nil {
		return errors.Wrap(err, "options")
	}
	opts.SessionStorage = m.opt.Store.Session(s.Name)
	if opts.OnAuthLost == nil {
		// Nothing can be done without an authorization: stop instead of
		// failing every request.
		opts.OnAuthLost = func(context.Context, error) error { return errAuthLost }
	}
	m.limits.apply(&opts, s.Group)
	acc := m.opt.Fleet.Account(s.Name)
	acc.SetGroup(s.Group)
	acc.Apply(&opts)
	member := &Member{Spec: s, Account: acc, Client: m.opt.NewClient(s, opts)}
	m.mux.Lock()
	r.member = member
	if r.isReady {
		// The previous client was up: wait for this one.
		r.ready, r.isReady = make(chan struct{}), false
	}
	m.mux.Unlock()
	return member.Client.Run(ctx, func(ctx context.Context) error {
		checkCtx, stopChecks := context.WithCancel(ctx)
		defer stopChecks()
		go m.checkLoop(checkCtx, member)
		m.mux.Lock()
		if r.member == member && !r.isReady {
			close(r.ready)
			r.isReady = true
		}
		m.mux.Unlock()
		if s.Lazy {
			return m.idle(ctx, r)
		}
		return m.opt.Run(ctx, member)
	})
}

// idle waits until a lazy account was not used by Do for IdleTimeout and
// returns errIdle to stop it.
func (m *Manager) idle(ctx context.Context, r *runner) error {
	t := time.NewTimer(m.opt.IdleTimeout)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		m.mux.Lock()
		left := m.opt.IdleTimeout - time.Since(r.used)
		if r.inflight > 0 {
			left = m.opt.IdleTimeout
		} else if left <= 0 {
			r.closing = true
			m.mux.Unlock()
			return errIdle
		}
		m.mux.Unlock()
		t.Reset(left)
	}
}

// Do calls fn with the member of an account once its client is up. It
// starts a lazy account (Spec.Lazy) that is idle and keeps it running while
// fn runs and for ManagerOptions.IdleTimeout after. For an account that
// does not run otherwise, it returns ErrNotRunning.
//
// The client of the member is not restarted while fn runs, but it can fail:
// fn sees the errors of its requests.
func (m *Manager) Do(ctx context.Context, name string, fn func(ctx context.Context, member *Member) error) error {
	r, err := m.acquire(ctx, name)
	if err != nil {
		return err
	}
	defer func() {
		m.mux.Lock()
		r.inflight--
		r.used = time.Now()
		m.mux.Unlock()
	}()
	m.mux.Lock()
	ready := r.ready
	m.mux.Unlock()
	select {
	case <-ready:
	case <-r.done:
		return errors.Wrapf(ErrNotRunning, "account %q stopped", name)
	case <-ctx.Done():
		return ctx.Err()
	}
	m.mux.Lock()
	member := r.member
	m.mux.Unlock()
	return fn(ctx, member)
}

// acquire returns the runner of an account, started if it is lazy, with a
// call of Do counted.
func (m *Manager) acquire(ctx context.Context, name string) (*runner, error) {
	for {
		m.mux.Lock()
		r, ok := m.running[name]
		if ok && !r.closing {
			r.inflight++
			m.mux.Unlock()
			return r, nil
		}
		m.mux.Unlock()
		if ok {
			// Stopping as idle: start it again once it stopped.
			select {
			case <-r.done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		s, err := m.opt.Store.Account(ctx, name)
		if err != nil {
			return nil, err
		}
		if !s.Lazy || s.Paused {
			return nil, errors.Wrapf(ErrNotRunning, "account %q", name)
		}
		m.mux.Lock()
		if m.ctx == nil || m.ctx.Err() != nil {
			m.mux.Unlock()
			return nil, errors.Wrap(ErrNotRunning, "manager")
		}
		m.startLocked(s)
		m.mux.Unlock()
	}
}
