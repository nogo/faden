package faden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nogo/faden/internal/attach"
)

const (
	maxAttempts    = 3
	continuePrompt = "Continue where you left off."
)

// Runner runs turns, one at a time per session, and continues the turns a
// crash cut off. It runs only the sessions it has claimed in the store, so
// several runners on one store serve different sessions at once.
type Runner struct {
	budget   int
	prepare  func(context.Context, Turn) (Setup, error)
	poll     time.Duration
	store    Store
	backends map[string]Backend
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	watchWG  sync.WaitGroup
	pollWG   sync.WaitGroup        // the loop that adopts sessions
	watchers map[*watcher]struct{} // guarded by mu

	steerMu sync.Mutex // orders steering appends, cancellation and completion

	// mu guards active, turns, changed, draining, fatal and watchers. It is
	// held only for work in memory, with one exception: update reads and
	// writes a turn under mu, so two status changes cannot both win. An
	// event append never holds it.
	mu       sync.Mutex
	turns    map[string]context.CancelFunc
	active   map[string]bool // sessions with a worker
	changed  chan struct{}   // closed and replaced when a turn reaches a final status
	fatal    error           // first store error a worker met
	draining bool            // Drain was called: no turn starts
}

// history is what a turn needs from its session's earlier events. One pass
// gathers it while holding one event at a time: the other turns are kept as
// their last sequence numbers, and this turn's own events as a range.
type history struct {
	last      map[string]int64 // request id of another turn -> seq of its last event
	lastOther string           // request id of the newest event of another turn
	marker    *Event           // this turn's handover event, if a retry finds one
	firstOwn  int64            // seq of this turn's first other event, or 0
	lastSeq   int64            // seq of the session's last event
	hasInput  bool             // this turn's user message is stored
}

// A store can identify the last turn that emitted an event without a scan.
type lastEventReader interface {
	LastEventRequestID(context.Context, string) (string, error)
}

// Only a restart or a backend switch needs the full history on disk.
func (r *Runner) readHistory(t Turn) (history, error) {
	if s, ok := r.store.(lastEventReader); ok && t.Attempts == 1 {
		id, err := s.LastEventRequestID(r.ctx, t.Session)
		if err != nil || id == "" {
			return history{}, err
		}
		if id != t.RequestID {
			previous, err := r.backendOf(id)
			if err != nil || previous == t.Backend {
				return history{}, err
			}
		}
	}
	h := history{last: map[string]int64{}}
	for e, err := range r.store.Events(r.ctx, t.Session, 0) {
		if err != nil {
			return h, err
		}
		h.lastSeq = e.Seq
		switch {
		case e.RequestID != t.RequestID:
			h.last[e.RequestID] = e.Seq
			h.lastOther = e.RequestID
		case e.Kind == Handover:
			h.marker = &e
		default:
			h.hasInput = h.hasInput || e.Kind == UserMessage
			if h.firstOwn == 0 {
				h.firstOwn = e.Seq
			}
		}
	}
	return h, nil
}

// catchUp derives the boundary from executed turns, not the queued session
// backend. Only a handover reads the session again, from its boundary on.
func (r *Runner) catchUp(a *Attempt, h history) error {
	t := a.turn
	var boundary HandoverBoundary
	if h.marker != nil {
		var err error
		if boundary, err = HandoverOf(*h.marker); err != nil {
			return err
		}
	} else {
		if h.lastOther == "" {
			return nil
		}
		previous, err := r.backendOf(h.lastOther)
		if err != nil || previous == t.Backend {
			return err
		}
		boundary = HandoverBoundary{From: previous, To: t.Backend, Budget: r.budget}
		for id, seq := range h.last {
			if seq <= boundary.After {
				continue
			}
			name, err := r.backendOf(id)
			if err != nil {
				return err
			}
			if name == t.Backend {
				boundary.After = seq
			}
		}
		if err := a.Emit(r.ctx, boundary.event()); err != nil {
			return err
		}
	}
	a.budget = boundary.Budget
	a.catchUp.others, a.catchUp.after = true, boundary.After
	return nil
}

