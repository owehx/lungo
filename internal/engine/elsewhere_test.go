package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"skybuild/internal/config"
	"skybuild/internal/model"
)

const (
	convX = "c3b90c7a-1111-4222-8333-444455556666"
	convY = "14f8f4da-1111-4222-8333-444455556666"
)

func running(machine, name, sid, path string) Session {
	return Session{Machine: machine, Name: name, SID: sid, Path: path, Claude: true, Agent: "claude", Command: "claude"}
}

// forgetWhere starts this process's knowledge over, as a new process (after a restart) would.
func forgetWhere() {
	where.mu.Lock()
	where.pending, where.known, where.answers, where.asking = nil, nil, nil, nil
	where.written = time.Time{}
	where.mu.Unlock()
}

// The decision itself, from what is known.
func TestElsewhereDecides(t *testing.T) {
	heaven := &model.Machine{Name: "heaven", Status: model.StatusRunning}
	ms := []*model.Machine{heaven, {Name: "mini", Status: model.StatusStopped}}
	now := time.Now().Unix()
	type tc struct {
		name      string
		seen      map[string]place
		answers   map[string][]Session
		maybe     map[string]string
		restoring bool
		want      *Elsewhere
	}
	for _, c := range []tc{
		{name: "running on a machine", restoring: true,
			answers: map[string][]Session{"heaven": {running("heaven", "claude-rubi", convX, "/home/t/rubi")}},
			want:    &Elsewhere{SID: convX, Machine: "heaven", Session: "claude-rubi", Path: "/home/t/rubi", Live: true}},
		{name: "running on a machine, picked up on purpose",
			answers: map[string][]Session{"heaven": {running("heaven", "claude-rubi", convX, "/home/t/rubi")}},
			want:    &Elsewhere{SID: convX, Machine: "heaven", Session: "claude-rubi", Path: "/home/t/rubi", Live: true}},
		{name: "running in another session here", restoring: true,
			answers: map[string][]Session{LocalMachine: {running(LocalMachine, "claude-rubi", convX, "/Users/t/rubi")}},
			want:    &Elsewhere{SID: convX, Machine: LocalMachine, Session: "claude-rubi", Path: "/Users/t/rubi", Live: true}},
		{name: "its own session doesn't count", restoring: true,
			answers: map[string][]Session{LocalMachine: {running(LocalMachine, "claude-me", convX, "/Users/t/rubi")}}},
		{name: "a machine no longer saved doesn't count", restoring: true,
			answers: map[string][]Session{"box": {running("box", "claude-rubi", convX, "/home/t/rubi")}}},
		{name: "Claude ended there", restoring: true,
			answers: map[string][]Session{"heaven": {{Machine: "heaven", Name: "claude-rubi", SID: convX, Claude: true, Command: "zsh"}}}},
		{name: "as last seen (stale) isn't running", restoring: true,
			answers: map[string][]Session{"heaven": {{Machine: "heaven", Name: "claude-rubi", SID: convX, Claude: true, Agent: "claude", Command: "claude", Stale: true}}}},
		{name: "went on on the machine, which isn't answering", restoring: true,
			seen: map[string]place{LocalMachine: {Session: "claude-me", At: now - 15}, "heaven": {Session: "claude-rubi", Path: "/home/t/rubi", At: now - 10}},
			want: &Elsewhere{SID: convX, Machine: "heaven", Session: "claude-rubi", Path: "/home/t/rubi", At: now - 10, Unsure: true}},
		{name: "ran in both at once, the machine answers and it ended there", restoring: true,
			seen:    map[string]place{LocalMachine: {Session: "claude-me", At: now - 5}, "heaven": {Session: "claude-rubi", Path: "/home/t/rubi", At: now - 12}},
			answers: map[string][]Session{"heaven": {}},
			want:    &Elsewhere{SID: convX, Machine: "heaven", Session: "claude-rubi", Path: "/home/t/rubi", At: now - 12}},
		{name: "its session there runs another conversation now", restoring: true,
			seen:    map[string]place{"heaven": {Session: "claude-rubi", Path: "/home/t/rubi", At: now - 600}},
			answers: map[string][]Session{"heaven": {running("heaven", "claude-rubi", convY, "/home/t/rubi")}},
			want:    &Elsewhere{SID: convX, Machine: "heaven", Path: "/home/t/rubi", At: now - 600}},
		{name: "went on on a stopped machine", restoring: true,
			seen: map[string]place{"mini": {Session: "claude-x", Path: "/Users/t/x", At: now - 60}},
			want: &Elsewhere{SID: convX, Machine: "mini", Session: "claude-x", Path: "/Users/t/x", At: now - 60}},
		{name: "went on there, picked up here on purpose",
			seen: map[string]place{"heaven": {Session: "claude-rubi", At: now - 10}}},
		{name: "came back here since", restoring: true,
			seen:    map[string]place{LocalMachine: {Session: "claude-me", At: now - 60}, "heaven": {Session: "claude-rubi", At: now - 3600}},
			answers: map[string][]Session{"heaven": {}}},
		{name: "a synced machine that isn't answering", restoring: true,
			maybe: map[string]string{"heaven": "/home/t/rubi"},
			want:  &Elsewhere{SID: convX, Machine: "heaven", Path: "/home/t/rubi", Unsure: true}},
		{name: "a synced machine that says it isn't there", restoring: true,
			maybe: map[string]string{"heaven": "/home/t/rubi"}, answers: map[string][]Session{"heaven": {}}},
		{name: "a synced machine not answering, picked up on purpose",
			maybe: map[string]string{"heaven": "/home/t/rubi"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := elsewhere(convX, "claude-me", ms, c.seen, c.answers, c.maybe, c.restoring)
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
			if got != nil && got.Why() == "" {
				t.Fatal("no reason given")
			}
		})
	}
}

