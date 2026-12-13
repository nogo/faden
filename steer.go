package faden

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotRunning is what a steering backend returns when the running turn
// takes no more input. The runner then queues the submission as a turn.
var ErrNotRunning = errors.New("faden: turn takes no more input")

// errAlreadySubmitted stops delivery when a retry won the race to join.
var errAlreadySubmitted = errors.New("faden: request already submitted")

// JoiningStore is an optional store capability for steering. Stores without
// it queue the submission as a separate turn.
type JoiningStore interface {
	// JoinTurn atomically stores a final Joined turn and a UserMessage on
	// running, respecting the session claim. Return ErrNotRunning if running
	// has ended. A known request ID returns the existing turn and false
	// without writing anything. Only a new join returns true.
	JoinTurn(ctx context.Context, running, requestID, input string) (Turn, bool, error)
}

// steeringBackend is a backend that takes input into a running turn.
type steeringBackend interface {
	// Steer delivers text to the running turn t. It calls store first and
	// writes only after store succeeds, so a stored message always reaches
	// the agent while the process lives. If t takes no more input, it returns
	// ErrNotRunning without calling store.
	Steer(ctx context.Context, t Turn, text string, store func() error) error
}

// steer joins s to the running turn of its session. It reports false, having
// stored nothing, when s must be queued as a turn of its own.
func (r *Runner) steer(ctx context.Context, s Submission) (Turn, bool, error) {
	if s.Context != "" || len(s.Files) > 0 {
		return Turn{}, false, nil // a steered message is text only
	}
	if t, err := r.store.Turn(ctx, s.RequestID); err == nil {
		return t, true, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Turn{}, true, fmt.Errorf("faden: submit %s: %w", s.RequestID, err)
	}
	running, ok, err := r.runningTurn(ctx, s.Session)
	if err != nil {
		return Turn{}, true, fmt.Errorf("faden: submit %s: %w", s.RequestID, err)
	}
	if !ok || running.Backend != s.Backend || running.Model != s.Model || running.Effort != s.Effort {
		return Turn{}, false, nil
	}
	store, ok := r.store.(JoiningStore)
	if !ok {
		return Turn{}, false, nil
	}
	b, ok := r.backends[running.Backend].(steeringBackend)
	if !ok {
		return Turn{}, false, nil
	}
	var joined Turn
	err = b.Steer(ctx, running, s.Input, func() error {
		var err error
		joined, err = r.join(ctx, store, s, running.RequestID)
		return err
	})
	switch {
	case err == nil || errors.Is(err, errAlreadySubmitted):
		return joined, true, nil
	case joined.RequestID == "" && errors.Is(err, ErrNotRunning):
		return Turn{}, false, nil
	case joined.RequestID != "":
		return joined, true, fmt.Errorf("faden: submit %s: joined %s, but not delivered: %w", s.RequestID, running.RequestID, err)
	default:
		return Turn{}, true, fmt.Errorf("faden: submit %s: %w", s.RequestID, err)
	}
}

// runningTurn returns the session's running turn if this runner runs it.
func (r *Runner) runningTurn(ctx context.Context, session string) (Turn, bool, error) {
	turns, err := r.store.Unfinished(ctx)
	if err != nil {
		return Turn{}, false, err
	}
	for _, t := range turns {
		if t.Session != session || t.Status != Running {
			continue
		}
		r.mu.Lock()
		local := r.turns[t.RequestID] != nil && r.ctx.Err() == nil
		r.mu.Unlock()
		return t, local, nil
	}
	return Turn{}, false, nil
}

// steerMu orders a join with cancellation and completion.
func (r *Runner) join(ctx context.Context, store JoiningStore, s Submission, running string) (Turn, error) {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	t, created, err := store.JoinTurn(ctx, running, s.RequestID, s.Input)
	if err != nil {
		return Turn{}, err
	}
	if !created {
		return t, errAlreadySubmitted
	}
	r.mu.Lock()
	r.notify(t.Session)
	r.broadcast()
	r.mu.Unlock()
	return t, nil
}
