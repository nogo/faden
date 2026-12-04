package llama_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nogo/faden"
	"github.com/nogo/faden/llama"
)

func heapInUse() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// idle is a backend that ran the earlier turns of a session.
type idle struct{}

func (idle) ContinuesWithoutPrompt() bool                          { return false }
func (idle) Stop(context.Context, faden.Turn) error                { return nil }
func (idle) Run(context.Context, faden.Turn, *faden.Attempt) error { return nil }

// When llama takes a long thread from another backend, it sends the model a
// budgeted selection. While it waits for the model, it must hold that
// selection, not the thread it selected from.
func TestRunHoldsTheSelectionNotTheThreadAfterAHandover(t *testing.T) {
	ctx := t.Context()
	store := openStore(t, t.TempDir())
	if _, err := store.SubmitTurn(ctx, faden.Turn{RequestID: "old", Session: "s1", Backend: "other"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTurn(ctx, faden.Turn{RequestID: "old", Progress: faden.Progress{Status: faden.Done}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "old", Kind: faden.UserMessage, Text: "start"}); err != nil {
		t.Fatal(err)
	}
	output := strings.Repeat("x", 100<<10)
	const events = 200 // 20 MB of tool output
	for range events {
		if _, err := store.AppendEvent(ctx, faden.Event{Session: "s1", RequestID: "old", Kind: faden.ToolResult, Output: output}); err != nil {
			t.Fatal(err)
		}
	}
	output = ""
	final, err := os.ReadFile(filepath.Join("testdata", "final.json"))
	if err != nil {
		t.Fatal(err)
	}
	var held int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		held = heapInUse()
		w.Header().Set("Content-Type", "application/json")
		w.Write(final)
	}))
	defer srv.Close()
	b, err := llama.New(llama.Config{URL: srv.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	before := heapInUse()
	r, err := faden.Open(store, map[string]faden.Backend{"other": idle{}, "llama": b})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Submit(ctx, faden.Submission{Session: "s1", RequestID: "next", Input: "go on", Backend: "llama"}); err != nil {
		t.Fatal(err)
	}
	got, err := r.Wait(ctx, "next")
	if err != nil || got.Status != faden.Done {
		t.Fatalf("turn = %+v, %v", got, err)
	}
	t.Logf("heap while the model answers: %+d KB for %d events of 100 KB", (held-before)>>10, events)
	if grew := held - before; grew > 4<<20 {
		t.Fatalf("heap grew %d KB while the model answered", grew>>10)
	}
}
