// Package replay records the session of a client, its requests with their
// answers and the updates it got, and plays it back in tests, without a
// network or a server.
//
// Record a session against Telegram or a test server:
//
//	rec := replay.NewRecorder(file)
//	rec.Apply(&opts) // the middleware and the update handler
//	// ... run the client ...
//
// and play it in a test of the code that ran on it:
//
//	p, err := replay.Load(file)
//	api := tg.NewClient(p)
//	err = p.Run(ctx, handler, func(ctx context.Context) error {
//		return bot.Work(ctx, api) // the same code, the recorded answers
//	})
//
// A record holds what was sent and received: message texts, phone numbers,
// media. It is as private as the account; use Options.Skip to leave methods
// out, and keep records of test accounts only in a repository.
package replay

import (
	"time"
)

// Kinds of entries.
const (
	KindCall   = "call"
	KindUpdate = "update"
)

// Entry is one line of a record: a call or an update.
type Entry struct {
	Kind string `json:"kind"`
	// At is the time since the start of the record.
	At time.Duration `json:"at"`
	// Method of a call, as telegram.MethodName gives it.
	Method string `json:"method,omitempty"`
	// Request and Response of a call, and Update, in TL binary.
	Request  []byte `json:"request,omitempty"`
	Response []byte `json:"response,omitempty"`
	Update   []byte `json:"update,omitempty"`
	// Error of a call: an RPC error with its code, or another error by its
	// text.
	Error *Error `json:"error,omitempty"`
}

// Error of a recorded call.
type Error struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message"`
}
