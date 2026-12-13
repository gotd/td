package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/session/tdesktop"
)

func TestTDesktopSession(t *testing.T) {
	key := crypto.Key{}
	keyID := key.ID()

	tests := []struct {
		name    string
		account tdesktop.Account
		want    *Data
		wantErr bool
	}{
		{"OK", tdesktop.Account{
			Authorization: tdesktop.MTPAuthorization{
				MainDC: 2,
				Keys: map[int]crypto.Key{
					2: key,
				},
			},
		}, &Data{
			DC: 2,
			Config: Config{
				ThisDC: 2,
			},
			Addr:      "149.154.167.41:443",
			AuthKey:   key[:],
			AuthKeyID: keyID[:],
		}, false},
		{"SkipsIPv6AndIncludesPort", tdesktop.Account{
			Authorization: tdesktop.MTPAuthorization{
				MainDC: 2,
				Keys: map[int]crypto.Key{
					2: key,
				},
			},
			Config: tdesktop.MTPConfig{
				DCOptions: tdesktop.MTPDCOptions{
					Options: []tdesktop.MTPDCOption{
						{ID: 2, Flags: bin.Fields(1), IP: "2001:67c:4e8:f002::a", Port: 443},
						{ID: 2, IP: "149.154.167.50", Port: 8443},
					},
				},
			},
		}, &Data{
			DC: 2,
			Config: mapConfig(2, tdesktop.MTPConfig{
				DCOptions: tdesktop.MTPDCOptions{
					Options: []tdesktop.MTPDCOption{
						{ID: 2, Flags: bin.Fields(1), IP: "2001:67c:4e8:f002::a", Port: 443},
						{ID: 2, IP: "149.154.167.50", Port: 8443},
					},
				},
			}),
			Addr:      "149.154.167.50:8443",
			AuthKey:   key[:],
			AuthKeyID: keyID[:],
		}, false},
		{"UnknownDC", tdesktop.Account{
			Authorization: tdesktop.MTPAuthorization{
				MainDC: 200,
				Keys: map[int]crypto.Key{
					200: key,
				},
			},
		}, nil, true},
		{"NoKey", tdesktop.Account{}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := require.New(t)
			got, err := TDesktopSession(tt.account)
			if tt.wantErr {
				a.Nil(got)
				a.Error(err)
			} else {
				a.Equal(tt.want, got)
				a.NoError(err)
			}
		})
	}
}
