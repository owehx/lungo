// Package panes is the way agents reach Lungo's windows: which sessions each window shows as
// panes, in which tabs, side by side or stacked, and changes to that (open, move, group, close,
// focus). Every running Lungo window (each its own process) listens on a socket of its own,
// ~/.skybuild/windows/<pid>.sock (0600), and answers one request per connection: a line of
// JSON in, a line of JSON out. lungo-control's pane tools (sky mcp) are the client.
//
// The window passes each request on to its page, which does it with the store's own actions
// (desktop/panetools.go, frontend lib/agentpanes.ts). Closing a pane never ends its session.
package panes

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"skybuild/internal/paths"
)

// Dir is where the windows' sockets are (next to their <pid>.json records).
func Dir() string { return filepath.Join(paths.Root(), "windows") }

// Socket is where the window running as pid takes requests.
func Socket(pid int) string { return filepath.Join(Dir(), strconv.Itoa(pid)+".sock") }

// Request is one thing asked of a window. Panes and tabs are named by their keys in that
// window (t3, g2); machines as the engine names them ("@local" for this Mac).
type Request struct {
	Op string `json:"op"` // list, open, move, group, close, release, focus

	Pane     string    `json:"pane,omitempty"`     // move, close, release, focus: the pane
	Machine  string    `json:"machine,omitempty"`  // open: the session to show
	Session  string    `json:"session,omitempty"`  //
	Sessions []Session `json:"sessions,omitempty"` // group: the sessions to put side by side

	// Where (open, move): beside a pane (NextTo), else beside the focused pane of a tab (Tab),
	// else a tab of its own; or a window of its own (NewWindow). Side: right (default), left,
	// below or above.
	NextTo    string `json:"nextTo,omitempty"`
	Tab       string `json:"tab,omitempty"`
	Side      string `json:"side,omitempty"`
	NewWindow bool   `json:"newWindow,omitempty"`

	// Focus: it becomes the pane in front of its window. Otherwise the person's focus stays
	// where it was. Raise also brings the window forward.
	Focus bool `json:"focus,omitempty"`
	Raise bool `json:"raise,omitempty"`
}

// Session names a session on a device.
type Session struct {
	Machine string `json:"machine"`
	Session string `json:"session"`
}

// Reply is a window's answer: the window as it is now, and the pane the request was about.
type Reply struct {
	OK     bool    `json:"ok"`
	Error  string  `json:"error,omitempty"`
	Pane   string  `json:"pane,omitempty"`
	Window *Window `json:"window,omitempty"`
}

// Window is one Lungo window and what it shows.
type Window struct {
	ID        string `json:"id"`  // set by the app
	Pid       int    `json:"pid"` // set by the app
	Primary   bool   `json:"primary,omitempty"`
	Front     bool   `json:"front,omitempty"` // has the keyboard: the window the person is in
	Shown     bool   `json:"shown,omitempty"` // on screen (not minimised, covered or on another Space)
	Ready     bool   `json:"ready,omitempty"` // its tabs are back after a start
	View      string `json:"view,omitempty"`  // what the window shows: sessions, machines, settings…
	Workspace string `json:"workspace,omitempty"`
	Active    string `json:"active,omitempty"`  // the tab in front
	Focused   string `json:"focused,omitempty"` // the pane in front
	Tabs      []Tab  `json:"tabs"`
}

// Tab is an entry in a window's tab bar: one pane, or several split.
type Tab struct {
	ID        string `json:"id"`
	Layout    Layout `json:"layout"`
	Focus     string `json:"focus"` // its focused pane
	Zoom      bool   `json:"zoom,omitempty"`
	Pinned    bool   `json:"pinned,omitempty"`
	Workspace string `json:"ws,omitempty"`
	Panes     []Pane `json:"panes"`
}

// Layout is how a tab's panes are split: a pane, or a row (side by side) or col (stacked).
type Layout struct {
	Pane     string    `json:"pane,omitempty"`
	Dir      string    `json:"dir,omitempty"`
	Children []Layout  `json:"children,omitempty"`
	Sizes    []float64 `json:"sizes,omitempty"`
}

