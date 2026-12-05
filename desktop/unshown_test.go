package main

import (
	"slices"
	"testing"
	"time"

	"skybuild/internal/engine"
)

func claudeOn(machine, name, sid string, made time.Time) engine.Session {
	return engine.Session{Machine: machine, Name: name, Claude: true, Agent: "claude", SID: sid, Created: made}
}

func names(list []engine.Session) []string {
	var out []string
	for _, s := range list {
		out = append(out, s.Machine+"/"+s.Name)
	}
	return out
}

// A Claude session on a machine that no window shows opens in a window by itself, once it
// has gone unshown for a moment, and only once.
func TestAdoptUnshownSession(t *testing.T) {
	restoringHome(t)
	w := &window{id: "wa"}
	now := time.Now()
	made := now.Add(-time.Hour)
	list := []engine.Session{
		claudeOn("heaven", "claude-core", "s1", made),
		claudeOn("heaven", "claude-seen", "s2", made),
		{Machine: "heaven", Name: "shell-1234", Created: made},                            // a shell: no pane needed
		{Machine: engine.LocalMachine, Name: "claude-x", Claude: true, Created: made},     // this computer's
		{Machine: "mini", Name: "claude-y", Claude: true, Stale: true, Created: made},     // as last seen
		{Machine: "heaven", Name: "claude-tty", Claude: true, Attached: 1, Created: made}, // someone has it
		claudeOn("heaven", "claude-twin", "s2", made),                                     // claude-seen's conversation, resumed again
	}
	w.setSessions([]string{"heaven/claude-seen"}, nil)
	if got := w.adopt(list, now); len(got) != 0 {
		t.Fatalf("taken at first sight: %v", names(got))
	}
	if got := w.adopt(list, now.Add(5*time.Second)); len(got) != 0 {
		t.Fatalf("taken before the wait: %v", names(got))
	}
	got := w.adopt(list, now.Add(13*time.Second))
	if !slices.Equal(names(got), []string{"heaven/claude-core"}) {
		t.Fatalf("taken: %v, want heaven/claude-core", names(got))
	}
	if st := readState("wa"); !slices.Contains(st.Sessions, "heaven/claude-core") {
		t.Fatalf("not counted as this window's: %v", st.Sessions)
	}
	if got := w.adopt(list, now.Add(30*time.Second)); len(got) != 0 {
		t.Fatalf("taken twice: %v", names(got))
	}
}

// A session whose pane you closed stays put away until it ends; one made again under the
// same name opens as usual, and so does the closed one once a window shows it again.
func TestClosedSessionStaysAway(t *testing.T) {
	restoringHome(t)
	w := &window{id: "wa"}
	now := time.Now()
	made := now.Add(-time.Hour)
	list := []engine.Session{claudeOn("heaven", "claude-core", "s1", made)}
	noteClosed([]SessionRef{{Machine: "heaven", Session: "claude-core", Created: made.Format(time.RFC3339Nano)}})
	w.adopt(list, now)
	if got := w.adopt(list, now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("a closed session opened again: %v", names(got))
	}
	// Another session under the name: the note was for the old one.
	again := []engine.Session{claudeOn("heaven", "claude-core", "s9", now)}
	w.adopt(again, now.Add(2*time.Minute))
	if got := w.adopt(again, now.Add(3*time.Minute)); len(got) != 1 {
		t.Fatalf("a new session under a closed one's name: %v", names(got))
	}
	if _, held := readClosed()["heaven/claude-core"]; held {
		t.Fatal("the note outlived its session")
	}

	// Shown again from the sidebar: no longer closed on purpose.
	noteClosed([]SessionRef{{Machine: "heaven", Session: "claude-other"}})
	w.setSessions([]string{"heaven/claude-core", "heaven/claude-other"}, nil)
	if _, held := readClosed()["heaven/claude-other"]; held {
		t.Fatal("a session shown again is still held back")
	}
}

// The window to take a session: the one with a pane on its conversation, else the one
// showing that machine's sessions. Others leave it alone.
func TestAdoptPicksWindow(t *testing.T) {
	restoringHome(t)
	now := time.Now()
	made := now.Add(-time.Hour)
	a := &window{id: "wa"}
	a.setSessions([]string{"heaven/claude-1"}, nil)
	(&window{id: "wb"}).setSessions([]string{"heaven/claude-2", "heaven/claude-3"}, nil)
	(&window{id: "wc"}).setSessions([]string{"box/claude-old"}, []string{"conv-moved"})

	list := []engine.Session{
		claudeOn("heaven", "claude-1", "", made),
		claudeOn("heaven", "claude-new", "conv-new", made),     // heaven's sessions are in wb
		claudeOn("heaven", "claude-moved", "conv-moved", made), // wc has a pane on its conversation
	}
	order := []string{"wa", "wb", "wc"}
	running := map[string]bool{"wa": true, "wb": true, "wc": true}
	states := map[string]windowState{"wa": readState("wa"), "wb": readState("wb"), "wc": readState("wc")}
	if got := taker(list[1], order, running, states); got != "wb" {
		t.Errorf("new heaven session goes to %q, want wb", got)
	}
	if got := taker(list[2], order, running, states); got != "wc" {
		t.Errorf("moved conversation goes to %q, want wc (its pane)", got)
	}
	// Window wa takes neither, with wb and wc asking too.
	(&window{id: "wb"}).adopt(nil, now)
	(&window{id: "wc"}).adopt(nil, now)
	a.adopt(list, now)
	later := now.Add(15 * time.Second)
	(&window{id: "wb"}).adopt(nil, later)
	(&window{id: "wc"}).adopt(nil, later)
	if got := a.adopt(list, later); len(got) != 0 {
		t.Fatalf("wa took %v", names(got))
	}
	// wb and wc stop asking (their pages asleep, or closed): wa takes them.
	if got := a.adopt(list, now.Add(time.Minute)); len(got) != 2 {
		t.Fatalf("wa alone took %v, want both", names(got))
	}
	// A window not open (to come back) keeps its sessions but takes none.
	if got := taker(list[1], order, map[string]bool{"wa": true}, states); got != "wa" {
		t.Errorf("with only wa open: %q", got)
	}
}

// Closing a window with its close button puts its sessions away with it.
func TestForgottenWindowsSessionsStayAway(t *testing.T) {
	restoringHome(t)
	w := &window{id: "wb"}
	w.setSessions([]string{"heaven/claude-1", "@local/shell-1"}, nil)
	w.forget()
	c := readClosed()
	if _, ok := c["heaven/claude-1"]; !ok {
		t.Fatalf("closed: %v, want heaven/claude-1", c)
	}
	if _, ok := c["@local/shell-1"]; ok {
		t.Fatal("this computer's sessions aren't noted")
	}
}
