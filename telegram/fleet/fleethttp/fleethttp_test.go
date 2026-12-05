package fleethttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/fleet"
)

type idleClient struct{}

func (idleClient) Run(ctx context.Context, f func(ctx context.Context) error) error {
	return f(ctx)
}

type api struct {
	t   *testing.T
	srv *httptest.Server
	m   *fleet.Manager
	st  *fleet.MemoryStore
}

func newAPI(t *testing.T, opt Options) *api {
	t.Helper()
	st := fleet.NewMemoryStore()
	m, err := fleet.NewManager(fleet.ManagerOptions{
		Store:         st,
		CheckInterval: -1,
		NewClient:     func(fleet.Spec, telegram.Options) fleet.Client { return idleClient{} },
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = m.Run(ctx) }()
	srv := httptest.NewServer(Handler(m, opt))
	t.Cleanup(func() {
		srv.Close()
		cancel()
		<-done
	})
	// Wait for Run to take the context.
	require.Eventually(t, func() bool {
		return m.Add(ctx, fleet.Spec{Name: "probe"}) == nil && m.Remove(ctx, "probe") == nil
	}, time.Second, time.Millisecond)
	return &api{t: t, srv: srv, m: m, st: st}
}

func (a *api) do(method, path, body string, out any) int {
	a.t.Helper()
	req, err := http.NewRequest(method, a.srv.URL+path, strings.NewReader(body))
	require.NoError(a.t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(a.t, err)
	defer func() { _ = res.Body.Close() }()
	if out != nil && res.StatusCode != http.StatusNoContent {
		// Start from zero: omitted fields must not keep older values.
		v := reflect.ValueOf(out).Elem()
		v.Set(reflect.Zero(v.Type()))
		require.NoError(a.t, json.NewDecoder(res.Body).Decode(out))
	}
	return res.StatusCode
}

func (a *api) running(name string) bool {
	_, ok := a.m.Member(name)
	return ok
}

func TestAccounts(t *testing.T) {
	a := newAPI(t, Options{})
	var acc Account
	require.Equal(t, http.StatusCreated, a.do("POST", "/accounts", `{"name":"a1","group":"proxy-1","labels":{"role":"bot"}}`, &acc))
	require.Equal(t, "proxy-1", acc.Group)
	require.Eventually(t, func() bool { return a.running("a1") }, time.Second, time.Millisecond)

	var e apiError
	require.Equal(t, http.StatusConflict, a.do("POST", "/accounts", `{"name":"a1"}`, &e))
	require.Equal(t, http.StatusBadRequest, a.do("POST", "/accounts", `{"name":"../x"}`, &e))
	require.Equal(t, http.StatusBadRequest, a.do("POST", "/accounts", `{"name":"a2","nope":1}`, &e))
	require.Equal(t, http.StatusNotFound, a.do("GET", "/accounts/a2", "", &e))
	require.Equal(t, http.StatusBadRequest, a.do("GET", "/accounts/a%20b", "", &e))

	var all []Account
	require.Equal(t, http.StatusOK, a.do("GET", "/accounts", "", &all))
	require.Len(t, all, 1)
	require.True(t, all[0].Running)
	require.Equal(t, "bot", all[0].Labels["role"])
	require.Contains(t, all[0].Signals, "flood_wait")

	// Pause survives in the store; resume starts again.
	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/pause", `{"reason":"spam report"}`, &acc))
	require.True(t, acc.Paused)
	require.Equal(t, "spam report", acc.PauseReason)
	require.False(t, acc.Running)
	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/start", "", &acc))
	require.False(t, acc.Running, "paused accounts don't start")
	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/resume", "", &acc))
	require.False(t, acc.Paused)
	require.Eventually(t, func() bool { return a.running("a1") }, time.Second, time.Millisecond)

	// Update keeps the pause state and moves the group.
	require.Equal(t, http.StatusOK, a.do("PUT", "/accounts/a1", `{"group":"proxy-2"}`, &acc))
	require.Equal(t, "proxy-2", acc.Group)
	require.Nil(t, acc.Labels)
	s, err := a.st.Account(context.Background(), "a1")
	require.NoError(t, err)
	require.Equal(t, "proxy-2", s.Group)

	var h fleet.Health
	require.Eventually(t, func() bool { return a.running("a1") }, time.Second, time.Millisecond)
	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/check", "", &h))
	require.True(t, h.OK())

	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/stop", "", &acc))
	require.False(t, acc.Running)
	require.Equal(t, http.StatusConflict, a.do("POST", "/accounts/a1/check", "", &e))
	require.Equal(t, http.StatusNotFound, a.do("POST", "/accounts/a1/explode", "", &e))
	require.Equal(t, http.StatusOK, a.do("POST", "/accounts/a1/restart", "", &acc))
	require.Eventually(t, func() bool { return a.running("a1") }, time.Second, time.Millisecond)

	res, err := http.Get(a.srv.URL + "/accounts/a1/blackbox")
	require.NoError(t, err)
	var head struct{ Reason string }
	require.NoError(t, json.NewDecoder(res.Body).Decode(&head))
	_ = res.Body.Close()
	require.Equal(t, "requested", head.Reason)

	var f Fleet
	require.Equal(t, http.StatusOK, a.do("GET", "/fleet", "", &f))
	require.Len(t, f.Groups, 1)
	require.Equal(t, "proxy-2", f.Groups[0].Name)
	require.Contains(t, f.Worst, "errors")

	var rep fleet.HealthReport
	// The fake client never connects: the only account is not ready.
	require.Equal(t, http.StatusServiceUnavailable, a.do("GET", "/healthz", "", &rep))
	require.Equal(t, 1, rep.Running)
	require.Equal(t, "a1", rep.Unhealthy[0].Name)

	require.Equal(t, http.StatusNoContent, a.do("DELETE", "/accounts/a1", "", nil))
	require.False(t, a.running("a1"))
	require.Equal(t, http.StatusNotFound, a.do("DELETE", "/accounts/a1", "", &e))
	require.Equal(t, http.StatusNotFound, a.do("GET", "/accounts/a1/blackbox", "", &e))
}

func TestReadOnly(t *testing.T) {
	a := newAPI(t, Options{ReadOnly: true})
	var e apiError
	require.Equal(t, http.StatusForbidden, a.do("POST", "/accounts", `{"name":"a1"}`, &e))
	require.Equal(t, http.StatusForbidden, a.do("POST", "/accounts/a1/stop", "", &e))
	require.Equal(t, http.StatusForbidden, a.do("DELETE", "/accounts/a1", "", &e))
	var all []Account
	require.Equal(t, http.StatusOK, a.do("GET", "/accounts", "", &all))
	require.Empty(t, all)
}

// gramJS encodes a GramJS string session.
func gramJS(dc uint8, addr string, port uint16, key []byte) string {
	var b bytes.Buffer
	b.WriteByte(dc)
	_ = binary.Write(&b, binary.BigEndian, int16(len(addr)))
	b.WriteString(addr)
	_ = binary.Write(&b, binary.BigEndian, int16(port))
	b.Write(key)
	return "1" + base64.StdEncoding.EncodeToString(b.Bytes())
}

func TestImport(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 256)
	str := gramJS(2, "149.154.167.41", 443, key)
	body := `{"name":"imported","session":"` + str + `"}`

	var e apiError
	off := newAPI(t, Options{})
	require.Equal(t, http.StatusForbidden, off.do("POST", "/accounts", body, &e))
	require.Equal(t, http.StatusNotFound, off.do("GET", "/accounts/imported", "", &e))

	a := newAPI(t, Options{Import: true})
	var acc Account
	require.Equal(t, http.StatusCreated, a.do("POST", "/accounts", body, &acc))
	require.NotContains(t, acc.Name+acc.Group, str)
	data, err := (&session.Loader{Storage: a.st.Session("imported")}).Load(context.Background())
	require.NoError(t, err)
	require.Equal(t, key, data.AuthKey)
	require.Equal(t, 2, data.DC)

	require.Equal(t, http.StatusBadRequest, a.do("POST", "/accounts", `{"name":"bad","session":"1garbage"}`, &e))
	require.NotContains(t, e.Error, "1garbage")
}
