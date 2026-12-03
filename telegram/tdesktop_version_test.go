package telegram

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/tg"
)

// DeviceTDesktopWindows must claim the version of Telegram Desktop that
// speaks the layer of the client: run make download_schema, which updates
// both, instead of updating the schema alone.
func TestTDesktopVersionMatchesLayer(t *testing.T) {
	require.Equal(t, tg.Layer, tdesktopLayer,
		"layer of the schema and of Telegram Desktop %s differ", tdesktopAppVersion)
	require.Equal(t, tdesktopAppVersion+" x64", DeviceTDesktopWindows().AppVersion)
}
