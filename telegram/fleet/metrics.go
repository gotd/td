package fleet

import (
	"context"
	"time"

	"github.com/go-faster/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type metrics struct {
	transitions metric.Int64Counter
	checks      metric.Float64Histogram
	waits       metric.Float64Histogram
	reg         metric.Registration
}

func newMetrics(provider metric.MeterProvider, f *Fleet) (*metrics, error) {
	meter := provider.Meter("github.com/gotd/td/telegram/fleet")
	m := &metrics{}
	var err error
	if m.transitions, err = meter.Int64Counter("gotd.fleet.transitions",
		metric.WithUnit("{transition}"),
		metric.WithDescription("State changes of accounts, by the states they left and got to. "+
			"A rise of to=\"auth_lost\", \"frozen\" or \"banned\" is accounts being lost."),
	); err != nil {
		return nil, errors.Wrap(err, "transitions")
	}
	if m.checks, err = meter.Float64Histogram("gotd.fleet.check.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Health checks of accounts by a Manager, by result: ok, error."),
		metric.WithExplicitBucketBoundaries(0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30),
	); err != nil {
		return nil, errors.Wrap(err, "checks")
	}
	if m.waits, err = meter.Float64Histogram("gotd.fleet.limit.wait",
		metric.WithUnit("s"),
		metric.WithDescription("Waits of the clients of a Manager for the budget of their group or of "+
			"all accounts (ManagerOptions.Limits, Limit), by group and kind: connect, request. "+
			"Only waits are recorded: a rise means the budget is what holds the fleet back."),
		metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60),
	); err != nil {
		return nil, errors.Wrap(err, "limit waits")
	}
	accounts, err := meter.Int64ObservableGauge("gotd.fleet.accounts",
		metric.WithUnit("{account}"),
		metric.WithDescription("Accounts of the fleet by state: idle, ready, flood_wait, connecting, "+
			"disconnected, frozen, auth_lost, banned."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "accounts")
	}
	outliers, err := meter.Int64ObservableGauge("gotd.fleet.outliers",
		metric.WithUnit("{account}"),
		metric.WithDescription("Accounts with several times more of a signal (errors, flood_wait seconds, "+
			"disconnects over the window) than the median of the fleet."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "outliers")
	}
	median, err := meter.Float64ObservableGauge("gotd.fleet.signal.median",
		metric.WithUnit("{unit}"),
		metric.WithDescription("Median over the accounts of a signal summed over the window: "+
			"requests, errors, flood_wait seconds, disconnects."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "median")
	}
	groupConnected, err := meter.Float64ObservableGauge("gotd.fleet.group.connected",
		metric.WithUnit("{unit}"),
		metric.WithDescription("Share of the accounts of a group (Spec.Group: a proxy, an IP) that are "+
			"connected, of those not idle, with the number of accounts as accounts. A group at 0 "+
			"while others are fine points to its proxy or network."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "group connected")
	}
	groupAccounts, err := meter.Int64ObservableGauge("gotd.fleet.group.accounts",
		metric.WithUnit("{account}"),
		metric.WithDescription("Accounts of a group that are not idle."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "group accounts")
	}
	room, err := meter.Float64ObservableGauge("gotd.fleet.headroom",
		metric.WithUnit("1"),
		metric.WithDescription("Headroom of the accounts to the server's limits by class of requests "+
			"(Options.Headroom, package headroom), over the accounts that use the class: stat=min, median. "+
			"0 is at the count that got a FLOOD_WAIT, below 0 past it."),
	)
	if err != nil {
		return nil, errors.Wrap(err, "headroom")
	}
	instruments := []metric.Observable{accounts, outliers, median, groupConnected, groupAccounts, room}
	var worstGauge metric.Float64ObservableGauge
	if f.opt.Top > 0 {
		if worstGauge, err = meter.Float64ObservableGauge("gotd.fleet.worst",
			metric.WithUnit("{unit}"),
			metric.WithDescription("The accounts with the most of a signal over the window, by name: "+
				"the only fleet metric with an account attribute, bounded by Options.Top per signal."),
		); err != nil {
			return nil, errors.Wrap(err, "worst")
		}
		instruments = append(instruments, worstGauge)
	}

	m.reg, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, g := range f.Groups() {
			if g.Group == "" {
				continue
			}
			attr := metric.WithAttributes(attribute.String("group", g.Group))
			o.ObserveFloat64(groupConnected, g.Connected(), attr)
			o.ObserveInt64(groupAccounts, int64(g.Accounts-g.States[StateIdle]), attr)
		}
		for _, h := range f.Headroom() {
			class := attribute.String("class", h.Class)
			o.ObserveFloat64(room, h.Min, metric.WithAttributes(class, attribute.String("stat", "min")))
			o.ObserveFloat64(room, h.Median, metric.WithAttributes(class, attribute.String("stat", "median")))
		}
		all := f.Statuses()
		var counts [stateCount]int64
		for _, s := range all {
			counts[s.State]++
		}
		for state, n := range counts {
			o.ObserveInt64(accounts, n, metric.WithAttributes(
				attribute.String("state", State(state).String()),
			))
		}
		for i := 0; i < signalCount; i++ {
			sig := Signal(i)
			attr := attribute.String("signal", sig.String())
			o.ObserveFloat64(median, medianOf(all, sig), metric.WithAttributes(attr))
			if _, ok := f.opt.OutlierMin[sig]; ok {
				o.ObserveInt64(outliers, int64(len(f.outliers(all, sig))), metric.WithAttributes(attr))
			}
			if worstGauge == nil || sig == Requests {
				continue
			}
			for _, s := range worst(all, sig, f.opt.Top) {
				o.ObserveFloat64(worstGauge, s.Signals[sig], metric.WithAttributes(
					attr, attribute.String("account", s.Account),
				))
			}
		}
		return nil
	}, instruments...)
	if err != nil {
		return nil, errors.Wrap(err, "register callback")
	}
	return m, nil
}

func (m *metrics) transition(ctx context.Context, from, to State) {
	m.transitions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("from", from.String()),
		attribute.String("to", to.String()),
	))
}

func (m *metrics) check(ctx context.Context, h Health) {
	result := "ok"
	if h.Err != "" {
		result = "error"
	}
	m.checks.Record(ctx, h.Took.Seconds(), metric.WithAttributes(attribute.String("result", result)))
}

func (m *metrics) limitWait(ctx context.Context, group, kind string, d time.Duration) {
	m.waits.Record(ctx, d.Seconds(), metric.WithAttributes(
		attribute.String("group", group),
		attribute.String("kind", kind),
	))
}

func (m *metrics) close() error {
	return m.reg.Unregister()
}