// backendOf names the backend that ran the turn with this request id.
func (r *Runner) backendOf(requestID string) (string, error) {
	turn, err := r.store.Turn(r.ctx, requestID)
	return turn.Backend, err
}

// HandoverBoundary is what a handover event records: the backend that
// held the session, the one that takes it, the last event the taking
// backend had seen, and the host's byte budget for the catch-up. A retry of
// the turn reads it back, so it sees the same range and budget.
type HandoverBoundary struct {
	From   string `json:"from"`
	To     string `json:"to"`
	After  int64  `json:"after"`
	Budget int    `json:"budget"`
}

// HandoverOf returns the boundary a handover event records. It fails for an
// event of another kind. Read a handover only through it: the event's
// encoding belongs to this package.
func HandoverOf(e Event) (HandoverBoundary, error) {
	var b HandoverBoundary
	if e.Kind != Handover {
		return b, fmt.Errorf("faden: event %d is a %s, not a handover", e.Seq, e.Kind)
	}
	if err := json.Unmarshal(e.Input, &b); err != nil {
		return b, fmt.Errorf("faden: handover %d: %w", e.Seq, err)
	}
	return b, nil
}

// event encodes the boundary as a handover event. Text is for people only.
func (b HandoverBoundary) event() Event {
	data, _ := json.Marshal(b) // plain strings and numbers cannot fail
	return Event{Kind: Handover, Action: b.To, Text: b.From + " -> " + b.To, Input: data}
}

// Submission is what a host asks the runner to run.
type Submission struct {
	Session   string
	RequestID string
	Input     string
	// Context is stored with the turn and sent before Input on every attempt.
	Context string
	// Files are paths relative to the attempt's Setup.Dir, sent with every attempt.
	Files   []string
	Backend string
	Model   string
	// Effort is the backend's reasoning level, such as "high". faden does not
	// check it: the levels differ per backend. Empty means the default.
	Effort string
	// Steer asks to put Input into the session's running turn, if it can take
	// it, instead of queuing a turn. See Runner.Submit.
	Steer bool
}

// Setup is the host's preparation of one attempt. A backend applies what it
// can; a field it cannot apply is ignored. Setup is never stored, because Env
// may carry a credential.
type Setup struct {
	// Dir is the working directory of the attempt.
	Dir string
	// Args follow the backend's own arguments.
	Args []string
	// Env holds NAME=value entries added to the command's environment.
	Env []string
	// System is the system prompt, added to the agent's own.
	System string
}

// Options configures the runner.
type Options struct {
	// Budget is the byte budget of a handover. Zero uses 16,000 bytes.
	Budget int
	// Prepare, if set, runs before every attempt, a continuation included.
	// t.Attempts is 1 for a first attempt and above 1 for a continuation, so
	// a host can keep the workspace a killed attempt left. Its result reaches
	// the backend through Attempt.Setup. An error fails the turn.
	Prepare func(ctx context.Context, t Turn) (Setup, error)
	// Poll is how often the runner looks in the store for what other
	// processes did: a session whose owner is gone, and a turn that another
	// process runs (for Wait). Zero uses one second.
	Poll time.Duration
}

// Open starts a runner on store with the backends by name. Before it returns,
// the runner has claimed every session with an unfinished turn that has no
// live owner, and every running turn in those sessions has its attempt count
// raised in the store; each then continues in the background. A session owned
// by another process is left to it. The runner looks again every Options.Poll,
// so it also takes over a session whose owner died. The host owns the store
// and closes it after Close.
func Open(store Store, backends map[string]Backend, options ...Options) (*Runner, error) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		store:    store,
		backends: backends,
		ctx:      ctx,
		cancel:   cancel,
		active:   map[string]bool{},
		turns:    map[string]context.CancelFunc{},
		changed:  make(chan struct{}),
	}
	if len(options) > 0 {
		r.budget = options[0].Budget
		r.prepare = options[0].Prepare
		r.poll = options[0].Poll
	}
	if r.poll <= 0 {
		r.poll = time.Second
	}
	if err := r.adoptAll(); err != nil {
		r.Close()
		return nil, fmt.Errorf("faden: open: %w", err)
	}
	r.pollWG.Go(func() {
		tick := time.NewTicker(r.poll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				// A failed look is retried at the next tick; a store that stays
				// broken fails the calls that need it.
				r.adoptAll()
			}
		}
	})
	return r, nil
}

