package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"skybuild/internal/panes"
)

// ---------- Lungo's panes ----------
//
// The pane tools ask the Lungo windows on the Mac (each its own process, each with a socket of
// its own: internal/panes) what they show, and have them open, move, group, close and focus
// panes. A window does it with its page's own actions. Closing a pane never ends its session.

// lwin is a Lungo window, as it answered just now.
type lwin struct {
	ep panes.Endpoint
	w  panes.Window
}

// paneAt is a pane in a window.
type paneAt struct {
	w   *lwin
	tab panes.Tab
	p   panes.Pane
}

func (w *lwin) id(key string) string { return w.w.ID + ":" + key }

func paneSession(p panes.Pane) string {
	if p.Session == "" {
		return ""
	}
	return devName(p.Machine) + "/" + p.Session
}

// lungo asks every Lungo window what it shows. The first window ever ("main") comes first.
func (c *Control) lungo(ctx context.Context) ([]*lwin, error) {
	eps, err := panes.Endpoints()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	out := make([]*lwin, len(eps))
	errs := make([]error, len(eps))
	var wg sync.WaitGroup
	for i, ep := range eps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := panes.Ask(ctx, ep, panes.Request{Op: "list"})
			switch {
			case err != nil:
				errs[i] = err
			case !rep.OK || rep.Window == nil:
				errs[i] = fmt.Errorf("window %d: %s", ep.Pid, cmp.Or(rep.Error, "no answer"))
			default:
				out[i] = &lwin{ep: ep, w: *rep.Window}
			}
		}()
	}
	wg.Wait()
	var ws []*lwin
	var problems []string
	gone := 0
	for i, w := range out {
		switch {
		case w != nil:
			ws = append(ws, w)
		case panes.IsGone(errs[i]):
			gone++
		default:
			problems = append(problems, errs[i].Error())
		}
	}
	if len(ws) == 0 {
		if len(problems) == 0 {
			return nil, panes.ErrNotOpen
		}
		return nil, errors.New("Lungo's windows didn't answer: " + strings.Join(problems, "; "))
	}
	sort.SliceStable(ws, func(i, j int) bool { return ws[i].w.ID == "main" && ws[j].w.ID != "main" })
	return ws, nil
}

// ask has a window do something, and keeps what it says it shows now.
func (c *Control) ask(ctx context.Context, w *lwin, req panes.Request) (panes.Reply, error) {
	rep, err := panes.Ask(ctx, w.ep, req)
	if err != nil {
		if panes.IsGone(err) {
			return rep, fmt.Errorf("window %s has closed", w.w.ID)
		}
		return rep, fmt.Errorf("window %s: %v", w.w.ID, err)
	}
	if !rep.OK {
		return rep, fmt.Errorf("window %s: %s", w.w.ID, rep.Error)
	}
	if rep.Window != nil {
		w.w = *rep.Window
	}
	return rep, nil
}

func allPanes(ws []*lwin) []paneAt {
	var out []paneAt
	for _, w := range ws {
		for _, t := range w.w.Tabs {
			for _, p := range t.Panes {
				out = append(out, paneAt{w: w, tab: t, p: p})
			}
		}
	}
	return out
}

func (pa paneAt) id() string { return pa.w.id(pa.p.Key) }

// isMe: the pane shows the caller's own session.
func (pa paneAt) isMe(who Caller) bool {
	return who.Session != "" && pa.p.Session == who.Session && devName(pa.p.Machine) == who.device()
}

