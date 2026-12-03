package rpc

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/gotd/log/logzap"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/mt"
)

// Results nobody waits for are expected after a canceled request or a
// reconnect: only a result for an unknown request of this engine warns.
func TestEngineLateResult(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	e := New(NopSend, Options{Logger: logzap.New(zap.New(core))})
	defer e.ForceClose()

	// A request of a previous connection: before any request of this one.
	require.NoError(t, e.NotifyResult(5, &bin.Buffer{}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, e.Do(ctx, Request{MsgID: 10, Input: &mt.PingRequest{}}))
	require.NoError(t, e.NotifyResult(10, &bin.Buffer{})) // abandoned
	require.NoError(t, e.NotifyResult(7, &bin.Buffer{}))  // previous connection
	require.NoError(t, e.NotifyResult(20, &bin.Buffer{})) // unknown

	var got []string
	for _, l := range logs.FilterLevelExact(zapcore.DebugLevel).All() {
		if strings.HasPrefix(l.Message, "Result for") {
			got = append(got, l.Message)
		}
	}
	require.Equal(t, []string{
		"Result for a request of a previous connection",
		"Result for an abandoned request",
		"Result for a request of a previous connection",
	}, got)
	warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
	require.Len(t, warns, 1)
	require.Equal(t, int64(20), warns[0].ContextMap()["msg_id"])
}
