// Package fleethttp serves an HTTP API to watch and manage the accounts of
// a fleet.Manager: list them with their state, add and import accounts,
// start, stop, restart, pause, resume and check them, read their black box.
//
// The handler has no authentication of its own. Serve it on a private
// address, or wrap it in the application's authentication: it can stop
// every account and, with Options.Import, takes sessions, which are
// credentials. It never returns a session.
//
// Routes, relative to where the handler is mounted:
//
//	GET    /accounts                   all accounts
//	POST   /accounts                   add an account: a Spec, with "session" to import one
//	GET    /accounts/{name}            one account
//	PUT    /accounts/{name}            change the group and labels, restarting a running account
//	DELETE /accounts/{name}            stop the account, delete it with its session
//	POST   /accounts/{name}/start      start a stopped account
//	POST   /accounts/{name}/stop       stop until the next start of the process
//	POST   /accounts/{name}/restart    stop and start
//	POST   /accounts/{name}/pause      stop and keep stopped, {"reason": "..."}
//	POST   /accounts/{name}/resume     start a paused account
//	POST   /accounts/{name}/check      run the health check now
//	GET    /accounts/{name}/blackbox   the black box record, JSON lines
//	GET    /fleet                      accounts by state, groups, outliers, worst accounts
//	GET    /healthz                    fleet.Manager.Report, 503 when not OK
//
// Errors are {"error": "..."} with status 400 for a bad request, 404 for an
// unknown account, 409 for a name that is taken, 403 for a write when the
// handler is read-only.
package fleethttp

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/fleet"
	"github.com/gotd/td/telegram/headroom"
)

// Options of the handler.
type Options struct {
	// ReadOnly serves only the GET routes and the health check.
	ReadOnly bool
	// Import allows POST /accounts with a session string (Telethon,
	// Pyrogram, GramJS, gogram; see session.StringSession). Off by default:
	// a session is a credential.
	Import bool
	// MaxUnready is the share of running accounts that may be not ready
	// before /healthz fails. Defaults to 0.5.
	MaxUnready float64
	// Top is how many worst accounts /fleet lists by signal. Defaults to 5.
	Top int
	// MaxBody limits request bodies. Defaults to 64 KiB.
	MaxBody int64
}

// Handler returns the HTTP API of the manager.
func Handler(m *fleet.Manager, opt Options) http.Handler {
	if opt.MaxUnready <= 0 {
		opt.MaxUnready = 0.5
	}
	if opt.Top <= 0 {
		opt.Top = fleet.DefaultTop
	}
	if opt.MaxBody <= 0 {
		opt.MaxBody = 64 << 10
	}
	h := &handler{m: m, opt: opt}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /accounts", h.list)
	mux.HandleFunc("GET /accounts/{name}", named(h.get))
	mux.HandleFunc("GET /accounts/{name}/blackbox", named(h.blackbox))
	mux.HandleFunc("GET /fleet", h.fleet)
	mux.Handle("GET /healthz", m.Healthz(opt.MaxUnready))

	mux.HandleFunc("POST /accounts", h.write(h.add))
	mux.HandleFunc("PUT /accounts/{name}", h.write(named(h.update)))
	mux.HandleFunc("DELETE /accounts/{name}", h.write(named(h.remove)))
	mux.HandleFunc("POST /accounts/{name}/{action}", h.write(named(h.action)))
	return mux
}

type handler struct {
	m   *fleet.Manager
	opt Options
}

// Account is an account as the API shows it: its spec and its status.
type Account struct {
	fleet.Spec
	// Running is true while the manager runs the client.
	Running bool `json:"running"`
	// State of the account (see fleet.State) and since when.
	State string    `json:"state"`
	Since time.Time `json:"since"`
	// DC is the data center of the account, 0 if not known yet.
	DC int `json:"dc,omitempty"`
	// Signals over the window of the fleet, by name.
	Signals map[string]float64 `json:"signals"`
	// Health is the last health check.
	Health *fleet.Health `json:"health,omitempty"`
	// Headroom to the server's limits by class of requests, the least
	// first, with fleet.Options.Headroom.
	Headroom []headroom.Headroom `json:"headroom,omitempty"`
}

func (h *handler) account(s fleet.Spec) Account {
	_, running := h.m.Member(s.Name)
	out := Account{Spec: s, Running: running, State: fleet.StateIdle.String(), Signals: map[string]float64{}}
	a, ok := h.m.Fleet().Lookup(s.Name)
	if !ok {
		return out
	}
	st := a.Status()
	out.State, out.Since, out.DC = st.State.String(), st.Since, st.DC
	for sig := fleet.Requests; sig <= fleet.Disconnects; sig++ {
		out.Signals[sig.String()] = st.Signal(sig)
	}
	if !st.Health.Time.IsZero() {
		hl := st.Health
		out.Health = &hl
	}
	out.Headroom = a.Headroom()
	return out
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	specs, err := h.m.Store().Accounts(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]Account, 0, len(specs))
	for _, s := range specs {
		out = append(out, h.account(s))
	}
	reply(w, http.StatusOK, out)
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	s, err := h.m.Store().Account(r.Context(), r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, h.account(s))
}

