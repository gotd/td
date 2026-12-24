package calls

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNegotiateContentFeedbackSubtype guards against regressing the omitempty
// bug: tgcalls' FeedbackType parser rejects the whole NegotiateChannels message
// if any feedbackType lacks a "subtype" key, which silently breaks media setup.
func TestNegotiateContentFeedbackSubtype(t *testing.T) {
	for _, content := range []mediaContent{audioContent(1000), videoContent(1002)} {
		data, err := json.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		// Every feedbackType object must carry a "subtype" field.
		fbCount := 0
		for _, pt := range content.PayloadTypes {
			fbCount += len(pt.FeedbackTypes)
		}
		if got := strings.Count(string(data), `"subtype"`); got != fbCount {
			t.Fatalf("%s: %d subtype keys, want %d in %s", content.Type, got, fbCount, data)
		}
	}
}

func TestSignalingType(t *testing.T) {
	typ, err := signalingType([]byte(`{"@type":"InitialSetup","ufrag":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if typ != typeInitialSetup {
		t.Fatalf("type = %q, want %q", typ, typeInitialSetup)
	}
	if _, err := signalingType([]byte(`{"ufrag":"x"}`)); err == nil {
		t.Fatal("missing @type accepted")
	}
	if _, err := signalingType([]byte(`not json`)); err == nil {
		t.Fatal("invalid json accepted")
	}
}

// TestNegotiatorOfferAnswer verifies that an answer confirms our outgoing
// streams and that a separate peer offer establishes incoming streams.
func TestNegotiatorOfferAnswer(t *testing.T) {
	n := newContentNegotiation()
	offer := n.proposeChannels(1000, 1001)
	require.NotNil(t, offer)
	require.Nil(t, n.proposeChannels(1000, 1001))
	require.Empty(t, n.negotiatedChannels())

	answer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: offer.ExchangeID,
		Contents:   []mediaContent{audioContent(1000)},
	}
	require.Nil(t, n.applyRemoteChannels(answer))

	channels := n.negotiatedChannels()
	require.Empty(t, channels.incoming)
	require.Equal(t, answer.Contents, channels.outgoing)

	require.Nil(t, n.applyRemoteChannels(answer))

	peerOffer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: "4095396201",
		Contents:   []mediaContent{audioContent(5000)},
	}
	reply := n.applyRemoteChannels(peerOffer)
	require.NotNil(t, reply)
	require.Equal(t, peerOffer.ExchangeID, reply.ExchangeID)
	require.Equal(t, uint32(5000), reply.ssrc("audio"))

	require.Equal(t, negotiatedChannels{
		incoming: peerOffer.Contents,
		outgoing: answer.Contents,
	}, n.negotiatedChannels())
}

// TestNegotiatorRemoteOffer verifies that the peer can offer its streams
// before we propose our own.
func TestNegotiatorRemoteOffer(t *testing.T) {
	n := newContentNegotiation()
	peerOffer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: "999",
		Contents:   []mediaContent{audioContent(5000), videoContent(5001)},
	}
	reply := n.applyRemoteChannels(peerOffer)
	require.NotNil(t, reply)
	require.Equal(t, peerOffer.ExchangeID, reply.ExchangeID)
	require.Equal(t, peerOffer.Contents, reply.Contents)
	require.Equal(t, reply, n.applyRemoteChannels(peerOffer))

	require.Equal(t, negotiatedChannels{
		incoming: peerOffer.Contents,
	}, n.negotiatedChannels())

	offer := n.proposeChannels(1000, 1001)
	require.NotNil(t, offer)

	answer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: offer.ExchangeID,
		Contents:   offer.Contents,
	}
	require.Nil(t, n.applyRemoteChannels(answer))

	require.Equal(t, negotiatedChannels{
		incoming: peerOffer.Contents,
		outgoing: offer.Contents,
	}, n.negotiatedChannels())
}

func TestParseCandidate(t *testing.T) {
	line := "candidate:1 1 udp 2122260223 192.168.1.5 54321 typ host generation 0"
	cand, err := parseCandidate(line)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cand.Address != "192.168.1.5" {
		t.Fatalf("address = %q", cand.Address)
	}
	if cand.Port != 54321 {
		t.Fatalf("port = %d", cand.Port)
	}
}
