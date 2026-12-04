package auth

import (
	"context"

	"github.com/go-faster/errors"
)

// EmailAuthenticator is an optional UserAuthenticator extension for the
// email steps of sign-in. Without it, Flow fails when the server asks for
// an email.
type EmailAuthenticator interface {
	// Email returns the email to bind to the account, when the server asks
	// for one before sign-in (WaitEmailAddress).
	Email(ctx context.Context, st WaitEmailAddress) (string, error)
	// EmailCode returns the code sent to the email (WaitEmailCode).
	EmailCode(ctx context.Context, st WaitEmailCode) (string, error)
}

// ErrEmailNotProvided is returned by Flow when the server asks for an email
// and the authenticator does not implement EmailAuthenticator.
var ErrEmailNotProvided = errors.New("email requested but not provided")

// runSession runs the flow on a Session, used when client is *Client.
func (f Flow) runSession(ctx context.Context, c *Client, phone string) error {
	settings := f.Options.Settings
	if f.Options.AllowAppHash {
		settings.SetAllowAppHash(true)
	}
	if f.Options.AllowFlashCall {
		settings.SetAllowFlashcall(true)
	}
	if f.Options.CurrentNumber {
		settings.SetCurrentNumber(true)
	}
	opts := SessionOptions{Settings: settings}
	if p, ok := f.Auth.(FirebaseSMSProvider); ok {
		opts.Firebase = p
	}
	s := NewSession(c, phone, opts)
	email, _ := f.Auth.(EmailAuthenticator)

	st, err := s.Start(ctx)
	for err == nil {
		switch v := st.(type) {
		case Ready:
			return nil
		case WaitCode:
			code, cerr := f.Auth.Code(ctx, v.SentCode)
			if cerr != nil {
				return errors.Wrap(cerr, "get code")
			}
			st, err = s.Code(ctx, code)
			if err != nil {
				err = errors.Wrap(err, "sign in")
			}
		case WaitEmailAddress:
			if email == nil {
				return ErrEmailNotProvided
			}
			addr, eerr := email.Email(ctx, v)
			if eerr != nil {
				return errors.Wrap(eerr, "get email")
			}
			st, err = s.SetEmail(ctx, addr)
			if err != nil {
				err = errors.Wrap(err, "set email")
			}
		case WaitEmailCode:
			if email == nil {
				return ErrEmailNotProvided
			}
			code, eerr := email.EmailCode(ctx, v)
			if eerr != nil {
				return errors.Wrap(eerr, "get email code")
			}
			st, err = s.EmailCode(ctx, code)
			if err != nil {
				err = errors.Wrap(err, "check email code")
			}
		case WaitPassword:
			hash, herr := f.passwordHash(ctx)
			if herr != nil {
				return herr
			}
			st, err = s.Password(ctx, hash)
			if err != nil {
				err = errors.Wrap(err, "sign in with password")
			}
		case WaitRegistration:
			if terr := f.Auth.AcceptTermsOfService(ctx, v.TermsOfService); terr != nil {
				return errors.Wrap(terr, "confirm TOS")
			}
			info, uerr := f.Auth.SignUp(ctx)
			if uerr != nil {
				return errors.Wrap(uerr, "sign up info not provided")
			}
			st, err = s.SignUp(ctx, info.FirstName, info.LastName)
			if err != nil {
				err = errors.Wrap(err, "sign up")
			}
		case WaitPayment:
			return errors.New("the server sends the code only after a payment: use auth.Session")
		default:
			return errors.Errorf("unexpected state %T", st)
		}
	}
	return err
}

func (f Flow) passwordHash(ctx context.Context) (PasswordHashFunc, error) {
	if hp, ok := f.Auth.(PasswordHashProvider); ok {
		return hp.PasswordHash, nil
	}
	password, err := f.Auth.Password(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "get password")
	}
	return PasswordHashFor([]byte(password)), nil
}
