package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nogo/faden"
	"github.com/nogo/faden/internal/continuationtest"
	"github.com/nogo/faden/jsonl"
)

// newAttempt submits turn to store and returns a run of it with the cursor
// the store holds, as the runner would without catch-up.
func newAttempt(t *testing.T, store faden.Store, turn faden.Turn) *faden.Attempt {
	t.Helper()
	turn.Backend = "claude"
	if _, err := store.SubmitTurn(t.Context(), turn); err != nil {
		t.Fatal(err)
	}
	a, err := faden.NewAttempt(t.Context(), store, turn)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func openStore(t *testing.T, dir string) *jsonl.Store {
	t.Helper()
	store, err := jsonl.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func claudeCursor(t *testing.T, store faden.Store) cursor {
	t.Helper()
	sess, err := store.Session(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	var c cursor
	json.Unmarshal(sess.Cursors["claude"], &c)
	return c
}

// These invented lines exercise the wire format. They are not a real-run recording.
const stream = `{"type":"system","subtype":"init","session_id":"ignored"}
{"type":"assistant","message":{"id":"msg_invented","role":"assistant","content":[{"type":"text","text":"I will inspect the file."},{"type":"tool_use","id":"tool_invented","name":"Bash","input":{"command":"cat greeting.txt"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_invented","content":[{"type":"text","text":"hello"}]}]}}
{"type":"assistant","message":{"id":"msg_answer","role":"assistant","content":[{"type":"text","text":"The file says hello."}]}}
{"type":"result","subtype":"success","is_error":false,"result":"The file says hello."}
`

func TestTurns(t *testing.T) {
	dir := t.TempDir()
	program := "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\nIFS= read -r line; printf '%s\\n' \"$line\" > input\ncat fixture\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(stream), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	store := openStore(t, filepath.Join(dir, "store"))
	b, err := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir, Env: append(os.Environ(), "INVENTED_TOKEN=environment-only")}, Args: []string{"--permission-mode", "acceptEdits"}})
	if err != nil {
		t.Fatal(err)
	}
	first := faden.Turn{Session: "s", RequestID: "r1", Input: "Read greeting.txt", Effort: "high"}
	if err := b.Run(t.Context(), first, newAttempt(t, store, first)); err != nil {
		t.Fatal(err)
	}
	c := claudeCursor(t, store)
	if len(c.SessionID) != 36 || c.SessionID[14] != '4' || c.LastAssistantID != "msg_answer" {
		t.Fatalf("cursor: %+v", c)
	}
	events, err := faden.CollectEvents(store.Events(t.Context(), "s", 0))
	if err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--session-id\n"+c.SessionID) || !strings.Contains(string(args), "\n--effort\nhigh\n") || strings.Contains(string(args), "environment-only") {
		t.Fatalf("args: %s", args)
	}
	// The runner stores the user message; the backend stores only what Claude says and does.
	want := []faden.Kind{faden.AssistantMessage, faden.ToolCall, faden.ToolResult, faden.AssistantMessage, faden.TurnEnded}
	var kinds []faden.Kind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		// The CLI keeps its own session; faden stores normalized fields only.
		if e.Native != nil {
			t.Fatalf("native payload stored: %q", e.Native)
		}
	}
	if !reflect.DeepEqual(kinds, want) || events[1].Action != "cat greeting.txt" || events[2].Output != "hello" {
		t.Fatalf("events: %+v", events)
	}
	second := faden.Turn{Session: "s", RequestID: "r2", Input: "Continue where you left off."}
	if err := b.Run(t.Context(), second, newAttempt(t, store, second)); err != nil {
		t.Fatal(err)
	}
	args, _ = os.ReadFile(filepath.Join(dir, "args"))
	input, _ := os.ReadFile(filepath.Join(dir, "input"))
	if !strings.Contains(string(args), "--resume\n"+c.SessionID) || strings.Contains(string(args), "--effort") || !strings.Contains(string(input), "Continue where you left off.") {
		t.Fatalf("resume: %s %s", args, input)
	}
}

type inspectRuntime struct {
	store  faden.Store
	output string
	code   int
}

func (r inspectRuntime) Stop(context.Context, string) error { return nil }
func (r inspectRuntime) Run(ctx context.Context, command faden.Command) (faden.Result, error) {
	w := command.Stdout
	if sess, err := r.store.Session(ctx, "s"); err != nil || len(sess.Cursors["claude"]) == 0 {
		return faden.Result{}, errors.New("cursor missing before launch")
	}
	_, err := io.WriteString(w, r.output)
	return faden.Result{ExitCode: r.code}, err
}

func TestCheckpointAndStreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		code         int
	}{
		{"success", stream, 0}, {"missing result", strings.Split(stream, `{"type":"result"`)[0], 0}, {"malformed", "{\n", 0}, {"exit", stream, 2}, {"error result", `{"type":"result","is_error":true}` + "\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t, t.TempDir())
			b, _ := New(Config{Runtime: inspectRuntime{s, tc.output, tc.code}})
			turn := faden.Turn{Session: "s", RequestID: "r"}
			err := b.Run(t.Context(), turn, newAttempt(t, s, turn))
			if (err == nil) != (tc.name == "success") {
				t.Fatalf("error: %v", err)
			}
		})
	}
}

func waitFile(t *testing.T, path string) []byte {
	t.Helper()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return data
		}
		select {
		case <-timer.C:
			t.Fatalf("waiting for %s: %v", path, err)
		case <-tick.C:
		}
	}
}

func runnerBackend(t *testing.T, dir string) continuationtest.Factory {
	t.Helper()
	return func() faden.Backend {
		b, err := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir}, Args: []string{"--permission-mode", "bypassPermissions"}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

func TestHostHelper(t *testing.T) {
	dir := os.Getenv("FADEN_CLAUDE_HOST")
	if dir == "" {
		return
	}
	input := "Write first.txt containing FIRST. Then run bash sleep 120. Then write second.txt and third.txt containing DONE, one after another. If interrupted and resumed, before using tools say FIRST_FILE_KNOWN if this conversation shows that first.txt was written, or FIRST_FILE_UNKNOWN otherwise."
	continuationtest.Host(t, dir, "claude", input, runnerBackend(t, dir))
}

func TestLiveResumeAfterKill(t *testing.T) {
	t.Setenv("FADEN_KILL_AFTER_FILE", "first.txt")
	if os.Getenv("FADEN_LIVE") != "1" {
		t.Skip("set FADEN_LIVE=1 to run Claude Code")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	continuationtest.KillHost(t, dir, "FADEN_CLAUDE_HOST")
	events := continuationtest.Continue(t, dir, "claude", runnerBackend(t, dir))
	var answer strings.Builder
	for _, e := range events {
		if e.Kind == faden.AssistantMessage {
			answer.WriteString(e.Text)
		}
	}
	waitFile(t, filepath.Join(dir, "second.txt"))
	waitFile(t, filepath.Join(dir, "third.txt"))
	knowledge := "indeterminate"
	if strings.Contains(answer.String(), "FIRST_FILE_KNOWN") {
		knowledge = "known"
	} else if strings.Contains(answer.String(), "FIRST_FILE_UNKNOWN") {
		knowledge = "unknown"
	}
	t.Logf("Claude knowledge of first file: %s", knowledge)
	t.Logf("Claude resume after a kill; first file before kill: FIRST; resumed assistant: %s", answer.String())
}

func TestRunnerContinuesStoredTurn(t *testing.T) {
	dir := t.TempDir()
	program := "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\nIFS= read -r line; printf '%s\\n' \"$line\" > input\ncat fixture\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(stream), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	store, err := jsonl.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.SubmitTurn(t.Context(), faden.Turn{Session: "s", RequestID: "r", Backend: "claude", Input: "original"})
	if err != nil {
		t.Fatal(err)
	}
	turn.Status, turn.Attempts = faden.Running, 1
	if err := store.SaveTurn(t.Context(), turn); err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"session_id":"12345678-1234-4123-8123-123456789abc"}`)
	if err := store.SetCursor(t.Context(), "s", "claude", raw); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendEvent(t.Context(), faden.Event{Session: "s", RequestID: "r", Kind: faden.AssistantMessage, Text: strings.Repeat("x", 200)}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = jsonl.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	b, _ := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir}})
	runner, err := faden.Open(store, map[string]faden.Backend{"claude": b}, faden.Options{Budget: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	finished, err := runner.Wait(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != faden.Done || finished.Attempts != 2 {
		t.Fatalf("turn: %+v", finished)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	input, _ := os.ReadFile(filepath.Join(dir, "input"))
	if strings.Contains(string(input), strings.Repeat("x", 200)) || !strings.Contains(string(input), "Omitted events") {
		t.Fatalf("host budget ignored: %s", input)
	}
	if !strings.Contains(string(args), "--resume\n12345678-1234-4123-8123-123456789abc") || !strings.Contains(string(input), "Continue where you left off.") {
		t.Fatalf("args %s input %s", args, input)
	}
	session, err := store.Session(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	var c cursor
	json.Unmarshal(session.Cursors["claude"], &c)
	if c.LastAssistantID != "msg_answer" {
		t.Fatalf("cursor: %+v", c)
	}
}

type threadGrant struct{ revoked bool }

func (g *threadGrant) Grant(string) (string, error) { return "invented-token", nil }
func (g *threadGrant) Revoke(string)                { g.revoked = true }
func (g *threadGrant) Config() []byte {
	return []byte(`{"mcpServers":{"faden":{"type":"http","url":"http://127.0.0.1:1/mcp","headers":{"Authorization":"Bearer ${FADEN_MCP_TOKEN}"}}}}`)
}

type hostRuntime struct{ faden.Local }

func TestThreadsTokenOnlyInEnvironment(t *testing.T) {
	dir := t.TempDir()
	program := "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\nIFS= read -r line; printf '%s\\n' \"$line\" > input\nwhile [ $# -gt 0 ]; do [ \"$1\" = --mcp-config ] && cp \"$2\" config; shift; done\nprintf '%s' \"$FADEN_MCP_TOKEN\" > token\ncat fixture\n"
	os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700)
	os.WriteFile(filepath.Join(dir, "fixture"), []byte(stream), 0600)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	grant := &threadGrant{}
	b, err := New(Config{Runtime: hostRuntime{faden.Local{PIDDir: dir, Dir: dir}}, Threads: grant})
	if err != nil {
		t.Fatal(err)
	}
	turn := faden.Turn{Session: "s", RequestID: "r", Input: "hi"}
	if err := b.Run(t.Context(), turn, newAttempt(t, openStore(t, filepath.Join(dir, "store")), turn)); err != nil {
		t.Fatal(err)
	}
	token, _ := os.ReadFile(filepath.Join(dir, "token"))
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	config, _ := os.ReadFile(filepath.Join(dir, "config"))
	if string(token) != "invented-token" || strings.Contains(string(args), "invented-token") || strings.Contains(string(config), "invented-token") {
		t.Fatalf("token %q args %q config %q", token, args, config)
	}
	if !strings.Contains(string(args), "--mcp-config") || !strings.Contains(string(config), "${FADEN_MCP_TOKEN}") || !grant.revoked {
		t.Fatalf("args %q config %q revoked %v", args, config, grant.revoked)
	}
}

func TestKilledTurnCarriesStoredToolEvents(t *testing.T) {
	t.Setenv("FADEN_TEST_CONTEXT", "Vault rules for this turn.")
	dir := t.TempDir()
	program := "#!/bin/sh\nIFS= read -r line; printf '%s\\n' \"$line\" > input\ncat fixture\nexec sleep 120\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	partial, _, _ := strings.Cut(stream, `{"type":"assistant","message":{"id":"msg_answer"`)
	if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(partial), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	continuationtest.KillHost(t, dir, "FADEN_CLAUDE_HOST")
	if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(stream), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\nIFS= read -r line; printf '%s\\n' \"$line\" > input\ncat fixture\n"), 0700); err != nil {
		t.Fatal(err)
	}
	continuationtest.Continue(t, dir, "claude", runnerBackend(t, dir))
	data, err := os.ReadFile(filepath.Join(dir, "input"))
	if err != nil {
		t.Fatal(err)
	}
	var input struct{ Message struct{ Content string } }
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatal(err)
	}
	prompt := input.Message.Content
	end := strings.Index(prompt, "Continue where you left off.")
	for _, text := range []string{"cat greeting.txt", "hello", "Vault rules for this turn."} {
		at := strings.Index(prompt, text)
		if at < 0 || end < 0 || at >= end {
			t.Fatalf("missing %q before continuation: %s", text, prompt)
		}
	}
}

func TestFailedToolResultIsMarked(t *testing.T) {
	var got []faden.Event
	emit := func(e faden.Event) error { got = append(got, e); return nil }
	line := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"no such file","is_error":true},{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`
	if err := (&output{emit: emit, addUsage: func(faden.ModelUsage) {}}).line([]byte(line)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].Failed || got[0].Output != "no such file" || got[1].Failed {
		t.Fatalf("events: %+v", got)
	}
}

// A fake claude that records its directory, arguments and selected variables.
const recordingClaude = "#!/bin/sh\npwd > pwd\nprintf '%s\\n' \"$@\" > args\nprintf '%s' \"$HOST_VAR\" > var\nprintf '%s' \"$CLAUDE_CODE_ENTRYPOINT\" > entrypoint\nIFS= read -r line; printf '%s\\n' \"$line\" > input\ncat fixture\n"

func TestPrepareSetupReachesCommandAndSystemOnlyOnFirstAttempt(t *testing.T) {
	dir, work := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(dir, "claude"), []byte(recordingClaude), 0700)
	os.WriteFile(filepath.Join(work, "fixture"), []byte(stream), 0600)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "sdk-cli")
	store := openStore(t, filepath.Join(dir, "store"))
	b, _ := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir}, Args: []string{"--own"}})
	var attempts []int
	runner, err := faden.Open(store, map[string]faden.Backend{"claude": b}, faden.Options{Prepare: func(_ context.Context, turn faden.Turn) (faden.Setup, error) {
		attempts = append(attempts, turn.Attempts)
		env := []string{"HOST_VAR=invented"}
		if turn.RequestID == "r2" {
			env = append(env, "CLAUDE_CODE_ENTRYPOINT=host-choice")
		}
		return faden.Setup{Dir: work, Args: []string{"--effort", "high"}, Env: env, System: "invented rules"}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	submit := func(id string) {
		t.Helper()
		if _, err := runner.Submit(t.Context(), faden.Submission{Session: "s", RequestID: id, Input: "hi", Backend: "claude"}); err != nil {
			t.Fatal(err)
		}
		if got, err := runner.Wait(t.Context(), id); err != nil || got.Status != faden.Done {
			t.Fatalf("turn %s = %+v, %v", id, got, err)
		}
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	submit("r1")
	if got := read("entrypoint"); got != "faden" {
		t.Fatalf("entrypoint = %q, want faden", got)
	}
	wantDir, _ := filepath.EvalSymlinks(work)
	args := read("args")
	if strings.TrimSpace(read("pwd")) != wantDir || read("var") != "invented" ||
		!strings.Contains(args, "--append-system-prompt\ninvented rules\n") || !strings.HasSuffix(args, "--own\n--append-system-prompt\ninvented rules\n--effort\nhigh\n") {
		t.Fatalf("pwd %q var %q args %q", read("pwd"), read("var"), args)
	}

	submit("r2") // the session has a cursor now: Claude resumes
	if got := read("entrypoint"); got != "host-choice" {
		t.Fatalf("entrypoint = %q, want host-choice", got)
	}
	args = read("args")
	if strings.Contains(args, "--append-system-prompt") || !strings.HasSuffix(args, "--effort\nhigh\n") {
		t.Fatalf("resumed args %q", args)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 1 {
		t.Fatalf("Prepare attempts %v", attempts)
	}
}

func TestFilesSendImageAsBlockAndTextFileAsPathLine(t *testing.T) {
	dir := t.TempDir()
	work := t.TempDir()
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg==")
	for name, data := range map[string][]byte{"shot.png": png, "notes.txt": []byte("invented notes")} {
		if err := os.WriteFile(filepath.Join(work, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	program := "#!/bin/sh\nIFS= read -r line; printf '%s\\n' \"$line\" > " + dir + "/input\ncat " + dir + "/fixture\n"
	os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700)
	os.WriteFile(filepath.Join(dir, "fixture"), []byte(stream), 0600)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	store := openStore(t, filepath.Join(dir, "store"))
	b, err := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := faden.Open(store, map[string]faden.Backend{"claude": b}, faden.Options{Prepare: func(context.Context, faden.Turn) (faden.Setup, error) {
		return faden.Setup{Dir: work}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Submit(t.Context(), faden.Submission{Session: "s", RequestID: "r1", Input: "look", Context: "Vault rules.", Files: []string{"shot.png", "notes.txt"}, Backend: "claude"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Wait(t.Context(), "r1"); err != nil || got.Status != faden.Done {
		t.Fatalf("turn = %+v, %v", got, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "input"))
	var m struct {
		Message struct {
			Content []struct {
				Type, Text string
				Source     struct{ Media_type, Data string }
			}
		}
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	c := m.Message.Content
	sent, _ := base64.StdEncoding.DecodeString(c[len(c)-1].Source.Data)
	if len(c) != 2 || c[0].Text != "Vault rules.\n\nlook\nAttached file: notes.txt\n" || c[1].Source.Media_type != "image/png" || !reflect.DeepEqual(sent, png) {
		t.Fatalf("content = %+v", c)
	}
	events, _ := faden.CollectEvents(store.Events(t.Context(), "s", 0))
	if events[0].Text != "look\nAttached file: shot.png\nAttached file: notes.txt\n" {
		t.Fatalf("user message = %q", events[0].Text)
	}
	if err := os.WriteFile(filepath.Join(dir, "outside.png"), png, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "outside.png"), filepath.Join(work, "outside.png")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Submit(t.Context(), faden.Submission{Session: "s", RequestID: "r2", Input: "look", Files: []string{"outside.png"}, Backend: "claude"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Wait(t.Context(), "r2"); err != nil || got.Status != faden.Failed || !strings.Contains(got.Error, "outside the working directory") {
		t.Fatalf("outside symlink turn = %+v, %v", got, err)
	}
}

func TestLongOutputLinePasses(t *testing.T) {
	// A tool result of 1 MiB is one line of Claude's stream.
	big := strings.Repeat("x", 1<<20)
	output := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"` + big + `"}]}}` + "\n" + `{"type":"result","result":"done"}` + "\n"
	s := openStore(t, t.TempDir())
	b, _ := New(Config{Runtime: inspectRuntime{s, output, 0}})
	turn := faden.Turn{Session: "s", RequestID: "r"}
	if err := b.Run(t.Context(), turn, newAttempt(t, s, turn)); err != nil {
		t.Fatal(err)
	}
	events, err := faden.CollectEvents(s.Events(t.Context(), "s", 0))
	if err != nil || len(events) != 2 || len(events[0].Output) != len(big) {
		t.Fatalf("events: %d, %v", len(events), err)
	}
}

type countingStore struct {
	faden.Store
	saves int
}

func (s *countingStore) SetCursor(ctx context.Context, session, backend string, cursor json.RawMessage) error {
	s.saves++
	return s.Store.SetCursor(ctx, session, backend, cursor)
}

func TestCursorIsSavedOnlyWhenTheAssistantIDChanges(t *testing.T) {
	dir := t.TempDir()
	partial := `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}}` + "\n"
	fixture := strings.Replace(stream, `{"type":"user"`, strings.Repeat(partial, 20)+`{"type":"user"`, 1)
	fixture = strings.Replace(fixture, `{"type":"result"`, strings.Repeat(partial, 20)+`{"type":"result"`, 1)
	program := "#!/bin/sh\nIFS= read -r line\ncat fixture\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	store := &countingStore{Store: openStore(t, filepath.Join(dir, "store"))}
	b, err := New(Config{Runtime: faden.Local{PIDDir: dir, Dir: dir, Env: os.Environ()}})
	if err != nil {
		t.Fatal(err)
	}
	turn := faden.Turn{Session: "s", RequestID: "r1", Input: "Read greeting.txt"}
	if err := b.Run(t.Context(), turn, newAttempt(t, store, turn)); err != nil {
		t.Fatal(err)
	}
	if store.saves != 3 {
		t.Fatalf("SetCursor calls = %d, want 3 (launch plus two assistant messages)", store.saves)
	}
}

// Only stream_event lines carry an event object. Any other line may name a
// string "event", and the turn must go on past it: a host saw every turn fail
// with "cannot unmarshal string into Go struct field .event".
func TestLineWithStringEventIsSkipped(t *testing.T) {
	output := `{"type":"system","subtype":"ui_invalidate","event":"ui.render"}` + "\n" + stream
	s := openStore(t, t.TempDir())
	b, _ := New(Config{Runtime: inspectRuntime{s, output, 0}})
	turn := faden.Turn{Session: "s", RequestID: "r"}
	// The runner marks a turn Done when Run returns nil.
	if err := b.Run(t.Context(), turn, newAttempt(t, s, turn)); err != nil {
		t.Fatal(err)
	}
	events, err := faden.CollectEvents(s.Events(t.Context(), "s", 0))
	if err != nil || len(events) != 5 || events[3].Kind != faden.AssistantMessage || events[3].Text != "The file says hello." {
		t.Fatalf("events=%+v err=%v", events, err)
	}
}
