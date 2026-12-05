package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"skybuild/internal/engine"
)

// ---------- sessions no window shows ----------
//
// A long-lived session on a machine stays in view, the way an app's windows come back with
// the computer. A session running an agent that no window shows, with nobody attached, opens
// in a window by itself. That happens when it was started or brought back from the command
// line, moved over from a machine that went away, or when its pane was lost. It opens in
// the window that has a pane on its conversation (that pane takes it), else in the one
// that holds that machine's sessions. A session whose pane you closed, or whose window you
// closed, stays out of sight: closed.json keeps it until the session ends.

// unshownWait is how long a new session goes unshown before a window takes it: whatever
// made it (a pane being opened, a session being moved) shows it well within that.
const unshownWait = 12 * time.Second

func closedFile() string { return filepath.Join(windowsDir(), "closed.json") }

// closedSessions: "machine/session" → when that session was made (unix seconds; 0 for
// whichever session has the name), so a new session under the same name isn't held back.
type closedSessions map[string]int64

func readClosed() closedSessions {
	c := closedSessions{}
	if b, err := os.ReadFile(closedFile()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}

func writeClosed(c closedSessions) {
	b, _ := json.Marshal(c)
	tmp := closedFile() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, closedFile())
	}
}

// withSessionsLock runs f holding windows/sessions.lock: windows are processes of their own,
// and they note closed sessions and take unshown ones at the same moments.
func withSessionsLock(f func()) {
	_ = os.MkdirAll(windowsDir(), 0o700)
	l := flock.New(filepath.Join(windowsDir(), "sessions.lock"))
	if l.Lock() == nil {
		defer l.Unlock()
	}
	f()
}

// SessionRef names a session whose pane was closed while it keeps running.
type SessionRef struct {
	Machine string `json:"machine"`
	Session string `json:"session"`
	Created string `json:"created,omitempty"` // when it was made (RFC 3339), if known
}

func sessionKey(machine, session string) string { return machine + "/" + session }

// noteClosed keeps sessions out of sight whose panes were closed while they go on running.
func noteClosed(refs []SessionRef) {
	withSessionsLock(func() {
		c := readClosed()
		for _, r := range refs {
			if r.Machine == "" || r.Session == "" || engine.IsLocal(r.Machine) {
				continue
			}
			var at int64
			if t, err := time.Parse(time.RFC3339Nano, r.Created); err == nil && !t.IsZero() {
				at = t.Unix()
			}
			c[sessionKey(r.Machine, r.Session)] = at
		}
		writeClosed(c)
	})
}

// reopened lets sessions be taken again once a window shows them again: opened from the
// sidebar after their pane was closed, they count as open, not as closed on purpose.
func reopened(keys []string) {
	if len(keys) == 0 {
		return
	}
	withSessionsLock(func() {
		c := readClosed()
		n := len(c)
		for _, k := range keys {
			delete(c, k)
		}
		if len(c) != n {
			writeClosed(c)
		}
	})
}

// adoptable: a session that is to be in view when nothing shows it. It runs an agent (a
// shell left alone needs no pane), on a machine (this computer's sessions come back with
// their windows), seen just now, with nobody attached (someone in a plain terminal has it).
func adoptable(s engine.Session) bool {
	return !engine.IsLocal(s.Machine) && !s.Stale && (s.Claude || s.Agent != "") && s.Attached == 0
}

// unshownSince is, in this window, when each session was first seen with no window
// showing it.
type unshownSince struct {
	mu sync.Mutex
	at map[string]time.Time
}

