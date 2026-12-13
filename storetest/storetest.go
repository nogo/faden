// Package storetest is the conformance suite every faden.Store passes. Call
// Run from the store's own test.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nogo/faden"
)

// Storage is one empty place a store keeps its data.
type Storage struct {
	// Open opens a store on the storage. The test closes it before opening again.
	Open func() faden.Store
	// Tear leaves a half-written record at the end of the storage, as a
	// crash in the middle of a write does. Nil if the store cannot tear.
	Tear func()
	// InterruptCreate leaves an empty or torn first record for session.
	// Nil if session creation is atomic.
	InterruptCreate func(session string, torn bool)
	// Shared is true when two stores opened on the storage may be open at the
	// same time, as two processes would hold them. It enables the claim tests.
	Shared bool
	// Lapse opens a store whose claims run out soon and are not renewed, as
	// the claims of a process that hangs do. Nil if a claim ends only when its
	// owner dies, which Close stands in for.
	Lapse func() faden.Store
}

// Run runs the suite. newStorage returns a fresh Storage for each test.
func Run(t *testing.T, newStorage func(t *testing.T) Storage) {
	ctx := context.Background()
	claims(t, newStorage)
	t.Run("JoinedTurnAndMessageSurviveRetry", func(t *testing.T) { testJoin(t, newStorage(t)) })
	t.Run("CancelledSurvivesReopen", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		turn, err := s.SubmitTurn(ctx, faden.Turn{RequestID: "cancel", Session: "s", Backend: "a"})
		if err != nil {
			t.Fatal(err)
		}
		turn.Status = faden.Cancelled
		if err := s.SaveTurn(ctx, turn); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = st.Open()
		defer s.Close()
		got, err := s.Turn(ctx, "cancel")
		if err != nil || got.Status != faden.Cancelled || !got.Status.Final() {
			t.Fatalf("turn = %+v, %v", got, err)
		}
		left, err := s.Unfinished(ctx)
		if err != nil || len(left) != 0 {
			t.Fatalf("unfinished = %+v, %v", left, err)
		}
	})
	t.Run("JoinedSurvivesReopen", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		turn, err := s.SubmitTurn(ctx, faden.Turn{RequestID: "steered", Session: "s", Backend: "a"})
		if err != nil {
			t.Fatal(err)
		}
		turn.Status, turn.Joined = faden.Joined, "running"
		if err := s.SaveTurn(ctx, turn); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = st.Open()
		defer s.Close()
		got, err := s.Turn(ctx, "steered")
		if err != nil || got.Status != faden.Joined || got.Joined != "running" || !got.Status.Final() {
			t.Fatalf("turn = %+v, %v", got, err)
		}
		left, err := s.Unfinished(ctx)
		if err != nil || len(left) != 0 {
			t.Fatalf("unfinished = %+v, %v", left, err)
		}
	})
	turn := func(id, session string) faden.Turn {
		return faden.Turn{RequestID: id, Session: session, Input: "in " + id, Backend: "a", Model: "m"}
	}

	t.Run("SubmitStoresPendingTurn", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		got, err := s.SubmitTurn(ctx, turn("r1", "s1"))
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != faden.Pending || got.Attempts != 0 || got.Created.IsZero() {
			t.Fatalf("submitted turn = %+v", got)
		}
		sess, err := s.Session(ctx, "s1")
		if err != nil || sess.ID != "s1" {
			t.Fatalf("session = %+v, %v", sess, err)
		}
	})

	t.Run("SubmitStartsEveryTurnAtPendingProgress", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		in := turn("r1", "s1")
		in.Progress = faden.Progress{Status: faden.Done, Attempts: 5, Error: "old", Failure: faden.FailureQuota,
			RetryAt: time.Unix(1800000000, 0).UTC(), LimitType: "five_hour", Usage: []faden.ModelUsage{{Model: "invented", InputTokens: 1}}}
		if _, err := s.SubmitTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		got, err := s.Turn(ctx, "r1")
		if err != nil || !reflect.DeepEqual(got.Progress, faden.Progress{Status: faden.Pending}) {
			t.Fatalf("submitted progress = %+v, %v", got.Progress, err)
		}
	})

	t.Run("RequestIDReuseReturnsExistingTurn", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		first, _ := s.SubmitTurn(ctx, turn("r1", "s1"))
		again := turn("r1", "s2")
		again.Input = "other"
		got, err := s.SubmitTurn(ctx, again)
		if err != nil {
			t.Fatal(err)
		}
		if got.Session != "s1" || got.Input != first.Input {
			t.Fatalf("reused request id returned %+v, want %+v", got, first)
		}
		if _, err := s.Session(ctx, "s2"); !errors.Is(err, faden.ErrNotFound) {
			t.Fatalf("session s2 err = %v, want ErrNotFound", err)
		}
		unfinished, _ := s.Unfinished(ctx)
		if len(unfinished) != 1 {
			t.Fatalf("unfinished = %d turns, want 1", len(unfinished))
		}
	})

	t.Run("RequestIDIsUniquePerStoreNotPerSession", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		got, _ := s.SubmitTurn(ctx, turn("r1", "s2"))
		if got.Session != "s1" {
			t.Fatalf("session = %q, want s1", got.Session)
		}
	})

	t.Run("LastEventRequestIDFollowsEventsNotSubmissions", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		reader, ok := s.(interface {
			LastEventRequestID(context.Context, string) (string, error)
		})
		if !ok {
			t.Skip("store scans history")
		}
		check := func(want string) {
			t.Helper()
			if got, err := reader.LastEventRequestID(ctx, "s1"); err != nil || got != want {
				t.Fatalf("last event request = %q, %v, want %q", got, err, want)
			}
		}
		for _, id := range []string{"r1", "r2", "queued"} {
			if _, err := s.SubmitTurn(ctx, turn(id, "s1")); err != nil {
				t.Fatal(err)
			}
		}
		check("")
		for _, id := range []string{"r1", "r2"} {
			if _, err := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: id, Kind: faden.UserMessage}); err != nil {
				t.Fatal(err)
			}
			check(id)
		}
	})

	t.Run("EventsKeepOrderAndSequencePerSession", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		s.SubmitTurn(ctx, turn("r2", "s2"))
		for _, text := range []string{"one", "two", "three"} {
			if _, err := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.AssistantMessage, Text: text}); err != nil {
				t.Fatal(err)
			}
		}
		other, _ := s.AppendEvent(ctx, faden.Event{Session: "s2", RequestID: "r2", Kind: faden.UserMessage, Text: "x"})
		if other.Seq != 1 {
			t.Fatalf("first event of s2 has seq %d, want 1", other.Seq)
		}
		for after := int64(0); after < 4; after++ {
			e, err := s.NextEvent(ctx, "s1", after)
			if err != nil {
				t.Fatal(err)
			}
			if after < 3 && (e == nil || e.Seq != after+1) {
				t.Fatalf("next after %d: %+v", after, e)
			}
			if after == 3 && e != nil {
				t.Fatalf("unexpected next: %+v", e)
			}
		}
		got, err := faden.CollectEvents(s.Events(ctx, "s1", 0))
		if err != nil {
			t.Fatal(err)
		}
		for i, text := range []string{"one", "two", "three"} {
			if got[i].Text != text || got[i].Seq != int64(i+1) {
				t.Fatalf("event %d = %+v", i, got[i])
			}
		}
		rest, _ := faden.CollectEvents(s.Events(ctx, "s1", 2))
		if len(rest) != 1 || rest[0].Text != "three" {
			t.Fatalf("events after 2 = %+v", rest)
		}
	})

	t.Run("EventsYieldsManyInOrderAndAllowsStoreCallsInTheLoop", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		const n = 150 // more than one page of a store that reads in pages
		for i := range n {
			if _, err := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.AssistantMessage, Text: fmt.Sprint(i)}); err != nil {
				t.Fatal(err)
			}
		}
		var seen int64
		for e, err := range s.Events(ctx, "s1", 0) {
			if err != nil {
				t.Fatal(err)
			}
			if e.Seq != seen+1 || e.Text != fmt.Sprint(seen) {
				t.Fatalf("event %d = %+v", seen+1, e)
			}
			seen = e.Seq
			if _, err := s.Turn(ctx, "r1"); err != nil {
				t.Fatalf("store call inside the loop: %v", err)
			}
			if seen == 100 {
				break
			}
		}
		if seen != 100 {
			t.Fatalf("saw %d events, want 100", seen)
		}
		if _, err := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.TurnEnded}); err != nil {
			t.Fatalf("append after an early stop: %v", err)
		}
		for _, err := range s.Events(ctx, "nope", 0) {
			if !errors.Is(err, faden.ErrNotFound) {
				t.Fatalf("unknown session err = %v, want ErrNotFound", err)
			}
		}
	})

	t.Run("EventKeepsNativePayload", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		native := json.RawMessage(`{"type":"tool_use","id":"t1"}`)
		input := json.RawMessage(`{"cmd":"ls"}`)
		s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.ToolCall, Tool: "bash", Action: "run", Input: input, Output: "o", Failed: true, Native: native})
		got, _ := faden.CollectEvents(s.Events(ctx, "s1", 0))
		if len(got) != 1 || string(got[0].Native) != string(native) || string(got[0].Input) != string(input) ||
			got[0].Tool != "bash" || got[0].Action != "run" || got[0].Output != "o" || !got[0].Failed {
			t.Fatalf("event = %+v", got)
		}
	})

	t.Run("EventBuffersAreNotSharedWithCallers", func(t *testing.T) {
		for _, source := range []string{"input", "append result", "events", "next event"} {
			t.Run(source, func(t *testing.T) {
				s := newStorage(t).Open()
				defer s.Close()
				if _, err := s.SubmitTurn(ctx, turn("r1", "s1")); err != nil {
					t.Fatal(err)
				}
				in := faden.Event{Session: "s1", RequestID: "r1", Kind: faden.ToolCall,
					Input: json.RawMessage(`{"n":1}`), Native: json.RawMessage(`{"x":1}`)}
				appended, err := s.AppendEvent(ctx, in)
				if err != nil {
					t.Fatal(err)
				}
				changed := in
				switch source {
				case "append result":
					changed = appended
				case "events":
					events, err := faden.CollectEvents(s.Events(ctx, "s1", 0))
					if err != nil || len(events) != 1 {
						t.Fatalf("events = %+v, %v", events, err)
					}
					changed = events[0]
				case "next event":
					next, err := s.NextEvent(ctx, "s1", 0)
					if err != nil || next == nil {
						t.Fatalf("next event = %+v, %v", next, err)
					}
					changed = *next
				}
				copy(changed.Input, `{"n":9}`)
				copy(changed.Native, `{"x":9}`)
				check := func(e faden.Event) {
					t.Helper()
					if string(e.Input) != `{"n":1}` || string(e.Native) != `{"x":1}` {
						t.Errorf("stored buffers: input = %s, native = %s", e.Input, e.Native)
					}
				}
				events, err := faden.CollectEvents(s.Events(ctx, "s1", 0))
				if err != nil || len(events) != 1 {
					t.Fatalf("events = %+v, %v", events, err)
				}
				check(events[0])
				next, err := s.NextEvent(ctx, "s1", 0)
				if err != nil || next == nil {
					t.Fatalf("next event = %+v, %v", next, err)
				}
				check(*next)
			})
		}
	})

	t.Run("LargeEventSurvivesReopen", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		large := strings.Repeat("o", 1<<20)
		s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.ToolResult, Output: large})
		s.SetCursor(ctx, "s1", "a", json.RawMessage(`{"n":1}`))
		s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.AssistantMessage, Text: "after"})
		s.Close()

		s = st.Open()
		defer s.Close()
		events, err := faden.CollectEvents(s.Events(ctx, "s1", 0))
		if err != nil || len(events) != 2 || events[0].Output != large || events[1].Text != "after" || events[1].Seq != 2 {
			t.Fatalf("events after reopen: %d, %v", len(events), err)
		}
	})

	t.Run("OneCursorPerBackend", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		s.SetCursor(ctx, "s1", "a", json.RawMessage(`{"n":1}`))
		s.SetCursor(ctx, "s1", "b", json.RawMessage(`{"n":2}`))
		s.SetCursor(ctx, "s1", "a", json.RawMessage(`{"n":3}`))
		sess, _ := s.Session(ctx, "s1")
		if len(sess.Cursors) != 2 || string(sess.Cursors["a"]) != `{"n":3}` || string(sess.Cursors["b"]) != `{"n":2}` {
			t.Fatalf("cursors = %v", sess.Cursors)
		}
	})

	t.Run("CursorBytesAreNotSharedWithCallers", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		in := json.RawMessage(`{"n":1}`)
		if err := s.SetCursor(ctx, "s1", "a", in); err != nil {
			t.Fatal(err)
		}
		in[5] = '9'
		sess, _ := s.Session(ctx, "s1")
		if string(sess.Cursors["a"]) != `{"n":1}` {
			t.Fatalf("cursor after changing the saved bytes = %s", sess.Cursors["a"])
		}
		sess.Cursors["a"][5] = '8'
		again, _ := s.Session(ctx, "s1")
		if string(again.Cursors["a"]) != `{"n":1}` {
			t.Fatalf("cursor after changing the returned bytes = %s", again.Cursors["a"])
		}
	})

	t.Run("LaterSubmitKeepsSession", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		s.SetCursor(ctx, "s1", "a", json.RawMessage(`{"n":1}`))
		before, _ := s.Session(ctx, "s1")
		other := turn("r2", "s1")
		other.Backend = "b"
		if _, err := s.SubmitTurn(ctx, other); err != nil {
			t.Fatal(err)
		}
		s.Close()

		s = st.Open()
		defer s.Close()
		sess, err := s.Session(ctx, "s1")
		if err != nil || string(sess.Cursors["a"]) != `{"n":1}` || !sess.Created.Equal(before.Created) {
			t.Fatalf("session after a later submit = %+v, %v; created before %v", sess, err, before.Created)
		}
	})

	t.Run("SubmitToAKnownSessionReturnsTheStoredTurn", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		got, err := s.SubmitTurn(ctx, turn("r2", "s1"))
		if err != nil {
			t.Fatal(err)
		}
		stored, _ := s.Turn(ctx, "r2")
		if got.RequestID != "r2" || got.Status != faden.Pending || got.Created.IsZero() || !got.Created.Equal(stored.Created) {
			t.Fatalf("submitted turn = %+v, stored %+v", got, stored)
		}
	})

	t.Run("UnfinishedOrdersBySubmissionNotByRequestID", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		for _, id := range []string{"z", "a", "m"} {
			s.SubmitTurn(ctx, turn(id, "s1"))
		}
		got, _ := s.Unfinished(ctx)
		var ids []string
		for _, t := range got {
			ids = append(ids, t.RequestID)
		}
		if strings.Join(ids, ",") != "z,a,m" {
			t.Fatalf("unfinished = %v, want z,a,m", ids)
		}
	})

	t.Run("UnfinishedListsPendingAndRunningOldestFirst", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		for _, id := range []string{"r1", "r2", "r3", "r4"} {
			s.SubmitTurn(ctx, turn(id, "s1"))
		}
		r1, _ := s.Turn(ctx, "r1")
		r1.Status = faden.Done
		s.SaveTurn(ctx, r1)
		r2, _ := s.Turn(ctx, "r2")
		r2.Status, r2.Attempts = faden.Running, 1
		s.SaveTurn(ctx, r2)
		r4, _ := s.Turn(ctx, "r4")
		r4.Status, r4.Error = faden.Failed, "boom"
		s.SaveTurn(ctx, r4)
		got, _ := s.Unfinished(ctx)
		if len(got) != 2 || got[0].RequestID != "r2" || got[0].Status != faden.Running || got[0].Attempts != 1 || got[1].RequestID != "r3" {
			t.Fatalf("unfinished = %+v", got)
		}
	})

	t.Run("MissingThingsAreNotFound", func(t *testing.T) {
		s := newStorage(t).Open()
		defer s.Close()
		if _, err := s.Turn(ctx, "nope"); !errors.Is(err, faden.ErrNotFound) {
			t.Fatalf("Turn err = %v", err)
		}
		if _, err := s.Session(ctx, "nope"); !errors.Is(err, faden.ErrNotFound) {
			t.Fatalf("Session err = %v", err)
		}
		if err := s.SaveTurn(ctx, turn("nope", "s1")); !errors.Is(err, faden.ErrNotFound) {
			t.Fatalf("SaveTurn err = %v", err)
		}
		if _, err := s.AppendEvent(ctx, faden.Event{Session: "nope"}); !errors.Is(err, faden.ErrNotFound) {
			t.Fatalf("AppendEvent err = %v", err)
		}
	})

	t.Run("FilesAreNotSharedWithCallers", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		defer s.Close()
		in := turn("r1", "s1")
		in.Files = []string{"original.txt"}
		submitted, err := s.SubmitTurn(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		in.Files[0] = "changed-input.txt"
		submitted.Files[0] = "changed-submitted.txt"
		got, _ := s.Turn(ctx, "r1")
		if !reflect.DeepEqual(got.Files, []string{"original.txt"}) {
			t.Fatalf("files after changing submit slices = %v", got.Files)
		}
		got.Files[0] = "changed-turn.txt"
		left, _ := s.Unfinished(ctx)
		if len(left) != 1 || !reflect.DeepEqual(left[0].Files, []string{"original.txt"}) {
			t.Fatalf("unfinished after changing Turn slice = %+v", left)
		}
		left[0].Files[0] = "changed-unfinished.txt"
		again, _ := s.SubmitTurn(ctx, in)
		again.Files[0] = "changed-resubmit.txt"
		got, _ = s.Turn(ctx, "r1")
		if !reflect.DeepEqual(got.Files, []string{"original.txt"}) {
			t.Fatalf("files after changing returned slices = %v", got.Files)
		}
	})

	t.Run("EverythingSurvivesReopen", func(t *testing.T) {
		st := newStorage(t)
		s := st.Open()
		withFiles := turn("r1", "s1")
		withFiles.Context = "Vault rules for this turn."
		withFiles.Files = []string{"shot.png", "notes.txt"}
		withFiles.Effort = "high"
		s.SubmitTurn(ctx, withFiles)
		s.SubmitTurn(ctx, turn("r2", "s1"))
		r1, _ := s.Turn(ctx, "r1")
		r1.Status, r1.Attempts = faden.Running, 2
		r1.Failure, r1.RetryAt, r1.LimitType = faden.FailureQuota, time.Unix(1800000000, 0).UTC(), "five_hour"
		r1.Usage = []faden.ModelUsage{{Model: "invented", InputTokens: 90, OutputTokens: 12, CacheReadTokens: 30, CacheWriteTokens: 20, CostUSD: 0.125}}
		s.SaveTurn(ctx, r1)
		s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.UserMessage, Text: "hi"})
		s.SetCursor(ctx, "s1", "a", json.RawMessage(`{"n":1}`))
		s.Close()

		s = st.Open()
		defer s.Close()
		got, _ := s.Turn(ctx, "r1")
		if got.Context != withFiles.Context || got.Effort != "high" || got.Status != faden.Running || got.Attempts != 2 || !reflect.DeepEqual(got.Files, []string{"shot.png", "notes.txt"}) || !reflect.DeepEqual(got.Usage, r1.Usage) ||
			got.Failure != r1.Failure || !got.RetryAt.Equal(r1.RetryAt) || got.LimitType != r1.LimitType {
			t.Fatalf("turn = %+v", got)
		}
		if plain, err := s.Turn(ctx, "r2"); err != nil || plain.Effort != "" {
			t.Fatalf("turn without effort = %+v, %v", plain, err)
		}
		events, _ := faden.CollectEvents(s.Events(ctx, "s1", 0))
		sess, _ := s.Session(ctx, "s1")
		if len(events) != 1 || events[0].Text != "hi" || string(sess.Cursors["a"]) != `{"n":1}` {
			t.Fatalf("events = %+v, session = %+v", events, sess)
		}
		next, _ := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.AssistantMessage})
		if next.Seq != 2 {
			t.Fatalf("seq after reopen = %d, want 2", next.Seq)
		}
	})

	for _, torn := range []bool{false, true} {
		name := "EmptySessionIsAbsentAtOpen"
		if torn {
			name = "TornFirstRecordIsAbsentAtOpen"
		}
		t.Run(name, func(t *testing.T) {
			st := newStorage(t)
			if st.InterruptCreate == nil {
				t.Skip("session creation is atomic")
			}
			s := st.Open()
			want, err := s.SubmitTurn(ctx, turn("r1", "s1"))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			st.InterruptCreate("s", torn)
			s = st.Open()
			defer s.Close()
			if _, err := s.Session(ctx, "s"); !errors.Is(err, faden.ErrNotFound) {
				t.Fatalf("interrupted session err = %v, want ErrNotFound", err)
			}
			if sess, err := s.Session(ctx, "s1"); err != nil || sess.ID != "s1" {
				t.Fatalf("valid session = %+v, %v", sess, err)
			}
			if got, err := s.Turn(ctx, "r1"); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("valid turn = %+v, %v; want %+v", got, err, want)
			}
			if _, err := s.SubmitTurn(ctx, turn("r2", "s")); err != nil {
				t.Fatalf("create interrupted session again: %v", err)
			}
		})
	}

	t.Run("TornLastWriteIsCutAtOpen", func(t *testing.T) {
		st := newStorage(t)
		if st.Tear == nil {
			t.Skip("store cannot tear")
		}
		s := st.Open()
		s.SubmitTurn(ctx, turn("r1", "s1"))
		s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Kind: faden.UserMessage, Text: "kept"})
		s.Close()
		st.Tear()

		s = st.Open()
		events, _ := faden.CollectEvents(s.Events(ctx, "s1", 0))
		if len(events) != 1 || events[0].Text != "kept" {
			t.Fatalf("events after tear = %+v", events)
		}
		if _, err := s.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "r1", Text: "after"}); err != nil {
			t.Fatal(err)
		}
		s.Close()

		s = st.Open()
		defer s.Close()
		events, _ = faden.CollectEvents(s.Events(ctx, "s1", 0))
		if len(events) != 2 || events[1].Text != "after" || events[1].Seq != 2 {
			t.Fatalf("events after tear and write = %+v", events)
		}
	})
}