// adoptAll tries to claim every session that has an unfinished turn.
func (r *Runner) adoptAll() error {
	turns, err := r.store.Unfinished(r.ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, t := range turns {
		if seen[t.Session] {
			continue
		}
		seen[t.Session] = true
		if err := r.kick(t.Session); err != nil {
			return err
		}
	}
	return nil
}

// adopt claims session and prepares the running turns it finds there for a
// continuation: their owner is gone, so the attempt count rises, or the turn
// is given up after maxAttempts. It reports false when another process owns
// the session.
func (r *Runner) adopt(session string) (bool, error) {
	if err := r.store.Claim(r.ctx, session); err != nil {
		if errors.Is(err, ErrLocked) {
			return false, nil
		}
		return false, fmt.Errorf("claim session %s: %w", session, err)
	}
	turns, err := r.store.Unfinished(r.ctx)
	if err != nil {
		return true, err
	}
	for _, t := range turns {
		if t.Session != session || t.Status != Running {
			continue
		}
		// A given-up turn never continues, so nothing else would stop what its
		// last attempt left running. The claim keeps Attempts from changing;
		// only a Cancel can change the turn meanwhile, and it stops it too.
		var stopErr error
		if t.Attempts >= maxAttempts {
			if b, ok := r.backends[t.Backend]; ok {
				stopErr = b.Stop(r.ctx, t)
			}
		}
		_, err := r.update(r.ctx, t.RequestID, func(t *Turn) bool {
			if t.Status != Running {
				return false
			}
			if t.Attempts < maxAttempts {
				t.Attempts++
				return true
			}
			t.Status = Failed
			t.Error = fmt.Sprintf("faden: turn stopped after %d attempts; send a new turn", t.Attempts)
			if stopErr != nil {
				t.Error += fmt.Sprintf("; its leftover could not be stopped: %v", stopErr)
			}
			return true
		})
		if err != nil {
			return true, fmt.Errorf("turn %s: %w", t.RequestID, err)
		}
	}
	return true, nil
}

// Submit stores a pending turn and returns it. A known RequestID returns the
// existing turn and runs nothing. If another process owns the session, that
// process runs the turn.
//
// With s.Steer and a JoiningStore, the input joins a running turn when this runner
// runs it on a backend that takes input during a turn, with the same backend,
// model and effort, and s has no Context or Files. Submit then returns a turn with
// status Joined; its Progress.Joined names the turn that answers it. In every
// other case s is queued as usual.
func (r *Runner) Submit(ctx context.Context, s Submission) (Turn, error) {
	if s.Steer {
		if t, done, err := r.steer(ctx, s); done {
			return t, err
		}
	}
	t, err := r.store.SubmitTurn(ctx, Turn{
		RequestID: s.RequestID,
		Session:   s.Session,
		Input:     s.Input,
		Context:   s.Context,
		Files:     slices.Clone(s.Files),
		Backend:   s.Backend,
		Model:     s.Model,
		Effort:    s.Effort,
	})
	if err != nil {
		return Turn{}, fmt.Errorf("faden: submit %s: %w", s.RequestID, err)
	}
	if err := r.kick(t.Session); err != nil {
		return t, fmt.Errorf("faden: submit %s: turn stored: %w", s.RequestID, err)
	}
	return t, nil
}

// Cancel permanently ends one turn. Final turns are returned unchanged.
// The cancellation is stored before the backend is stopped.
func (r *Runner) Cancel(ctx context.Context, requestID string) (Turn, error) {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	var running bool
	var stop context.CancelFunc
	t, err := r.update(ctx, requestID, func(t *Turn) bool {
		if t.Status.Final() {
			return false
		}
		running, stop = t.Status == Running, r.turns[requestID]
		t.Status = Cancelled
		return true
	})
	if err != nil {
		return Turn{}, fmt.Errorf("faden: cancel %s: %w", requestID, err)
	}
	if stop != nil {
		stop()
	}
	if running {
		// Only a turn that started has work in the thread to cut off. A
		// pending turn leaves no event, so no reader of the thread meets a
		// request that ended without its user message.
		if err := r.append(ctx, Event{Session: t.Session, RequestID: requestID, Kind: TurnEnded, Text: "cancelled", Time: time.Now().UTC()}); err != nil {
			return t, fmt.Errorf("faden: cancel event %s: %w", requestID, err)
		}
		if b := r.backends[t.Backend]; b != nil {
			if err := b.Stop(ctx, t); err != nil {
				return t, fmt.Errorf("faden: stop cancelled turn %s: %w", requestID, err)
			}
		}
	}
	return t, nil
}

// Wait returns the turn once it reaches a final status.
func (r *Runner) Wait(ctx context.Context, requestID string) (Turn, error) {
	for {
		r.mu.Lock()
		changed, fatal := r.changed, r.fatal
		r.mu.Unlock()
		t, err := r.store.Turn(ctx, requestID)
		if err != nil {
			return Turn{}, fmt.Errorf("faden: wait %s: %w", requestID, err)
		}
		if t.Status.Final() {
			return t, nil
		}
		if fatal != nil {
			return Turn{}, fatal
		}
		// Another process may finish the turn, and only the store shows it.
		poll := time.NewTimer(r.poll)
		select {
		case <-changed:
		case <-poll.C:
		case <-ctx.Done():
			poll.Stop()
			return Turn{}, ctx.Err()
		case <-r.ctx.Done():
			poll.Stop()
			return Turn{}, errors.New("faden: wait: runner closed")
		}
		poll.Stop()
	}
}

// Close stops the running turns and waits for them. A stopped turn stays
// running, so the next Open continues it.
func (r *Runner) Close() error {
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
	r.pollWG.Wait()
	r.watchWG.Wait()
	return nil
}

// Drain starts no new turn and waits for the running turns to end. Turns
// submitted meanwhile stay pending. When ctx is done first, Drain closes the
// runner as Close does and returns the context's error; the turns still
// running continue on the next Open. The host sets the grace period with
// the deadline of ctx.
func (r *Runner) Drain(ctx context.Context) error {
	r.mu.Lock()
	r.draining = true
	r.mu.Unlock()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		r.Close()
		return fmt.Errorf("faden: drain: %w", ctx.Err())
	}
}

