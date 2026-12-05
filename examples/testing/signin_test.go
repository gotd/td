package testing

import (
	"context"
	"crypto/rand"
	"testing"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

// A sign-in where the server sends the code to an email and the account has
// 2FA: every answer of the server is scripted, so each state of
// auth.Session can be tested, including errors.
func TestSignInEmailCode(t *testing.T) {
	ctx := context.Background()
	tries := 0
	api := tg.NewClient(tgmock.Invoker(func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			return &tg.AuthSentCode{
				Type:          &tg.AuthSentCodeTypeEmailCode{EmailPattern: "a***@example.com", Length: 6},
				PhoneCodeHash: "hash",
			}, nil
		case *tg.AuthSignInRequest:
			v, _ := r.GetEmailVerification()
			if v.(*tg.EmailVerificationCode).Code != "123456" {
				tries++
				return nil, tgerr.New(400, "EMAIL_CODE_INVALID")
			}
			return nil, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
		case *tg.AccountGetPasswordRequest:
			p := &tg.AccountPassword{
				NewAlgo:       &tg.PasswordKdfAlgoUnknown{},
				NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{},
			}
			p.SetHint("pet's name")
			return p, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}))
	s := auth.NewSession(auth.NewClient(api, rand.Reader, 1, "hash"), "+15550000000", auth.SessionOptions{})

	st, err := s.Start(ctx)
	require.NoError(t, err)
	email, ok := st.(auth.WaitEmailCode)
	require.True(t, ok)
	require.Equal(t, "a***@example.com", email.Pattern)

	// A mistyped code: the error is returned and the state stays, so the
	// user can try again.
	_, err = s.EmailCode(ctx, "000000")
	require.True(t, tgerr.Is(err, "EMAIL_CODE_INVALID"))
	require.IsType(t, auth.WaitEmailCode{}, s.State())
	require.Equal(t, 1, tries)

	st, err = s.EmailCode(ctx, "123456")
	require.NoError(t, err)
	require.Equal(t, auth.WaitPassword{Hint: "pet's name"}, st)
}
