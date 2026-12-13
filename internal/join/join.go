// Package join builds the two views of a steered submission for stores.
package join

import (
	"errors"
	"time"

	"github.com/nogo/faden"
)

// Turn inherits the running turn's settings, but none of its progress.
func Turn(parent faden.Turn, id, input string) (faden.Turn, error) {
	if id == "" {
		return faden.Turn{}, errors.New("faden: join: request id is required")
	}
	if parent.Status != faden.Running {
		return faden.Turn{}, faden.ErrNotRunning
	}
	return faden.Turn{
		Session: parent.Session, RequestID: id, Input: input, Created: time.Now().UTC(),
		Backend: parent.Backend, Model: parent.Model, Effort: parent.Effort,
		Progress: faden.Progress{Status: faden.Joined, Joined: parent.RequestID},
	}, nil
}

// Message belongs to the running turn so continuation can replay it.
func Message(t faden.Turn) faden.Event {
	return faden.Event{Session: t.Session, RequestID: t.Joined, Kind: faden.UserMessage, Text: t.Input, Time: t.Created}
}