// kick starts the worker of a session unless it has one, the runner drains,
// or another process owns the session.
func (r *Runner) kick(session string) error {
	r.mu.Lock()
	if r.active[session] || r.draining || r.ctx.Err() != nil {
		r.mu.Unlock()
		return nil
	}
	r.active[session] = true
	r.wg.Add(1) // under mu, so Close cannot wait between the check and the worker
	r.mu.Unlock()
	owned, err := r.adopt(session)
	if err != nil || !owned {
		if owned {
			r.store.Release(context.WithoutCancel(r.ctx), session)
		}
		r.mu.Lock()
		delete(r.active, session)
		r.mu.Unlock()
		r.wg.Done()
		return err
	}
	go func() {
		defer r.wg.Done()
		r.work(session)
	}()
	return nil
}

// work runs the turns of one session while this runner owns it, then
// releases it so another process may take its next turn.
func (r *Runner) work(session string) {
	idle, err := r.serve(session)
	// The release comes before active is cleared, so a Submit that finds the
	// worker still active leaves its turn to the check below.
	r.store.Release(context.WithoutCancel(r.ctx), session)
	r.mu.Lock()
	delete(r.active, session)
	r.mu.Unlock()
	switch {
	case errors.Is(err, ErrLocked):
		// The claim was lost, so another process owns the session now.
	case err != nil:
		r.fail(err)
	case idle && r.ctx.Err() == nil:
		// A turn stored after the last look, by a process that found the
		// session owned, would wait for the next poll. Look once more.
		_, ok, err := r.next(session)
		if err == nil && ok {
			err = r.kick(session)
		}
		if err != nil {
			r.fail(err)
		}
	}
}