func (h *handler) blackbox(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	a, ok := h.m.Fleet().Lookup(name)
	if !ok || a.Blackbox() == nil {
		fail(w, fleet.ErrNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/jsonl")
	_ = a.Blackbox().Dump("requested").WriteJSON(w)
}

// Fleet is what GET /fleet serves.
type Fleet struct {
	// Accounts by state.
	Accounts map[string]int `json:"accounts"`
	// Groups by name, with their accounts by state.
	Groups []Group `json:"groups,omitempty"`
	// Outliers are the names of the accounts that stand out, by signal.
	Outliers map[string][]string `json:"outliers"`
	// Worst are the names of the accounts with the highest signal.
	Worst map[string][]string `json:"worst"`
	// Headroom by class of requests over the accounts, the least first,
	// with fleet.Options.Headroom.
	Headroom []ClassHeadroom `json:"headroom,omitempty"`
}

// ClassHeadroom is fleet.ClassHeadroom.
type ClassHeadroom struct {
	Class    string  `json:"class"`
	Accounts int     `json:"accounts"`
	Min      float64 `json:"min"`
	Median   float64 `json:"median"`
	Worst    string  `json:"worst"`
}

// Group of accounts of a Fleet.
type Group struct {
	Name      string         `json:"name"`
	Accounts  int            `json:"accounts"`
	States    map[string]int `json:"states"`
	Connected float64        `json:"connected"`
}

func (h *handler) fleet(w http.ResponseWriter, _ *http.Request) {
	f := h.m.Fleet()
	out := Fleet{
		Accounts: map[string]int{},
		Outliers: map[string][]string{},
		Worst:    map[string][]string{},
	}
	for st, n := range f.Counts() {
		out.Accounts[st.String()] = n
	}
	for _, g := range f.Groups() {
		v := Group{Name: g.Group, Accounts: g.Accounts, States: map[string]int{}, Connected: g.Connected()}
		for st, n := range g.States {
			v.States[st.String()] = n
		}
		out.Groups = append(out.Groups, v)
	}
	for sig := fleet.Requests; sig <= fleet.Disconnects; sig++ {
		out.Outliers[sig.String()] = names(f.Outliers(sig))
		out.Worst[sig.String()] = names(f.Worst(sig, h.opt.Top))
	}
	for _, c := range f.Headroom() {
		out.Headroom = append(out.Headroom, ClassHeadroom(c))
	}
	reply(w, http.StatusOK, out)
}

func names(all []fleet.Status) []string {
	out := make([]string, 0, len(all))
	for _, s := range all {
		out = append(out, s.Account)
	}
	return out
}

// named rejects a route whose account name is invalid.
func named(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := (fleet.Spec{Name: r.PathValue("name")}).Validate(); err != nil {
			reply(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		f(w, r)
	}
}

// write guards a route that changes the fleet.
func (h *handler) write(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.opt.ReadOnly {
			reply(w, http.StatusForbidden, apiError{Error: "read-only"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, h.opt.MaxBody)
		f(w, r)
	}
}

// AddRequest is the body of POST /accounts.
type AddRequest struct {
	fleet.Spec
	// Session to import, in a format session.StringSession knows. Optional;
	// without it the account must sign in by other means.
	Session string `json:"session,omitempty"`
}

func (h *handler) add(w http.ResponseWriter, r *http.Request) {
	var req AddRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		reply(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	if req.Session == "" {
		if err := h.m.Add(r.Context(), req.Spec); err != nil {
			fail(w, err)
			return
		}
	} else {
		if !h.opt.Import {
			reply(w, http.StatusForbidden, apiError{Error: "import is disabled"})
			return
		}
		data, err := session.StringSession(req.Session)
		if err != nil {
			// The error never carries the session itself.
			reply(w, http.StatusBadRequest, apiError{Error: "session: " + err.Error()})
			return
		}
		if err := h.m.Import(r.Context(), req.Spec, data); err != nil {
			fail(w, err)
			return
		}
	}
	reply(w, http.StatusCreated, h.account(req.Spec))
}

func (h *handler) update(w http.ResponseWriter, r *http.Request) {
	var s fleet.Spec
	if !decode(w, r, &s) {
		return
	}
	s.Name = r.PathValue("name")
	if err := h.m.Update(r.Context(), s); err != nil {
		fail(w, err)
		return
	}
	h.get(w, r)
}

func (h *handler) remove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := h.m.Store().Account(r.Context(), name); err != nil {
		fail(w, err)
		return
	}
	if err := h.m.Remove(r.Context(), name); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) action(w http.ResponseWriter, r *http.Request) {
	ctx, name := r.Context(), r.PathValue("name")
	if _, err := h.m.Store().Account(ctx, name); err != nil {
		fail(w, err)
		return
	}
	var err error
	switch r.PathValue("action") {
	case "start":
		err = h.m.Start(ctx, name)
	case "stop":
		h.m.Stop(name)
	case "restart":
		err = h.m.Restart(ctx, name)
	case "pause":
		var req struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength != 0 && !decode(w, r, &req) {
			return
		}
		err = h.m.Pause(ctx, name, req.Reason)
	case "resume":
		err = h.m.Resume(ctx, name)
	case "check":
		health, err := h.m.Check(ctx, name)
		if err != nil {
			reply(w, http.StatusConflict, apiError{Error: err.Error()})
			return
		}
		reply(w, http.StatusOK, health)
		return
	default:
		reply(w, http.StatusNotFound, apiError{Error: "unknown action"})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	h.get(w, r)
}

type apiError struct {
	Error string `json:"error"`
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		reply(w, http.StatusBadRequest, apiError{Error: "body: " + err.Error()})
		return false
	}
	return true
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, fleet.ErrExists):
		code = http.StatusConflict
	}
	reply(w, code, apiError{Error: err.Error()})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
