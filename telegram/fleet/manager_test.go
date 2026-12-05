package fleet

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tgerr"
)

// fakeClient runs f, after failing as many times as fail says.
type fakeClient struct {
	m    *fakeClients
	spec Spec
	opts telegram.Options
}

type fakeClients struct {
	mux     sync.Mutex
	runs    map[string]int
	fail    map[string][]error // errors of the next runs, then f runs
	session map[string]session.Storage
	dial    bool // connect through the resolver of the options first
}

func (c *fakeClient) Run(ctx context.Context, f func(ctx context.Context) error) error {
	c.m.mux.Lock()
	c.m.runs[c.spec.Name]++
	c.m.session[c.spec.Name] = c.opts.SessionStorage
	var err error
	if errs := c.m.fail[c.spec.Name]; len(errs) > 0 {
		err, c.m.fail[c.spec.Name] = errs[0], errs[1:]
	}
	dial := c.m.dial
	c.m.mux.Unlock()
	if dial {
		if _, err := c.opts.Resolver.Primary(ctx, 2, dcs.List{}); err != nil {
			return err
		}
	}
	if tgerr.Is(err, "SESSION_REVOKED") {
		// As the client does: OnAuthLost decides.
		if stop := c.opts.OnAuthLost(ctx, err); stop != nil {
			return &telegram.AuthLostError{Err: err, Reason: stop}
		}
		return nil
	}
	if err != nil {
		return err
	}
	c.opts.OnConnectionStateEvent(telegram.ConnectionStateEvent{DC: 2, State: telegram.ConnectionStateReady})
	return f(ctx)
}

func (c *fakeClients) runsOf(name string) int {
	c.mux.Lock()
	defer c.mux.Unlock()
	return c.runs[name]
}

type testManager struct {
	*Manager
	clients *fakeClients
	stops   chan stopped
	cancel  context.CancelFunc
	done    chan error
}

type stopped struct {
	name string
	err  error
}

func newTestManager(t *testing.T, store Store) *testManager {
	tm := &testManager{
		clients: &fakeClients{runs: map[string]int{}, fail: map[string][]error{}, session: map[string]session.Storage{}},
		stops:   make(chan stopped, 10),
		done:    make(chan error, 1),
	}
	m, err := NewManager(ManagerOptions{
		Store: store,
		NewClient: func(s Spec, opts telegram.Options) Client {
			return &fakeClient{m: tm.clients, spec: s, opts: opts}
		},
		Backoff: func() backoff.BackOff { return backoff.NewConstantBackOff(time.Millisecond) },
		OnStop:  func(s Spec, err error) { tm.stops <- stopped{s.Name, err} },
	})
	require.NoError(t, err)
	tm.Manager = m
	return tm
}

func (tm *testManager) start(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tm.cancel = cancel
	go func() { tm.done <- tm.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-tm.done)
	})
}

func (tm *testManager) waitState(t *testing.T, name string, state State) {
	require.Eventually(t, func() bool {
		return tm.Fleet().Account(name).Status().State == state
	}, 5*time.Second, time.Millisecond, "%s: want %s", name, state)
}

