package auth_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
)

// flowClient answers sendCode with a Firebase SMS code type and records
// requestFirebaseSms.
type flowClient struct {
	sentType tg.AuthSentCodeTypeClass
	firebase []auth.FirebaseSMS
	settings tg.CodeSettings
	signedIn string
}

func (c *flowClient) SendCode(_ context.Context, _ string, o auth.SendCodeOptions) (tg.AuthSentCodeClass, error) {
	c.settings = o.Settings
	return &tg.AuthSentCode{Type: c.sentType, PhoneCodeHash: "hash"}, nil
}

func (c *flowClient) SignIn(_ context.Context, _, code, _ string) (*tg.AuthAuthorization, error) {
	c.signedIn = code
	return &tg.AuthAuthorization{}, nil
}

func (c *flowClient) Password(context.Context, string) (*tg.AuthAuthorization, error) {
	return nil, nil
}

func (c *flowClient) SignUp(context.Context, auth.SignUp) (*tg.AuthAuthorization, error) {
	return nil, nil
}

func (c *flowClient) RequestFirebaseSMS(_ context.Context, _, hash string, f auth.FirebaseSMS) error {
	if hash != "hash" {
		return nil
	}
	c.firebase = append(c.firebase, f)
	return nil
}

type firebaseAuth struct {
	auth.UserAuthenticator
	proof auth.FirebaseSMS
	got   *tg.AuthSentCodeTypeFirebaseSMS
}

func (a *firebaseAuth) FirebaseSMS(_ context.Context, _ string, t *tg.AuthSentCodeTypeFirebaseSMS) (auth.FirebaseSMS, error) {
	a.got = t
	return a.proof, nil
}

func TestFlowFirebaseSMS(t *testing.T) {
	ctx := context.Background()
	fbType := &tg.AuthSentCodeTypeFirebaseSMS{Length: 5}
	fbType.SetPlayIntegrityNonce([]byte{1, 2})
	opts := auth.SendCodeOptions{Settings: tg.CodeSettings{AllowFirebase: true}}

	t.Run("Provider", func(t *testing.T) {
		c := &flowClient{sentType: fbType}
		a := &firebaseAuth{
			UserAuthenticator: auth.CodeOnly("+100", askCode("12345", nil)),
			proof:             auth.FirebaseSMS{PlayIntegrityToken: "it"},
		}
		require.NoError(t, auth.NewFlow(a, opts).Run(ctx, c))
		require.True(t, c.settings.AllowFirebase, "settings are passed through")
		require.Equal(t, fbType, a.got)
		require.Equal(t, []auth.FirebaseSMS{{PlayIntegrityToken: "it"}}, c.firebase)
		require.Equal(t, "12345", c.signedIn)
	})
	t.Run("Declined", func(t *testing.T) {
		c := &flowClient{sentType: fbType}
		a := &firebaseAuth{UserAuthenticator: auth.CodeOnly("+100", askCode("12345", nil))}
		require.NoError(t, auth.NewFlow(a, opts).Run(ctx, c))
		require.Empty(t, c.firebase, "zero proof skips the request")
		require.Equal(t, "12345", c.signedIn)
	})
	t.Run("NoProvider", func(t *testing.T) {
		c := &flowClient{sentType: fbType}
		require.NoError(t, auth.NewFlow(auth.CodeOnly("+100", askCode("12345", nil)), opts).Run(ctx, c))
		require.Empty(t, c.firebase)
	})
	t.Run("OtherType", func(t *testing.T) {
		c := &flowClient{sentType: &tg.AuthSentCodeTypeSMS{Length: 5}}
		a := &firebaseAuth{
			UserAuthenticator: auth.CodeOnly("+100", askCode("12345", nil)),
			proof:             auth.FirebaseSMS{PlayIntegrityToken: "it"},
		}
		require.NoError(t, auth.NewFlow(a, opts).Run(ctx, c))
		require.Nil(t, a.got)
		require.Empty(t, c.firebase)
	})
}
