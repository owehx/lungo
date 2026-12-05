package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"skybuild/internal/panes"
)

// Agents place sessions in this window's panes through lungo-control's pane tools (`sky mcp`,
// internal/control): they ask over a socket this window owns (internal/panes), the window
// passes each request on to its page ("panes:ask"), and the page does it with the store's own
// actions and answers (PanesAnswer, from lib/agentpanes.ts).

// paneWait is how long the page has to answer.
var paneWait = 8 * time.Second

// paneDesk takes requests for this window's panes and waits for the page's answers.
type paneDesk struct {
	mu      sync.Mutex
	ask     func(id string, req panes.Request) // passes a request to the page
	raise   func()                             // brings this window forward
	seq     int
	waiting map[string]chan panes.Reply
	ln      net.Listener
}

func newPaneDesk() *paneDesk { return &paneDesk{waiting: map[string]chan panes.Reply{}} }

// servesPanes: whether this window takes pane requests. A hidden dev instance or a dev build on
// a tmux server of its own takes none in the user's own home: they'd be asked about windows
// nobody sees. One with a home of its own (SKYBUILD_HOME) is a world of its own and does.
func servesPanes() bool { return os.Getenv("SKYBUILD_HOME") != "" || restores() }

// start listens on this window's socket (until stop), passing requests on with ask.
func (d *paneDesk) start(ctx context.Context, ask func(string, panes.Request), raise func()) error {
	ln, err := panes.Listen(os.Getpid())
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.ask, d.raise, d.ln = ask, raise, ln
	d.mu.Unlock()
	go panes.Serve(ctx, ln, d.answer)
	return nil
}

// stop closes the socket (and takes its file away).
func (d *paneDesk) stop() {
	d.mu.Lock()
	ln := d.ln
	d.ln = nil
	d.mu.Unlock()
	if ln != nil {
		ln.Close()
		os.Remove(panes.Socket(os.Getpid()))
	}
}

// answer asks the page, and brings the window forward when the request says so and it worked.
func (d *paneDesk) answer(ctx context.Context, req panes.Request) panes.Reply {
	d.mu.Lock()
	d.seq++
	id := strconv.Itoa(d.seq)
	ch := make(chan panes.Reply, 1)
	d.waiting[id] = ch
	ask, raise := d.ask, d.raise
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.waiting, id)
		d.mu.Unlock()
	}()
	ask(id, req)
	t := time.NewTimer(paneWait)
	defer t.Stop()
	select {
	case rep := <-ch:
		if rep.OK && req.Raise && raise != nil {
			raise()
		}
		return rep
	case <-t.C:
		return panes.Reply{Error: "this Lungo window didn't answer in time (it may be busy, or still starting)"}
	case <-ctx.Done():
		return panes.Reply{Error: ctx.Err().Error()}
	}
}

// answered takes the page's answer to request id (JSON of a panes.Reply).
func (d *paneDesk) answered(id, answer string, fill func(*panes.Window)) {
	var rep panes.Reply
	if err := json.Unmarshal([]byte(answer), &rep); err != nil {
		rep = panes.Reply{Error: fmt.Sprintf("the window's answer didn't read: %v", err)}
	}
	if rep.Window != nil && fill != nil {
		fill(rep.Window)
	}
	d.mu.Lock()
	ch := d.waiting[id]
	d.mu.Unlock()
	if ch != nil {
		select {
		case ch <- rep:
		default:
		}
	}
}

// startPanes opens this window to pane requests (from domReady: the page is up to answer).
func (a *App) startPanes(ctx context.Context) {
	if !servesPanes() {
		return
	}
	err := a.panes.start(ctx, func(id string, req panes.Request) {
		wruntime.EventsEmit(ctx, "panes:ask", map[string]any{"id": id, "req": req})
	}, func() {
		wruntime.WindowUnminimise(ctx)
		_ = activate(os.Getpid())
	})
	if err != nil {
		noteErr("pane tools: %v", err)
	}
}

// PanesAnswer is the page's answer to a pane request (see lib/agentpanes.ts): a panes.Reply
// in JSON. The window's own id and pid are filled in here.
func (a *App) PanesAnswer(id, answer string) {
	a.panes.answered(id, answer, func(w *panes.Window) {
		w.ID, w.Pid, w.Primary = a.win.id, os.Getpid(), a.win.primary.Load()
	})
}
