package rpc

import (
	"time"

	"github.com/gotd/log"

	"github.com/gotd/td/clock"
)

// Options of rpc engine.
type Options struct {
	RetryInterval time.Duration
	MaxRetries    int
	Logger        log.Logger
	Clock         clock.Clock
	DropHandler   DropHandler
	// Backlog returns how long the data already written to the connection
	// may take to reach the server. A request is not acknowledged before
	// its own data arrives, so a resend is postponed by it. Nil is zero.
	Backlog func() time.Duration
}

func (cfg *Options) setDefaults() {
	if cfg.RetryInterval == 0 {
		cfg.RetryInterval = time.Second * 10
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 5
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Nop
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.System
	}
	if cfg.Backlog == nil {
		cfg.Backlog = func() time.Duration { return 0 }
	}
	if cfg.DropHandler == nil {
		cfg.DropHandler = NopDrop
	}
}
