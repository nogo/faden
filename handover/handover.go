// Package handover selects thread items for a backend that has not seen them,
// and serves read_thread, the tool that fetches the items a selection left out.
package handover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"unicode/utf8"

	"github.com/nogo/faden"
)

// DefaultBudget is the catch-up budget in bytes.
const DefaultBudget = 16000

// maxItem is the length in runes of an item that is not a user or assistant message.
const maxItem = 240

// Item is an attributed message or a reference to omitted events.
type Item struct {
	Role string
	Text string
}

// Select keeps the first user message, then the newest items that fit.
// The request consumes budget but is sent separately and is never shortened.
func Select(events []faden.Event, request string, budget int) []Item {
	items, _ := SelectSeq(func(yield func(faden.Event, error) bool) {
		for _, e := range events {
			if !yield(e, nil) {
				return
			}
		}
	}, request, budget)
	return items
}

// SelectSeq is Select over a sequence, for a reader that holds one event at
// a time. It ranges over events twice, once to measure each event's text
// and once to render the chosen ones, so both passes must yield the same
// events; it fails if they differ, or with the sequence's first error. It
// holds one number per event and the chosen texts, never the events,
// because a tool output can be megabytes and a thread holds many.
func SelectSeq(events iter.Seq2[faden.Event, error], request string, budget int) ([]Item, error) {
	if budget <= 0 {
		budget = DefaultBudget
	}
	var sizes []int
	first := -1
	for e, err := range events {
		if err != nil {
			return nil, err
		}
		if first < 0 && e.Kind == faden.UserMessage {
			first = len(sizes)
		}
		sizes = append(sizes, len(text(e)))
	}
	remaining := budget - len(request)
	chosen := make([]bool, len(sizes))
	if first >= 0 {
		chosen[first] = true
		remaining -= sizes[first]
	}
	for i := len(sizes) - 1; i >= 0; i-- {
		if i == first {
			continue
		}
		if sizes[i] > remaining {
			break
		}
		chosen[i] = true
		remaining -= sizes[i]
	}
	var items []Item
	var start, end int64 // the omitted range being gathered; zero when none
	omitted := func() {
		if start != 0 {
			items = append(items, Item{"user", fmt.Sprintf("Omitted events %d-%d; use %s to read them.", start, end, ThreadTool)})
			start = 0
		}
	}
	i := 0
	for e, err := range events {
		if err != nil {
			return nil, err
		}
		if i == len(sizes) {
			return nil, errors.New("handover: the events changed between two reads")
		}
		if !chosen[i] {
			if start == 0 {
				start = e.Seq
			}
			end = e.Seq
			i++
			continue
		}
		omitted()
		role := "user"
		if e.Kind == faden.AssistantMessage {
			role = "assistant"
		}
		items = append(items, Item{role, text(e)})
		i++
	}
	if i != len(sizes) {
		return nil, errors.New("handover: the events changed between two reads")
	}
	omitted()
	return items, nil
}

// text is an event's catch-up text. Items other than user and assistant
// messages are shortened to maxItem runes; only the bytes that can survive
// the cut are copied, because a tool output can be megabytes.
func text(e faden.Event) string {
	if e.Kind == faden.UserMessage || e.Kind == faden.AssistantMessage {
		return e.Text
	}
	const limit = (maxItem + 1) * utf8.UTFMax
	var b strings.Builder
	cut := false
	kind := string(e.Kind)
	if e.Failed {
		kind += " failed"
	}
	for i, part := range [...]string{kind, e.Tool, e.Text, e.Action, string(e.Input), e.Output} {
		if i > 0 {
			b.WriteByte(' ')
		}
		if room := limit - b.Len(); len(part) > room {
			for room > 0 && !utf8.RuneStart(part[room]) {
				room--
			}
			b.WriteString(part[:room])
			cut = true
			break
		}
		b.WriteString(part)
	}
	s := strings.TrimSpace(b.String())
	if cut || utf8.RuneCountInString(s) > maxItem {
		s = clip(s, maxItem-3) + "..."
	}
	return s
}

// clip returns the first n runes of s.
func clip(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// Prompt is what a CLI backend sends for t: its input, preceded by one
// attributed text block of a's catch-up when it has one. Context goes
// immediately before the input and does not consume the selection budget.
// It fails when the catch-up cannot be read.
func Prompt(ctx context.Context, t faden.Turn, a *faden.Attempt) (string, error) {
	events, budget := a.CatchUp(ctx)
	items, err := SelectSeq(events, t.Input, budget)
	if err != nil {
		return "", fmt.Errorf("handover: catch-up: %w", err)
	}
	if len(items) == 0 {
		if t.Context != "" {
			return t.Context + "\n\n" + t.Input, nil
		}
		return t.Input, nil
	}
	var b strings.Builder
	for _, item := range items {
		fmt.Fprintf(&b, "[%s]\n%s\n", item.Role, item.Text)
	}
	b.WriteString("\n")
	if t.Context != "" {
		b.WriteString(t.Context)
		b.WriteString("\n\n")
	}
	b.WriteString(t.Input)
	return b.String(), nil
}

// ThreadTool is the name of the read-only tool that returns a session's
// events by sequence range. ThreadToolDescription and ThreadToolSchema
// describe it to a model.
const (
	ThreadTool            = "read_thread"
	ThreadToolDescription = "Read events of this conversation by sequence number, from first to last inclusive."
	ThreadToolSchema      = `{"type":"object","properties":{"from":{"type":"integer"},"to":{"type":"integer"}},"required":["from","to"]}`
)

// maxThreadItems and maxThreadBytes bound one ReadThread answer. The byte
// bound is soft: an answer stops once it reaches it, so one event larger
// than the bound is still answered whole and a reader always moves on.
const (
	maxThreadItems = 100
	maxThreadBytes = 64 << 10
)

// Events reads a session's next event after a sequence number, or nil when
// none is left. A faden.Store implements it.
type Events interface {
	NextEvent(ctx context.Context, session string, after int64) (*faden.Event, error)
}

// ReadThread runs ThreadTool for session own. args holds from, to and an
// optional session, which must be own. The answer has one JSON event per
// line, without native payloads, at most 100 events, and stops once it
// holds 64 KB; a last line says where to continue. It reads one event at a
// time, whatever the range.
func ReadThread(ctx context.Context, events Events, own string, args json.RawMessage) (string, error) {
	var a struct {
		Session string `json:"session"`
		From    int64  `json:"from"`
		To      int64  `json:"to"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	if a.Session != "" && a.Session != own {
		return "", errors.New("only this conversation can be read")
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	after := max(a.From, 1) - 1
	for n := 0; ; n++ {
		e, err := events.NextEvent(ctx, own, after)
		if err != nil {
			return "", err
		}
		if e == nil || e.Seq > a.To {
			break
		}
		if n == maxThreadItems || b.Len() >= maxThreadBytes {
			fmt.Fprintf(&b, "[cut: ask again from %d]\n", e.Seq)
			break
		}
		after = e.Seq
		e.Native, e.Session, e.RequestID = nil, "", ""
		if err := enc.Encode(e); err != nil {
			return "", err
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}
