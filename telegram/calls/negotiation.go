package calls

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"strconv"

	"github.com/go-faster/errors"
)

// tgcalls JSON signaling message types (the "@type" discriminator).
const (
	typeInitialSetup      = "InitialSetup"
	typeCandidates        = "Candidates"
	typeMediaState        = "MediaState"
	typeNegotiateChannels = "NegotiateChannels"
)

type sigFingerprint struct {
	Hash        string `json:"hash"`
	Setup       string `json:"setup"`
	Fingerprint string `json:"fingerprint"`
}

type sigFeedback struct {
	Type string `json:"type"`
	// Subtype must always be serialized (even empty): tgcalls' FeedbackType
	// parser rejects the whole message if the "subtype" key is missing, which
	// would make the peer ignore our channel negotiation entirely.
	Subtype string `json:"subtype"`
}

type sigPayloadType struct {
	ID            int               `json:"id"`
	Name          string            `json:"name"`
	Clockrate     int               `json:"clockrate"`
	Channels      int               `json:"channels,omitempty"`
	FeedbackTypes []sigFeedback     `json:"feedbackTypes,omitempty"`
	Parameters    map[string]string `json:"parameters,omitempty"`
}

type sigSsrcGroup struct {
	Semantics string   `json:"semantics"`
	Ssrcs     []string `json:"ssrcs"`
}

type sigExtension struct {
	ID  int    `json:"id"`
	URI string `json:"uri"`
}

// initialSetupMessage carries the local ICE credentials and DTLS fingerprint.
type initialSetupMessage struct {
	Type         string           `json:"@type"`
	Ufrag        string           `json:"ufrag"`
	Pwd          string           `json:"pwd"`
	Renomination bool             `json:"renomination"`
	Fingerprints []sigFingerprint `json:"fingerprints"`
}

type candidateDescription struct {
	SdpString string `json:"sdpString"`
}

// candidatesMessage carries trickled ICE candidates.
type candidatesMessage struct {
	Type       string                 `json:"@type"`
	Candidates []candidateDescription `json:"candidates"`
}

// mediaStateMessage reports mute/video state to the peer.
type mediaStateMessage struct {
	Type            string `json:"@type"`
	Muted           bool   `json:"muted"`
	LowBattery      bool   `json:"lowBattery"`
	VideoState      string `json:"videoState"`
	VideoRotation   int    `json:"videoRotation"`
	ScreencastState string `json:"screencastState"`
}

type mediaContent struct {
	Type          string           `json:"type"`
	Ssrc          string           `json:"ssrc"`
	SsrcGroups    []sigSsrcGroup   `json:"ssrcGroups,omitempty"`
	PayloadTypes  []sigPayloadType `json:"payloadTypes"`
	RtpExtensions []sigExtension   `json:"rtpExtensions,omitempty"`
}

// negotiateChannelsMessage exchanges SSRCs and codec parameters for the media tracks.
type negotiateChannelsMessage struct {
	Type       string         `json:"@type"`
	ExchangeID string         `json:"exchangeId"`
	Contents   []mediaContent `json:"contents"`
}

// envelope is used to peek at the message type before full decoding.
type envelope struct {
	Type string `json:"@type"`
}

// signalingType extracts the "@type" of a raw JSON control message.
func signalingType(data []byte) (string, error) {
	var e envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return "", errors.Wrap(err, "decode envelope")
	}
	if e.Type == "" {
		return "", errors.New("signaling message missing @type")
	}
	return e.Type, nil
}

// contentNegotiation tracks the two independent exchanges of a 1:1 call.
// Each answer identifies streams from the corresponding offer.
type contentNegotiation struct {
	localOffer   *negotiateChannelsMessage
	remoteAnswer *negotiateChannelsMessage
	localAnswer  *negotiateChannelsMessage
}

func newContentNegotiation() *contentNegotiation { return &contentNegotiation{} }

// proposeChannels builds our NegotiateChannels offer once.
func (n *contentNegotiation) proposeChannels(audioSSRC, videoSSRC uint32) *negotiateChannelsMessage {
	if n.localOffer != nil {
		return nil
	}
	n.localOffer = &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: randomExchangeID(),
		Contents:   []mediaContent{audioContent(audioSSRC), videoContent(videoSSRC)},
	}
	return n.localOffer
}

