package updates

import (
	"context"
	"sort"
	"time"

	"github.com/gotd/log"
	"go.opentelemetry.io/otel/trace"
)

type sequenceBox struct {
	state      int
	gaps       gapBuffer
	gapTimeout *time.Timer
	pending    []update
	// applying is set while applyPending runs apply, which may re-enter the
	// box through a nested getDifference (resyncPending).
	applying bool

	apply   func(ctx context.Context, state int, updates []update) error
	log     log.Helper
	tracer  trace.Tracer
	metrics *updatesMetrics
	kind    string
	name    string
}

type sequenceConfig struct {
	InitialState int
	Apply        func(ctx context.Context, state int, updates []update) error
	Logger       log.Logger
	Tracer       trace.Tracer
	// Metrics, Kind (common or channel) and Name (pts, qts or seq) of the
	// sequence, for gap metrics (optional).
	Metrics *updatesMetrics
	Kind    string
	Name    string
}

func newSequenceBox(cfg sequenceConfig) *sequenceBox {
	if cfg.Apply == nil {
		panic("Apply func nil")
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Nop
	}
	if cfg.Tracer == nil {
		cfg.Tracer = trace.NewNoopTracerProvider().Tracer("")
	}

	logger := log.For(cfg.Logger)
	logger.Debug(context.Background(), "Initialized", log.Int("internalState", cfg.InitialState))

	t := time.NewTimer(fastgapTimeout)
	_ = t.Stop()
	return &sequenceBox{
		state:      cfg.InitialState,
		gapTimeout: t,
		apply:      cfg.Apply,
		log:        logger,
		tracer:     cfg.Tracer,
		metrics:    cfg.Metrics,
		kind:       cfg.Kind,
		name:       cfg.Name,
	}
}

func (s *sequenceBox) Handle(ctx context.Context, u update) error {
	ctx, span := s.tracer.Start(ctx, "sequenceBox.Handle")
	defer span.End()

	logger := s.log.With(log.Int("upd_from", u.start()), log.Int("upd_to", u.end()))
	if checkGap(s.state, u.State, u.Count) == gapIgnore {
		logger.Debug(ctx, "Outdated update, skipping", log.Int("internalState", s.state))
		return nil
	}

	if s.gaps.Has() {
		s.pending = append(s.pending, u)
		if accepted := s.gaps.Consume(u); !accepted {
			logger.Debug(ctx, "Out of gap range, postponed", log.Stringer("gaps", s.gaps))
			return nil
		}

		logger.Debug(ctx, "Gap accepted", log.Stringer("gaps", s.gaps))
		if !s.gaps.Has() {
			_ = s.gapTimeout.Stop()
			s.log.Debug(ctx, "Gap was resolved by waiting")
			s.metrics.gap(ctx, s.kind, s.name, gapResolvedWaiting)
			return s.applyPending(ctx)
		}
		return nil
	}
	switch checkGap(s.state, u.State, u.Count) {
	case gapApply:
		if len(s.pending) > 0 {
			s.pending = append(s.pending, u)
			return s.applyPending(ctx)
		}

		if err := s.apply(ctx, u.State, []update{u}); err != nil {
			return err
		}

		logger.Debug(ctx, "Accepted")
		s.setState(u.State, "update")
		return nil
	case gapRefetch:
		s.pending = append(s.pending, u)
		s.gaps.Enable(s.state, u.start())
		s.metrics.gap(ctx, s.kind, s.name, gapDetected)

		// Check if we already have acceptable updates in buffer.
		for _, u := range s.pending {
			_ = s.gaps.Consume(u)
		}

		if !s.gaps.Has() {
			logger.Debug(ctx, "Gap was resolved by pending updates")
			s.metrics.gap(ctx, s.kind, s.name, gapResolvedPending)
			return s.applyPending(ctx)
		}

		_ = s.gapTimeout.Reset(fastgapTimeout)
		s.log.Debug(ctx, "Gap detected", log.Stringer("gap", s.gaps))
		return nil
	default:
		panic("unreachable")
	}
}

