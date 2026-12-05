package control

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"skybuild/internal/engine"
	"skybuild/internal/panes"
)

// fakeWin is a Lungo window for tests: it keeps its tabs the simple way (a tab's panes side by
// side, or stacked when asked) and notes every request.
type fakeWin struct {
	mu   sync.Mutex
	w    panes.Window
	reqs []panes.Request
	seq  int
}

func newFakeWin(t *testing.T, pid int, id string, front bool) *fakeWin {
	t.Helper()
	ln, err := panes.Listen(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeWin{w: panes.Window{ID: id, Pid: pid, Front: front, Shown: true, Ready: true, View: "sessions"}}
	go panes.Serve(context.Background(), ln, f.answer)
	return f
}

func (f *fakeWin) key() string { f.seq++; return "t" + strconv.Itoa(f.seq) }

// tab adds a tab of panes ("machine/session" each) and gives their keys.
func (f *fakeWin) tab(sessions ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ps []panes.Pane
	for _, s := range sessions {
		m, n, _ := strings.Cut(s, "/")
		ps = append(ps, panes.Pane{Key: f.key(), Kind: "session", Machine: m, Session: n, Title: n})
	}
	f.addTab(ps, "row")
	var keys []string
	for _, p := range ps {
		keys = append(keys, p.Key)
	}
	return keys
}

func (f *fakeWin) addTab(ps []panes.Pane, dir string) string {
	id := "g" + strconv.Itoa(len(f.w.Tabs)+100)
	t := panes.Tab{ID: id, Focus: ps[0].Key, Panes: ps}
	f.w.Tabs = append(f.w.Tabs, t)
	f.relayout(len(f.w.Tabs)-1, dir)
	if f.w.Active == "" {
		f.w.Active, f.w.Focused = id, ps[0].Key
	}
	return id
}

func (f *fakeWin) relayout(i int, dir string) {
	t := &f.w.Tabs[i]
	if len(t.Panes) == 1 {
		t.Layout = panes.Layout{Pane: t.Panes[0].Key}
		return
	}
	t.Layout = panes.Layout{Dir: dir}
	for _, p := range t.Panes {
		t.Layout.Children = append(t.Layout.Children, panes.Layout{Pane: p.Key})
	}
}

// take removes a pane, and its tab with its last one.
func (f *fakeWin) take(key string) (panes.Pane, bool) {
	for i := range f.w.Tabs {
		for j, p := range f.w.Tabs[i].Panes {
			if p.Key != key {
				continue
			}
			f.w.Tabs[i].Panes = slices.Delete(f.w.Tabs[i].Panes, j, j+1)
			if len(f.w.Tabs[i].Panes) == 0 {
				f.w.Tabs = slices.Delete(f.w.Tabs, i, i+1)
			} else {
				f.relayout(i, "row")
			}
			return p, true
		}
	}
	return panes.Pane{}, false
}

func (f *fakeWin) bySession(m, s string) (panes.Pane, bool) {
	for _, t := range f.w.Tabs {
		for _, p := range t.Panes {
			if p.Machine == m && p.Session == s {
				return p, true
			}
		}
	}
	return panes.Pane{}, false
}

// put places a pane beside another (or as a tab of its own).
func (f *fakeWin) put(p panes.Pane, nextTo, side string) {
	if nextTo == "" {
		f.addTab([]panes.Pane{p}, "row")
		return
	}
	for i := range f.w.Tabs {
		for _, q := range f.w.Tabs[i].Panes {
			if q.Key == nextTo {
				f.w.Tabs[i].Panes = append(f.w.Tabs[i].Panes, p)
				dir := "row"
				if side == "below" || side == "above" {
					dir = "col"
				}
				f.relayout(i, dir)
				return
			}
		}
	}
}

func (f *fakeWin) answer(_ context.Context, r panes.Request) panes.Reply {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	key := r.Pane
	nextTo := r.NextTo
	if nextTo == "" && r.Tab != "" {
		for _, t := range f.w.Tabs {
			if t.ID == r.Tab {
				nextTo = t.Focus
			}
		}
	}
	switch r.Op {
	case "list":
	case "open":
		p, ok := f.bySession(r.Machine, r.Session)
		if ok && nextTo == "" {
			key = p.Key
			break
		}
		if ok {
			f.take(p.Key)
		} else {
			p = panes.Pane{Key: f.key(), Kind: "session", Machine: r.Machine, Session: r.Session, Title: r.Session}
		}
		f.put(p, nextTo, r.Side)
		key = p.Key
	case "move":
		p, ok := f.take(r.Pane)
		if !ok {
			return panes.Reply{Error: "there's no pane " + r.Pane + " in this window"}
		}
		f.put(p, nextTo, r.Side)
	case "release", "close":
		if _, ok := f.take(r.Pane); !ok {
			return panes.Reply{Error: "there's no pane " + r.Pane + " in this window"}
		}
	case "focus":
		f.w.Focused = r.Pane
	case "group":
		var ps []panes.Pane
		for _, s := range r.Sessions {
			p, ok := f.bySession(s.Machine, s.Session)
			if ok {
				f.take(p.Key)
			} else {
				p = panes.Pane{Key: f.key(), Kind: "session", Machine: s.Machine, Session: s.Session, Title: s.Session}
			}
			ps = append(ps, p)
		}
		f.addTab(ps, "row")
		key = ps[0].Key
	}
	w := f.w
	w.Tabs = slices.Clone(f.w.Tabs)
	return panes.Reply{OK: true, Pane: key, Window: &w}
}

func (f *fakeWin) asked() []panes.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []panes.Request
	for _, r := range f.reqs {
		if r.Op != "list" {
			out = append(out, r)
		}
	}
	f.reqs = nil
	return out
}

