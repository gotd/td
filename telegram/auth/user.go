package auth

import (
	"context"

	"github.com/go-faster/errors"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrPasswordInvalid means that password provided to Password is invalid.
//
// Note that telegram does not trim whitespace characters by default, check
// that provided password is expected and clean whitespaces if needed.
// You can use strings.TrimSpace(password) for this.
var ErrPasswordInvalid = errors.New("invalid password")

// PasswordHashFunc computes the SRP answer from the account's password
// parameters (as returned by account.getPassword).
//
// It lets callers keep the plaintext password out of a Go string — which
// cannot be reliably zeroed (see #755) — for example in locked memory, and
// turn it into an answer on demand. See the telegram/auth/srpguard subpackage
// for a memguard-backed implementation.
type PasswordHashFunc func(ctx context.Context, p *tg.AccountPassword) (*tg.InputCheckPasswordSRP, error)

// PasswordHashFor returns a PasswordHashFunc that hashes the given password.
//
// It is the string-based default used by Password; prefer a secret-memory
// implementation (e.g. telegram/auth/srpguard) when handling sensitive input.
func PasswordHashFor(password []byte) PasswordHashFunc {
	return func(ctx context.Context, p *tg.AccountPassword) (*tg.InputCheckPasswordSRP, error) {
		return PasswordHash(password, p.SRPID, p.SRPB, p.SecureRandom, p.CurrentAlgo)
	}
}

// Password performs login via secure remote password (aka 2FA).
//
// Method can be called after SignIn to provide password if requested.
//
// Note that the password is passed as a string, which cannot be reliably
// zeroed from memory; use PasswordWith to provide it from protected memory.
func (c *Client) Password(ctx context.Context, password string) (*tg.AuthAuthorization, error) {
	return c.PasswordWith(ctx, PasswordHashFor([]byte(password)))
}

// PasswordWith performs login via secure remote password (aka 2FA), computing
// the SRP answer via hash so the password never has to be passed as a string.
//
// Method can be called after SignIn to provide password if requested.
func (c *Client) PasswordWith(ctx context.Context, hash PasswordHashFunc) (*tg.AuthAuthorization, error) {
	p, err := c.api.AccountGetPassword(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "get SRP parameters")
	}

	a, err := hash(ctx, p)
	if err != nil {
		return nil, errors.Wrap(err, "compute password hash")
	}

	auth, err := c.api.AuthCheckPassword(ctx, &tg.InputCheckPasswordSRP{
		SRPID: p.SRPID,
		A:     a.A,
		M1:    a.M1,
	})
	if tg.IsPasswordHashInvalid(err) {
		return nil, ErrPasswordInvalid
	}
	if err != nil {
		return nil, errors.Wrap(err, "check password")
	}
	result, err := checkResult(auth)
	if err != nil {
		return nil, errors.Wrap(err, "check")
	}
	return result, nil
}

// SendCodeOptions defines how to send auth code to user.
type SendCodeOptions struct {
	// AllowFlashCall allows phone verification via phone calls.
	AllowFlashCall bool
	// Pass true if the phone number is used on the current device.
	// Ignored if AllowFlashCall is not set.
	CurrentNumber bool
	// If a token that will be included in eventually sent SMSs is required:
	// required in newer versions of android, to use the android SMS receiver APIs.
	AllowAppHash bool
	// Settings are sent as code_settings, for the fields the options above
	// don't cover: allow_firebase (with FirebaseSMSProvider), logout_tokens,
	// token and app_sandbox, allow_missed_call, unknown_number. The options
	// above set their flags on top of it.
	Settings tg.CodeSettings
}

// SendCode requests code for provided phone number, returning code hash
// and error if any. Use AuthFlow to reduce boilerplate.
//
// This method should be called first in user authentication flow.
func (c *Client) SendCode(ctx context.Context, phone string, options SendCodeOptions) (tg.AuthSentCodeClass, error) {
	settings := options.Settings
	if options.AllowAppHash {
		settings.SetAllowAppHash(true)
	}
	if options.AllowFlashCall {
		settings.SetAllowFlashcall(true)
	}
	if options.CurrentNumber {
		settings.SetCurrentNumber(true)
	}

	sentCode, err := c.api.AuthSendCode(ctx, &tg.AuthSendCodeRequest{
		PhoneNumber: phone,
		APIID:       c.appID,
		APIHash:     c.appHash,
		Settings:    settings,
	})
	if err != nil {
		return nil, errors.Wrap(err, "send code")
	}
	return sentCode, nil
}

