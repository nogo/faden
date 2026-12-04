package faden

import (
	"context"
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
)

// adoptStore lists one unfinished turn per session once, then nothing. Its
// claims fail for the sessions in locked. Every other Store method is unused.
type adoptStore struct {
	Store
	mu     sync.Mutex
	turns  []Turn
	locked map[string]bool
}

func (s *adoptStore) Unfinished(context.Context) ([]Turn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	turns := s.turns
	s.turns = nil
	return turns, nil
}

func (s *adoptStore) Claim(_ context.Context, session string) error {
	if s.locked[session] {
		return ErrLocked
	}
	return nil
}

func (s *adoptStore) Release(context.Context, string) error { return nil }

func TestRunnerForgetsSessionsItNoLongerServes(t *testing.T) {
	store := &adoptStore{locked: map[string]bool{}}
	for i := range 100 {
		session := fmt.Sprint("s", i)
		store.turns = append(store.turns, Turn{RequestID: fmt.Sprint("r", i), Session: session, Progress: Progress{Status: Pending}})
		if i%2 == 0 {
			store.locked[session] = true
		}
	}
	r, err := Open(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if n := len(r.active); n != 0 {
		t.Fatalf("runner still tracks %d sessions after their workers ended", n)
	}
}

// drainRaceStore holds turns in memory. Its first Turn call marks r as
// draining: update calls Turn under r.mu, just before it admits the turn, so
// this is a Drain that arrives after serve found the turn and before run
// starts it.
type drainRaceStore struct {
	Store
	mu    sync.Mutex
	turns map[string]Turn
	r     *Runner
	armed bool
}

func (s *drainRaceStore) Unfinished(context.Context) ([]Turn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Turn
	for _, t := range s.turns {
		if !t.Status.Final() {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *drainRaceStore) Turn(_ context.Context, id string) (Turn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.armed {
		s.armed = false
		s.r.draining = true // the caller, update, holds r.mu
	}
	t, ok := s.turns[id]
	if !ok {
		return t, ErrNotFound
	}
	return t, nil
}

func (s *drainRaceStore) SaveTurn(_ context.Context, t Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns[t.RequestID] = t
	return nil
}

func (s *drainRaceStore) Claim(context.Context, string) error   { return nil }
func (s *drainRaceStore) Release(context.Context, string) error { return nil }
func (s *drainRaceStore) Session(_ context.Context, id string) (Session, error) {
	return Session{ID: id}, nil
}
func (s *drainRaceStore) Events(context.Context, string, int64) iter.Seq2[Event, error] {
	return func(func(Event, error) bool) {}
}
func (s *drainRaceStore) AppendEvent(_ context.Context, e Event) (Event, error) { return e, nil }

type countingBackend struct{ runs atomic.Int32 }

func (*countingBackend) ContinuesWithoutPrompt() bool     { return false }
func (*countingBackend) Stop(context.Context, Turn) error { return nil }
func (b *countingBackend) Run(context.Context, Turn, *Attempt) error {
	b.runs.Add(1)
	return nil
}

func TestDrainBetweenFindingAndStartingATurnKeepsItPending(t *testing.T) {
	store := &drainRaceStore{turns: map[string]Turn{}}
	b := &countingBackend{}
	r, err := Open(store, map[string]Backend{"fake": b})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	store.r = r
	store.mu.Lock()
	store.turns["late"] = Turn{RequestID: "late", Session: "s", Backend: "fake", Progress: Progress{Status: Pending}}
	store.armed = true
	store.mu.Unlock()
	if err := r.kick("s"); err != nil {
		t.Fatal(err)
	}
	r.wg.Wait() // the worker ends: the drain stopped its loop
	if store.armed {
		t.Fatal("the turn was never read for admission")
	}
	if n := b.runs.Load(); n != 0 {
		t.Fatalf("backend ran %d times during the drain", n)
	}
	if got := store.turns["late"]; got.Status != Pending {
		t.Fatalf("turn status = %s, want pending", got.Status)
	}
}