// findPane finds a pane by its id (main:t3, or t3 when only one window has one), its session
// (device/name, a name, words from its title), or "me": the caller's own.
func findPane(ws []*lwin, who Caller, ref string) (paneAt, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return paneAt{}, errors.New(`say which pane: its id from panes (like main:t3), its session (like heaven/claude-api), or "me"`)
	}
	all := allPanes(ws)
	pick := func(hits []paneAt) (paneAt, error) {
		switch len(hits) {
		case 1:
			return hits[0], nil
		case 0:
			return paneAt{}, fmt.Errorf("no pane in Lungo shows %q (panes lists them)", ref)
		}
		var ids []string
		for _, h := range hits {
			ids = append(ids, h.id())
		}
		return paneAt{}, fmt.Errorf("%q could be %s; say which", ref, strings.Join(ids, ", "))
	}
	if strings.EqualFold(ref, "me") {
		if who.Session == "" {
			return paneAt{}, errors.New("you don't run in a session, so you have no pane")
		}
		for _, pa := range all {
			if pa.isMe(who) {
				return pa, nil
			}
		}
		return paneAt{}, fmt.Errorf("your session (%s) isn't open in Lungo", who)
	}
	if wid, key, ok := strings.Cut(ref, ":"); ok {
		for _, w := range ws {
			if strings.EqualFold(w.w.ID, wid) {
				return pick(slices.DeleteFunc(slices.Clone(all), func(pa paneAt) bool { return pa.w != w || pa.p.Key != key }))
			}
		}
	}
	var hits []paneAt
	for _, pa := range all {
		if pa.p.Key == ref {
			hits = append(hits, pa)
		}
	}
	if len(hits) > 0 {
		return pick(hits)
	}
	if d, n, ok := strings.Cut(ref, "/"); ok {
		if isMacName(d) {
			d = Mac
		}
		for _, pa := range all {
			if devName(pa.p.Machine) == d && pa.p.Session == n && pa.p.Session != "" {
				hits = append(hits, pa)
			}
		}
		if len(hits) > 0 {
			return pick(hits)
		}
	}
	for _, pa := range all {
		if pa.p.Session == ref {
			hits = append(hits, pa)
		}
	}
	if len(hits) == 0 {
		for _, pa := range all {
			if strings.EqualFold(pa.p.Title, ref) {
				hits = append(hits, pa)
			}
		}
	}
	if len(hits) == 0 {
		low := strings.ToLower(ref)
		for _, pa := range all {
			if strings.Contains(strings.ToLower(pa.p.Title+" "+pa.p.Session), low) {
				hits = append(hits, pa)
			}
		}
	}
	return pick(hits)
}

// sessionFor is the session to show: one a pane shows already (then that pane too), else any
// session on any device.
func (c *Control) sessionFor(ctx context.Context, ws []*lwin, who Caller, ref string) (machine, name string, shown *paneAt, err error) {
	if pa, err := findPane(ws, who, ref); err == nil && pa.p.Session != "" {
		return pa.p.Machine, pa.p.Session, &pa, nil
	}
	s, err := c.findSession(ctx, who, ref)
	if err != nil {
		return "", "", nil, err
	}
	for _, pa := range allPanes(ws) {
		if pa.p.Machine == s.Machine && pa.p.Session == s.Name {
			return s.Machine, s.Name, &pa, nil
		}
	}
	return s.Machine, s.Name, nil, nil
}

// where is a place for a pane: a window (nil: wherever fits), beside a pane or in a tab there,
// or a new window.
type where struct {
	w         *lwin
	newWindow bool
	nextTo    string // a pane's key in w
	tab       string // a tab's id in w
	side      string
}

func (t where) somewhere() bool { return t.w != nil || t.newWindow }

func (t where) String() string {
	switch {
	case t.newWindow:
		return "in a new window"
	case t.nextTo != "":
		return sideWord(t.side) + " " + t.w.id(t.nextTo)
	case t.tab != "":
		return "in tab " + t.w.id(t.tab)
	}
	return "in a tab of its own"
}

func sideWord(s string) string {
	switch s {
	case "left":
		return "to the left of"
	case "below", "above":
		return s
	}
	return "to the right of"
}

