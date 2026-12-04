// Package verify answers the application verification checks of Telegram:
// Play Integrity (Android), APNS secret (Apple) and reCAPTCHA.
//
// Telegram may answer a request, usually auth.sendCode or a sign-up, with a
// 403 error asking for proof that the request comes from a genuine app:
//
//	INTEGRITY_CHECK_CLASSIC_<project>_<nonce>  Google Play Integrity (Classic)
//	APNS_VERIFY_CHECK_<nonce>                  Apple push secret
//	RECAPTCHA_CHECK_<action>__<key_id>         reCAPTCHA
//
// The official clients obtain the token and send the same request again
// wrapped in invokeWithGooglePlayIntegrity, invokeWithApnsSecret or
// invokeWithReCaptcha (tdlib: NetQueryDispatcher and NetQueryVerifier;
// Android: ConnectionsManager). This package does the same, but never
// obtains a token itself: the application decides whether and how to answer
// each check, through Handlers, as tdlib apps do on
// updateApplicationVerificationRequired. Without a handler for a check, the
// request fails with *Required, which the caller can answer later with Wrap.
//
// Getting such tokens is subject to the terms of Telegram, Google and Apple;
// gotd ships no credentials and no way to produce them.
package verify

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Kind is the kind of a verification check.
type Kind int

const (
	// PlayIntegrity is a Google Play Integrity (Classic) check.
	PlayIntegrity Kind = iota + 1
	// APNS is an Apple push notification secret check.
	APNS
	// ReCaptcha is a reCAPTCHA check.
	ReCaptcha
)

func (k Kind) String() string {
	switch k {
	case PlayIntegrity:
		return "play_integrity"
	case APNS:
		return "apns"
	case ReCaptcha:
		return "recaptcha"
	default:
		return "unknown"
	}
}

const (
	prefixIntegrity = "INTEGRITY_CHECK_CLASSIC_"
	prefixAPNS      = "APNS_VERIFY_CHECK_"
	prefixReCaptcha = "RECAPTCHA_CHECK_"
)

// Required is a verification check asked for by the server instead of the
// result of a request.
type Required struct {
	Kind Kind
	// ProjectNumber is the Google Cloud project number to request the Play
	// Integrity token for (PlayIntegrity).
	ProjectNumber int64
	// Nonce is the nonce to request the token for: for PlayIntegrity the
	// server nonce in base64url, as the Play Integrity API takes it; for APNS
	// as sent by the server. It is also sent back with the token.
	Nonce string
	// Action and KeyID are the reCAPTCHA action and site key (ReCaptcha).
	Action string
	KeyID  string
	// Err is the server error.
	Err *tgerr.Error
}

func (r *Required) Error() string {
	return "verification required: " + r.Kind.String() + ": " + r.Err.Message
}

// Unwrap returns the server error.
func (r *Required) Unwrap() error { return r.Err }

// Parse returns the verification check that err asks for, if any.
func Parse(err error) (*Required, bool) {
	rpcErr, ok := tgerr.As(err)
	if !ok || rpcErr.Code != 403 {
		return nil, false
	}
	msg := rpcErr.Message
	switch {
	case strings.HasPrefix(msg, prefixIntegrity):
		// <project>_<hex nonce>; the token and the wrapper take the nonce
		// in base64url (tdlib NetQueryVerifier::verify).
		project, nonce, ok := strings.Cut(strings.TrimPrefix(msg, prefixIntegrity), "_")
		if !ok {
			return nil, false
		}
		number, err := strconv.ParseInt(project, 10, 64)
		if err != nil {
			return nil, false
		}
		raw, err := hex.DecodeString(nonce)
		if err != nil {
			return nil, false
		}
		return &Required{
			Kind:          PlayIntegrity,
			ProjectNumber: number,
			Nonce:         base64.RawURLEncoding.EncodeToString(raw),
			Err:           rpcErr,
		}, true
	case strings.HasPrefix(msg, prefixAPNS):
		return &Required{Kind: APNS, Nonce: strings.TrimPrefix(msg, prefixAPNS), Err: rpcErr}, true
	case strings.HasPrefix(msg, prefixReCaptcha):
		// <action>__<key id>; the action may contain single underscores.
		params := strings.TrimPrefix(msg, prefixReCaptcha)
		i := strings.LastIndex(params, "__")
		if i < 0 {
			return nil, false
		}
		return &Required{Kind: ReCaptcha, Action: params[:i], KeyID: params[i+2:], Err: rpcErr}, true
	default:
		return nil, false
	}
}

// encoderObject lets an Encoder be the query of a wrapper.
type encoderObject struct{ bin.Encoder }

func (encoderObject) Decode(*bin.Buffer) error { return errors.New("decode of a wrapped query") }

func object(e bin.Encoder) bin.Object {
	if o, ok := e.(bin.Object); ok {
		return o
	}
	return encoderObject{e}
}

// Wrap returns query wrapped to answer r with token, to be sent again.
func Wrap(r *Required, token string, query bin.Encoder) bin.Encoder {
	q := object(query)
	switch r.Kind {
	case PlayIntegrity:
		return &tg.InvokeWithGooglePlayIntegrityRequest{Nonce: r.Nonce, Token: token, Query: q}
	case APNS:
		return &tg.InvokeWithApnsSecretRequest{Nonce: r.Nonce, Secret: token, Query: q}
	default:
		return &tg.InvokeWithReCaptchaRequest{Token: token, Query: q}
	}
}

// Handler returns the token answering r. An empty token with no error
// declines the check: the request fails with *Required.
type Handler func(ctx context.Context, r *Required) (token string, err error)

// Handlers answer verification checks. A nil handler declines its kind.
type Handlers struct {
	PlayIntegrity Handler
	APNS          Handler
	ReCaptcha     Handler
	// MaxAttempts bounds how many checks one request may answer, as
	// MAX_CAPTCHA_CHECKS of Telegram for Android. Defaults to 3.
	MaxAttempts int
}

func (h Handlers) handler(k Kind) Handler {
	switch k {
	case PlayIntegrity:
		return h.PlayIntegrity
	case APNS:
		return h.APNS
	case ReCaptcha:
		return h.ReCaptcha
	default:
		return nil
	}
}

// Middleware returns a telegram middleware that answers verification checks
// with h and sends the request again, wrapped. Put it in
// telegram.Options.Middlewares to cover every request of the client.
func (h Handlers) Middleware() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			return h.invoke(ctx, next, input, output)
		}
	})
}

// Invoker returns next that answers verification checks with h, e.g. for
// the requests of an auth.Client only.
func (h Handlers) Invoker(next tg.Invoker) tg.Invoker {
	return telegram.InvokeFunc(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		return h.invoke(ctx, next, input, output)
	})
}

func (h Handlers) invoke(ctx context.Context, next tg.Invoker, input bin.Encoder, output bin.Decoder) error {
	maxAttempts := h.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	req := input
	for attempt := 0; ; attempt++ {
		err := next.Invoke(ctx, req, output)
		r, ok := Parse(err)
		if !ok {
			return err
		}
		handle := h.handler(r.Kind)
		if handle == nil || attempt >= maxAttempts {
			return r
		}
		token, herr := handle(ctx, r)
		if herr != nil {
			return errors.Wrapf(herr, "answer %s check", r.Kind)
		}
		if token == "" {
			return r
		}
		// Always wrap the original request: a new check replaces the old
		// answer instead of nesting it (Android removeCaptchaWrappers).
		req = Wrap(r, token, input)
	}
}
