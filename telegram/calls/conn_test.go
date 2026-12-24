package calls

import (
	"testing"

	"github.com/gotd/log"
	"github.com/stretchr/testify/require"
)

func TestConnCallbacksAndState(t *testing.T) {
	c := newConn(true, log.For(log.Nop))
	require.Equal(t, "new", c.State())

	c.addTracks()
	require.NotNil(t, c.AudioTrack())
	require.NotNil(t, c.VideoTrack())
	require.NotZero(t, c.AudioSSRC())
	require.Equal(t, c.AudioSSRC()+1, c.VideoSSRC())

	connected := 0
	c.OnConnected(func() { connected++ })
	c.OnDisconnected(func() {})
	c.OnStateChange(func(string) {})
	require.Equal(t, 0, connected, "OnConnected must not fire before connection")

	// Simulate ICE+DTLS connected.
	c.mu.Lock()
	c.iceConnected = true
	c.dtlsConnected = true
	c.mu.Unlock()
	c.updateState()
	require.Equal(t, 1, connected)
	require.Equal(t, "connected", c.State())

	// Setting OnConnected after the fact fires immediately.
	fired := false
	c.OnConnected(func() { fired = true })
	require.True(t, fired)
}

func TestConnFireDisconnectedOnce(t *testing.T) {
	c := newConn(false, log.For(log.Nop))
	n := 0
	c.OnDisconnected(func() { n++ })
	c.fireDisconnected()
	c.fireDisconnected()
	require.Equal(t, 1, n)
	require.Equal(t, "closed", c.State())
	require.NoError(t, c.Close()) // nil pc
}

func TestConnEmitJSON(t *testing.T) {
	c := newConn(true, log.For(log.Nop))
	var sent []byte
	c.emit = func(b []byte) { sent = b }
	c.emitJSON(map[string]string{"@type": "X"})
	require.Contains(t, string(sent), "@type")
}

func TestConnOnSignal(t *testing.T) {
	c := newConn(true, log.For(log.Nop))

	require.NoError(t, c.onSignal([]byte(`{"@type":"MediaState","videoState":"active"}`)))
	require.NoError(t, c.onSignal([]byte(`{"@type":"SomethingUnknown"}`)))
	require.Error(t, c.onSignal([]byte(`not json`)))
}

// TestConnHandleNegotiate verifies that an early offer and its
// retransmission remain pending until DTLS is ready.
func TestConnHandleNegotiate(t *testing.T) {
	c := newConn(false, log.For(log.Nop))
	c.neg = newContentNegotiation()
	c.emit = func(data []byte) {
		t.Errorf("unexpected response before DTLS is ready: %s", data)
	}

	offer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: "999",
		Contents:   []mediaContent{audioContent(5000)},
	}
	data, err := jsonMarshal(offer)
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, c.onSignal(data))
		require.Equal(t, offer, c.pendingOffer)
		require.Nil(t, c.neg.localOffer)
		require.Nil(t, c.neg.localAnswer)
	}
}