// shortSkyHome is a SKYBUILD_HOME short enough for socket paths.
func shortSkyHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("SKYBUILD_HOME", dir)
	return dir
}

func paneCaller(t *testing.T, who Caller) func(name string, a map[string]any) (string, bool) {
	c := New(engine.New(), "test")
	h := c.For(who)
	return func(name string, a map[string]any) (string, bool) {
		t.Helper()
		raw, _ := json.Marshal(a)
		r := h.Call(context.Background(), name, raw)
		var b strings.Builder
		for _, x := range r.Content {
			b.WriteString(x.Text)
		}
		return b.String(), r.IsError
	}
}

func TestPanesWithoutLungo(t *testing.T) {
	home := shortSkyHome(t)
	call := paneCaller(t, Caller{Machine: engine.LocalMachine})
	if out, isErr := call("panes", nil); !isErr || out != "Lungo isn't open on the Mac" {
		t.Fatalf("no Lungo: %q %v", out, isErr)
	}
	// A Lungo from before pane requests: its windows have records, no sockets.
	os.MkdirAll(filepath.Join(home, "windows"), 0o700)
	os.WriteFile(filepath.Join(home, "windows", strconv.Itoa(os.Getpid())+".json"), []byte(`{"id":"main"}`), 0o600)
	if out, isErr := call("pane_focus", map[string]any{"pane": "main:t1"}); !isErr || !strings.Contains(out, "next Lungo update") {
		t.Fatalf("an old Lungo: %q %v", out, isErr)
	}
}