func (s *sequenceBox) applyPending(ctx context.Context) error {
	ctx, span := s.tracer.Start(ctx, "sequenceBox.applyPending")
	defer span.End()

	sort.SliceStable(s.pending, func(i, j int) bool {
		return s.pending[i].start() < s.pending[j].start()
	})

	var (
		cursor   = 0
		state    = s.state
		accepted []update
	)

loop:
	for i, update := range s.pending {
		switch checkGap(state, update.State, update.Count) {
		case gapApply:
			accepted = append(accepted, update)
			state = update.State
			cursor = i + 1
			continue

		case gapIgnore:
			cursor = i + 1
			continue

		case gapRefetch:
			break loop
		}
	}

	// Apply before trimming: if apply fails, the accepted updates stay pending
	// and are retried instead of being lost.
	if len(accepted) > 0 {
		s.applying = true
		err := s.apply(ctx, state, accepted)
		s.applying = false
		if err != nil {
			return err
		}
	}

	// Trim processed updates. Setting zero values for the rest
	// of the slice lets GC collect referenced objects.
	end := len(s.pending)
	trim := end - cursor
	copy(s.pending, s.pending[cursor:])
	for i := trim; i < end; i++ {
		s.pending[i] = update{}
	}
	s.pending = s.pending[:trim]
	if len(accepted) == 0 {
		s.log.Warn(ctx, "Empty buffer", log.Any("pending", s.pending), log.Int("internalState", s.state))
		return nil
	}

	s.log.Debug(ctx, "Pending updates applied",
		log.Int("prev_state", s.state),
		log.Int("new_state", state),
		log.Int("accepted_count", len(accepted)),
	)

	s.setState(state, "pending updates")
	return nil
}

// resyncPending reconciles pending updates with the current state after a
// difference set it, like TDLib process_postponed_pts_updates.
//
// Pending updates covered by the state (starting before it) were delivered by
// the difference and are dropped. An update with no count, such as
// updateReadChannelInbox, takes no place in the sequence: at exactly the state
// it is still due, so only one below the state is dropped. If the remaining
// pending updates continue the state, they are applied. If a gap still
// separates the state from them, the gap is re-armed with its timer, so a
// further difference recovers it.
func (s *sequenceBox) resyncPending(ctx context.Context) error {
	s.gaps.Clear()
	_ = s.gapTimeout.Stop()
	if s.applying {
		// Re-entered from apply of applyPending, which trims pending itself
		// when apply returns; the rest is resolved by the next update.
		return nil
	}

	kept := s.pending[:0]
	for _, u := range s.pending {
		if u.start() < s.state || (u.Count > 0 && u.end() <= s.state) {
			continue
		}
		kept = append(kept, u)
	}
	// Let GC collect dropped updates.
	for i := len(kept); i < len(s.pending); i++ {
		s.pending[i] = update{}
	}
	s.pending = kept
	if len(s.pending) == 0 {
		return nil
	}

	sort.SliceStable(s.pending, func(i, j int) bool {
		return s.pending[i].start() < s.pending[j].start()
	})
	if first := s.pending[0]; checkGap(s.state, first.State, first.Count) == gapApply {
		if err := s.applyPending(ctx); err != nil {
			return err
		}
	}
	if len(s.pending) == 0 {
		return nil
	}

	s.gaps.Enable(s.state, s.pending[0].start())
	s.metrics.gap(ctx, s.kind, s.name, gapDetected)
	_ = s.gapTimeout.Reset(fastgapTimeout)
	s.log.Debug(ctx, "Gap remains after difference", log.Stringer("gap", s.gaps))
	return nil
}

func (s *sequenceBox) State() int { return s.state }

func (s *sequenceBox) SetState(state int, reason string) {
	s.setState(state, reason)
}

func (s *sequenceBox) setState(state int, reason string) {
	old := s.state
	s.state = state
	s.log.Debug(context.Background(), "State changed",
		log.Int("old", old),
		log.Int("new", state),
		log.String("reason", reason),
	)
}