// adopt picks, of the sessions running now, the ones this window is to open, and counts them
// as its own at once (in its state file), so no other window takes them as well.
func (w *window) adopt(list []engine.Session, now time.Time) []engine.Session {
	w.unshown.mu.Lock()
	defer w.unshown.mu.Unlock()
	if w.unshown.at == nil {
		w.unshown.at = map[string]time.Time{}
	}
	var out []engine.Session
	withSessionsLock(func() {
		// The windows, the oldest first: those asking now take sessions (a hidden window's
		// page may be asleep), and every one, open or to come back, keeps its own.
		saved := readSaved().IDs
		running := asking(w.id, now)
		order := slices.Clone(saved)
		for id := range running {
			if !slices.Contains(order, id) {
				order = append(order, id)
			}
		}
		slices.Sort(order[len(saved):])
		states := map[string]windowState{}
		shown := map[string]bool{}
		for _, id := range order {
			st := readState(id)
			states[id] = st
			for _, k := range st.Sessions {
				shown[k] = true
			}
		}

		// A session closed on purpose is held back until it ends (or another takes its name).
		closed := readClosed()
		answered := map[string]bool{}
		made := map[string]int64{}
		for _, s := range list {
			if !s.Stale {
				answered[s.Machine] = true
			}
			made[sessionKey(s.Machine, s.Name)] = s.Created.Unix()
		}
		changed := false
		for k, at := range closed {
			m, _, _ := strings.Cut(k, "/")
			if c, ok := made[k]; answered[m] && (!ok || (at != 0 && c != at)) {
				delete(closed, k)
				changed = true
			}
		}
		if changed {
			writeClosed(closed)
		}

		// Conversations open in a session some window shows: a second Claude on one of them
		// (resumed again elsewhere) is not opened beside it.
		open := map[string]bool{}
		for _, s := range list {
			if s.SID != "" && shown[sessionKey(s.Machine, s.Name)] {
				open[s.SID] = true
			}
		}

		waiting := map[string]bool{}
		for _, s := range list {
			k := sessionKey(s.Machine, s.Name)
			if _, held := closed[k]; held || shown[k] || !adoptable(s) || (s.SID != "" && open[s.SID]) {
				continue
			}
			waiting[k] = true
			first, ok := w.unshown.at[k]
			if !ok {
				w.unshown.at[k] = now
				continue
			}
			if now.Sub(first) < unshownWait || taker(s, order, running, states) != w.id {
				continue
			}
			out = append(out, s)
		}
		for k := range w.unshown.at {
			if !waiting[k] {
				delete(w.unshown.at, k)
			}
		}
		if len(out) == 0 {
			return
		}
		st := states[w.id]
		for _, s := range out {
			st.Sessions = append(st.Sessions, sessionKey(s.Machine, s.Name))
			delete(w.unshown.at, sessionKey(s.Machine, s.Name))
		}
		w.writeState(st)
	})
	return out
}

// askingFile: when each window last asked for sessions to take (unix seconds).
func askingFile() string { return filepath.Join(windowsDir(), "asking.json") }

// askingFor is how recently a window must have asked to be given a session: windows ask every
// few seconds while their page is awake.
const askingFor = 20 * time.Second

// asking notes that window id is asking now, and returns the windows asking lately.
func asking(id string, now time.Time) map[string]bool {
	at := map[string]int64{}
	if b, err := os.ReadFile(askingFile()); err == nil {
		_ = json.Unmarshal(b, &at)
	}
	at[id] = now.Unix()
	out := map[string]bool{}
	for k, t := range at {
		if now.Sub(time.Unix(t, 0)) > askingFor {
			delete(at, k)
			continue
		}
		out[k] = true
	}
	b, _ := json.Marshal(at)
	tmp := askingFile() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, askingFile())
	}
	return out
}

// taker is the window asking now to show a session: the one with a pane on its conversation
// (a pane that lost it: it takes the session), else the one showing the most of its
// machine's sessions, else the oldest.
func taker(s engine.Session, order []string, running map[string]bool, states map[string]windowState) string {
	best, score := "", -1
	for _, id := range order {
		if !running[id] {
			continue
		}
		st := states[id]
		n := 0
		if s.SID != "" && slices.Contains(st.Sids, s.SID) {
			n += 10000
		}
		for _, k := range st.Sessions {
			if strings.HasPrefix(k, s.Machine+"/") {
				n++
			}
		}
		if n > score {
			best, score = id, n
		}
	}
	return best
}