func placeFrom(ws []*lwin, who Caller, a args) (where, error) {
	to := where{side: strings.ToLower(strings.TrimSpace(a.Side))}
	switch to.side {
	case "", "right", "left", "below", "above":
	case "down", "under", "bottom":
		to.side = "below"
	case "up", "top":
		to.side = "above"
	default:
		return where{}, fmt.Errorf("side is right, left, below or above (not %q)", a.Side)
	}
	if strings.TrimSpace(a.NextTo) != "" {
		pa, err := findPane(ws, who, a.NextTo)
		if err != nil {
			return where{}, err
		}
		to.w, to.nextTo = pa.w, pa.p.Key
	} else if tab := strings.TrimSpace(a.Tab); tab != "" {
		wid, gid, ok := strings.Cut(tab, ":")
		if !ok {
			gid = tab
		}
		for _, w := range ws {
			if ok && !strings.EqualFold(w.w.ID, wid) {
				continue
			}
			for _, t := range w.w.Tabs {
				if t.ID == gid {
					if to.w != nil {
						return where{}, fmt.Errorf("%q is in more than one window; say which (like %s)", tab, w.id(gid))
					}
					to.w, to.tab = w, gid
				}
			}
		}
		if to.w == nil {
			return where{}, fmt.Errorf("there's no tab %q (panes lists them)", tab)
		}
	}
	if win := strings.TrimSpace(a.Window); win != "" {
		if strings.EqualFold(win, "new") {
			if to.w != nil {
				return where{}, errors.New(`window "new" can't go with next_to or tab`)
			}
			to.newWindow = true
			return to, nil
		}
		var w *lwin
		for _, x := range ws {
			if strings.EqualFold(x.w.ID, win) {
				w = x
			}
		}
		if w == nil {
			var ids []string
			for _, x := range ws {
				ids = append(ids, x.w.ID)
			}
			return where{}, fmt.Errorf("there's no Lungo window %q; there are: %s (or \"new\")", win, strings.Join(ids, ", "))
		}
		if to.w != nil && to.w != w {
			return where{}, fmt.Errorf("that's in window %s, not %s", to.w.w.ID, w.w.ID)
		}
		to.w = w
	}
	return to, nil
}

// home is the window to use when none is named: the one with the caller's own pane, else the
// one the person is in, else one on screen, else the first.
func home(ws []*lwin, who Caller) *lwin {
	for _, pa := range allPanes(ws) {
		if pa.isMe(who) {
			return pa.w
		}
	}
	for _, w := range ws {
		if w.w.Front {
			return w
		}
	}
	for _, w := range ws {
		if w.w.Shown {
			return w
		}
	}
	return ws[0]
}

func (t where) request(op string) panes.Request {
	return panes.Request{Op: op, NextTo: t.nextTo, Tab: t.tab, Side: t.side}
}

// focusNote says where the person's focus is after a change.
func focusNote(focus bool) string {
	if focus {
		return " It's in front now."
	}
	return " The person's focus stayed where it was."
}

// find is a pane by its key in a window, as the window answered last.
func (w *lwin) find(key string) (paneAt, bool) {
	for _, t := range w.w.Tabs {
		for _, p := range t.Panes {
			if p.Key == key {
				return paneAt{w: w, tab: t, p: p}, true
			}
		}
	}
	return paneAt{}, false
}

// tabText is where a pane sits now: its tab, and the tab's split when there is one.
func (pa paneAt) tabText() string {
	s := "tab " + pa.w.id(pa.tab.ID)
	if len(pa.tab.Panes) > 1 {
		s += " " + pa.tab.Layout.String()
	}
	return s
}

// ---------- the tools ----------

