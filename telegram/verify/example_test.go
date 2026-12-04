package verify_test

import (
	"context"
	"errors"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/verify"
)

// The application decides how to answer each check: here a reCAPTCHA
// token comes from a page the user solves, Play Integrity is declined, so
// a request that needs it fails with *verify.Required.
func ExampleHandlers() {
	solve := func(ctx context.Context, action, keyID string) (string, error) {
		// Show a reCAPTCHA for keyID and action to the user, return the token.
		return "", errors.New("not implemented in the example")
	}
	h := verify.Handlers{
		ReCaptcha: func(ctx context.Context, r *verify.Required) (string, error) {
			return solve(ctx, r.Action, r.KeyID)
		},
	}
	client := telegram.NewClient(1, "hash", telegram.Options{
		Middlewares: []telegram.Middleware{h.Middleware()},
	})
	_ = client
}

// Without handlers, a request can be answered later: keep the *Required
// and send the same request again wrapped with the token.
func ExampleWrap() {
	var err error // from a request
	if r, ok := verify.Parse(err); ok {
		_ = r.Kind // obtain a token for r, then:
		// client.Invoke(ctx, verify.Wrap(r, token, request), result)
	}
}
