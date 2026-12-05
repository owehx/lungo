package panes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// shortHome gives the test a SKYBUILD_HOME short enough for socket paths (macOS allows 104 bytes).
func shortHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("SKYBUILD_HOME", dir)
	return dir
}

func TestAskAWindow(t *testing.T) {
	shortHome(t)
	if _, err := Endpoints(); !errors.Is(err, ErrNotOpen) {
		t.Fatalf("no windows: %v", err)
	}
	// A window of a Lungo from before pane requests: a record, no socket.
	os.MkdirAll(Dir(), 0o700)
	rec := filepath.Join(Dir(), strconv.Itoa(os.Getpid())+".json")
	os.WriteFile(rec, []byte(`{"id":"main"}`), 0o600)
	if _, err := Endpoints(); !errors.Is(err, ErrTooOld) {
		t.Fatalf("an old Lungo: %v", err)
	}
	os.Remove(rec)

	const pid = 999991 // no such process: the socket alone says the window is there
	ln, err := Listen(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if fi, err := os.Stat(Socket(pid)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", fi, err)
	}
	var got Request
	go Serve(context.Background(), ln, func(_ context.Context, r Request) Reply {
		got = r
		return Reply{OK: true, Pane: "t2", Window: &Window{Tabs: []Tab{{ID: "g1", Layout: Layout{Dir: "row", Children: []Layout{{Pane: "t1"}, {Dir: "col", Children: []Layout{{Pane: "t2"}, {Pane: "t3"}}}}}}}}}
	})
	eps, err := Endpoints()
	if err != nil || len(eps) != 1 || eps[0].Pid != pid {
		t.Fatalf("endpoints: %v %v", eps, err)
	}
	rep, err := Ask(context.Background(), eps[0], Request{Op: "open", Machine: "@local", Session: "api", NextTo: "t1", Side: "below"})
	if err != nil || !rep.OK || rep.Pane != "t2" || got.Op != "open" || got.Session != "api" || got.Side != "below" {
		t.Fatalf("ask: %+v %v (asked %+v)", rep, err, got)
	}
	if s := rep.Window.Tabs[0].Layout.String(); s != "row(t1, col(t2, t3))" {
		t.Fatalf("layout: %s", s)
	}

	// A socket left by a window that crashed: nobody answers, and it is cleared away.
	stale := Endpoint{Pid: 999992, Path: Socket(999992)}
	os.WriteFile(stale.Path, nil, 0o600)
	if _, err := Ask(context.Background(), stale, Request{Op: "list"}); !IsGone(err) {
		t.Fatalf("stale: %v", err)
	}
	if _, err := os.Stat(stale.Path); !os.IsNotExist(err) {
		t.Fatalf("stale socket kept: %v", err)
	}
}