func TestManager(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	require.NoError(t, store.Save(ctx, Spec{Name: "alice", Group: "proxy-1"}))
	require.NoError(t, store.Save(ctx, Spec{Name: "paused", Paused: true}))

	tm := newTestManager(t, store)
	// alice fails twice and is restarted.
	tm.clients.fail["alice"] = []error{errors.New("dial"), errors.New("dial")}
	tm.start(t)
	tm.waitState(t, "alice", StateReady)
	require.Equal(t, 3, tm.clients.runsOf("alice"))
	require.Equal(t, []string{"alice"}, tm.Running())
	require.Equal(t, StateIdle, tm.Fleet().Account("paused").Status().State, "known, not started")
	member, ok := tm.Member("alice")
	require.True(t, ok)
	require.Equal(t, "proxy-1", member.Spec.Group)
	require.Nil(t, member.Telegram(), "a fake client")
	require.Same(t, store.Session("alice"), tm.clients.session["alice"])

	// A new account starts at once; a name is checked.
	require.NoError(t, tm.Add(ctx, Spec{Name: "bob"}))
	tm.waitState(t, "bob", StateReady)
	require.Error(t, tm.Add(ctx, Spec{Name: "bob"}), "exists")
	require.Error(t, tm.Add(ctx, Spec{Name: "../x"}))

	// A lost authorization stops the account for good.
	tm.clients.fail["bob"] = []error{tgerr.New(401, "SESSION_REVOKED")}
	require.NoError(t, tm.Restart(ctx, "bob"))
	s := <-tm.stops
	require.Equal(t, "bob", s.name)
	require.Nil(t, s.err, "stopped by Restart")
	s = <-tm.stops
	require.Equal(t, "bob", s.name)
	require.True(t, IsFinal(s.err), "%v", s.err)
	require.Equal(t, 2, tm.clients.runsOf("bob"))
	require.Equal(t, []string{"alice"}, tm.Running())
	// After it signs in again, Start brings it back.
	require.NoError(t, tm.Start(ctx, "bob"))
	require.Eventually(t, func() bool { return len(tm.Running()) == 2 }, 5*time.Second, time.Millisecond)

	// Pause and resume, kept in the store.
	require.NoError(t, tm.Pause(ctx, "alice", "too many flood waits"))
	require.Equal(t, []string{"bob"}, tm.Running())
	spec, err := store.Account(ctx, "alice")
	require.NoError(t, err)
	require.Equal(t, Spec{Name: "alice", Group: "proxy-1", Paused: true, PauseReason: "too many flood waits"}, spec)
	require.NoError(t, tm.Start(ctx, "alice"), "paused: nothing to do")
	require.Equal(t, []string{"bob"}, tm.Running())
	require.NoError(t, tm.Resume(ctx, "paused"))
	tm.waitState(t, "paused", StateReady)

	// Remove stops and forgets.
	require.NoError(t, tm.Remove(ctx, "bob"))
	_, err = store.Account(ctx, "bob")
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, []string{"paused"}, tm.Running())
	require.Equal(t, 2, tm.Fleet().Len())
}

// Run returning nil stops the account; Run returning an error restarts it.
func TestManagerRunResult(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	require.NoError(t, store.Save(ctx, Spec{Name: "job"}))
	tm := newTestManager(t, store)
	var calls int
	tm.opt.Run = func(ctx context.Context, m *Member) error {
		calls++
		if calls < 3 {
			return errors.New("again")
		}
		return nil
	}
	tm.start(t)
	s := <-tm.stops
	require.NoError(t, s.err)
	require.Equal(t, 3, calls)
	require.Empty(t, tm.Running())
}

func TestDirStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := DirStore{Dir: filepath.Join(dir, "accounts")}

	specs, err := store.Accounts(ctx)
	require.NoError(t, err)
	require.Empty(t, specs, "no directory yet")

	alice := Spec{Name: "alice", Group: "proxy-1", Labels: map[string]string{"owner": "ops"}}
	require.NoError(t, store.Save(ctx, alice))
	require.NoError(t, store.Save(ctx, Spec{Name: "bob", Paused: true, PauseReason: "x"}))
	require.Error(t, store.Save(ctx, Spec{Name: ".."}))
	require.NoError(t, os.MkdirAll(filepath.Join(store.Dir, "not-an-account"), 0o700))

	specs, err = store.Accounts(ctx)
	require.NoError(t, err)
	require.Equal(t, []Spec{alice, {Name: "bob", Paused: true, PauseReason: "x"}}, specs)
	_, err = store.Account(ctx, "carol")
	require.ErrorIs(t, err, ErrNotFound)

	// The session of an account that is not saved yet, e.g. imported first.
	sess := store.Session("carol")
	_, err = sess.LoadSession(ctx)
	require.ErrorIs(t, err, session.ErrNotFound)
	require.NoError(t, sess.StoreSession(ctx, []byte("data")))
	data, err := store.Session("carol").LoadSession(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte("data"), data)
	info, err := os.Stat(filepath.Join(store.Dir, "carol", "session.json"))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	require.NoError(t, store.Delete(ctx, "alice"))
	require.NoError(t, store.Delete(ctx, "alice"), "again")
	_, err = os.Stat(filepath.Join(store.Dir, "alice"))
	require.True(t, os.IsNotExist(err))
}