func TestPaneTools(t *testing.T) {
	home := shortSkyHome(t)
	main := newFakeWin(t, 999991, "main", false)
	other := newFakeWin(t, 999992, "w1a2b3c", true)
	os.WriteFile(filepath.Join(home, "windows", "999993.sock"), nil, 0o600) // a window that crashed
	mk := main.tab("heaven/claude-api", "@local/shell-ab12")
	ok := other.tab("@local/claude-x")
	me := Caller{Machine: engine.LocalMachine, Session: "claude-x"}
	call := paneCaller(t, me)
	want := func(out string, isErr bool, parts ...string) {
		t.Helper()
		if isErr {
			t.Fatalf("error: %s", out)
		}
		for _, p := range parts {
			if !strings.Contains(out, p) {
				t.Fatalf("%q not in:\n%s", p, out)
			}
		}
	}
	fail := func(out string, isErr bool, part string) {
		t.Helper()
		if !isErr || !strings.Contains(out, part) {
			t.Fatalf("want an error with %q, got %v: %s", part, isErr, out)
		}
	}

	out, isErr := call("panes", nil)
	want(out, isErr, "2 Lungo windows", "Window main (1 tab)", "Window w1a2b3c (the person is in it, 1 tab)", // the crashed one is left out
		"- tab main:g100 (in front): row(t1, t2)", "main:t1 · heaven/claude-api", "main:t2 · mac/shell-ab12", "w1a2b3c:t1 · mac/claude-x · focused · ← you")
	if strings.Index(out, "Window main") > strings.Index(out, "Window w1a2b3c") {
		t.Fatalf("main first:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "windows", "999993.sock")); !os.IsNotExist(err) {
		t.Fatal("the crashed window's socket stays")
	}

	// Focus a pane by its session: its window does it and comes forward.
	out, isErr = call("pane_focus", map[string]any{"pane": "heaven/claude-api"})
	want(out, isErr, "main:t1 (heaven/claude-api) is in front now")
	if r := main.asked(); len(r) != 1 || r[0].Op != "focus" || r[0].Pane != mk[0] || !r[0].Raise {
		t.Fatalf("focus asked: %+v", r)
	}

	// Shown already, no place given: it stays.
	out, isErr = call("pane_open", map[string]any{"session": "heaven/claude-api"})
	want(out, isErr, "is open already as main:t1")
	if r := main.asked(); len(r) != 0 {
		t.Fatalf("nothing to do, but asked: %+v", r)
	}

	// Beside me, from another window: released there, opened here, quietly.
	out, isErr = call("pane_open", map[string]any{"session": "claude-api", "next_to": "me", "side": "below"})
	want(out, isErr, "Moved heaven/claude-api as w1a2b3c:t2, below w1a2b3c:t1", "col(t1, t2)", "focus stayed")
	if r := main.asked(); len(r) != 1 || r[0].Op != "release" || r[0].Pane != mk[0] {
		t.Fatalf("released: %+v", r)
	}
	if r := other.asked(); len(r) != 1 || r[0].Op != "open" || r[0].Machine != "heaven" || r[0].Session != "claude-api" || r[0].NextTo != ok[0] || r[0].Side != "below" || r[0].Focus {
		t.Fatalf("opened: %+v", r)
	}

	// Moving within its window: out of its split into a tab of its own.
	out, isErr = call("pane_move", map[string]any{"pane": "w1a2b3c:t2"})
	want(out, isErr, "Moved w1a2b3c:t2 in a tab of its own")
	if r := other.asked(); len(r) != 1 || r[0].Op != "move" || r[0].Pane != "t2" || r[0].NextTo != "" || r[0].Tab != "" {
		t.Fatalf("move: %+v", r)
	}
	out, isErr = call("pane_move", map[string]any{"pane": "main:t2"})
	want(out, isErr, "in a tab of its own already")

	// Into a tab of another window, focused.
	out, isErr = call("pane_move", map[string]any{"pane": "mac/shell-ab12", "tab": "w1a2b3c:g100", "focus": true})
	want(out, isErr, "Moved mac/shell-ab12 as w1a2b3c:t3, in tab w1a2b3c:g100", "It's in front now")
	if r := other.asked(); len(r) != 1 || r[0].Op != "open" || r[0].Tab != "g100" || !r[0].Focus || !r[0].Raise {
		t.Fatalf("into a tab: %+v", r)
	}
	if r := main.asked(); len(r) != 1 || r[0].Op != "release" || r[0].Pane != mk[1] {
		t.Fatalf("released from main: %+v", r)
	}

	// Side by side in one tab: the first one's window gets it.
	out, isErr = call("pane_group", map[string]any{"panes": []string{"me", "heaven/claude-api"}})
	want(out, isErr, "Put mac/claude-x, heaven/claude-api side by side in a new tab in window w1a2b3c")
	if r := other.asked(); len(r) != 1 || r[0].Op != "group" || len(r[0].Sessions) != 2 || r[0].Sessions[0] != (panes.Session{Machine: "@local", Session: "claude-x"}) {
		t.Fatalf("group: %+v", r)
	}

	// Close only the pane: the session goes on.
	out, isErr = call("pane_close", map[string]any{"pane": "heaven/claude-api"})
	want(out, isErr, "Its session heaven/claude-api keeps running")
	if r := other.asked(); len(r) != 1 || r[0].Op != "close" {
		t.Fatalf("close: %+v", r)
	}

	// Into a new window.
	out, isErr = call("pane_move", map[string]any{"pane": "me", "window": "new"})
	want(out, isErr, "into a new Lungo window")
	if r := other.asked(); len(r) != 1 || r[0].Op != "move" || !r[0].NewWindow {
		t.Fatalf("new window: %+v", r)
	}

	// What's wrong is said plainly.
	out, isErr = call("pane_focus", map[string]any{"pane": "nothing-like-it"})
	fail(out, isErr, "no pane in Lungo shows")
	out, isErr = call("pane_move", map[string]any{"pane": "me", "window": "elsewhere"})
	fail(out, isErr, "there are: main, w1a2b3c")
	out, isErr = call("pane_move", map[string]any{"pane": "me", "next_to": "me"})
	fail(out, isErr, "the pane itself")
	out, isErr = call("pane_open", map[string]any{"session": "claude-x", "side": "diagonal"})
	fail(out, isErr, "side is right, left, below or above")
	out, isErr = call("pane_open", map[string]any{"session": "claude-x", "new": "shell"})
	fail(out, isErr, "not both")
	out, isErr = call("pane_group", map[string]any{"panes": []string{"me"}})
	fail(out, isErr, "at least two")
	out, isErr = call("pane_move", map[string]any{"pane": "main:t9"})
	fail(out, isErr, `no pane in Lungo shows "main:t9"`)

	if log, _ := os.ReadFile(filepath.Join(home, "logs", "control.log")); !strings.Contains(string(log), "pane_group") || !strings.Contains(string(log), "mac/claude-x pane_close") {
		t.Fatalf("the log: %s", log)
	}
}

// Sessions no pane shows yet, and new ones, on this Mac's tmux (a server of the test's own).
func TestPaneOpenSessions(t *testing.T) {
	if engine.LocalTmux() == "" {
		t.Skip("no tmux")
	}
	shortSkyHome(t)
	sock := fmt.Sprintf("lungo-panes-test-%d", os.Getpid())
	t.Setenv("SKY_TMUX_SOCKET", sock)
	tm := engine.LocalTmux()
	work := t.TempDir()
	if out, err := exec.Command(tm, "-L", sock, "new-session", "-d", "-s", "demo", "-c", work).CombinedOutput(); err != nil {
		t.Fatalf("tmux: %v %s", err, out)
	}
	path, _ := exec.Command(tm, "-L", sock, "display-message", "-p", "#{socket_path}").Output()
	t.Cleanup(func() {
		exec.Command(tm, "-L", sock, "kill-server").Run()
		if p := strings.TrimSpace(string(path)); p != "" {
			os.Remove(p)
		}
	})
	win := newFakeWin(t, 999994, "main", true)
	call := paneCaller(t, Caller{Machine: engine.LocalMachine})

	out, isErr := call("pane_open", map[string]any{"session": "mac/demo", "focus": true})
	if isErr || !strings.Contains(out, "Opened mac/demo as main:t1") {
		t.Fatalf("open: %s", out)
	}
	if r := win.asked(); len(r) != 1 || r[0].Machine != engine.LocalMachine || r[0].Session != "demo" || !r[0].Raise {
		t.Fatalf("asked: %+v", r)
	}

	out, isErr = call("pane_open", map[string]any{"new": "shell", "folder": work, "prompt": "echo hi"})
	if isErr || !strings.Contains(out, "Started mac/shell-"+filepath.Base(work)) || !strings.Contains(out, "a shell running echo hi") || !strings.Contains(out, "as main:t2") {
		t.Fatalf("new: %s", out)
	}
	if r := win.asked(); len(r) != 1 || !strings.HasPrefix(r[0].Session, "shell-") {
		t.Fatalf("asked: %+v", r)
	}
	if err := exec.Command(tm, "-L", sock, "has-session", "-t", "=shell-"+filepath.Base(work)).Run(); err != nil {
		t.Fatalf("the new session isn't there: %v", err)
	}
	out, isErr = call("pane_open", map[string]any{"session": "no-such-session"})
	if !isErr || !strings.Contains(out, "there's no session") {
		t.Fatalf("missing: %s", out)
	}
}