// serve runs the unfinished turns of a session, oldest first. It reports
// idle when none is left.
func (r *Runner) serve(session string) (idle bool, err error) {
	for {
		t, ok, err := r.next(session)
		if !ok || err != nil {
			return !ok && err == nil, err
		}
		// run decides again under mu whether t may start; this check ends
		// the loop once nothing more will.
		r.mu.Lock()
		stop := r.ctx.Err() != nil || (r.draining && t.Status != Running)
		r.mu.Unlock()
		if stop {
			return false, nil
		}
		if err := r.run(t); err != nil {
			return false, err
		}
	}
}

func (r *Runner) next(session string) (Turn, bool, error) {
	turns, err := r.store.Unfinished(r.ctx)
	if err != nil {
		return Turn{}, false, fmt.Errorf("faden: list turns: %w", err)
	}
	for _, t := range turns {
		if t.Session == session {
			return t, true, nil
		}
	}
	return Turn{}, false, nil
}

func (r *Runner) fail(err error) {
	if r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	if r.fatal == nil {
		r.fatal = err
	}
	r.broadcast()
	r.mu.Unlock()
}

// append stores e, then wakes the watchers of its session. It holds r.mu
// only to wake them, never around the store write.
func (r *Runner) append(ctx context.Context, e Event) error {
	if _, err := r.store.AppendEvent(ctx, e); err != nil {
		return err
	}
	r.mu.Lock()
	r.notify(e.Session)
	r.mu.Unlock()
	return nil
}

// broadcast wakes every Wait. The caller holds r.mu.
func (r *Runner) broadcast() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *Runner) finish(t Turn, status Status, msg string) error {
	r.steerMu.Lock()
	defer r.steerMu.Unlock()
	_, err := r.update(context.WithoutCancel(r.ctx), t.RequestID, func(stored *Turn) bool {
		if stored.Status == Cancelled {
			stored.Usage = t.Usage
			return true
		}
		t.Status, t.Error = status, msg
		*stored = t
		return true
	})
	if err != nil {
		return fmt.Errorf("faden: finish turn %s: %w", t.RequestID, err)
	}
	return nil
}

// update is the only way the runner changes a stored turn. It reads the turn
// and calls change under mu, then saves it if change reports true and wakes
// every Wait. change may use the fields mu guards. update returns the turn as
// stored afterwards; change must not call the store or block.
func (r *Runner) update(ctx context.Context, requestID string, change func(*Turn) bool) (Turn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, err := r.store.Turn(ctx, requestID)
	if err != nil || !change(&t) {
		return t, err
	}
	if err := r.store.SaveTurn(ctx, t); err != nil {
		return Turn{}, err
	}
	r.broadcast()
	return t, nil
}

// recordInput stores the turn's user message unless an earlier attempt did.
// The runner owns it, not the backend: the input is in the store from
// Submit on, so a crash before the first event cannot lose it, and a
// continuation prompt never enters the thread as something the user said.
// It comes after any handover event, so a backend rebuilding its history
// finds the handover before the request. It also marks which backend ran
// the turn, which catchUp needs even when the backend emits nothing.
func (r *Runner) recordInput(a *Attempt, h history) error {
	if h.hasInput {
		return nil
	}
	return a.Emit(r.ctx, Event{Kind: UserMessage, Text: attach.WithLines(a.turn.Input, a.turn.Files)})
}