// String is the layout as a line: row(t1, col(t2, t3)).
func (l Layout) String() string {
	if l.Pane != "" || len(l.Children) == 0 {
		return l.Pane
	}
	parts := make([]string, len(l.Children))
	for i, c := range l.Children {
		parts[i] = c.String()
	}
	return l.Dir + "(" + strings.Join(parts, ", ") + ")"
}

// Pane is one terminal in a window.
type Pane struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`              // session, shell, local, joined
	Machine string `json:"machine,omitempty"` // where its session is ("@local": this Mac); none without one
	Session string `json:"session,omitempty"`
	Title   string `json:"title,omitempty"`
	Folder  string `json:"folder,omitempty"`
	Claude  bool   `json:"claude,omitempty"`
	Agent   string `json:"agent,omitempty"`
	State   string `json:"state,omitempty"` // "" attached; connecting, ended, or what went wrong
}

// ---------- the window's side ----------

// Listen opens the socket of the window running as pid (one left by an earlier process with
// that pid goes first). Only its owner can reach it.
func Listen(pid int) (net.Listener, error) {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return nil, err
	}
	p := Socket(pid)
	os.Remove(p)
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(p, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Serve answers requests on ln until it closes: one per connection.
func Serve(ctx context.Context, ln net.Listener, answer func(context.Context, Request) Reply) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			line, err := bufio.NewReaderSize(conn, 1<<16).ReadBytes('\n')
			if err != nil && len(line) == 0 {
				return
			}
			conn.SetReadDeadline(time.Time{})
			var req Request
			var rep Reply
			if err := json.Unmarshal(line, &req); err != nil {
				rep = Reply{Error: "bad request: " + err.Error()}
			} else {
				rep = answer(ctx, req)
			}
			b, _ := json.Marshal(rep)
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			conn.Write(append(b, '\n'))
		}()
	}
}

// ---------- the client's side ----------

// Endpoint is a running window's socket.
type Endpoint struct {
	Pid  int
	Path string
}

// ErrNotOpen: no Lungo window is open (on this Mac, in this SKYBUILD_HOME).
var ErrNotOpen = errors.New("Lungo isn't open on the Mac")

// ErrTooOld: Lungo is open, but no window of it takes pane requests: a version from before them.
var ErrTooOld = errors.New("Lungo is open, but its version can't be asked about panes yet (that comes with the next Lungo update)")

// Endpoints are the sockets of the windows running now, oldest window first. A socket whose
// window is gone is cleared away.
func Endpoints() ([]Endpoint, error) {
	entries, _ := os.ReadDir(Dir())
	var out []Endpoint
	records := false
	for _, e := range entries {
		name := e.Name()
		if pid, err := strconv.Atoi(strings.TrimSuffix(name, ".json")); err == nil && strings.HasSuffix(name, ".json") && alive(pid) {
			records = true
		}
		pid, err := strconv.Atoi(strings.TrimSuffix(name, ".sock"))
		if err != nil || !strings.HasSuffix(name, ".sock") {
			continue
		}
		out = append(out, Endpoint{Pid: pid, Path: filepath.Join(Dir(), name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pid < out[j].Pid })
	if len(out) == 0 {
		if records {
			return nil, ErrTooOld
		}
		return nil, ErrNotOpen
	}
	return out, nil
}

// Ask sends a request to a window and waits for its answer.
func Ask(ctx context.Context, ep Endpoint, req Request) (Reply, error) {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	conn, err := d.DialContext(dctx, "unix", ep.Path)
	cancel()
	if err != nil {
		if !alive(ep.Pid) {
			os.Remove(ep.Path) // left by a window that crashed
		}
		return Reply{}, errGone
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	b, _ := json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return Reply{}, err
	}
	line, err := bufio.NewReaderSize(conn, 1<<20).ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return Reply{}, ctx.Err()
		}
		return Reply{}, errors.New("the window didn't answer")
	}
	var rep Reply
	if err := json.Unmarshal(line, &rep); err != nil {
		return Reply{}, err
	}
	return rep, nil
}

// errGone: the window's socket is there but nobody answers (it quit, or is quitting).
var errGone = errors.New("that window has closed")

// IsGone tells a window that has closed from one that answered with an error.
func IsGone(err error) bool { return errors.Is(err, errGone) }

func alive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return runtime.GOOS == "windows" || p.Signal(syscall.Signal(0)) == nil
}