func (c *Control) panesList(ctx context.Context, who Caller) (string, error) {
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	n := "1 Lungo window"
	if len(ws) > 1 {
		n = fmt.Sprintf("%d Lungo windows", len(ws))
	}
	fmt.Fprintf(&b, "%s on the Mac. Pane ids are window:pane (like %s:t1); a session (heaven/claude-api) or \"me\" (your own pane) works too. In a split, row(…) is side by side and col(…) stacked.\n", n, ws[0].w.ID)
	for _, w := range ws {
		var about []string
		if w.w.Front {
			about = append(about, "the person is in it")
		} else if !w.w.Shown {
			about = append(about, "not on screen")
		}
		if w.w.View != "" && w.w.View != "sessions" {
			about = append(about, "showing "+w.w.View)
		}
		if w.w.Workspace != "" {
			about = append(about, "workspace "+w.w.Workspace)
		}
		if !w.w.Ready {
			about = append(about, "still starting")
		}
		tabs := fmt.Sprintf("%d tabs", len(w.w.Tabs))
		if len(w.w.Tabs) == 1 {
			tabs = "1 tab"
		}
		about = append(about, tabs)
		fmt.Fprintf(&b, "\nWindow %s (%s)\n", w.w.ID, strings.Join(about, ", "))
		for _, t := range w.w.Tabs {
			line := "- tab " + w.id(t.ID)
			if t.ID == w.w.Active {
				line += " (in front)"
			}
			if t.Pinned {
				line += " (pinned)"
			}
			if t.Workspace != "" && t.Workspace != w.w.Workspace {
				line += " (workspace " + t.Workspace + ")"
			}
			if len(t.Panes) > 1 {
				line += ": " + t.Layout.String()
				if t.Zoom {
					line += ", " + t.Focus + " zoomed"
				}
			}
			b.WriteString(line + "\n")
			for _, p := range t.Panes {
				pa := paneAt{w: w, tab: t, p: p}
				parts := []string{pa.id()}
				if s := paneSession(p); s != "" {
					parts = append(parts, s)
				} else {
					parts = append(parts, p.Kind)
				}
				switch {
				case p.Claude:
					parts = append(parts, "Claude")
				case p.Agent != "":
					parts = append(parts, p.Agent)
				}
				if p.Title != "" && p.Title != p.Session {
					parts = append(parts, fmt.Sprintf("%q", p.Title))
				}
				if p.Folder != "" {
					parts = append(parts, p.Folder)
				}
				if p.State != "" {
					parts = append(parts, p.State)
				}
				if p.Key == w.w.Focused && t.ID == w.w.Active {
					parts = append(parts, "focused")
				}
				if pa.isMe(who) {
					parts = append(parts, "← you")
				}
				b.WriteString("  - " + strings.Join(parts, " · ") + "\n")
			}
		}
		if len(w.w.Tabs) == 0 {
			b.WriteString("- no tabs\n")
		}
	}
	return b.String(), nil
}

func (c *Control) paneOpen(ctx context.Context, who Caller, a args) (string, error) {
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	to, err := placeFrom(ws, who, a)
	if err != nil {
		return "", err
	}
	var machine, name, started string
	var shown *paneAt
	switch kind := strings.ToLower(strings.TrimSpace(a.New)); {
	case kind != "" && strings.TrimSpace(a.Session) != "":
		return "", errors.New("give session (one that runs) or new (one to start), not both")
	case kind == "claude" || kind == "shell":
		b := a
		claude := kind == "claude"
		b.Claude = &claude
		if !claude && b.Command == "" {
			b.Command, b.Prompt = b.Prompt, ""
		}
		d, n, what, folder, err := c.startSession(ctx, who, b)
		if err != nil {
			return "", err
		}
		machine, name = d.machine, n
		started = fmt.Sprintf("Started %s/%s (%s in %s). ", d.name, n, what, folder)
	case kind != "":
		return "", fmt.Errorf(`new is "claude" or "shell" (not %q)`, a.New)
	default:
		if machine, name, shown, err = c.sessionFor(ctx, ws, who, a.Session); err != nil {
			return "", err
		}
	}
	id := devName(machine) + "/" + name
	if shown != nil && (!to.somewhere() || to.w == shown.w && to.nextTo == "" && to.tab == "") {
		if a.Focus {
			if _, err := c.ask(ctx, shown.w, panes.Request{Op: "focus", Pane: shown.p.Key, Raise: true}); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s is open as %s; it's in front now.", id, shown.id()), nil
		}
		return fmt.Sprintf("%s is open already as %s (%s). Give next_to, tab or window to move it.", id, shown.id(), shown.tabText()), nil
	}
	if to.newWindow {
		from := home(ws, who)
		if shown != nil {
			from = shown.w
		}
		if _, err := c.ask(ctx, from, panes.Request{Op: "open", Machine: machine, Session: name, NewWindow: true}); err != nil {
			return "", err
		}
		return started + fmt.Sprintf("Opened %s in a new Lungo window (panes shows it once it's up).", id), nil
	}
	if to.w == nil {
		to.w = home(ws, who)
	}
	return c.place(ctx, started, id, machine, name, shown, to, a.Focus)
}