// FirebaseSMS is the proof sent with auth.requestFirebaseSms: one of the
// fields, obtained by the application, e.g. a Play Integrity token for the
// nonce of tg.AuthSentCodeTypeFirebaseSms. gotd does not obtain it.
type FirebaseSMS struct {
	SafetyNetToken     string
	PlayIntegrityToken string
	IOSPushSecret      string
}

// IsZero reports whether no proof is set.
func (f FirebaseSMS) IsZero() bool {
	return f.SafetyNetToken == "" && f.PlayIntegrityToken == "" && f.IOSPushSecret == ""
}

// RequestFirebaseSMS asks the server to send the code by SMS after
// auth.sendCode returned tg.AuthSentCodeTypeFirebaseSms, with proof f.
func (c *Client) RequestFirebaseSMS(ctx context.Context, phone, hash string, f FirebaseSMS) error {
	req := &tg.AuthRequestFirebaseSMSRequest{PhoneNumber: phone, PhoneCodeHash: hash}
	if f.SafetyNetToken != "" {
		req.SetSafetyNetToken(f.SafetyNetToken)
	}
	if f.PlayIntegrityToken != "" {
		req.SetPlayIntegrityToken(f.PlayIntegrityToken)
	}
	if f.IOSPushSecret != "" {
		req.SetIosPushSecret(f.IOSPushSecret)
	}
	ok, err := c.api.AuthRequestFirebaseSMS(ctx, req)
	if err != nil {
		return errors.Wrap(err, "request firebase sms")
	}
	if !ok {
		return errors.New("request firebase sms: not accepted")
	}
	return nil
}

func (c *Client) ResendCode(ctx context.Context, phone string, hash string) (tg.AuthSentCodeClass, error) {
	sentCode, err := c.api.AuthResendCode(ctx, &tg.AuthResendCodeRequest{
		PhoneNumber:   phone,
		PhoneCodeHash: hash,
	})

	if err != nil {
		return nil, errors.Wrap(err, "resend code")
	}

	return sentCode, nil
}

// ErrPasswordAuthNeeded means that 2FA auth is required.
//
// Call Client.Password to provide 2FA password.
var ErrPasswordAuthNeeded = errors.New("2FA required")

// SignIn performs sign in with provided user phone, code and code hash.
//
// If ErrPasswordAuthNeeded is returned, call Password to provide 2FA
// password.
//
// To obtain codeHash, use SendCode.
func (c *Client) SignIn(ctx context.Context, phone, code, codeHash string) (*tg.AuthAuthorization, error) {
	auth, err := c.api.AuthSignIn(ctx, &tg.AuthSignInRequest{
		PhoneNumber:   phone,
		PhoneCodeHash: codeHash,
		PhoneCode:     code,
	})
	if tgerr.Is(err, "SESSION_PASSWORD_NEEDED") {
		return nil, ErrPasswordAuthNeeded
	}
	if err != nil {
		return nil, errors.Wrap(err, "sign in")
	}
	result, err := checkResult(auth)
	if err != nil {
		return nil, errors.Wrap(err, "check")
	}
	return result, nil
}

// AcceptTOS accepts version of Terms Of Service.
func (c *Client) AcceptTOS(ctx context.Context, id tg.DataJSON) error {
	_, err := c.api.HelpAcceptTermsOfService(ctx, id)
	return err
}

// SignUp wraps parameters for SignUp.
type SignUp struct {
	PhoneNumber   string
	PhoneCodeHash string
	FirstName     string
	LastName      string
}

// SignUp registers a validated phone number in the system.
//
// To obtain codeHash, use SendCode.
// Use AuthFlow helper to handle authentication flow.
func (c *Client) SignUp(ctx context.Context, s SignUp) (*tg.AuthAuthorization, error) {
	auth, err := c.api.AuthSignUp(ctx, &tg.AuthSignUpRequest{
		LastName:      s.LastName,
		PhoneCodeHash: s.PhoneCodeHash,
		PhoneNumber:   s.PhoneNumber,
		FirstName:     s.FirstName,
	})
	if err != nil {
		return nil, errors.Wrap(err, "request")
	}
	result, err := checkResult(auth)
	if err != nil {
		return nil, errors.Wrap(err, "check")
	}
	return result, nil
}
