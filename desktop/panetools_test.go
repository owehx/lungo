package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"skybuild/internal/panes"
)

// The window's end of the pane tools: a request on its socket goes to the page, and the
// page's answer comes back (here a fake page answers).
func TestPaneDesk(t *testing.T) {
	dir, err := os.MkdirTemp("", "lp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("SKYBUILD_HOME", dir) // socket paths stay short
	d := newPaneDesk()
	var raised atomic.Int32
	page := func(id string, req panes.Request) {
		switch req.Session {
		case "silent": // a page that never answers
			return
		case "garbled":
			go d.answered(id, "{not json", nil)
			return
		}
		rep := panes.Reply{OK: req.Session != "missing", Pane: "t2", Window: &panes.Window{Tabs: []panes.Tab{{ID: "g1"}}}}
		if !rep.OK {
			rep.Error = "there's no such session"
		}
		b, _ := json.Marshal(rep)
		go d.answered(id, string(b), func(w *panes.Window) { w.ID, w.Pid = "w123", os.Getpid() })
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.start(ctx, page, func() { raised.Add(1) }); err != nil {
		t.Fatal(err)
	}
	ep := panes.Endpoint{Pid: os.Getpid(), Path: panes.Socket(os.Getpid())}
	if fi, err := os.Stat(ep.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", fi, err)
	}

	rep, err := panes.Ask(ctx, ep, panes.Request{Op: "open", Machine: "heaven", Session: "api", Raise: true})
	if err != nil || !rep.OK || rep.Pane != "t2" || rep.Window.ID != "w123" || rep.Window.Pid != os.Getpid() || raised.Load() != 1 {
		t.Fatalf("open: %+v %v (raised %d)", rep, err, raised.Load())
	}
	// It didn't work: the window isn't brought forward.
	if rep, _ = panes.Ask(ctx, ep, panes.Request{Op: "open", Session: "missing", Raise: true}); rep.OK || rep.Error != "there's no such session" || raised.Load() != 1 {
		t.Fatalf("missing: %+v (raised %d)", rep, raised.Load())
	}
	if rep, _ = panes.Ask(ctx, ep, panes.Request{Op: "open", Session: "garbled"}); rep.OK || !strings.Contains(rep.Error, "didn't read") {
		t.Fatalf("garbled: %+v", rep)
	}
	was := paneWait
	paneWait = 100 * time.Millisecond
	defer func() { paneWait = was }()
	start := time.Now()
	if rep, _ = panes.Ask(ctx, ep, panes.Request{Op: "list", Session: "silent"}); rep.OK || !strings.Contains(rep.Error, "didn't answer in time") || time.Since(start) > 3*time.Second {
		t.Fatalf("silent: %+v", rep)
	}
	d.mu.Lock()
	left := len(d.waiting)
	d.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d requests still waiting", left)
	}
	// An answer to a request nobody waits for any more goes nowhere.
	d.answered("999", `{"ok":true}`, nil)

	d.stop()
	if _, err := os.Stat(ep.Path); !os.IsNotExist(err) {
		t.Fatalf("socket left after stop: %v", err)
	}
	if _, err := panes.Endpoints(); !errors.Is(err, panes.ErrNotOpen) {
		t.Fatalf("after stop: %v", err)
	}
}

// Only a window in the user's world, or in a world of its own, takes pane requests.
func TestServesPanes(t *testing.T) {
	for _, c := range []struct {
		home, headless, socket string
		want                   bool
	}{
		{"", "", "", true},                     // the app
		{"", "1", "", false},                   // a hidden dev instance among the user's windows
		{"", "", "skybuild-dev", false},        // a dev build on its own tmux server, in the user's home
		{"/tmp/lungo-x", "1", "lungo-x", true}, // a test world of its own
	} {
		t.Setenv("SKYBUILD_HOME", c.home)
		t.Setenv("SKY_HEADLESS", c.headless)
		t.Setenv("SKY_TMUX_SOCKET", c.socket)
		if got := servesPanes(); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
