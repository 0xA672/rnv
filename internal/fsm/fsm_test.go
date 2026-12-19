package fsm

import (
	"errors"
	"strings"
	"testing"
)

type state int

const (
	stateA state = iota + 1
	stateB
	stateC
)

type event int

const (
	eventGo event = iota + 1
	eventStop
	eventRetry
)

func TestFireFollowsTheTable(t *testing.T) {
	m, err := New[state, event]("test", stateA, []Edge[state, event]{
		{From: stateA, Event: eventGo, To: stateB},
		{From: stateB, Event: eventStop, To: stateC},
		{From: stateB, Event: eventRetry, To: stateB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.State() != stateA || m.Initial() != stateA {
		t.Fatalf("initial state = %v, want %v", m.State(), stateA)
	}
	if !m.Can(eventGo) || m.Can(eventStop) {
		t.Fatalf("Can reported wrong edges in the initial state")
	}
	if got, err := m.Fire(eventGo); err != nil || got != stateB {
		t.Fatalf("Fire(eventGo) = %v, %v; want %v, nil", got, err, stateB)
	}
	// A self-transition is legal and still counts as a step.
	if got, err := m.Fire(eventRetry); err != nil || got != stateB {
		t.Fatalf("Fire(eventRetry) = %v, %v; want %v, nil", got, err, stateB)
	}
	if got, err := m.Fire(eventStop); err != nil || got != stateC {
		t.Fatalf("Fire(eventStop) = %v, %v; want %v, nil", got, err, stateC)
	}
	if !m.Terminal(stateC) {
		t.Errorf("stateC reported as non-terminal")
	}
	if m.Terminal(stateB) {
		t.Errorf("stateB reported as terminal")
	}
	if m.Steps() != 3 {
		t.Errorf("Steps() = %d, want 3", m.Steps())
	}
}

// TestUndefinedTransitionIsAnErrorAndLeavesStateAlone is the property that makes
// the machine safer than a switch: an unexpected event is reported, not ignored.
func TestUndefinedTransitionIsAnErrorAndLeavesStateAlone(t *testing.T) {
	m, err := New[state, event]("test", stateA, []Edge[state, event]{
		{From: stateA, Event: eventGo, To: stateB},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Fire(eventStop)
	if !errors.Is(err, ErrUndefined) {
		t.Fatalf("Fire of an undefined event returned %v, want ErrUndefined", err)
	}
	if got != stateA || m.State() != stateA {
		t.Errorf("state changed on a failed transition: %v / %v", got, m.State())
	}
	if m.Steps() != 0 {
		t.Errorf("a failed transition was counted: %d", m.Steps())
	}
}

func TestTraceSeesEverySuccessfulTransition(t *testing.T) {
	m, err := New[string, string]("trace", "off", []Edge[string, string]{
		{From: "off", Event: "toggle", To: "on"},
		{From: "on", Event: "toggle", To: "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	m.SetTrace(func(from string, ev string, to string) {
		got = append(got, from+"--"+ev+"-->"+to)
	})
	m.Fire("toggle")
	m.Fire("nope")
	m.Fire("toggle")
	want := []string{"off--toggle-->on", "on--toggle-->off"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("trace = %v, want %v", got, want)
	}
	// Clearing the hook silences it.
	m.SetTrace(nil)
	m.Fire("toggle")
	if len(got) != 2 {
		t.Errorf("trace fired after being cleared: %v", got)
	}
}

func TestNewRejectsMalformedTables(t *testing.T) {
	if _, err := New[string, string]("dup", "a", []Edge[string, string]{
		{From: "a", Event: "e", To: "b"},
		{From: "a", Event: "e", To: "c"},
	}); err == nil {
		t.Error("duplicate (from, event) edge accepted")
	}
	if _, err := New[string, string]("zero", "a", []Edge[string, string]{
		{From: "a", Event: "e", To: ""},
	}); err == nil {
		t.Error("edge with an empty target accepted")
	}
	if _, err := New[string, string]("empty", "a", nil); err != nil {
		// An empty table is degenerate but well-formed: every event is undefined.
		t.Errorf("empty table rejected: %v", err)
	}
}

func TestValidateFindsUnreachableStates(t *testing.T) {
	m, err := New[string, string]("reach", "a", []Edge[string, string]{
		{From: "a", Event: "e", To: "b"},
		{From: "b", Event: "e", To: "c"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Errorf("reachable machine failed validation: %v", err)
	}
	// "orphan" is only ever a source of an edge that cannot be reached from "a".
	bad, err := New[string, string]("unreach", "a", []Edge[string, string]{
		{From: "a", Event: "e", To: "b"},
		{From: "orphan", Event: "e", To: "b"},
		{From: "orphan", Event: "f", To: "dead"},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = bad.Validate()
	if err == nil || !strings.Contains(err.Error(), "orphan") {
		t.Errorf("Validate() = %v, want an unreachable-state report naming orphan", err)
	}
}

// TestEdgesAndStatesAreCopies guards the documentation/test surface: mutating
// what the machine returns must not change the machine.
func TestEdgesAndStatesAreCopies(t *testing.T) {
	m, err := New[string, string]("copy", "a", []Edge[string, string]{
		{From: "a", Event: "e", To: "b"},
		{From: "b", Event: "f", To: "a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	edges := m.Edges()
	edges[0].To = "mutated"
	if m.Edges()[0].To != "b" {
		t.Error("Edges() returned an alias into the table")
	}
	states := m.States()
	if strings.Join(states, ",") != "a,b" {
		t.Errorf("States() = %v, want [a b] sorted", states)
	}
	events := m.Events()
	if strings.Join(events, ",") != "e,f" {
		t.Errorf("Events() = %v, want [e f] sorted", events)
	}
}
