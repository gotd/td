package auth

import (
	"context"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// State is a state of a Session: one of WaitCode, WaitEmailAddress,
// WaitEmailCode, WaitPayment, WaitPassword, WaitRegistration or Ready.
//
// States mirror the authorizationState values of tdlib.
type State interface {
	authState()
}

// WaitCode waits for the code sent to the phone (or to another Telegram
// session, Fragment, a call…), see Session.Code.
type WaitCode struct {
	// Type is how the code was sent: *tg.AuthSentCodeTypeApp, Sms, Call,
	// FlashCall (Pattern), MissedCall (Prefix), FragmentSMS (URL),
	// FirebaseSMS, SMSWord, SMSPhrase (Beginning).
	Type tg.AuthSentCodeTypeClass
	// NextType is how the code is sent on Session.Resend, nil if it can't
	// be resent.
	NextType tg.AuthCodeTypeClass
	// ResendAfter is when the code may be resent, zero if any time.
	ResendAfter time.Time
	// SentCode is the server's answer as is.
	SentCode *tg.AuthSentCode
}

// WaitEmailAddress waits for an email to bind to the account before
// sign-in, see Session.SetEmail. The server asks for it with
// auth.sentCodeTypeSetUpEmailRequired.
type WaitEmailAddress struct {
	AllowApple  bool
	AllowGoogle bool
}

// WaitEmailCode waits for the code sent to an email, see Session.EmailCode.
type WaitEmailCode struct {
	// Pattern is the obfuscated email, e.g. "a**@g***.com".
	Pattern string
	Length  int
	// Setup is set when the email is being bound (after WaitEmailAddress),
	// unset when it is the sign-in method.
	Setup       bool
	AllowApple  bool
	AllowGoogle bool
	// ResetAvailableAfter is when Session.ResetEmail can be called
	// (sign-in method only), zero if it can't.
	ResetAvailableAfter time.Time
	// ResetPendingUntil is set while a requested reset is pending.
	ResetPendingUntil time.Time
}

// WaitPayment means the server sends the code only after a payment
// (auth.sentCodePaymentRequired). The application pays through the store
// (payments.canPurchaseStore, payments.assignPlayMarketTransaction or
// assignAppStoreTransaction with inputStorePaymentAuthCode); the code then
// arrives in updateSentPhoneCode, to be passed to Session.HandleSentCode.
type WaitPayment struct {
	*tg.AuthSentCodePaymentRequired
}

// WaitPassword waits for the 2FA password, see Session.Password.
type WaitPassword struct {
	Hint            string
	HasRecovery     bool
	RecoveryPattern string
}

// WaitRegistration means the number is not registered: accept the terms
// and call Session.SignUp.
type WaitRegistration struct {
	TermsOfService tg.HelpTermsOfService
}

// Ready means the session is signed in.
type Ready struct {
	Authorization *tg.AuthAuthorization
}

func (WaitCode) authState()         {}
func (WaitEmailAddress) authState() {}
func (WaitEmailCode) authState()    {}
func (WaitPayment) authState()      {}
func (WaitPassword) authState()     {}
func (WaitRegistration) authState() {}
func (Ready) authState()            {}

// ErrWrongState is returned by a Session input that the current state does
// not accept.
var ErrWrongState = errors.New("wrong sign-in state")

// ErrCannotResend is returned by Session.Resend when the code has no next
// type or its timeout has not passed.
var ErrCannotResend = errors.New("code can't be resent now")

// SessionOptions configure a Session.
type SessionOptions struct {
	// Settings are sent as code_settings of auth.sendCode, e.g.
	// LogoutTokens to sign in again without a code.
	Settings tg.CodeSettings
	// Firebase, if set, is asked for the proof when the code is to be sent
	// by Firebase SMS, and the SMS is requested before WaitCode is entered.
	Firebase FirebaseSMSProvider
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// Session walks sign-in and sign-up of a phone number through every answer
// of the server: phone codes of all types, resend, email set-up and email
// codes, paid codes, 2FA and registration.
//
// Every input checks the state and returns ErrWrongState otherwise. On an
// RPC error the state stays, so the input can be retried (e.g. a mistyped
// code); tgerr helpers tell the error apart (PHONE_CODE_INVALID,
// PHONE_CODE_EXPIRED, EMAIL_INVALID…).
//
// Verification checks the server may ask for during any step are answered
// by verify.Handlers set on the client.
//
// A Session is not safe for concurrent use.
type Session struct {
	c     *Client
	phone string
	opts  SessionOptions

	hash  string
	state State
}

// NewSession returns a Session for phone; call Start.
func NewSession(c *Client, phone string, opts SessionOptions) *Session {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Session{c: c, phone: phone, opts: opts}
}

// State returns the current state, nil before Start.
func (s *Session) State() State { return s.state }

// PhoneCodeHash returns the current phone_code_hash.
func (s *Session) PhoneCodeHash() string { return s.hash }

// Start sends the code (auth.sendCode).
func (s *Session) Start(ctx context.Context) (State, error) {
	if s.state != nil {
		return s.state, ErrWrongState
	}
	sc, err := s.c.SendCode(ctx, s.phone, SendCodeOptions{Settings: s.opts.Settings})
	if err != nil {
		return s.onError(ctx, err)
	}
	return s.HandleSentCode(ctx, sc)
}

// HandleSentCode moves the session by a sent code from outside the
// session, e.g. updateSentPhoneCode after a payment.
func (s *Session) HandleSentCode(ctx context.Context, sc tg.AuthSentCodeClass) (State, error) {
	switch sc := sc.(type) {
	case *tg.AuthSentCodeSuccess:
		return s.onAuthorization(ctx, sc.Authorization)
	case *tg.AuthSentCodePaymentRequired:
		s.hash = sc.PhoneCodeHash
		s.state = WaitPayment{AuthSentCodePaymentRequired: sc}
		return s.state, nil
	case *tg.AuthSentCode:
		s.hash = sc.PhoneCodeHash
		switch t := sc.Type.(type) {
		case *tg.AuthSentCodeTypeSetUpEmailRequired:
			s.state = WaitEmailAddress{AllowApple: t.AppleSigninAllowed, AllowGoogle: t.GoogleSigninAllowed}
			return s.state, nil
		case *tg.AuthSentCodeTypeEmailCode:
			st := WaitEmailCode{
				Pattern:     t.EmailPattern,
				Length:      t.Length,
				AllowApple:  t.AppleSigninAllowed,
				AllowGoogle: t.GoogleSigninAllowed,
			}
			now := s.opts.Now()
			if d, ok := t.GetResetPendingDate(); ok && d > 0 {
				st.ResetPendingUntil = time.Unix(int64(d), 0)
			} else if p, ok := t.GetResetAvailablePeriod(); ok && p > 0 {
				st.ResetAvailableAfter = now.Add(time.Duration(p) * time.Second)
			}
			s.state = st
			return s.state, nil
		}
		st := WaitCode{Type: sc.Type, SentCode: sc}
		if next, ok := sc.GetNextType(); ok {
			st.NextType = next
		}
		if timeout, ok := sc.GetTimeout(); ok && timeout > 0 {
			st.ResendAfter = s.opts.Now().Add(time.Duration(timeout) * time.Second)
		}
		if t, ok := sc.Type.(*tg.AuthSentCodeTypeFirebaseSMS); ok && s.opts.Firebase != nil {
			proof, err := s.opts.Firebase.FirebaseSMS(ctx, s.phone, t)
			if err != nil {
				return s.state, errors.Wrap(err, "get firebase sms proof")
			}
			if !proof.IsZero() {
				if err := s.c.RequestFirebaseSMS(ctx, s.phone, s.hash, proof); err != nil {
					return s.state, err
				}
			}
		}
		s.state = st
		return s.state, nil
	default:
		return s.state, errors.Errorf("unexpected sent code %T", sc)
	}
}

func (s *Session) onAuthorization(ctx context.Context, a tg.AuthAuthorizationClass) (State, error) {
	switch a := a.(type) {
	case *tg.AuthAuthorization:
		s.state = Ready{Authorization: a}
		return s.state, nil
	case *tg.AuthAuthorizationSignUpRequired:
		s.state = WaitRegistration{TermsOfService: a.TermsOfService}
		return s.state, nil
	default:
		return s.state, errors.Errorf("unexpected authorization %T", a)
	}
}

// onError moves to WaitPassword on SESSION_PASSWORD_NEEDED, which any step
// may return; otherwise the state stays.
func (s *Session) onError(ctx context.Context, err error) (State, error) {
	if !tgerr.Is(err, "SESSION_PASSWORD_NEEDED") && !errors.Is(err, ErrPasswordAuthNeeded) {
		return s.state, err
	}
	p, perr := s.c.api.AccountGetPassword(ctx)
	if perr != nil {
		return s.state, errors.Wrap(perr, "get password")
	}
	st := WaitPassword{Hint: p.Hint, HasRecovery: p.HasRecovery}
	if pattern, ok := p.GetEmailUnconfirmedPattern(); ok {
		st.RecoveryPattern = pattern
	}
	s.state = st
	return s.state, nil
}

// Code checks the phone code (auth.signIn).
func (s *Session) Code(ctx context.Context, code string) (State, error) {
	if _, ok := s.state.(WaitCode); !ok {
		return s.state, ErrWrongState
	}
	req := &tg.AuthSignInRequest{
		PhoneNumber:   s.phone,
		PhoneCodeHash: s.hash,
		PhoneCode:     code,
	}
	a, err := s.c.api.AuthSignIn(ctx, req)
	if err != nil {
		return s.onError(ctx, err)
	}
	return s.onAuthorization(ctx, a)
}

// Resend sends the code again by NextType (auth.resendCode). reason is
// sent when an automatic verification of the code failed (e.g. the error
// of Firebase), empty for a request of the user. Before ResendAfter or
// without NextType it returns ErrCannotResend without a request.
func (s *Session) Resend(ctx context.Context, reason string) (State, error) {
	st, ok := s.state.(WaitCode)
	if !ok {
		return s.state, ErrWrongState
	}
	if st.NextType == nil || s.opts.Now().Before(st.ResendAfter) {
		return s.state, ErrCannotResend
	}
	req := &tg.AuthResendCodeRequest{PhoneNumber: s.phone, PhoneCodeHash: s.hash}
	if reason != "" {
		req.SetReason(reason)
	}
	sc, err := s.c.api.AuthResendCode(ctx, req)
	if err != nil {
		return s.onError(ctx, err)
	}
	return s.HandleSentCode(ctx, sc)
}

// ReportMissing reports that the code did not arrive, with the mobile
// network code of the carrier (auth.reportMissingCode).
func (s *Session) ReportMissing(ctx context.Context, mnc string) error {
	if _, ok := s.state.(WaitCode); !ok {
		return ErrWrongState
	}
	_, err := s.c.api.AuthReportMissingCode(ctx, &tg.AuthReportMissingCodeRequest{
		PhoneNumber:   s.phone,
		PhoneCodeHash: s.hash,
		Mnc:           mnc,
	})
	return err
}

func (s *Session) loginSetup() *tg.EmailVerifyPurposeLoginSetup {
	return &tg.EmailVerifyPurposeLoginSetup{PhoneNumber: s.phone, PhoneCodeHash: s.hash}
}

// SetEmail binds email to the account before sign-in
// (account.sendVerifyEmailCode with emailVerifyPurposeLoginSetup). Allowed in
// WaitEmailAddress, and in WaitEmailCode while setting up, to change it.
func (s *Session) SetEmail(ctx context.Context, email string) (State, error) {
	switch st := s.state.(type) {
	case WaitEmailAddress:
	case WaitEmailCode:
		if !st.Setup {
			return s.state, ErrWrongState
		}
	default:
		return s.state, ErrWrongState
	}
	sent, err := s.c.api.AccountSendVerifyEmailCode(ctx, &tg.AccountSendVerifyEmailCodeRequest{
		Purpose: s.loginSetup(),
		Email:   email,
	})
	if err != nil {
		return s.onError(ctx, err)
	}
	prev, _ := s.state.(WaitEmailAddress)
	s.state = WaitEmailCode{
		Pattern:     sent.EmailPattern,
		Length:      sent.Length,
		Setup:       true,
		AllowApple:  prev.AllowApple,
		AllowGoogle: prev.AllowGoogle,
	}
	return s.state, nil
}

// EmailCode checks the code sent to the email.
//
// While setting up the email, it verifies it (account.verifyEmail) and the
// server sends the phone code: the session moves to WaitCode with a new
// hash. When the email is the sign-in method, it signs in (auth.signIn
// with email_verification).
func (s *Session) EmailCode(ctx context.Context, code string) (State, error) {
	return s.Email(ctx, &tg.EmailVerificationCode{Code: code})
}

// Email is EmailCode with any verification: *tg.EmailVerificationCode,
// *tg.EmailVerificationGoogle or *tg.EmailVerificationApple (tokens of
// Google or Apple sign-in, when WaitEmailCode allows them).
func (s *Session) Email(ctx context.Context, v tg.EmailVerificationClass) (State, error) {
	st, ok := s.state.(WaitEmailCode)
	if !ok {
		return s.state, ErrWrongState
	}
	if st.Setup {
		res, err := s.c.api.AccountVerifyEmail(ctx, &tg.AccountVerifyEmailRequest{
			Purpose:      s.loginSetup(),
			Verification: v,
		})
		if err != nil {
			return s.onError(ctx, err)
		}
		login, ok := res.(*tg.AccountEmailVerifiedLogin)
		if !ok {
			return s.state, errors.Errorf("unexpected email verification result %T", res)
		}
		return s.HandleSentCode(ctx, login.SentCode)
	}
	req := &tg.AuthSignInRequest{PhoneNumber: s.phone, PhoneCodeHash: s.hash}
	req.SetEmailVerification(v)
	a, err := s.c.api.AuthSignIn(ctx, req)
	if err != nil {
		return s.onError(ctx, err)
	}
	return s.onAuthorization(ctx, a)
}

// ResendEmail sends the email code again while setting up the email.
func (s *Session) ResendEmail(ctx context.Context, email string) (State, error) {
	return s.SetEmail(ctx, email)
}

// ResetEmail asks to reset the sign-in email (auth.resetLoginEmail), when
// WaitEmailCode.ResetAvailableAfter has passed. The server answers with a
// new way to send the code, or the reset becomes pending
// (TASK_ALREADY_EXISTS).
func (s *Session) ResetEmail(ctx context.Context) (State, error) {
	st, ok := s.state.(WaitEmailCode)
	if !ok || st.Setup {
		return s.state, ErrWrongState
	}
	sc, err := s.c.api.AuthResetLoginEmail(ctx, &tg.AuthResetLoginEmailRequest{
		PhoneNumber:   s.phone,
		PhoneCodeHash: s.hash,
	})
	if tgerr.Is(err, "TASK_ALREADY_EXISTS") && !st.ResetAvailableAfter.IsZero() {
		// tdlib: the reset was requested, it is pending for the period.
		period := st.ResetAvailableAfter.Sub(s.opts.Now())
		if period < 0 {
			period = 0
		}
		st.ResetPendingUntil = s.opts.Now().Add(period)
		st.ResetAvailableAfter = time.Time{}
		s.state = st
		return s.state, nil
	}
	if err != nil {
		return s.onError(ctx, err)
	}
	return s.HandleSentCode(ctx, sc)
}

// Password checks the 2FA password, computed by hash (see PasswordHashFor
// and the srpguard package).
func (s *Session) Password(ctx context.Context, hash PasswordHashFunc) (State, error) {
	if _, ok := s.state.(WaitPassword); !ok {
		return s.state, ErrWrongState
	}
	a, err := s.c.PasswordWith(ctx, hash)
	if err != nil {
		var signUp *SignUpRequired
		if errors.As(err, &signUp) {
			s.state = WaitRegistration{TermsOfService: signUp.TermsOfService}
			return s.state, nil
		}
		return s.state, err
	}
	s.state = Ready{Authorization: a}
	return s.state, nil
}

// SignUp registers the number (auth.signUp) after the terms of service of
// WaitRegistration are accepted by the user.
func (s *Session) SignUp(ctx context.Context, firstName, lastName string) (State, error) {
	if _, ok := s.state.(WaitRegistration); !ok {
		return s.state, ErrWrongState
	}
	a, err := s.c.SignUp(ctx, SignUp{
		PhoneNumber:   s.phone,
		PhoneCodeHash: s.hash,
		FirstName:     firstName,
		LastName:      lastName,
	})
	if err != nil {
		return s.onError(ctx, err)
	}
	s.state = Ready{Authorization: a}
	return s.state, nil
}
