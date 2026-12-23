package mt

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
)

func TestFutureSalts_DecodeNegativeBareVectorLength(t *testing.T) {
	var b bin.Buffer
	b.PutID(FutureSaltsTypeID)
	b.PutLong(1)
	b.PutInt(2)
	b.PutInt(-1)

	var salts FutureSalts
	err := salts.Decode(&b)
	require.Error(t, err)

	var lengthErr *bin.InvalidLengthError
	require.ErrorAs(t, err, &lengthErr)
	require.Equal(t, -1, lengthErr.Length)
	require.Empty(t, salts.Salts)
}

func TestFutureSalts_DecodeBareVector(t *testing.T) {
	tests := []FutureSalts{
		{ReqMsgID: 1, Now: 2},
		{ReqMsgID: 1, Now: 2, Salts: []FutureSalt{{ValidSince: 3, ValidUntil: 4, Salt: 5}}},
	}
	for _, want := range tests {
		var b bin.Buffer
		require.NoError(t, want.Encode(&b))

		var got FutureSalts
		require.NoError(t, got.Decode(&b))
		require.Equal(t, want, got)
		require.Zero(t, b.Len(), "buffer should be consumed")
	}
}