func TestManagerImport(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	tm := newTestManager(t, store)
	tm.start(t)

	key := make([]byte, 256)
	key[0] = 1
	data := &session.Data{DC: 2, Addr: "149.154.167.41:443", AuthKey: key, AuthKeyID: make([]byte, 8), UserID: 42}
	require.NoError(t, tm.Import(ctx, Spec{Name: "imported", Group: "proxy-1"}, data))
	tm.waitState(t, "imported", StateReady)

	got, err := (&session.Loader{Storage: tm.clients.session["imported"]}).Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, got.DC)
	require.Equal(t, key, got.AuthKey)
	require.Equal(t, int64(42), got.UserID)

	require.Error(t, tm.Import(ctx, Spec{Name: "imported"}, data), "exists")
	require.Error(t, tm.Import(ctx, Spec{Name: "nokey"}, &session.Data{DC: 2}))
	_, err = store.Account(ctx, "nokey")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestManagerLazy(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	require.NoError(t, store.Save(ctx, Spec{Name: "lazy", Lazy: true}))
	require.NoError(t, store.Save(ctx, Spec{Name: "sleepy", Lazy: true, Paused: true}))
	require.NoError(t, store.Save(ctx, Spec{Name: "eager"}))
	tm := newTestManager(t, store)
	tm.opt.IdleTimeout = 50 * time.Millisecond
	var runs atomic.Int32
	tm.opt.Run = func(ctx context.Context, m *Member) error {
		runs.Add(1)
		<-ctx.Done()
		return nil
	}

	require.ErrorIs(t, tm.Do(ctx, "lazy", nil), ErrNotRunning, "manager does not run")
	tm.start(t)
	tm.waitState(t, "eager", StateReady)
	require.Equal(t, []string{"eager"}, tm.Running(), "lazy waits for Do")
	require.Equal(t, StateIdle, tm.Fleet().Account("lazy").Status().State)

	// Do starts it, waits until it is up and keeps it while fn runs.
	require.NoError(t, tm.Do(ctx, "lazy", func(ctx context.Context, m *Member) error {
		require.Equal(t, "lazy", m.Spec.Name)
		require.Equal(t, StateReady, m.Account.Status().State)
		time.Sleep(100 * time.Millisecond)
		return nil
	}))
	require.Equal(t, []string{"eager", "lazy"}, tm.Running(), "not idle long enough yet")
	// Then it stops as idle, with no OnStop: it is not stopped for good.
	require.Eventually(t, func() bool { return len(tm.Running()) == 1 }, 5*time.Second, time.Millisecond)
	tm.waitState(t, "lazy", StateIdle)
	select {
	case s := <-tm.stops:
		t.Fatalf("OnStop(%s, %v)", s.name, s.err)
	default:
	}
	require.Equal(t, int32(1), runs.Load(), "Run is for accounts that are not lazy")

	// And starts again for the next call; calls at once share the client.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert := func(err error) {
				if err != nil {
					t.Error(err)
				}
			}
			assert(tm.Do(ctx, "lazy", func(context.Context, *Member) error { return nil }))
		}()
	}
	wg.Wait()
	require.Equal(t, 2, tm.clients.runsOf("lazy"))

	// The others: Do uses a running account, refuses a stopped or paused one.
	require.NoError(t, tm.Do(ctx, "eager", func(context.Context, *Member) error { return nil }))
	require.ErrorIs(t, tm.Do(ctx, "sleepy", nil), ErrNotRunning)
	require.NoError(t, tm.Resume(ctx, "sleepy"))
	require.NotContains(t, tm.Running(), "sleepy", "resumed, still lazy")
	tm.Stop("eager")
	<-tm.stops
	require.ErrorIs(t, tm.Do(ctx, "eager", nil), ErrNotRunning)
	_, err := store.Account(ctx, "nobody")
	require.ErrorIs(t, tm.Do(ctx, "nobody", nil), err)
}