func testJoin(t *testing.T, st Storage) {
	ctx := t.Context()
	s := st.Open()
	defer func() { s.Close() }()
	j, ok := s.(faden.JoiningStore)
	if !ok {
		t.Skip("store queues steering")
	}
	parent, err := s.SubmitTurn(ctx, faden.Turn{Session: "s", RequestID: "r", Backend: "a", Model: "m", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.JoinTurn(ctx, "r", "blue", "use blue"); !errors.Is(err, faden.ErrNotRunning) {
		t.Fatalf("join pending turn: %v", err)
	}
	parent.Status = faden.Running
	if err := s.SaveTurn(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if err := s.Claim(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if st.Shared {
		other := st.Open()
		defer other.Close()
		if _, _, err := other.(faden.JoiningStore).JoinTurn(ctx, "r", "blue", "use blue"); !errors.Is(err, faden.ErrLocked) {
			t.Fatalf("foreign join: %v", err)
		}
	}
	got, created, err := j.JoinTurn(ctx, "r", "blue", "use blue")
	if err != nil || !created || got.Status != faden.Joined || got.Joined != "r" || got.Input != "use blue" || got.RequestID != "blue" || got.Model != "m" || got.Effort != "high" || got.Backend != "a" {
		t.Fatalf("join = %+v, %v, %v", got, created, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = st.Open()
	again, created, err := s.(faden.JoiningStore).JoinTurn(ctx, "r", "blue", "changed")
	if err != nil || created || !reflect.DeepEqual(got, again) {
		t.Fatalf("retry = %+v, %v, %v", again, created, err)
	}
	left, err := s.Unfinished(ctx)
	if err != nil || len(left) != 1 || left[0].RequestID != "r" {
		t.Fatalf("unfinished = %+v, %v", left, err)
	}
	events, err := faden.CollectEvents(s.Events(ctx, "s", 0))
	want := faden.Event{Session: "s", RequestID: "r", Seq: 1, Kind: faden.UserMessage, Text: "use blue", Time: got.Created}
	if err != nil || len(events) != 1 || !reflect.DeepEqual(events[0], want) {
		t.Fatalf("events = %+v, %v", events, err)
	}
	if e, err := s.NextEvent(ctx, "s", 0); err != nil || !reflect.DeepEqual(e, &want) {
		t.Fatalf("next = %+v, %v", e, err)
	}
}
