package auth

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/go-faster/errors"
	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
)

type sessionServer struct {
	t     *testing.T
	calls []bin.Encoder
	h     func(req bin.Encoder) (bin.Encoder, error)
}

func newTestSession(t *testing.T, h func(req bin.Encoder) (bin.Encoder, error), opts SessionOptions) (*Session, *sessionServer) {
	srv := &sessionServer{t: t, h: h}
	inv := tgmock.Invoker(func(body bin.Encoder) (bin.Encoder, error) {
		srv.calls = append(srv.calls, body)
		return srv.h(body)
	})
	c := NewClient(tg.NewClient(inv), rand.Reader, 1, "hash")
	return NewSession(c, "+100", opts), srv
}

var testNow = time.Unix(1_700_000_000, 0)

func fixedNow() time.Time { return testNow }

func TestSessionPhoneCode(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestSession(t, func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{Length: 5}, PhoneCodeHash: "h1",
				NextType: &tg.AuthCodeTypeSMS{}, Timeout: 30, Flags: 2 | 4}, nil
		case *tg.AuthResendCodeRequest:
			require.Equal(t, "h1", r.PhoneCodeHash)
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSMS{Length: 5}, PhoneCodeHash: "h2"}, nil
		case *tg.AuthSignInRequest:
			require.Equal(t, "h2", r.PhoneCodeHash)
			if r.PhoneCode == "1" {
				return nil, tgerr.New(400, "PHONE_CODE_INVALID")
			}
			return &tg.AuthAuthorization{User: &tg.User{ID: 1}}, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}, SessionOptions{Now: fixedNow})

	st, err := s.Start(ctx)
	require.NoError(t, err)
	wc := st.(WaitCode)
	require.Equal(t, testNow.Add(30*time.Second), wc.ResendAfter)

	_, err = s.Resend(ctx, "")
	require.ErrorIs(t, err, ErrCannotResend, "timer")
	testNow = testNow.Add(time.Minute)
	defer func() { testNow = time.Unix(1_700_000_000, 0) }()

	st, err = s.Resend(ctx, "")
	require.NoError(t, err)
	require.IsType(t, &tg.AuthSentCodeTypeSMS{}, st.(WaitCode).Type)
	_, err = s.Resend(ctx, "")
	require.ErrorIs(t, err, ErrCannotResend, "no next type")

	_, err = s.SignUp(ctx, "a", "b")
	require.ErrorIs(t, err, ErrWrongState)

	_, err = s.Code(ctx, "1")
	require.True(t, tgerr.Is(err, "PHONE_CODE_INVALID"))
	require.IsType(t, WaitCode{}, s.State(), "state stays on error")

	st, err = s.Code(ctx, "2")
	require.NoError(t, err)
	require.IsType(t, Ready{}, st)
}

func TestSessionEmailSetup(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestSession(t, func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSetUpEmailRequired{GoogleSigninAllowed: true}, PhoneCodeHash: "h1"}, nil
		case *tg.AccountSendVerifyEmailCodeRequest:
			p := r.Purpose.(*tg.EmailVerifyPurposeLoginSetup)
			require.Equal(t, "h1", p.PhoneCodeHash)
			require.Equal(t, "a@b.c", r.Email)
			return &tg.AccountSentEmailCode{EmailPattern: "a*@b.c", Length: 6}, nil
		case *tg.AccountVerifyEmailRequest:
			require.Equal(t, "777", r.Verification.(*tg.EmailVerificationCode).Code)
			return &tg.AccountEmailVerifiedLogin{Email: "a@b.c",
				SentCode: &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSMS{Length: 5}, PhoneCodeHash: "h2"}}, nil
		case *tg.AuthSignInRequest:
			require.Equal(t, "h2", r.PhoneCodeHash)
			return &tg.AuthAuthorizationSignUpRequired{}, nil
		case *tg.AuthSignUpRequest:
			require.Equal(t, "h2", r.PhoneCodeHash)
			return &tg.AuthAuthorization{User: &tg.User{ID: 1}}, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}, SessionOptions{Now: fixedNow})

	st, err := s.Start(ctx)
	require.NoError(t, err)
	require.Equal(t, WaitEmailAddress{AllowGoogle: true}, st)
	st, err = s.SetEmail(ctx, "a@b.c")
	require.NoError(t, err)
	require.Equal(t, WaitEmailCode{Pattern: "a*@b.c", Length: 6, Setup: true, AllowGoogle: true}, st)
	st, err = s.EmailCode(ctx, "777")
	require.NoError(t, err)
	require.IsType(t, WaitCode{}, st)
	require.Equal(t, "h2", s.PhoneCodeHash())
	st, err = s.Code(ctx, "12345")
	require.NoError(t, err)
	require.IsType(t, WaitRegistration{}, st)
	st, err = s.SignUp(ctx, "A", "")
	require.NoError(t, err)
	require.IsType(t, Ready{}, st)
}

