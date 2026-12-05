package replay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// ErrNoMatch is returned by Player.Invoke for a call that is not in the
// record, or not anymore.
var ErrNoMatch = errors.New("no recorded call")

// PlayerOptions of a Player.
type PlayerOptions struct {
	// Strict matches a call by its request too, byte for byte; by default a
	// call gets the answer of the next recorded call of its method, as
	// requests carry random ids, dates and hashes.
	Strict bool
}

// Player answers calls with a recorded session and delivers its updates.
// It is a tg.Invoker: use tg.NewClient(player). Safe for concurrent use.
type Player struct {
	opt     PlayerOptions
	entries []Entry

	mux      sync.Mutex
	used     []bool        // calls answered and updates delivered, by entry index
	answered chan struct{} // closed and replaced on each answer
}

// Load reads a record written by a Recorder.
func Load(r io.Reader, opt PlayerOptions) (*Player, error) {
	p := &Player{opt: opt, answered: make(chan struct{})}
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for line := 1; s.Scan(); line++ {
		if len(bytes.TrimSpace(s.Bytes())) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(s.Bytes(), &e); err != nil {
			return nil, errors.Wrapf(err, "line %d", line)
		}
		p.entries = append(p.entries, e)
	}
	if err := s.Err(); err != nil {
		return nil, errors.Wrap(err, "read")
	}
	p.used = make([]bool, len(p.entries))
	return p, nil
}

// Entries returns the entries of the record.
func (p *Player) Entries() []Entry { return p.entries }

// Invoke answers a call with the next recorded call of its method.
func (p *Player) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	method := telegram.MethodName(input)
	var req []byte
	if p.opt.Strict {
		var err error
		if req, err = encode(input); err != nil {
			return errors.Wrap(err, "encode")
		}
	}

	p.mux.Lock()
	idx := -1
	for i, e := range p.entries {
		if p.used[i] || e.Kind != KindCall || e.Method != method {
			continue
		}
		if p.opt.Strict && !bytes.Equal(e.Request, req) {
			continue
		}
		idx = i
		break
	}
	if idx >= 0 {
		p.used[idx] = true
		close(p.answered)
		p.answered = make(chan struct{})
	}
	p.mux.Unlock()

	if idx < 0 {
		return errors.Wrapf(ErrNoMatch, "%s", method)
	}
	e := p.entries[idx]
	if e.Error != nil {
		if e.Error.Code != 0 {
			return tgerr.New(e.Error.Code, e.Error.Message)
		}
		return errors.New(e.Error.Message)
	}
	if output == nil {
		return nil
	}
	if err := output.Decode(&bin.Buffer{Buf: e.Response}); err != nil {
		return errors.Wrapf(err, "decode answer of %s", method)
	}
	return nil
}

// callsBefore reports whether all calls recorded before entry idx are
// answered, and a channel closed on the next answer.
func (p *Player) callsBefore(idx int) (bool, <-chan struct{}) {
	p.mux.Lock()
	defer p.mux.Unlock()
	for i := 0; i < idx; i++ {
		if p.entries[i].Kind == KindCall && !p.used[i] {
			return false, p.answered
		}
	}
	return true, nil
}

// Run calls f and delivers the recorded updates to h meanwhile, each once
// the calls recorded before it are answered: an update that came after a
// request comes after it again. It returns when f returns, or, with a nil
// f, when all updates are delivered; the next Run goes on from there.
func (p *Player) Run(ctx context.Context, h telegram.UpdateHandler, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	delivered := make(chan error, 1)
	go func() { delivered <- p.deliver(ctx, h) }()
	if f == nil {
		return <-delivered
	}
	err := f(ctx)
	cancel()
	if derr := <-delivered; err == nil && derr != nil && !errors.Is(derr, context.Canceled) {
		err = derr
	}
	return err
}

func (p *Player) deliver(ctx context.Context, h telegram.UpdateHandler) error {
	for i, e := range p.entries {
		p.mux.Lock()
		done := p.used[i]
		p.mux.Unlock()
		if e.Kind != KindUpdate || done {
			continue
		}
		for {
			ok, next := p.callsBefore(i)
			if ok {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-next:
			}
		}
		u, err := tg.DecodeUpdates(&bin.Buffer{Buf: e.Update})
		if err != nil {
			return errors.Wrapf(err, "decode update %d", i)
		}
		if h != nil {
			if err := h.Handle(ctx, u); err != nil {
				return errors.Wrap(err, "handle")
			}
		}
		p.mux.Lock()
		p.used[i] = true
		p.mux.Unlock()
	}
	return nil
}

// Left returns an error naming the recorded calls not answered yet, nil if
// all were: the code under test did less than the record.
func (p *Player) Left() error {
	p.mux.Lock()
	defer p.mux.Unlock()
	var left []string
	for i, e := range p.entries {
		if e.Kind == KindCall && !p.used[i] {
			left = append(left, e.Method)
		}
	}
	if len(left) == 0 {
		return nil
	}
	return fmt.Errorf("%d recorded calls not made: %s", len(left), strings.Join(left, ", "))
}
