package mtproto

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/gotd/log"
	"github.com/gotd/log/logzap"
	"github.com/gotd/neo"
)

// Acks that fail to be written because the connection is closing are
// dropped quietly: the server resends on the next connection.
func TestConnAckLoopClosing(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	for range 50 {
		acks := make(chan int64, 1)
		acks <- 1
		c := &Conn{
			clock:        neo.NewTime(time.Unix(100, 0)),
			log:          log.For(logzap.New(zap.New(core))),
			ackSendChan:  acks,
			ackBatchSize: 1,
			ackInterval:  time.Hour,
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, c.ackLoop(ctx), context.Canceled)
	}
	require.Zero(t, logs.Len(), "%v", logs.All())
}
