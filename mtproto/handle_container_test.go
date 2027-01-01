package mtproto

import (
	"context"
	"crypto/rand"
	"io"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/gotd/neo"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/testutil"
)

func TestConnContainerAck(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()
	clock := neo.NewTime(testutil.Date())

	var key crypto.Key
	_, err := io.ReadFull(rand.Reader, key[:])
	a.NoError(err)
	authKey := key.WithID()

	gen := proto.NewMessageIDGen(clock.Now)
	var (
		contentID = gen.New(proto.MessageFromServer) // e.g. updates, odd seqno
		serviceID = gen.New(proto.MessageFromServer) // not content-related, even seqno
		outerID   = gen.New(proto.MessageFromServer) // container, even seqno
	)
	body := func() []byte {
		b := new(bin.Buffer)
		b.PutID(0xdeadbeef) // handled by Handler.OnMessage
		b.PutInt32(42)
		return b.Copy()
	}
	container := proto.MessageContainer{Messages: []proto.Message{
		{ID: contentID, SeqNo: 1, Bytes: len(body()), Body: body()},
		{ID: serviceID, SeqNo: 2, Bytes: len(body()), Body: body()},
	}}
	plain := new(bin.Buffer)
	a.NoError(container.Encode(plain))

	msg := new(bin.Buffer)
	a.NoError(crypto.NewServerCipher(rand.Reader).Encrypt(authKey, crypto.EncryptedMessageData{
		MessageID:              outerID,
		SeqNo:                  4,
		MessageDataLen:         int32(plain.Len()),
		MessageDataWithPadding: plain.Copy(),
	}, msg))

	acks := make(chan int64, 10)
	c := &Conn{
		handler:      nopHandler{},
		clock:        clock,
		rand:         rand.Reader,
		cipher:       crypto.NewClientCipher(rand.Reader),
		log:          log.For(log.Nop),
		messageIDBuf: proto.NewMessageIDBuf(10),
		authKey:      authKey,
		ackSendChan:  acks,
	}
	a.NoError(c.consumeMessage(ctx, clock.Now(), msg))

	close(acks)
	var got []int64
	for id := range acks {
		got = append(got, id)
	}
	a.Equal([]int64{contentID}, got, "only the odd-seqno inner message must be acked")
}

type countHandler struct{ n int }

func (h *countHandler) OnMessage(*bin.Buffer) error { h.n++; return nil }
func (h *countHandler) OnSession(Session) error     { return nil }

// A content message the server sends again in a new container (e.g. after
// our ack was lost) is acknowledged again but handled once.
func TestConnContainerInnerDedup(t *testing.T) {
	a := require.New(t)
	ctx := context.Background()
	clock := neo.NewTime(testutil.Date())

	var key crypto.Key
	_, err := io.ReadFull(rand.Reader, key[:])
	a.NoError(err)
	authKey := key.WithID()

	gen := proto.NewMessageIDGen(clock.Now)
	contentID := gen.New(proto.MessageFromServer)
	body := func() []byte {
		b := new(bin.Buffer)
		b.PutID(0xdeadbeef) // handled by Handler.OnMessage
		b.PutInt32(42)
		return b.Copy()
	}
	encrypt := func(outerID int64) *bin.Buffer {
		container := proto.MessageContainer{Messages: []proto.Message{
			{ID: contentID, SeqNo: 1, Bytes: len(body()), Body: body()},
		}}
		plain := new(bin.Buffer)
		a.NoError(container.Encode(plain))
		msg := new(bin.Buffer)
		a.NoError(crypto.NewServerCipher(rand.Reader).Encrypt(authKey, crypto.EncryptedMessageData{
			MessageID:              outerID,
			SeqNo:                  2,
			MessageDataLen:         int32(plain.Len()),
			MessageDataWithPadding: plain.Copy(),
		}, msg))
		return msg
	}

	h := &countHandler{}
	acks := make(chan int64, 10)
	c := &Conn{
		handler:      h,
		clock:        clock,
		rand:         rand.Reader,
		cipher:       crypto.NewClientCipher(rand.Reader),
		log:          log.For(log.Nop),
		messageIDBuf: proto.NewMessageIDBuf(10),
		authKey:      authKey,
		ackSendChan:  acks,
	}
	a.NoError(c.consumeMessage(ctx, clock.Now(), encrypt(gen.New(proto.MessageFromServer))))
	a.NoError(c.consumeMessage(ctx, clock.Now(), encrypt(gen.New(proto.MessageFromServer))))

	close(acks)
	var got []int64
	for id := range acks {
		got = append(got, id)
	}
	a.Equal(1, h.n, "inner message handled once")
	a.Equal([]int64{contentID, contentID}, got, "acked on every delivery")
}

type blockedHandler struct {
	nopHandler
	calls   chan struct{}
	release chan struct{}
}

func (h *blockedHandler) OnMessage(*bin.Buffer) error {
	h.calls <- struct{}{}
	<-h.release
	return nil
}

// The connection ends while the handler is blocked on the first message: the
// rest of the container is still handled.
func TestConnContainerReadDone(t *testing.T) {
	a := require.New(t)
	b := new(bin.Buffer)
	b.PutID(0xdeadbeef) // handled by Handler.OnMessage
	container := proto.MessageContainer{Messages: []proto.Message{
		{ID: 1, SeqNo: 1, Bytes: b.Len(), Body: b.Copy()},
		{ID: 5, SeqNo: 3, Bytes: b.Len(), Body: b.Copy()},
	}}
	plain := new(bin.Buffer)
	a.NoError(container.Encode(plain))

	h := &blockedHandler{calls: make(chan struct{}, 2), release: make(chan struct{})}
	defer close(h.release)
	c := &Conn{
		handler:     h,
		clock:       neo.NewTime(testutil.Date()),
		log:         log.For(log.Nop),
		ackSendChan: make(chan int64), // nobody sends acks anymore
		readDone:    make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.handleContainer(ctx, testutil.Date(), plain) }()

	a.Eventually(func() bool { return len(h.calls) == 1 }, 5*time.Second, time.Millisecond)
	cancel()
	close(c.readDone)
	a.Eventually(func() bool { return len(h.calls) == 2 && len(done) == 1 }, 5*time.Second, time.Millisecond)
	a.NoError(<-done)
}
