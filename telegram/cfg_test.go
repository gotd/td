package telegram

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestClient_fetchConfig(t *testing.T) {
	a := require.New(t)
	cfg := &tg.Config{
		ThisDC: 10,
	}
	client := newTestClient(func(id int64, body bin.Encoder) (bin.Encoder, error) {
		a.IsType(&tg.HelpGetConfigRequest{}, body)
		return cfg, nil
	})

	a.NoError(client.processUpdates(context.Background(), &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateConfig{}},
	}))

	a.Equal(*cfg, client.Config())
}
