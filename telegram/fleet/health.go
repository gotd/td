package fleet

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/go-faster/errors"
)

// Check is a health check of a running account: nil if it is healthy.
type Check func(ctx context.Context, m *Member) error

// DefaultCheck asks the server who the account is, which proves the
// connection and the authorization. For a frozen account it also reads the
// freeze state, the only way to learn that a freeze is over.
func DefaultCheck(ctx context.Context, m *Member) error {
	c := m.Telegram()
	if c == nil {
		return nil
	}
	frozen := m.Account.Status().State == StateFrozen
	// A frozen account may fail even this; its freeze state tells.
	if _, err := c.Self(ctx); err != nil && !frozen {
		return errors.Wrap(err, "self")
	}
	if !frozen {
		return nil
	}
	st, err := c.FreezeState(ctx)
	if err != nil {
		return errors.Wrap(err, "freeze state")
	}
	m.Account.SetFrozen(st.Frozen(), "app config")
	return nil
}

// Health is the last health check of an account.
type Health struct {
	// Time is when the check finished, zero if there was none.
	Time time.Time     `json:"time"`
	Took time.Duration `json:"took"`
	// Err is the error of the check, empty if it passed.
	Err string `json:"error,omitempty"`
}

// OK reports whether the check passed.
func (h Health) OK() bool { return !h.Time.IsZero() && h.Err == "" }

// checkLoop checks the account every ManagerOptions.CheckInterval while its
// client runs, the first time after a random part of the interval, so that
// the accounts of a fleet don't check at once.
func (m *Manager) checkLoop(ctx context.Context, member *Member) {
	interval := m.opt.CheckInterval
	if interval <= 0 {
		return
	}
	delay := time.Duration(rand.Int64N(int64(interval)))
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		m.CheckMember(ctx, member)
		// ±10% so that the checks stay spread.
		delay = interval - interval/10 + time.Duration(rand.Int64N(int64(interval/5)+1))
	}
}

// CheckMember runs the health check of a running account now and records
// the result.
func (m *Manager) CheckMember(ctx context.Context, member *Member) Health {
	ctx, cancel := context.WithTimeout(ctx, m.opt.CheckTimeout)
	defer cancel()
	start := m.opt.Fleet.opt.Now()
	err := m.opt.Check(ctx, member)
	h := Health{Time: m.opt.Fleet.opt.Now()}
	h.Took = h.Time.Sub(start)
	if err != nil {
		h.Err = err.Error()
	}
	member.Account.setHealth(h)
	m.opt.Fleet.metrics.check(ctx, h)
	return h
}

// Check runs the health check of the account of the name now. It fails for
// an account that is not running.
func (m *Manager) Check(ctx context.Context, name string) (Health, error) {
	member, ok := m.Member(name)
	if !ok {
		return Health{}, errors.Errorf("account %q is not running", name)
	}
	return m.CheckMember(ctx, member), nil
}

// HealthReport is what Manager.Healthz serves.
type HealthReport struct {
	// OK is false when too many accounts are not ready.
	OK bool `json:"ok"`
	// Accounts by state.
	Accounts map[string]int `json:"accounts"`
	Running  int            `json:"running"`
	// Unhealthy are the accounts that are not ready or failed their last
	// check, by name.
	Unhealthy []UnhealthyAccount `json:"unhealthy,omitempty"`
}

// UnhealthyAccount is an account of a HealthReport.
type UnhealthyAccount struct {
	Name   string    `json:"name"`
	State  string    `json:"state"`
	Since  time.Time `json:"since"`
	Health Health    `json:"health"`
}

// Report returns the health of the fleet. It is not OK when more than
// maxUnready of the running accounts are not ready, flood waits counting as
// ready.
func (m *Manager) Report(maxUnready float64) HealthReport {
	r := HealthReport{Accounts: map[string]int{}}
	running := map[string]bool{}
	for _, name := range m.Running() {
		running[name] = true
	}
	r.Running = len(running)
	var unready int
	for _, s := range m.opt.Fleet.Statuses() {
		r.Accounts[s.State.String()]++
		ready := s.State == StateReady || s.State == StateFloodWait
		if running[s.Account] && !ready {
			unready++
		}
		if ready && s.Health.Err == "" {
			continue
		}
		if s.State == StateIdle && !running[s.Account] && s.Health.Err == "" {
			// Stopped or paused on purpose.
			continue
		}
		r.Unhealthy = append(r.Unhealthy, UnhealthyAccount{
			Name: s.Account, State: s.State.String(), Since: s.Since, Health: s.Health,
		})
	}
	r.OK = r.Running == 0 || float64(unready)/float64(r.Running) <= maxUnready
	return r
}

// Healthz returns an HTTP handler that serves the Report as JSON, with
// status 503 when it is not OK.
func (m *Manager) Healthz(maxUnready float64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r := m.Report(maxUnready)
		w.Header().Set("Content-Type", "application/json")
		if !r.OK {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(r)
	})
}
