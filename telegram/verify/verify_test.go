package verify

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestParse(t *testing.T) {
	for _, tt := range []struct {
		msg  string
		code int
		want *Required
	}{
		{
			msg: "INTEGRITY_CHECK_CLASSIC_123456_0aff10", code: 403,
			want: &Required{Kind: PlayIntegrity, ProjectNumber: 123456,
				Nonce: base64.RawURLEncoding.EncodeToString([]byte{0x0a, 0xff, 0x10})},
		},
		{msg: "APNS_VERIFY_CHECK_abc", code: 403, want: &Required{Kind: APNS, Nonce: "abc"}},
		{
			msg: "RECAPTCHA_CHECK_SIGN_UP__6Lc-key_id", code: 403,
			want: &Required{Kind: ReCaptcha, Action: "SIGN_UP", KeyID: "6Lc-key_id"},
		},
		{msg: "INTEGRITY_CHECK_CLASSIC_x_00", code: 403},
		{msg: "INTEGRITY_CHECK_CLASSIC_1_zz", code: 403},
		{msg: "RECAPTCHA_CHECK_NOKEY", code: 403},
		{msg: "RECAPTCHA_CHECK_A__B", code: 400},
		{msg: "PHONE_NUMBER_INVALID", code: 403},
	} {
		t.Run(tt.msg, func(t *testing.T) {
			r, ok := Parse(tgerr.New(tt.code, tt.msg))
			if tt.want == nil {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			tt.want.Err = r.Err
			require.Equal(t, tt.want, r)
			require.Equal(t, tt.msg, r.Err.Message)
		})
	}
	_, ok := Parse(errors.New("plain"))
	require.False(t, ok)
}

// server asks for a check until the request comes wrapped with the token.
type server struct {
	ask   []string // errors to answer with, one per call
	calls []bin.Encoder
}

func (s *server) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	s.calls = append(s.calls, input)
	if len(s.ask) > 0 {
		msg := s.ask[0]
		s.ask = s.ask[1:]
		return tgerr.New(403, msg)
	}
	b := &bin.Buffer{}
	if err := (&tg.BoolTrue{}).Encode(b); err != nil {
		return err
	}
	return output.Decode(b)
}

func call(t *testing.T, inv tg.Invoker) error {
	t.Helper()
	_, err := tg.NewClient(inv).AuthSendCode(context.Background(), &tg.AuthSendCodeRequest{
		PhoneNumber: "+100", Settings: tg.CodeSettings{},
	})
	return err
}

func TestInvokerAnswers(t *testing.T) {
	s := &server{ask: []string{"INTEGRITY_CHECK_CLASSIC_7_01"}}
	var got *Required
	h := Handlers{PlayIntegrity: func(_ context.Context, r *Required) (string, error) {
		got = r
		return "token", nil
	}}
	// The fake server answers boolTrue, which AuthSendCode cannot decode:
	// only the wrapping is checked here.
	_ = call(t, h.Invoker(s))
	require.Equal(t, int64(7), got.ProjectNumber)
	require.Len(t, s.calls, 2)
	w, ok := s.calls[1].(*tg.InvokeWithGooglePlayIntegrityRequest)
	require.True(t, ok, "%T", s.calls[1])
	require.Equal(t, "token", w.Token)
	require.Equal(t, got.Nonce, w.Nonce)
	_, ok = w.Query.(*tg.AuthSendCodeRequest)
	require.True(t, ok, "%T", w.Query)
}

func TestInvokerDeclines(t *testing.T) {
	// No handler: *Required is returned and nothing is sent again.
	s := &server{ask: []string{"RECAPTCHA_CHECK_SIGN_UP__key"}}
	err := call(t, Handlers{}.Invoker(s))
	var r *Required
	require.ErrorAs(t, err, &r)
	require.Equal(t, ReCaptcha, r.Kind)
	require.True(t, tgerr.Is(err, "RECAPTCHA_CHECK_SIGN_UP__key"), "server error stays reachable")
	require.Len(t, s.calls, 1)

	// Empty token declines too; a handler error is returned.
	s = &server{ask: []string{"APNS_VERIFY_CHECK_n"}}
	err = call(t, Handlers{APNS: func(context.Context, *Required) (string, error) { return "", nil }}.Invoker(s))
	require.ErrorAs(t, err, &r)
	s = &server{ask: []string{"APNS_VERIFY_CHECK_n"}}
	boom := errors.New("boom")
	err = call(t, Handlers{APNS: func(context.Context, *Required) (string, error) { return "", boom }}.Invoker(s))
	require.ErrorIs(t, err, boom)
}

func TestInvokerRecaptchaNotNested(t *testing.T) {
	s := &server{ask: []string{"RECAPTCHA_CHECK_A__k", "RECAPTCHA_CHECK_A__k", "RECAPTCHA_CHECK_A__k", "RECAPTCHA_CHECK_A__k"}}
	n := 0
	h := Handlers{ReCaptcha: func(context.Context, *Required) (string, error) {
		n++
		return "t", nil
	}}
	err := call(t, h.Invoker(s))
	var r *Required
	require.ErrorAs(t, err, &r, "gives up after MaxAttempts")
	require.Equal(t, 3, n)
	for _, c := range s.calls[1:] {
		w := c.(*tg.InvokeWithReCaptchaRequest)
		_, ok := w.Query.(*tg.AuthSendCodeRequest)
		require.True(t, ok, "a new answer replaces the old one: %T", w.Query)
	}
}

func TestMiddleware(t *testing.T) {
	var _ telegram.Middleware = Handlers{}.Middleware()
	s := &server{ask: []string{"APNS_VERIFY_CHECK_n"}}
	h := Handlers{APNS: func(context.Context, *Required) (string, error) { return "secret", nil }}
	_ = call(t, h.Middleware().Handle(s))
	w, ok := s.calls[1].(*tg.InvokeWithApnsSecretRequest)
	require.True(t, ok, "%T", s.calls[1])
	require.Equal(t, "secret", w.Secret)
	require.Equal(t, "n", w.Nonce)
}
