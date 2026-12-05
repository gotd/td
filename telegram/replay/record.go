package replay

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// RecorderOptions of a Recorder.
type RecorderOptions struct {
	// Skip leaves the calls of a method out of the record, e.g. those whose
	// answers should not be kept. Optional.
	Skip func(method string) bool
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// Recorder writes a session as JSON lines of Entry. Safe for concurrent
// use.
type Recorder struct {
	opt   RecorderOptions
	start time.Time

	mux sync.Mutex
	enc *json.Encoder
	err error // the first write error
}

// NewRecorder creates a Recorder writing to w.
func NewRecorder(w io.Writer, opt RecorderOptions) *Recorder {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Skip == nil {
		opt.Skip = func(string) bool { return false }
	}
	return &Recorder{opt: opt, start: opt.Now(), enc: json.NewEncoder(w)}
}

// Err returns the first error of writing the record.
func (r *Recorder) Err() error {
	r.mux.Lock()
	defer r.mux.Unlock()
	return r.err
}

// Apply adds the middleware of the Recorder to opt, last, to record what
// the server answered before other middlewares retry, and wraps the update
// handler of opt.
func (r *Recorder) Apply(opt *telegram.Options) {
	n := len(opt.Middlewares)
	opt.Middlewares = append(opt.Middlewares[:n:n], r.Middleware())
	if opt.UpdateHandler != nil {
		opt.UpdateHandler = r.UpdateHandler(opt.UpdateHandler)
	}
}

func (r *Recorder) write(e Entry) {
	e.At = r.opt.Now().Sub(r.start)
	r.mux.Lock()
	defer r.mux.Unlock()
	if r.err != nil {
		return
	}
	if err := r.enc.Encode(e); err != nil {
		r.err = errors.Wrap(err, "write")
	}
}

func encode(v bin.Encoder) ([]byte, error) {
	var b bin.Buffer
	if err := v.Encode(&b); err != nil {
		return nil, err
	}
	return b.Buf, nil
}

// Middleware records every call and its answer.
func (r *Recorder) Middleware() telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			method := telegram.MethodName(input)
			if r.opt.Skip(method) {
				return next.Invoke(ctx, input, output)
			}
			req, encErr := encode(input)
			err := next.Invoke(ctx, input, output)
			if encErr != nil {
				return err
			}
			e := Entry{Kind: KindCall, Method: method, Request: req}
			switch {
			case err != nil:
				e.Error = &Error{Message: err.Error()}
				if rpcErr, ok := tgerr.As(err); ok {
					e.Error = &Error{Code: rpcErr.Code, Message: rpcErr.Message}
				}
			default:
				out, ok := output.(bin.Encoder)
				if !ok {
					return err
				}
				if e.Response, encErr = encode(out); encErr != nil {
					return err
				}
			}
			r.write(e)
			return err
		}
	})
}

// UpdateHandler records the updates before next handles them.
func (r *Recorder) UpdateHandler(next telegram.UpdateHandler) telegram.UpdateHandler {
	return telegram.UpdateHandlerFunc(func(ctx context.Context, u tg.UpdatesClass) error {
		if data, err := encode(u); err == nil {
			r.write(Entry{Kind: KindUpdate, Update: data})
		}
		return next.Handle(ctx, u)
	})
}