// applyRemoteChannels returns a reply only for the peer's own offer.
func (n *contentNegotiation) applyRemoteChannels(msg *negotiateChannelsMessage) *negotiateChannelsMessage {
	if n.localOffer != nil && msg.ExchangeID == n.localOffer.ExchangeID {
		n.applyAnswer(msg)
		return nil
	}

	return n.createAnswer(msg)
}

// applyAnswer records which of our streams the peer accepted.
func (n *contentNegotiation) applyAnswer(msg *negotiateChannelsMessage) {
	if n.remoteAnswer != nil {
		return
	}
	answer := &negotiateChannelsMessage{Type: typeNegotiateChannels, ExchangeID: msg.ExchangeID}
	for _, offered := range n.localOffer.Contents {
		for _, accepted := range msg.Contents {
			if accepted.Type == offered.Type && accepted.Ssrc == offered.Ssrc {
				answer.Contents = append(answer.Contents, accepted)
				break
			}
		}
	}
	n.remoteAnswer = answer
}

// createAnswer uses the peer's stream identifiers with our existing media descriptions.
func (n *contentNegotiation) createAnswer(offer *negotiateChannelsMessage) *negotiateChannelsMessage {
	if n.localAnswer != nil && n.localAnswer.ExchangeID == offer.ExchangeID {
		return n.localAnswer
	}
	answer := &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: offer.ExchangeID,
		Contents:   make([]mediaContent, 0, 2),
	}
	for _, offered := range offer.Contents {
		ssrc := parseSSRC(offered.Ssrc)
		if ssrc == 0 || answer.ssrc(offered.Type) != 0 {
			continue
		}
		var content mediaContent
		switch offered.Type {
		case "audio":
			content = audioContent(ssrc)
		case "video":
			content = videoContent(ssrc)
		default:
			continue
		}
		content.SsrcGroups = offered.SsrcGroups
		answer.Contents = append(answer.Contents, content)
	}
	n.localAnswer = answer
	return answer
}

// negotiatedChannels describes accepted streams from the local client's perspective.
// The slices share storage with the answers and must be treated as read-only.
type negotiatedChannels struct {
	incoming []mediaContent
	outgoing []mediaContent
}

func (n *contentNegotiation) negotiatedChannels() negotiatedChannels {
	var channels negotiatedChannels
	if n.localAnswer != nil {
		channels.incoming = n.localAnswer.Contents
	}
	if n.remoteAnswer != nil {
		channels.outgoing = n.remoteAnswer.Contents
	}
	return channels
}

func (m *negotiateChannelsMessage) ssrc(kind string) uint32 {
	if m == nil {
		return 0
	}
	for _, content := range m.Contents {
		if content.Type == kind {
			return parseSSRC(content.Ssrc)
		}
	}
	return 0
}

func audioContent(ssrc uint32) mediaContent {
	return mediaContent{
		Type: "audio",
		Ssrc: ssrcString(ssrc),
		PayloadTypes: []sigPayloadType{{
			ID: 111, Name: "opus", Clockrate: 48000, Channels: 2,
			FeedbackTypes: []sigFeedback{{Type: "transport-cc"}},
			Parameters:    map[string]string{"minptime": "10", "useinbandfec": "1"},
		}},
		RtpExtensions: rtpExtensions(),
	}
}

func videoContent(ssrc uint32) mediaContent {
	return mediaContent{
		Type: "video",
		Ssrc: ssrcString(ssrc),
		SsrcGroups: []sigSsrcGroup{{
			Semantics: "FID",
			Ssrcs:     []string{ssrcString(ssrc), ssrcString(ssrc + 1)},
		}},
		PayloadTypes: []sigPayloadType{{
			ID: 100, Name: "VP8", Clockrate: 90000,
			FeedbackTypes: []sigFeedback{
				{Type: "goog-remb"}, {Type: "transport-cc"},
				{Type: "ccm", Subtype: "fir"},
				{Type: "nack"}, {Type: "nack", Subtype: "pli"},
			},
		}},
		RtpExtensions: rtpExtensions(),
	}
}

func rtpExtensions() []sigExtension {
	return []sigExtension{
		{ID: 2, URI: "http://www.webrtc.org/experiments/rtp-hdrext/abs-send-time"},
		{ID: 3, URI: "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"},
	}
}

func ssrcString(ssrc uint32) string { return strconv.FormatUint(uint64(ssrc), 10) }

func parseSSRC(s string) uint32 {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func randomExchangeID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	id := binary.BigEndian.Uint32(buf[:]) & 0x7fffffff
	if id == 0 {
		id = 1
	}
	return strconv.FormatUint(uint64(id), 10)
}
