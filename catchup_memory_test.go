package faden_test

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/nogo/faden"
	"github.com/nogo/faden/handover"
	"github.com/nogo/faden/jsonl"
)

func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// A backend that never took part in a long thread gets a catch-up of all of
// it. The attempt must not hold that thread while the backend runs: the
// handover reads it from the store and keeps only what it selects.
func TestHandoverDoesNotHoldTheThreadWhileTheBackendRuns(t *testing.T) {
	ctx := t.Context()
	store := openStore(t, t.TempDir())
	if _, err := store.SubmitTurn(ctx, faden.Turn{RequestID: "old", Session: "s", Backend: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTurn(ctx, faden.Turn{RequestID: "old", Progress: faden.Progress{Status: faden.Done}}); err != nil {
		t.Fatal(err)
	}
	output := strings.Repeat("x", 100<<10)
	const events = 200 // 20 MB of tool output
	for range events {
		if _, err := store.AppendEvent(ctx, faden.Event{Session: "s", RequestID: "old", Kind: faden.ToolResult, Output: output}); err != nil {
			t.Fatal(err)
		}
	}
	output = ""
	var held int64
	var prompt string
	b := &fake{run: func(ctx context.Context, turn faden.Turn, a *faden.Attempt) error {
		var err error
		if prompt, err = handover.Prompt(ctx, turn, a); err != nil {
			return err
		}
		held = heapInUse()
		return nil
	}}
	before := heapInUse()
	r, err := faden.Open(store, map[string]faden.Backend{"first": &fake{}, "second": b})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	next := sub("s", "next", "go on")
	next.Backend = "second"
	if _, err := r.Submit(ctx, next); err != nil {
		t.Fatal(err)
	}
	wait(t, r, "next")
	if !strings.Contains(prompt, "Omitted events") {
		t.Fatalf("prompt has no catch-up: %.200q", prompt)
	}
	if grew := held - before; grew > 4<<20 {
		t.Fatalf("heap grew %d KB while the backend ran", grew>>10)
	}
	t.Logf("heap during Run: %+d KB for %d events of 100 KB", (held-before)>>10, events)
}

func BenchmarkSameBackendTurn(b *testing.B) {
	for _, events := range []int{20, 200} {
		b.Run(fmt.Sprintf("%dKiB", events*100), func(b *testing.B) {
			ctx := b.Context()
			store, err := jsonl.Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			old, err := store.SubmitTurn(ctx, faden.Turn{Session: "s", RequestID: "old", Backend: "fake"})
			if err != nil {
				b.Fatal(err)
			}
			old.Status = faden.Done
			if err := store.SaveTurn(ctx, old); err != nil {
				b.Fatal(err)
			}
			output := strings.Repeat("x", 100<<10)
			for range events {
				if _, err := store.AppendEvent(ctx, faden.Event{Session: "s", RequestID: "old", Kind: faden.ToolResult, Output: output}); err != nil {
					b.Fatal(err)
				}
			}
			backend := &fake{run: func(context.Context, faden.Turn, *faden.Attempt) error { return nil }}
			r, err := faden.Open(store, map[string]faden.Backend{"fake": backend})
			if err != nil {
				b.Fatal(err)
			}
			defer r.Close()
			i := 0
			for b.Loop() {
				i++
				id := strconv.Itoa(i)
				if _, err := r.Submit(ctx, sub("s", id, "next")); err != nil {
					b.Fatal(err)
				}
				if got, err := r.Wait(ctx, id); err != nil || got.Status != faden.Done {
					b.Fatalf("turn = %+v, error = %v", got, err)
				}
			}
		})
	}
}