// Where conversations run is written down, and is known again in a new process (after the
// Mac restarted): stale and stopped Claudes don't count.
func TestPlacesOutlastARestart(t *testing.T) {
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	forgetWhere()
	t.Cleanup(forgetWhere)
	NoteSessions("heaven", []Session{
		running("heaven", "claude-rubi", convX, "/home/t/rubi"),
		{Machine: "heaven", Name: "claude-old", SID: convY, Claude: true, Command: "zsh"},
	})
	NoteSessions(LocalMachine, []Session{{Machine: LocalMachine, Name: "claude-y", SID: convY, Claude: true, Agent: "claude", Command: "claude", Stale: true}})
	forgetWhere()
	got := placesOf(convX)
	if p := got["heaven"]; p.Session != "claude-rubi" || p.Path != "/home/t/rubi" || time.Since(time.Unix(p.At, 0)) > time.Minute {
		t.Fatalf("heaven's: %+v", got)
	}
	if len(placesOf(convY)) != 0 {
		t.Fatalf("a Claude that isn't running was noted: %+v", placesOf(convY))
	}
	// An older sighting written by another window doesn't replace a newer one.
	if err := writePlaces(placeBook{convX: {"heaven": {Session: "claude-older", At: 1}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if p := placesOf(convX)["heaven"]; p.Session != "claude-rubi" {
		t.Fatalf("an older sighting won: %+v", p)
	}
}

// Opening a pane on this computer whose session is gone doesn't resume a conversation that is
// running on a machine or went on there; one that came back here is resumed as before. Runs
// against a tmux server of the test's own; skipped where tmux isn't installed.
func TestLocalPaneNotResumedElsewhere(t *testing.T) {
	if LocalTmux() == "" {
		t.Skip("tmux is not installed")
	}
	root := t.TempDir()
	t.Setenv("SKYBUILD_HOME", root)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("SKY_TMUX_SOCKET", fmt.Sprintf("skytest-else-%d", os.Getpid()))
	ctx := context.Background()
	t.Cleanup(func() { _, _ = localSh(ctx, "tmux kill-server 2>/dev/null; true") })
	forgetWhere()
	t.Cleanup(forgetWhere)
	var mu sync.Mutex
	heaven := struct {
		list []Session
		err  error
		n    int
	}{err: errors.New("heaven isn't answering")}
	old := askSessions
	askSessions = func(ctx context.Context, e *Engine, machine string) ([]Session, error) {
		mu.Lock()
		defer mu.Unlock()
		heaven.n++
		return heaven.list, heaven.err
	}
	t.Cleanup(func() { askSessions = old })
	if err := config.Update(func(c *config.Config) error {
		c.Put(&model.Machine{Name: "heaven", Provider: model.ProviderSSH, Host: "heaven.invalid", User: "t", Status: model.StatusRunning})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := localSh(ctx, "tmux new-session -d -s other -c "+dir); err != nil {
		t.Fatal(err)
	}
	e := New()
	restarted := time.Now().Unix() - 3600 // last seen before this tmux server started: the Mac restarted
	open := func(session string, o AttachOptions) *Elsewhere {
		t.Helper()
		_, err := e.LocalAttachArgs(session, o)
		var w *ElsewhereError
		if errors.As(err, &w) {
			return &w.Elsewhere
		}
		if err != nil {
			t.Fatal(err)
		}
		return nil
	}

	// Running on heaven (the poll just said so): not resumed here, on a restore or on purpose.
	NoteSessions("heaven", []Session{running("heaven", "claude-rubi", convX, "/home/t/rubi")})
	for _, seen := range []int64{restarted, 0} {
		if w := open("claude-x", AttachOptions{Dir: dir, Resume: convX, Seen: seen}); w == nil || !w.Live || w.Machine != "heaven" || w.Session != "claude-rubi" {
			t.Fatalf("seen %d: running on heaven: %+v", seen, w)
		}
	}
	// Moved back here on purpose a moment after it stopped there: heaven says so when asked.
	const back = "828043b4-1111-4222-8333-444455556666"
	NoteSessions("heaven", []Session{running("heaven", "claude-rubi", convX, "/home/t/rubi"), running("heaven", "claude-core", back, "/home/t/core")})
	mu.Lock()
	heaven.list, heaven.err = []Session{running("heaven", "claude-rubi", convX, "/home/t/rubi")}, nil
	mu.Unlock()
	if w := open("claude-back", AttachOptions{Dir: dir, Resume: back}); w != nil {
		t.Fatalf("moved back here after it stopped on heaven: %+v", w)
	}
	mu.Lock()
	heaven.list, heaven.err = nil, errors.New("heaven isn't answering")
	mu.Unlock()
	// "The latest conversation in the folder" is the same one.
	proj := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", encodeProject(dir))
	os.MkdirAll(proj, 0o700)
	os.WriteFile(filepath.Join(proj, convY+".jsonl"), []byte("{}\n"), 0o600)
	os.Chtimes(filepath.Join(proj, convY+".jsonl"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	os.WriteFile(filepath.Join(proj, convX+".jsonl"), []byte("{}\n"), 0o600)
	if w := open("claude-x", AttachOptions{Dir: dir, Resume: "continue", Seen: restarted}); w == nil || w.SID != convX {
		t.Fatalf("--continue picks up the conversation running on heaven: %+v", w)
	}
	// A session that is still here is only attached to: nothing is resumed.
	if w := open("other", AttachOptions{Dir: dir, Resume: convX, Seen: restarted}); w != nil {
		t.Fatalf("attaching to a session that is there: %+v", w)
	}

	// After a restart (a new process), heaven not answering: it was last seen running there.
	forgetWhere()
	if w := open("claude-x", AttachOptions{Dir: dir, Resume: convX, Seen: restarted}); w == nil || w.Machine != "heaven" || w.Session != "claude-rubi" || !w.Unsure {
		t.Fatalf("went on on heaven, which isn't answering: %+v", w)
	}
	// Picked up again on purpose it is resumed: nothing says it is running anywhere.
	if w := open("claude-x2", AttachOptions{Dir: dir, Resume: convX}); w != nil {
		t.Fatalf("picked up on purpose: %+v", w)
	}

	// A conversation that came back here since it ran on heaven is resumed here.
	forgetWhere()
	if err := writePlaces(placeBook{convY: {"heaven": {Session: "claude-y", At: time.Now().Unix() - 7200}, LocalMachine: {Session: "claude-y", At: time.Now().Unix() - 60}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	heaven.list, heaven.err = []Session{}, nil
	mu.Unlock()
	if w := open("claude-y", AttachOptions{Dir: dir, Resume: convY, Seen: restarted}); w != nil {
		t.Fatalf("came back here: %+v", w)
	}

	// The folder is kept in sync with heaven: not resumed until heaven says it isn't there.
	forgetWhere()
	const sid = "38744e9a-1111-4222-8333-444455556666"
	b, _ := json.Marshal([]SyncedFolder{{ID: "heaven-1", Machine: "heaven", Local: dir, Remote: "/home/t/x"}})
	os.MkdirAll(filepath.Join(root, "state"), 0o700)
	if err := os.WriteFile(filepath.Join(root, "state", "synced.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	heaven.list, heaven.err = nil, errors.New("heaven isn't answering")
	mu.Unlock()
	if w := open("claude-z", AttachOptions{Dir: dir, Resume: sid, Seen: restarted}); w == nil || !w.Unsure || w.Machine != "heaven" || w.Path != "/home/t/x" || w.Session != "" {
		t.Fatalf("synced with heaven, which isn't answering: %+v", w)
	}
	forgetWhere() // a while later
	mu.Lock()
	heaven.list, heaven.err = []Session{}, nil
	mu.Unlock()
	if w := open("claude-z", AttachOptions{Dir: dir, Resume: sid, Seen: restarted}); w != nil {
		t.Fatalf("heaven says it isn't there: %+v", w)
	}

	// Two panes bringing back the same conversation here: the second shows the first's.
	if w := open("claude-twin", AttachOptions{Dir: dir, Resume: sid, Seen: restarted}); w == nil || !w.Live || w.Machine != LocalMachine || w.Session != "claude-z" {
		t.Fatalf("a second pane on the same conversation: %+v", w)
	}
}
