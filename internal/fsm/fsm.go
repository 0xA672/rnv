// Package fsm provides an explicit, inspectable state machine: named states, an
// event-keyed transition table, and an optional trace hook.
//
// The package exists because the application's interesting behaviour is stateful
// — a build-log classifier that opens and closes result blocks, a `wait`
// subscription that moves from "no run yet" to "terminal" — and a pile of
// booleans and switch arms hides that state: it cannot be inspected, traced or
// tested edge by edge. Here the states, the events and every legal edge are data,
// so a missing transition is a returned error rather than a silent fall-through,
// and a test can exhaustively walk the table.
//
// The machine is generic over comparable state and event types so a hot loop can
// use small integer enums (a map lookup on an int key, no allocation) while a
// user-facing machine can use readable strings. Formatting for human output is
// the caller's trace callback, not this package's concern.
//
// A Machine is not safe for concurrent use; each goroutine owns its own.
package fsm

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrUndefined is the error for an event that has no edge from the current
// state. Callers that treat "no transition" as a bug should check for it; a
// state machine that silently ignores an unexpected event hides exactly the
// state corruption the machine exists to make visible.
var ErrUndefined = errors.New("fsm: undefined transition")

// Edge is one legal transition: from From, firing Event lands in To.
type Edge[S, E comparable] struct {
	From  S
	Event E
	To    S
}

// edgeKey is the part of an Edge that selects a transition. The target is the
// value, not part of the key: two edges sharing (from, event) are a duplicate even
// when they disagree about where they go.
type edgeKey[S, E comparable] struct {
	from  S
	event E
}

// Machine is an explicit state machine over states S and events E.
type Machine[S, E comparable] struct {
	name    string
	initial S
	state   S
	table   map[edgeKey[S, E]]S
	edges   []Edge[S, E]
	trace   func(from S, event E, to S)
	steps   int
}

// New builds a machine in its initial state from an explicit transition table.
// The table is validated up front: an empty field, a duplicate (from, event) pair
// and a target state that appears nowhere as a source are all programming errors
// and are reported here rather than discovered as a runtime surprise.
//
// A target with no outgoing edges is a terminal state and is legal.
func New[S, E comparable](name string, initial S, edges []Edge[S, E]) (*Machine[S, E], error) {
	m := &Machine[S, E]{
		name:    name,
		initial: initial,
		state:   initial,
		table:   make(map[edgeKey[S, E]]S, len(edges)),
		edges:   make([]Edge[S, E], 0, len(edges)),
	}
	for _, e := range edges {
		if anyZero(e.From) || anyZero(e.Event) || anyZero(e.To) {
			return nil, fmt.Errorf("fsm %s: edge %v has an empty field", name, e)
		}
		key := edgeKey[S, E]{from: e.From, event: e.Event}
		if _, dup := m.table[key]; dup {
			return nil, fmt.Errorf("fsm %s: duplicate edge %v", name, e)
		}
		m.table[key] = e.To
		m.edges = append(m.edges, e)
	}
	return m, nil
}

// anyZero reports whether v is the zero value of its type, so New can reject an
// edge built with a missing state or event instead of creating an unreachable
// corner of the machine.
func anyZero[T comparable](v T) bool {
	var zero T
	return v == zero
}

// Name returns the machine's name (used in error and trace messages).
func (m *Machine[S, E]) Name() string { return m.name }

// State returns the current state.
func (m *Machine[S, E]) State() S { return m.state }

// Initial returns the state the machine started in.
func (m *Machine[S, E]) Initial() S { return m.initial }

// Can reports whether event has an edge from the current state.
func (m *Machine[S, E]) Can(event E) bool {
	_, ok := m.table[edgeKey[S, E]{from: m.state, event: event}]
	return ok
}

// Fire applies event, moving to its target state and returning it. An event with
// no edge from the current state is an error and leaves the state unchanged.
func (m *Machine[S, E]) Fire(event E) (S, error) {
	from := m.state
	to, ok := m.table[edgeKey[S, E]{from: from, event: event}]
	if !ok {
		return from, fmt.Errorf("%w: %s in state %v, event %v", ErrUndefined, m.name, from, event)
	}
	m.state = to
	m.steps++
	if m.trace != nil {
		m.trace(from, event, to)
	}
	return to, nil
}

// Steps returns how many transitions have fired successfully.
func (m *Machine[S, E]) Steps() int { return m.steps }

// SetTrace installs a callback invoked after every successful transition. Passing
// nil removes it.
func (m *Machine[S, E]) SetTrace(fn func(from S, event E, to S)) { m.trace = fn }

// Edges returns a copy of the transition table in declaration order, so docs and
// tests can enumerate every legal move.
func (m *Machine[S, E]) Edges() []Edge[S, E] {
	out := make([]Edge[S, E], len(m.edges))
	copy(out, m.edges)
	return out
}

// States returns every distinct state in the table, ordered by fmt's string form
// so the result is deterministic without requiring S to be ordered.
func (m *Machine[S, E]) States() []string {
	seen := make(map[string]bool)
	for _, e := range m.edges {
		seen[fmt.Sprint(e.From)] = true
		seen[fmt.Sprint(e.To)] = true
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Events returns every distinct event in the table, ordered deterministically.
func (m *Machine[S, E]) Events() []string {
	seen := make(map[string]bool)
	for _, e := range m.edges {
		seen[fmt.Sprint(e.Event)] = true
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Terminal reports whether state has no outgoing edge, which is what makes it
// absorbing in practice: any further Fire returns ErrUndefined.
func (m *Machine[S, E]) Terminal(state S) bool {
	for _, e := range m.edges {
		if e.From == state {
			return false
		}
	}
	return true
}

// Validate walks the entire transition table from the initial state and reports
// states that cannot be reached, which is the machine equivalent of dead code:
// an edge nobody can fire is a documented transition that does not exist.
func (m *Machine[S, E]) Validate() error {
	reachable := map[S]bool{m.initial: true}
	changed := true
	for changed {
		changed = false
		for _, e := range m.edges {
			if reachable[e.From] && !reachable[e.To] {
				reachable[e.To] = true
				changed = true
			}
		}
	}
	var unreachable []string
	// Collect every state that appears in the table and report the ones the walk
	// never visited.
	all := make(map[S]bool)
	for _, e := range m.edges {
		all[e.From] = true
		all[e.To] = true
	}
	for s := range all {
		if !reachable[s] {
			unreachable = append(unreachable, fmt.Sprint(s))
		}
	}
	if len(unreachable) > 0 {
		sort.Strings(unreachable)
		return fmt.Errorf("fsm %s: unreachable state(s): %s", m.name, strings.Join(unreachable, ", "))
	}
	return nil
}
