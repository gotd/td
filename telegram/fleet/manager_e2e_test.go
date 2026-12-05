package fleet_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/tdsync"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/fleet"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

// Two accounts of a DirStore run real clients against the test server, each
// with its own session file.
func TestManagerE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := tdsync.NewCancellableGroup(ctx)

	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	c.Dispatch(2, "server").HandleFunc(tg.UsersGetUsersRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		return server.SendVector(req, &tg.User{ID: 10, AccessHash: 10, Self: true})
	})
	g.Go(c.Up)
	select {
	case <-c.Ready():
	case <-ctx.Done():
		t.Fatal("cluster is not ready")
	}

	store := fleet.DirStore{Dir: t.TempDir()}
	for _, name := range []string{"alice", "bob"} {
		require.NoError(t, store.Save(ctx, fleet.Spec{Name: name}))
	}
	var (
		mux  sync.Mutex
		self = map[string]int64{}
		all  sync.WaitGroup
	)
	all.Add(2)
	m, err := fleet.NewManager(fleet.ManagerOptions{
		Store: store, AppID: 1, AppHash: "hash",
		Options: func(fleet.Spec) (telegram.Options, error) {
			return telegram.Options{
				PublicKeys: c.Keys(), Resolver: c.Resolver(), DCList: c.List(),
				NoUpdates: true,
			}, nil
		},
		Run: func(ctx context.Context, member *fleet.Member) error {
			me, err := member.Telegram().Self(ctx)
			if err != nil {
				return err
			}
			mux.Lock()
			self[member.Spec.Name] = me.ID
			mux.Unlock()
			all.Done()
			<-ctx.Done()
			return nil
		},
	})
	require.NoError(t, err)
	g.Go(m.Run)

	done := make(chan struct{})
	go func() { all.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("accounts did not start")
	}
	require.Equal(t, map[string]int64{"alice": 10, "bob": 10}, self)
	require.Equal(t, map[fleet.State]int{fleet.StateReady: 2}, m.Fleet().Counts())
	for _, name := range []string{"alice", "bob"} {
		data, err := store.Session(name).LoadSession(ctx)
		require.NoError(t, err, name)
		require.NotEmpty(t, data, "the session of %s is stored", name)
	}
	cancel()
	_ = g.Wait()
}