// place shows a session in a window as to says, taking its pane from the window it's in now
// (a pane moves between windows as its session: released there, opened here).
func (c *Control) place(ctx context.Context, prefix, id, machine, name string, shown *paneAt, to where, focus bool) (string, error) {
	moved := shown != nil && shown.w != to.w
	if moved {
		if _, err := c.ask(ctx, shown.w, panes.Request{Op: "release", Pane: shown.p.Key}); err != nil {
			return "", err
		}
	}
	req := to.request("open")
	req.Machine, req.Session, req.Focus, req.Raise = machine, name, focus, focus
	rep, err := c.ask(ctx, to.w, req)
	if err != nil {
		if moved { // back where it was
			c.ask(ctx, shown.w, panes.Request{Op: "open", Machine: machine, Session: name})
		}
		return "", err
	}
	verb := "Opened"
	if shown != nil {
		verb = "Moved"
	}
	pa, ok := to.w.find(rep.Pane)
	if !ok {
		return prefix + fmt.Sprintf("%s %s %s.", verb, id, to), nil
	}
	return prefix + fmt.Sprintf("%s %s as %s, %s: %s.", verb, id, pa.id(), to, pa.tabText()) + focusNote(focus), nil
}

func (c *Control) paneMove(ctx context.Context, who Caller, a args) (string, error) {
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	pa, err := findPane(ws, who, a.Pane)
	if err != nil {
		return "", err
	}
	to, err := placeFrom(ws, who, a)
	if err != nil {
		return "", err
	}
	if to.nextTo == pa.p.Key && to.w == pa.w {
		return "", errors.New("that's the pane itself: put it next to another one")
	}
	if to.newWindow {
		if _, err := c.ask(ctx, pa.w, panes.Request{Op: "move", Pane: pa.p.Key, NewWindow: true}); err != nil {
			return "", err
		}
		return fmt.Sprintf("Moved %s into a new Lungo window (panes shows it once it's up).", pa.id()), nil
	}
	if to.w != nil && to.w != pa.w {
		if pa.p.Session == "" {
			return "", errors.New(`only a pane with a session can go to another window (window "new" works for any)`)
		}
		return c.place(ctx, "", paneSession(pa.p), pa.p.Machine, pa.p.Session, &pa, to, a.Focus)
	}
	to.w = pa.w
	if to.nextTo == "" && to.tab == "" && len(pa.tab.Panes) == 1 {
		return fmt.Sprintf("%s is in a tab of its own already (%s). Give next_to, tab or window to move it.", pa.id(), pa.tabText()), nil
	}
	req := to.request("move")
	req.Pane, req.Focus, req.Raise = pa.p.Key, a.Focus, a.Focus
	if _, err := c.ask(ctx, pa.w, req); err != nil {
		return "", err
	}
	now, ok := pa.w.find(pa.p.Key)
	if !ok {
		return fmt.Sprintf("Moved %s %s.", pa.id(), to), nil
	}
	return fmt.Sprintf("Moved %s %s: %s.", pa.id(), to, now.tabText()) + focusNote(a.Focus), nil
}

