package proto

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
)

func TestMessageContainer_DecodeNegativeLength(t *testing.T) {
	var b bin.Buffer
	b.PutID(MessageContainerTypeID)
	b.PutInt(-1)

	var c MessageContainer
	err := c.Decode(&b)
	require.Error(t, err)

	var lengthErr *bin.InvalidLengthError
	require.ErrorAs(t, err, &lengthErr)
	require.Equal(t, -1, lengthErr.Length)
	require.Empty(t, c.Messages)
}

func TestMessageContainer_RoundTrip(t *testing.T) {
	want := MessageContainer{Messages: []Message{
		{ID: 1, SeqNo: 1, Bytes: 2, Body: []byte{1, 2}},
	}}

	var b bin.Buffer
	require.NoError(t, want.Encode(&b))

	var got MessageContainer
	require.NoError(t, got.Decode(&b))
	require.Equal(t, want, got)
	require.Zero(t, b.Len(), "buffer should be consumed")
}
