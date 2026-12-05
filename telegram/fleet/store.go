package fleet

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"

	"github.com/go-faster/errors"

	"github.com/gotd/td/session"
)

// Spec describes an account of a fleet, as the Store keeps it.
type Spec struct {
	// Name identifies the account in the fleet: letters, digits, '.', '_'
	// and '-'.
	Name string `json:"name"`
	// Group is what accounts share and can fail together, e.g. the proxy or
	// the IP address they connect through. Optional.
	Group string `json:"group,omitempty"`
	// Paused accounts are kept but not started; PauseReason tells why.
	Paused      bool   `json:"paused,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`
	// Lazy accounts are not started with the others: Manager.Do starts one
	// when it is needed, and the Manager stops it after
	// ManagerOptions.IdleTimeout without a call. An idle account costs no
	// connection and no goroutines; it is not checked while it is idle.
	Lazy bool `json:"lazy,omitempty"`
	// Labels are the application's own data, e.g. an owner or a role.
	Labels map[string]string `json:"labels,omitempty"`
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Validate checks the spec.
func (s Spec) Validate() error {
	if !nameRe.MatchString(s.Name) || s.Name == "." || s.Name == ".." {
		return errors.Errorf("invalid account name %q", s.Name)
	}
	return nil
}

// ErrNotFound is returned by a Store for an unknown account.
var ErrNotFound = errors.New("account not found")

// ErrExists is returned by Manager.Add and Manager.Import for a name that
// is taken.
var ErrExists = errors.New("account exists")

// Store keeps the accounts of a fleet and their sessions, so that a fleet
// starts again as it was. Implementations must be safe for concurrent use.
type Store interface {
	// Accounts returns all accounts, sorted by name.
	Accounts(ctx context.Context) ([]Spec, error)
	// Account returns the account of the name, or ErrNotFound.
	Account(ctx context.Context, name string) (Spec, error)
	// Save adds or replaces an account.
	Save(ctx context.Context, s Spec) error
	// Delete removes an account and its session. Deleting an unknown
	// account is not an error.
	Delete(ctx context.Context, name string) error
	// Session returns the session storage of the account.
	Session(name string) session.Storage
}

// MemoryStore is a Store in memory, for tests and short-lived fleets.
type MemoryStore struct {
	mux      sync.Mutex
	specs    map[string]Spec
	sessions map[string]*session.StorageMemory
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore creates an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{specs: map[string]Spec{}, sessions: map[string]*session.StorageMemory{}}
}

// Accounts implements Store.
func (m *MemoryStore) Accounts(context.Context) ([]Spec, error) {
	m.mux.Lock()
	defer m.mux.Unlock()
	out := make([]Spec, 0, len(m.specs))
	for _, s := range m.specs {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Account implements Store.
func (m *MemoryStore) Account(_ context.Context, name string) (Spec, error) {
	m.mux.Lock()
	defer m.mux.Unlock()
	s, ok := m.specs[name]
	if !ok {
		return Spec{}, ErrNotFound
	}
	return s, nil
}

// Save implements Store.
func (m *MemoryStore) Save(_ context.Context, s Spec) error {
	if err := s.Validate(); err != nil {
		return err
	}
	m.mux.Lock()
	m.specs[s.Name] = s
	m.mux.Unlock()
	return nil
}

// Delete implements Store.
func (m *MemoryStore) Delete(_ context.Context, name string) error {
	m.mux.Lock()
	delete(m.specs, name)
	delete(m.sessions, name)
	m.mux.Unlock()
	return nil
}

// Session implements Store.
func (m *MemoryStore) Session(name string) session.Storage {
	m.mux.Lock()
	defer m.mux.Unlock()
	s, ok := m.sessions[name]
	if !ok {
		s = &session.StorageMemory{}
		m.sessions[name] = s
	}
	return s
}

// DirStore is a Store in a directory: a directory per account with
// account.json and session.json, readable by the owner only.
type DirStore struct {
	Dir string
}

var _ Store = DirStore{}

const (
	specFile    = "account.json"
	sessionFile = "session.json"
)

func (d DirStore) path(name string, file string) string {
	return filepath.Join(d.Dir, name, file)
}

// Accounts implements Store.
func (d DirStore) Accounts(ctx context.Context) ([]Spec, error) {
	entries, err := os.ReadDir(d.Dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrap(err, "read dir")
	}
	var out []Spec
	for _, e := range entries {
		if !e.IsDir() || !nameRe.MatchString(e.Name()) {
			continue
		}
		s, err := d.Account(ctx, e.Name())
		if errors.Is(err, ErrNotFound) {
			// A directory without account.json is not an account.
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// Account implements Store.
func (d DirStore) Account(_ context.Context, name string) (Spec, error) {
	if err := (Spec{Name: name}).Validate(); err != nil {
		return Spec{}, err
	}
	data, err := os.ReadFile(d.path(name, specFile))
	if os.IsNotExist(err) {
		return Spec{}, ErrNotFound
	}
	if err != nil {
		return Spec{}, errors.Wrap(err, "read")
	}
	var s Spec
	if err := json.Unmarshal(data, &s); err != nil {
		return Spec{}, errors.Wrapf(err, "decode %s", name)
	}
	// The directory is the name.
	s.Name = name
	return s, nil
}

// Save implements Store. The file is replaced atomically.
func (d DirStore) Save(_ context.Context, s Spec) error {
	if err := s.Validate(); err != nil {
		return err
	}
	dir := filepath.Join(d.Dir, s.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.Wrap(err, "mkdir")
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return errors.Wrap(err, "encode")
	}
	tmp, err := os.CreateTemp(dir, specFile+".*")
	if err != nil {
		return errors.Wrap(err, "create")
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return errors.Wrap(err, "write")
	}
	if err := tmp.Close(); err != nil {
		return errors.Wrap(err, "close")
	}
	if err := os.Rename(tmp.Name(), d.path(s.Name, specFile)); err != nil {
		return errors.Wrap(err, "rename")
	}
	return nil
}

// Delete implements Store: the whole directory of the account goes.
func (d DirStore) Delete(_ context.Context, name string) error {
	if err := (Spec{Name: name}).Validate(); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(d.Dir, name)); err != nil {
		return errors.Wrap(err, "remove")
	}
	return nil
}

// Session implements Store.
func (d DirStore) Session(name string) session.Storage {
	return &dirSession{FileStorage: session.FileStorage{Path: d.path(name, sessionFile)}}
}

// dirSession creates the directory of the account before storing.
type dirSession struct {
	session.FileStorage
}

func (s *dirSession) StoreSession(ctx context.Context, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return errors.Wrap(err, "mkdir")
	}
	return s.FileStorage.StoreSession(ctx, data)
}
