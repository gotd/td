package fleet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
)

func TestManagerHealth(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	for _, name := range []string{"alice", "bob", "carol"} {
		require.NoError(t, store.Save(ctx, Spec{Name: name}))
	}
	require.NoError(t, store.Save(ctx, Spec{Name: "paused", Paused: true}))
	tm := newTestManager(t, store)
	var bobChecks atomic.Int64
	tm.opt.CheckInterval = 5 * time.Millisecond
	tm.opt.Check = func(ctx context.Context, m *Member) error {
		if m.Spec.Name == "bob" {
			bobChecks.Add(1)
			return errors.New("timeout")
		}
		return nil
	}
	tm.start(t)
	for _, name := range []string{"alice", "bob", "carol"} {
		tm.waitState(t, name, StateReady)
	}

	// Periodic checks run and are recorded.
	require.Eventually(t, func() bool { return bobChecks.Load() >= 3 }, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return tm.Fleet().Account("alice").Status().Health.OK() },
		5*time.Second, time.Millisecond)
	bob := tm.Fleet().Account("bob").Status().Health
	require.False(t, bob.OK())
	require.Equal(t, "timeout", bob.Err)

	// On demand.
	h, err := tm.Check(ctx, "alice")
	require.NoError(t, err)
	require.True(t, h.OK())
	_, err = tm.Check(ctx, "paused")
	require.Error(t, err, "not running")

	// bob failed its check; the paused account is not unhealthy.
	r := tm.Report(0.5)
	require.True(t, r.OK)
	require.Equal(t, 3, r.Running)
	require.Equal(t, map[string]int{"ready": 3, "idle": 1}, r.Accounts)
	require.Len(t, r.Unhealthy, 1)
	require.Equal(t, "bob", r.Unhealthy[0].Name)

	// Two of three lose their authorization: more than half unready.
	tm.opt.CheckInterval = -1
	for _, name := range []string{"bob", "carol"} {
		tm.clients.fail[name] = []error{tgerr.New(401, "SESSION_REVOKED")}
		tm.Stop(name)
		<-tm.stops
		require.NoError(t, tm.Start(ctx, name))
		<-tm.stops
	}
	r = tm.Report(0.5)
	require.True(t, r.OK, "stopped accounts don't count: only alice runs")
	require.Equal(t, 1, r.Running)
	require.Len(t, r.Unhealthy, 2)

	// Healthz serves the report, 503 when not OK.
	rec := httptest.NewRecorder()
	tm.Healthz(0.5).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var got HealthReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, 2, got.Accounts["auth_lost"])

	// alice, the one running account, loses its connection.
	tm.Fleet().Account("alice").connection(telegram.ConnectionStateEvent{
		DC: 2, State: telegram.ConnectionStateDisconnected,
	})
	rec = httptest.NewRecorder()
	tm.Healthz(0.5).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
