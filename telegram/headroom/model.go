package headroom

import (
	"sort"
	"sync"
	"time"
)

// Ceiling is how many requests of a class fit in a window, as far as the
// server showed: the count at which it answered with FLOOD_WAIT, raised when
// more went through later without one, or a known limit.
type Ceiling struct {
	Class  string        `json:"class"`
	Window time.Duration `json:"window"`
	Count  int           `json:"count"`
	// Known is a limit set with Model.Set, not learned yet.
	Known bool `json:"known,omitempty"`
	// FloodWaits is how many flood waits taught this ceiling; Wait is the
	// last one and At when it came.
	FloodWaits int           `json:"flood_waits,omitempty"`
	Wait       time.Duration `json:"wait,omitempty"`
	At         time.Time     `json:"at,omitempty"`
}

type ceilingKey struct {
	class  string
	window time.Duration
}

// Model holds the ceilings of request classes. Share one between the
// clients of a fleet, whose accounts have the same limits: what one account
// learns, the others know. Safe for concurrent use.
type Model struct {
	mux      sync.RWMutex
	ceilings map[ceilingKey]Ceiling
}

// NewModel creates an empty Model.
func NewModel() *Model {
	return &Model{ceilings: map[ceilingKey]Ceiling{}}
}

// Set sets a known limit: at most count requests of class in window, e.g.
// from Telegram's documentation. The Model still learns over it.
func (m *Model) Set(class string, window time.Duration, count int) {
	m.mux.Lock()
	defer m.mux.Unlock()
	m.ceilings[ceilingKey{class, window}] = Ceiling{Class: class, Window: window, Count: count, Known: true}
}

// Load adds ceilings, e.g. saved by an earlier run from Ceilings.
func (m *Model) Load(list []Ceiling) {
	m.mux.Lock()
	defer m.mux.Unlock()
	for _, c := range list {
		if c.Count > 0 && c.Window > 0 {
			m.ceilings[ceilingKey{c.Class, c.Window}] = c
		}
	}
}

// Ceilings returns all ceilings, by class and window.
func (m *Model) Ceilings() []Ceiling {
	m.mux.RLock()
	out := make([]Ceiling, 0, len(m.ceilings))
	for _, c := range m.ceilings {
		out = append(out, c)
	}
	m.mux.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Class != out[j].Class {
			return out[i].Class < out[j].Class
		}
		return out[i].Window < out[j].Window
	})
	return out
}

func (m *Model) ceiling(class string, window time.Duration) (Ceiling, bool) {
	m.mux.RLock()
	defer m.mux.RUnlock()
	c, ok := m.ceilings[ceilingKey{class, window}]
	return c, ok
}

// flood learns that count requests of class in window got a flood wait:
// count-1 is what fit.
func (m *Model) flood(class string, window time.Duration, count int, wait time.Duration, now time.Time) {
	fit := max(count-1, 1)
	m.mux.Lock()
	defer m.mux.Unlock()
	k := ceilingKey{class, window}
	c, ok := m.ceilings[k]
	if !ok {
		c = Ceiling{Class: class, Window: window}
	}
	c.Count, c.Known = fit, false
	c.FloodWaits++
	c.Wait, c.At = wait, now
	m.ceilings[k] = c
}

// passed learns that count requests of class in window went through: a
// ceiling under it is too low.
func (m *Model) passed(class string, window time.Duration, count int) {
	m.mux.RLock()
	c, ok := m.ceilings[ceilingKey{class, window}]
	m.mux.RUnlock()
	if !ok || count <= c.Count {
		return
	}
	m.mux.Lock()
	defer m.mux.Unlock()
	k := ceilingKey{class, window}
	if c, ok := m.ceilings[k]; ok && count > c.Count {
		c.Count = count
		m.ceilings[k] = c
	}
}