func (c *Control) paneGroup(ctx context.Context, who Caller, a args) (string, error) {
	if len(a.Panes) < 2 {
		return "", errors.New("name at least two panes or sessions to put side by side (panes)")
	}
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	type item struct {
		machine, name string
		shown         *paneAt
	}
	var items []item
	seen := map[string]bool{}
	for _, ref := range a.Panes {
		m, n, shown, err := c.sessionFor(ctx, ws, who, ref)
		if err != nil {
			if pa, perr := findPane(ws, who, ref); perr == nil && pa.p.Session == "" {
				return "", fmt.Errorf("%s has no session, so it can't be put with others", pa.id())
			}
			return "", err
		}
		if !seen[m+"/"+n] {
			seen[m+"/"+n] = true
			items = append(items, item{m, n, shown})
		}
	}
	if len(items) < 2 {
		return "", errors.New("those are all the same session: name at least two")
	}
	var w *lwin
	if win := strings.TrimSpace(a.Window); win != "" {
		to, err := placeFrom(ws, who, args{Window: win})
		if err != nil {
			return "", err
		}
		if to.newWindow {
			return "", errors.New(`pane_group puts them in a window there is (window "new" isn't one): group them, then pane_move one of them with window "new"`)
		}
		w = to.w
	}
	for _, it := range items {
		if w == nil && it.shown != nil {
			w = it.shown.w
		}
	}
	if w == nil {
		w = home(ws, who)
	}
	var released []item
	putBack := func() {
		for _, it := range released {
			c.ask(ctx, it.shown.w, panes.Request{Op: "open", Machine: it.machine, Session: it.name})
		}
	}
	req := panes.Request{Op: "group", Focus: a.Focus, Raise: a.Focus}
	var ids []string
	for _, it := range items {
		if it.shown != nil && it.shown.w != w {
			if _, err := c.ask(ctx, it.shown.w, panes.Request{Op: "release", Pane: it.shown.p.Key}); err != nil {
				putBack()
				return "", err
			}
			released = append(released, it)
		}
		req.Sessions = append(req.Sessions, panes.Session{Machine: it.machine, Session: it.name})
		ids = append(ids, devName(it.machine)+"/"+it.name)
	}
	rep, err := c.ask(ctx, w, req)
	if err != nil {
		putBack()
		return "", err
	}
	msg := fmt.Sprintf("Put %s side by side in a new tab in window %s", strings.Join(ids, ", "), w.w.ID)
	if pa, ok := w.find(rep.Pane); ok {
		msg += ": " + pa.tabText()
	}
	return msg + "." + focusNote(a.Focus), nil
}

func (c *Control) paneClose(ctx context.Context, who Caller, a args) (string, error) {
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	pa, err := findPane(ws, who, a.Pane)
	if err != nil {
		return "", err
	}
	if _, err := c.ask(ctx, pa.w, panes.Request{Op: "close", Pane: pa.p.Key}); err != nil {
		return "", err
	}
	if s := paneSession(pa.p); s != "" {
		return fmt.Sprintf("Closed pane %s. Its session %s keeps running (pane_open %s shows it again).", pa.id(), s, s), nil
	}
	return fmt.Sprintf("Closed pane %s.", pa.id()), nil
}

func (c *Control) paneFocus(ctx context.Context, who Caller, a args) (string, error) {
	ws, err := c.lungo(ctx)
	if err != nil {
		return "", err
	}
	pa, err := findPane(ws, who, a.Pane)
	if err != nil {
		return "", err
	}
	if _, err := c.ask(ctx, pa.w, panes.Request{Op: "focus", Pane: pa.p.Key, Raise: true}); err != nil {
		return "", err
	}
	what := pa.id()
	if s := paneSession(pa.p); s != "" {
		what += " (" + s + ")"
	}
	return fmt.Sprintf("%s is in front now, in window %s, brought forward on the Mac.", what, pa.w.w.ID), nil
}
