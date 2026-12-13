package mtproto

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func encodeTL(t *testing.T, v bin.Encoder) []byte {
	t.Helper()
	var b bin.Buffer
	require.NoError(t, v.Encode(&b))
	return b.Copy()
}

func TestBindTLMatchesTg(t *testing.T) {
	t.Run("ErrEncryptedMessageInvalid", func(t *testing.T) {
		require.Equal(t, tg.ErrEncryptedMessageInvalid, errEncryptedMessageInvalid)
	})
	t.Run("AuthBindTempAuthKeyRequest", func(t *testing.T) {
		for _, msg := range [][]byte{
			nil,
			{1},
			bytes.Repeat([]byte{0xab}, 253),
			bytes.Repeat([]byte{0xcd}, 254),
			bytes.Repeat([]byte{0xef}, 1000),
		} {
			for _, v := range []struct {
				perm, nonce int64
				expiresAt   int
			}{
				{0, 0, 0},
				{-1, 1, -1},
				{0x0123456789abcdef, -0x0123456789abcdef, 1 << 30},
			} {
				want := encodeTL(t, &tg.AuthBindTempAuthKeyRequest{
					PermAuthKeyID:    v.perm,
					Nonce:            v.nonce,
					ExpiresAt:        v.expiresAt,
					EncryptedMessage: msg,
				})
				got := encodeTL(t, &authBindTempAuthKeyRequest{
					PermAuthKeyID:    v.perm,
					Nonce:            v.nonce,
					ExpiresAt:        v.expiresAt,
					EncryptedMessage: msg,
				})
				require.Equal(t, want, got)
			}
		}
		require.Equal(t, (&tg.AuthBindTempAuthKeyRequest{}).TypeID(), (&authBindTempAuthKeyRequest{}).TypeID())
	})
	t.Run("HelpGetNearestDCRequest", func(t *testing.T) {
		require.Equal(t,
			encodeTL(t, &tg.HelpGetNearestDCRequest{}),
			encodeTL(t, &helpGetNearestDCRequest{}),
		)
		require.Equal(t, (&tg.HelpGetNearestDCRequest{}).TypeID(), (&helpGetNearestDCRequest{}).TypeID())
	})
	t.Run("Bool", func(t *testing.T) {
		for _, v := range []tg.BoolClass{&tg.BoolTrue{}, &tg.BoolFalse{}} {
			data := encodeTL(t, v)
			_, isTrue := v.(*tg.BoolTrue)

			var got boolBox
			b := &bin.Buffer{Buf: data}
			require.NoError(t, got.Decode(b))
			require.Equal(t, isTrue, got.Value)
			require.Zero(t, b.Len())
		}
		for _, data := range [][]byte{
			nil,
			{1, 2, 3},
			encodeTL(t, &tg.NearestDC{}),
		} {
			var want tg.BoolBox
			require.Error(t, want.Decode(&bin.Buffer{Buf: data}))
			var got boolBox
			require.Error(t, got.Decode(&bin.Buffer{Buf: data}))
		}
	})
	t.Run("NearestDC", func(t *testing.T) {
		for _, v := range []tg.NearestDC{
			{},
			{Country: "NL", ThisDC: 2, NearestDC: 4},
			{Country: string(bytes.Repeat([]byte{'x'}, 300)), ThisDC: -1, NearestDC: 1 << 30},
		} {
			data := encodeTL(t, &v)

			var got nearestDC
			b := &bin.Buffer{Buf: data}
			require.NoError(t, got.Decode(b))
			require.Equal(t, nearestDC{Country: v.Country, ThisDC: v.ThisDC, NearestDC: v.NearestDC}, got)
			require.Zero(t, b.Len())

			// Every truncation fails in both.
			for i := 0; i < len(data); i++ {
				var want tg.NearestDC
				require.Error(t, want.Decode(&bin.Buffer{Buf: data[:i]}))
				var got nearestDC
				require.Error(t, got.Decode(&bin.Buffer{Buf: data[:i]}))
			}
		}
		var got nearestDC
		require.Error(t, got.Decode(&bin.Buffer{Buf: encodeTL(t, &tg.BoolTrue{})}))
	})
}

func TestBindTempAuthKeyAttempt(t *testing.T) {
	for _, tt := range []struct {
		name   string
		result bin.Encoder
		err    error
		check  func(a *require.Assertions, err error)
	}{
		{"True", &tg.BoolTrue{}, nil, func(a *require.Assertions, err error) {
			a.NoError(err)
		}},
		{"False", &tg.BoolFalse{}, nil, func(a *require.Assertions, err error) {
			a.EqualError(err, "temp auth key bind rejected")
		}},
		{"EncryptedMessageInvalid", nil, tgerr.New(400, tg.ErrEncryptedMessageInvalid), func(a *require.Assertions, err error) {
			a.True(tgerr.Is(err, errEncryptedMessageInvalid))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := require.New(t)
			const expiresAt = 1700000000
			var req tg.AuthBindTempAuthKeyRequest
			conn := newTestClient(func(msgID int64, seqNo int32, body bin.Encoder) (bin.Encoder, error) {
				// Decode the request as the server would, with tg.
				var b bin.Buffer
				a.NoError(body.Encode(&b))
				a.NoError(req.Decode(&b))
				a.Zero(b.Len())
				return tt.result, tt.err
			})
			perm := crypto.Key{2}.WithID()
			conn.authKey = crypto.Key{1}.WithID()
			conn.permKey = perm
			conn.sessionID = 10
			conn.tempKeyExpiry = expiresAt

			tt.check(a, conn.bindTempAuthKeyAttempt(context.Background()))
			a.Equal(perm.IntID(), req.PermAuthKeyID)
			a.Equal(expiresAt, req.ExpiresAt)
			a.NotZero(req.Nonce)
			a.NotEmpty(req.EncryptedMessage)
		})
	}
}