func TestSessionEmailLogin(t *testing.T) {
	ctx := context.Background()
	reset := 0
	s, _ := newTestSession(t, func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			t := &tg.AuthSentCodeTypeEmailCode{EmailPattern: "a*@b.c", Length: 6}
			t.SetResetAvailablePeriod(60)
			return &tg.AuthSentCode{Type: t, PhoneCodeHash: "h1"}, nil
		case *tg.AuthResetLoginEmailRequest:
			reset++
			return nil, tgerr.New(400, "TASK_ALREADY_EXISTS")
		case *tg.AuthSignInRequest:
			_, hasCode := r.GetPhoneCode()
			require.False(t, hasCode)
			v, ok := r.GetEmailVerification()
			require.True(t, ok)
			require.Equal(t, "tok", v.(*tg.EmailVerificationGoogle).Token)
			return nil, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
		case *tg.AccountGetPasswordRequest:
			p := &tg.AccountPassword{HasRecovery: true, NewAlgo: &tg.PasswordKdfAlgoUnknown{}, NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{}}
			p.SetHint("hint")
			return p, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}, SessionOptions{Now: fixedNow})

	st, err := s.Start(ctx)
	require.NoError(t, err)
	require.Equal(t, testNow.Add(time.Minute), st.(WaitEmailCode).ResetAvailableAfter)
	_, err = s.SetEmail(ctx, "x@y.z")
	require.ErrorIs(t, err, ErrWrongState, "not a set-up")
	st, err = s.ResetEmail(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, reset)
	require.Equal(t, testNow.Add(time.Minute), st.(WaitEmailCode).ResetPendingUntil)

	st, err = s.Email(ctx, &tg.EmailVerificationGoogle{Token: "tok"})
	require.NoError(t, err)
	require.Equal(t, WaitPassword{Hint: "hint", HasRecovery: true}, st)
}

func TestSessionSentCodeVariants(t *testing.T) {
	ctx := context.Background()
	fb := &tg.AuthSentCodeTypeFirebaseSMS{Length: 5}
	auth := &tg.AuthAuthorization{User: &tg.User{ID: 1}}
	fbCode := &tg.AuthSentCode{Type: fb, PhoneCodeHash: "h"}
	for _, tt := range []struct {
		name string
		sc   tg.AuthSentCodeClass
		want State
	}{
		{"Success", &tg.AuthSentCodeSuccess{Authorization: auth}, Ready{Authorization: auth}},
		{"SuccessSignUp", &tg.AuthSentCodeSuccess{Authorization: &tg.AuthAuthorizationSignUpRequired{}}, WaitRegistration{}},
		{"Payment", &tg.AuthSentCodePaymentRequired{PhoneCodeHash: "p", PremiumDays: 7},
			WaitPayment{&tg.AuthSentCodePaymentRequired{PhoneCodeHash: "p", PremiumDays: 7}}},
		{"Firebase", fbCode, WaitCode{Type: fb, SentCode: fbCode}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestSession(t, func(req bin.Encoder) (bin.Encoder, error) {
				return tt.sc, nil
			}, SessionOptions{Now: fixedNow})
			st, err := s.Start(ctx)
			require.NoError(t, err)
			require.Equal(t, tt.want, st)
			_, err = s.Start(ctx)
			require.ErrorIs(t, err, ErrWrongState)
		})
	}
}

type testFirebase FirebaseSMS

func (f testFirebase) FirebaseSMS(context.Context, string, *tg.AuthSentCodeTypeFirebaseSMS) (FirebaseSMS, error) {
	return FirebaseSMS(f), nil
}

func TestSessionFirebase(t *testing.T) {
	ctx := context.Background()
	var got *tg.AuthRequestFirebaseSMSRequest
	s, _ := newTestSession(t, func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			require.True(t, r.Settings.AllowFirebase)
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeFirebaseSMS{Length: 5}, PhoneCodeHash: "h"}, nil
		case *tg.AuthRequestFirebaseSMSRequest:
			got = r
			return &tg.BoolTrue{}, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}, SessionOptions{
		Settings: tg.CodeSettings{AllowFirebase: true},
		Firebase: testFirebase{PlayIntegrityToken: "it"},
	})
	st, err := s.Start(ctx)
	require.NoError(t, err)
	require.IsType(t, WaitCode{}, st)
	require.NotNil(t, got)
	tok, _ := got.GetPlayIntegrityToken()
	require.Equal(t, "it", tok)
}

type emailFlowAuth struct {
	UserAuthenticator
}

func (emailFlowAuth) Email(context.Context, WaitEmailAddress) (string, error) { return "a@b.c", nil }
func (emailFlowAuth) EmailCode(context.Context, WaitEmailCode) (string, error) {
	return "777", nil
}

func TestFlowOverSessionEmail(t *testing.T) {
	ctx := context.Background()
	h := func(req bin.Encoder) (bin.Encoder, error) {
		switch r := req.(type) {
		case *tg.AuthSendCodeRequest:
			require.True(t, r.Settings.CurrentNumber, "options are kept")
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSetUpEmailRequired{}, PhoneCodeHash: "h1"}, nil
		case *tg.AccountSendVerifyEmailCodeRequest:
			return &tg.AccountSentEmailCode{EmailPattern: "a*@b.c", Length: 3}, nil
		case *tg.AccountVerifyEmailRequest:
			return &tg.AccountEmailVerifiedLogin{Email: "a@b.c",
				SentCode: &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSMS{Length: 5}, PhoneCodeHash: "h2"}}, nil
		case *tg.AuthSignInRequest:
			require.Equal(t, "h2", r.PhoneCodeHash)
			require.Equal(t, "12345", r.PhoneCode)
			return &tg.AuthAuthorization{User: &tg.User{ID: 1}}, nil
		}
		return nil, errors.Errorf("unexpected %T", req)
	}
	s, _ := newTestSession(t, h, SessionOptions{})
	code := CodeAuthenticatorFunc(func(_ context.Context, sc *tg.AuthSentCode) (string, error) {
		require.Equal(t, "h2", sc.PhoneCodeHash)
		return "12345", nil
	})
	opts := SendCodeOptions{CurrentNumber: true}
	require.NoError(t, NewFlow(emailFlowAuth{CodeOnly("+100", code)}, opts).Run(ctx, s.c))

	s, _ = newTestSession(t, h, SessionOptions{})
	require.ErrorIs(t, NewFlow(CodeOnly("+100", code), opts).Run(ctx, s.c), ErrEmailNotProvided)
}
