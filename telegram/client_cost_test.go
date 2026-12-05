package telegram_test

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"runtime"
	"runtime/pprof"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/session"
	"github.com/gotd/td/tdsync"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

// TestClientCost reports what an idle connected client costs: goroutines of
// the client alone, and memory together with the in-process test server,
// which is an upper bound. Set GOTD_COST_CLIENTS to the number of clients,
// e.g. 1000; it is skipped otherwise.
func TestClientCost(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("GOTD_COST_CLIENTS"))
	if n <= 0 {
		t.Skip("Set GOTD_COST_CLIENTS to run")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	g := tdsync.NewCancellableGroup(ctx)

	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	self := func(server *tgtest.Server, req *tgtest.Request) error {
		return server.SendVector(req, user)
	}
	c.Dispatch(2, "server").HandleFunc(tg.UsersGetUsersRequestTypeID, self)
	g.Go(c.Up)
	select {
	case <-c.Ready():
	case <-ctx.Done():
		t.Fatal("cluster is not ready")
	}

	measure := func() (heap, stack uint64) {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc, m.StackInuse
	}
	heap0, stack0 := measure()

	var ready sync.WaitGroup
	ready.Add(n)
	// Not more than 64 key exchanges at once.
	sem := make(chan struct{}, 64)
	for i := 0; i < n; i++ {
		g.Go(func(ctx context.Context) error {
			sem <- struct{}{}
			client := telegram.NewClient(1, "hash", telegram.Options{
				UpdateHandler:  telegram.UpdateHandlerFunc(func(context.Context, tg.UpdatesClass) error { return nil }),
				PublicKeys:     c.Keys(),
				Resolver:       c.Resolver(),
				SessionStorage: &session.StorageMemory{},
				DCList:         c.List(),
			})
			var err error
			// Goroutines started by the client inherit the label.
			pprof.Do(ctx, pprof.Labels("side", "client"), func(ctx context.Context) {
				err = client.Run(ctx, func(ctx context.Context) error {
					<-sem
					ready.Done()
					<-ctx.Done()
					return nil
				})
			})
			return err
		})
	}
	done := make(chan struct{})
	go func() { ready.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("clients are not ready")
	}
	// Let the connections settle.
	time.Sleep(3 * time.Second)

	heap1, stack1 := measure()
	var profile bytes.Buffer
	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&profile, 1))
	// Blocks of "N @ ..." followed by "# labels: {"side":"client"}".
	var clientGoroutines int
	for _, block := range regexp.MustCompile(`(?m)^(\d+) @[^\n]*\n# labels: \{"side":"client"\}`).
		FindAllStringSubmatch(profile.String(), -1) {
		k, _ := strconv.Atoi(block[1])
		clientGoroutines += k
	}

	if os.Getenv("GOTD_COST_PROFILE") != "" {
		t.Log(profile.String())
	}

	per := func(v uint64) float64 { return float64(v) / float64(n) / 1024 }
	t.Logf("%d idle clients: %.1f goroutines per client; with the test server: %.0f KB heap + %.0f KB stacks per client",
		n, float64(clientGoroutines)/float64(n), per(heap1-heap0), per(stack1-stack0))
	cancel()
	_ = g.Wait()
}