// run runs one turn. A running turn already has its attempt raised by Open.
func (r *Runner) run(t Turn) error {
	id := t.RequestID
	var ctx context.Context
	var cancel context.CancelFunc
	var refused bool
	t, err := r.update(r.ctx, id, func(t *Turn) bool {
		// A drain admits no new turn; serve sees the drain and stops.
		if t.Status.Final() || r.draining && t.Status == Pending {
			refused = true
			return false
		}
		// Registered before the turn starts, so a Cancel that sees it running
		// can stop it.
		ctx, cancel = context.WithCancel(r.ctx)
		r.turns[id] = cancel
		if t.Status != Pending {
			return false
		}
		t.Status, t.Attempts = Running, 1
		return true
	})
	if cancel != nil {
		defer func() { cancel(); r.mu.Lock(); delete(r.turns, id); r.mu.Unlock() }()
	}
	if err != nil {
		return fmt.Errorf("faden: start turn %s: %w", id, err)
	}
	if refused {
		return nil
	}
	backend, ok := r.backends[t.Backend]
	if !ok {
		return r.finish(t, Failed, fmt.Sprintf("faden: no backend %q", t.Backend))
	}
	session, err := r.store.Session(r.ctx, t.Session)
	if err != nil {
		return fmt.Errorf("faden: turn %s: %w", t.RequestID, err)
	}
	send := t
	if t.Attempts > 1 {
		if err := backend.Stop(r.ctx, t); err != nil {
			return r.finish(t, Failed, fmt.Sprintf("faden: stop turn %s: %v", t.RequestID, err))
		}
	}
	a := &Attempt{runner: r, store: r.store, turn: t, cursor: session.Cursors[t.Backend], usage: append([]ModelUsage(nil), t.Usage...)}
	if r.prepare != nil {
		setup, err := r.prepare(ctx, t)
		if err != nil {
			if r.ctx.Err() != nil {
				return nil // closed: the turn stays running for the next Open
			}
			return r.finish(t, Failed, fmt.Sprintf("faden: prepare turn %s: %v", t.RequestID, err))
		}
		a.setup = setup
	}
	// One pass serves catch-up, continuation and the input check. catchUp can
	// emit only this turn's handover marker, which neither later step reads.
	h, err := r.readHistory(t)
	if err != nil {
		return fmt.Errorf("faden: turn %s: %w", t.RequestID, err)
	}
	// The catch-up ends here: the input and what this attempt stores are
	// not news to the backend.
	a.catchUp.upto = h.lastSeq
	if err := r.catchUp(a, h); err != nil {
		return fmt.Errorf("faden: handover turn %s: %w", t.RequestID, err)
	}
	if t.Attempts > 1 {
		// A handover alone does not mean the backend started.
		switch {
		case backend.ContinuesWithoutPrompt():
			send.Input = ""
		case h.firstOwn != 0:
			send.Input = continuePrompt
			r.addOwnEvents(a, h)
		}
	}
	if err := r.recordInput(a, h); err != nil {
		return fmt.Errorf("faden: record input of turn %s: %w", t.RequestID, err)
	}
	var runErr error
	if ctx.Err() == nil {
		runErr = backend.Run(ctx, send, a)
	}
	t.Usage = a.usage
	if r.ctx.Err() != nil {
		// Keep reported usage for the next attempt, while leaving the turn running.
		return r.finish(t, Running, "")
	}
	if runErr != nil {
		var quota *QuotaError
		var unavailable *UnavailableError
		var rejected *RejectedError
		switch {
		case errors.As(runErr, &quota):
			t.Failure, t.RetryAt, t.LimitType = FailureQuota, quota.ResetsAt, quota.LimitType
		case errors.As(runErr, &unavailable):
			t.Failure = FailureUnavailable
		case errors.As(runErr, &rejected):
			t.Failure = FailureRejected
		}
		return r.finish(t, Failed, runErr.Error())
	}
	return r.finish(t, Done, "")
}

// addOwnEvents adds what earlier attempts of the turn stored to its
// catch-up, so a backend that only sees a continuation prompt still learns
// what the turn already did. A CLI's own session keeps little of a killed
// turn.
func (r *Runner) addOwnEvents(a *Attempt, h history) {
	if h.firstOwn == 0 {
		return
	}
	if a.budget == 0 {
		a.budget = r.budget
	}
	if !a.catchUp.others {
		a.catchUp.after = h.firstOwn - 1
	}
	a.catchUp.own = true
}
