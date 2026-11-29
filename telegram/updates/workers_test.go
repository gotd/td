package updates

import (
	"context"
	"testing"

	"golang.org/x/sync/errgroup"
)

// testWorkers returns the context and the group for the channel workers of a
// test state. The workers outlive the call that starts them, so they are
// stopped and awaited when the test ends: otherwise they keep logging through
// zaptest after the test has finished, which is a data race.
func testWorkers(t testing.TB) (context.Context, *errgroup.Group) {
	ctx, cancel := context.WithCancel(context.Background())
	g := &errgroup.Group{}
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})
	return ctx, g
}
