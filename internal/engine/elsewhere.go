package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"skybuild/internal/model"
	"skybuild/internal/paths"
)

// ---------- conversations that went on somewhere else ----------
//
// A pane on this computer whose tmux session is gone (the Mac restarted) makes it again and
// resumes its conversation with `claude --resume <id>`. After the 2026-12-03 restart that
// brought back here five conversations that had moved to heaven and were running there: the
// same conversation ran in two places. So before a session here resumes a conversation it is
// looked for (LocalResumeElsewhere), and it is not resumed here when
//
//   - it is running on a machine now, or in another session here (Live);
//   - a pane is being brought back (AttachOptions.Seen) and it was last seen running on a
//     machine at least as late as here: it went on there. Where conversations run is noted
//     from every session poll (NoteSessions) in state/conversation-places.json, so this
//     outlasts a restart and holds while the machine doesn't answer;
//   - a pane is being brought back, its folder is kept in sync with a machine (or it was last
//     seen running there) and that machine doesn't answer: it may be running there (Unsure).
//     It is resumed here once the machine says it isn't.
//
// Opening the pane then fails with an ElsewhereError; the app shows the conversation where it
// is instead (ConversationElsewhere, store.ts followElsewhere).

// Elsewhere is where a conversation is when it isn't to be resumed on this computer.
type Elsewhere struct {
	SID     string `json:"sid"`
	Machine string `json:"machine"`           // LocalMachine: another session on this computer
	Session string `json:"session,omitempty"` // the session it runs in there, or last ran in ("": none to show)
	Path    string `json:"path,omitempty"`    // its folder there
	Flags   string `json:"flags,omitempty"`   // how Claude was started there
	Live    bool   `json:"live"`              // running there now
	Unsure  bool   `json:"unsure,omitempty"`  // the machine didn't answer: it may be running there
	At      int64  `json:"at,omitempty"`      // when it was last seen running there (unix seconds)
}

// Why says it in a sentence.
func (w Elsewhere) Why() string {
	in := ""
	if w.Session != "" {
		in = " (" + w.Session + ")"
	}
	switch {
	case w.Live && IsLocal(w.Machine):
		return "This conversation is open in " + w.Session + " on this computer already, so it isn't resumed twice."
	case w.Live:
		return "This conversation is running on " + w.Machine + in + ", so it isn't resumed here as well."
	case w.Unsure:
		return "This conversation may be running on " + w.Machine + ", which isn't answering: it is resumed here only once " + w.Machine + " says it isn't."
	}
	return "This conversation went on on " + w.Machine + in + " after it stopped here, so it isn't resumed here."
}

// ElsewhereError is what opening a pane on this computer fails with when its conversation
// is not to be resumed here.
type ElsewhereError struct{ Elsewhere }

func (e *ElsewhereError) Error() string { return e.Why() }

// place is where a conversation was seen running on one device.
type place struct {
	Session string `json:"session"`
	Path    string `json:"path,omitempty"`
	Flags   string `json:"flags,omitempty"`
	At      int64  `json:"at"` // last seen running there (unix seconds)
}

// placeBook: conversation → device → where it ran there.
type placeBook map[string]map[string]place

func placesFile() string { return filepath.Join(paths.State(), "conversation-places.json") }
func claimsFile() string { return filepath.Join(paths.State(), "resuming.json") }

const (
	placesKeep  = 30 * 24 * time.Hour // a conversation not seen running for this long is forgotten
	placesFlush = 10 * time.Second    // how often what was seen is written (at once when it is new)
	// placesSlack: seen on a machine this much before it was last seen here still counts as
	// "as late as here" (both are noted every few seconds and written every placesFlush).
	placesSlack = 20
	answerFresh = 15 * time.Second // a device's sessions read this recently are taken as they are
	answerRetry = 10 * time.Second // a device that didn't answer isn't asked again before this
	claimFor    = 2 * time.Minute  // a resume started here holds its conversation this long
	claimNew    = 20 * time.Second // ... even before its session shows up in tmux
)

// where is what this process knows: what it saw and hasn't written yet, and each device's
// sessions as last read.
var where struct {
	mu      sync.Mutex
	pending placeBook
	written time.Time
	known   map[string]string // conversation + device → the session it was written with
	answers map[string]answer // device → its sessions as last read
	asking  map[string]*sync.Mutex
}

type answer struct {
	at     time.Time
	list   []Session
	failed bool // it didn't answer
}

// askSessions reads a machine's sessions (a test puts its own in).
var askSessions = func(ctx context.Context, e *Engine, machine string) ([]Session, error) {
	return e.Sessions(ctx, machine)
}

// runsClaude: Claude Code is running in the session now, in a conversation it names.
func runsClaude(s Session) bool {
	return !s.Stale && s.Claude && sessionID.MatchString(s.SID) && (s.Agent == "claude" || isClaudeCommand(s.Command))
}

// NoteSessions takes a device's sessions as just read (a poll): which conversations run where,
// for LocalResumeElsewhere. What is new is written at once, for other processes and for after
// a restart; the rest every few seconds.
func NoteSessions(machine string, list []Session) {
	now := time.Now()
	where.mu.Lock()
	defer where.mu.Unlock()
	noteLocked(machine, list, now)
}

func noteLocked(machine string, list []Session, now time.Time) {
	if where.answers == nil {
		where.answers, where.known, where.pending = map[string]answer{}, map[string]string{}, placeBook{}
	}
	where.answers[machine] = answer{at: now, list: slices.Clone(list)}
	urgent := false
	for _, s := range list {
		if s.Machine != machine || !runsClaude(s) {
			continue
		}
		if k := s.SID + "\x00" + machine; where.known[k] != s.Name {
			where.known[k] = s.Name
			urgent = true
		}
		if where.pending[s.SID] == nil {
			where.pending[s.SID] = map[string]place{}
		}
		where.pending[s.SID][machine] = place{Session: s.Name, Path: s.Path, Flags: s.Flags, At: now.Unix()}
	}
	if len(where.pending) > 0 && (urgent || now.Sub(where.written) >= placesFlush) {
		if writePlaces(where.pending, now) == nil {
			where.pending, where.written = placeBook{}, now
		}
	}
}

func readPlaces() placeBook {
	book := placeBook{}
	if b, err := os.ReadFile(placesFile()); err == nil {
		_ = json.Unmarshal(b, &book)
	}
	return book
}

// writePlaces adds to the file what was seen (the latest sighting wins), under a lock: every
// window notes what it reads.
func writePlaces(add placeBook, now time.Time) error {
	if err := os.MkdirAll(paths.State(), 0o700); err != nil {
		return err
	}
	lk := flock.New(placesFile() + ".lock")
	if lk.Lock() == nil {
		defer lk.Unlock()
	}
	book := readPlaces()
	for sid, by := range add {
		if book[sid] == nil {
			book[sid] = map[string]place{}
		}
		for m, p := range by {
			if old, ok := book[sid][m]; !ok || p.At >= old.At {
				book[sid][m] = p
			}
		}
	}
	cut := now.Add(-placesKeep).Unix()
	for sid, by := range book {
		for m, p := range by {
			if p.At < cut {
				delete(by, m)
			}
		}
		if len(by) == 0 {
			delete(book, sid)
		}
	}
	b, err := json.Marshal(book)
	if err != nil {
		return err
	}
	_, err = paths.WriteFile(placesFile(), b, 0o600)
	return err
}

// placesOf is where a conversation was seen running: written down, and seen by this process since.
func placesOf(sid string) map[string]place {
	out := map[string]place{}
	for m, p := range readPlaces()[sid] {
		out[m] = p
	}
	where.mu.Lock()
	for m, p := range where.pending[sid] {
		if old, ok := out[m]; !ok || p.At >= old.At {
			out[m] = p
		}
	}
	where.mu.Unlock()
	return out
}

// How sessionsOf gets a device's sessions.
const (
	cachedOnly  = iota // as read in the last few seconds, if they were
	cachedOrAsk        // that, or asked now
	askNow             // asked now: a session may have ended a moment ago (a move)
)

// sessionsOf is a device's sessions (see the modes above). Asking is one question at a time
// per device, and one that didn't answer isn't asked again for a few seconds. ok is false
// when there is no answer.
func (e *Engine) sessionsOf(ctx context.Context, machine string, mode int) ([]Session, bool) {
	since := time.Now()
	fresh := func(after time.Time) (answer, bool) {
		where.mu.Lock()
		defer where.mu.Unlock()
		a, ok := where.answers[machine]
		if !ok || a.at.Before(after) {
			return a, false
		}
		age := time.Since(a.at)
		return a, (a.failed && age < answerRetry) || (!a.failed && age < answerFresh)
	}
	if a, ok := fresh(time.Time{}); mode != askNow && (ok || mode == cachedOnly) {
		return a.list, ok && !a.failed
	} else if ok && a.failed {
		return nil, false // didn't answer a moment ago: not asked again yet
	}
	where.mu.Lock()
	if where.asking == nil {
		where.asking = map[string]*sync.Mutex{}
	}
	mu := where.asking[machine]
	if mu == nil {
		mu = &sync.Mutex{}
		where.asking[machine] = mu
	}
	where.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	after := time.Time{}
	if mode == askNow {
		after = since // only an answer to a question asked since
	}
	if a, ok := fresh(after); ok { // asked meanwhile
		return a.list, !a.failed
	}
	var list []Session
	var err error
	if IsLocal(machine) {
		list, err = e.LocalSessions(ctx)
	} else {
		list, err = askSessions(ctx, e, machine)
	}
	where.mu.Lock()
	defer where.mu.Unlock()
	if err != nil {
		if a, ok := where.answers[machine]; ok && !a.failed && time.Since(a.at) < answerFresh {
			return a.list, true // no answer now: what it said a moment ago
		}
		if where.answers == nil {
			where.answers, where.known, where.pending = map[string]answer{}, map[string]string{}, placeBook{}
		}
		where.answers[machine] = answer{at: time.Now(), failed: true}
		return nil, false
	}
	noteLocked(machine, list, time.Now())
	return list, true
}

// LocalResumeElsewhere says whether opening a session on this computer the way o asks would
// resume a conversation that is not to be resumed here, and where it is. Nil: go ahead.
func (e *Engine) LocalResumeElsewhere(ctx context.Context, session string, o AttachOptions) *Elsewhere {
	return e.localResumeElsewhere(ctx, session, o, false)
}

// localResumeElsewhere is LocalResumeElsewhere; with claim, a resume that may go ahead holds
// its conversation for a moment, so two panes bringing back the same one don't both resume it.
func (e *Engine) localResumeElsewhere(ctx context.Context, session string, o AttachOptions, claim bool) *Elsewhere {
	if session == "" || o.Resume == "" || (o.Agent != "" && o.Agent != "claude") {
		return nil
	}
	dir := paths.Expand(strings.TrimSpace(o.Dir))
	if dir == "" {
		dir = paths.Home()
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil // a folder that is gone starts nothing (see attachScriptWith)
	}
	sid := o.Resume
	if sid == "continue" {
		sid = latestConversation(dir)
	}
	if !sessionID.MatchString(sid) || !localWouldMake(ctx, session, o.Seen) {
		return nil
	}
	ms, _ := e.Machines()
	up := map[string]bool{}
	for _, m := range ms {
		up[m.Name] = m.Status != model.StatusStopped && m.Status != model.StatusMissing
	}
	seen := placesOf(sid)
	// The machines it may be running on: those its folder is kept in sync with, and those it
	// was last seen running on. They are asked; the others count when they answered lately.
	maybe := map[string]string{}
	if list, err := SyncedFolders(); err == nil {
		for _, f := range list {
			if up[f.Machine] && (dir == f.Local || strings.HasPrefix(dir, f.Local+"/")) {
				maybe[f.Machine] = f.Remote + strings.TrimPrefix(dir, f.Local)
			}
		}
	}
	here := seen[LocalMachine].At
	for name, p := range seen {
		if _, ok := maybe[name]; !ok && !IsLocal(name) && up[name] && p.At >= here-placesSlack {
			maybe[name] = p.Path
		}
	}
	actx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	answers := map[string][]Session{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range append([]string{LocalMachine}, elsewhereKeys(up)...) {
		if !IsLocal(name) && !up[name] {
			continue
		}
		// Asked: here, and the machines it may be on; afresh when it is picked up on purpose,
		// as that may come right after it stopped there (a move back here).
		mode := cachedOnly
		if _, ok := maybe[name]; ok || IsLocal(name) {
			mode = cachedOrAsk
			if o.Seen == 0 {
				mode = askNow
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if list, ok := e.sessionsOf(actx, name, mode); ok {
				mu.Lock()
				answers[name] = list
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	w := elsewhere(sid, session, ms, seen, answers, maybe, o.Seen > 0)
	if w == nil && claim {
		w = claimResume(ctx, sid, session, time.Now())
	}
	return w
}

func elsewhereKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// elsewhere decides from what is known. seen: where the conversation was seen running (device
// → place). answers: the devices that answered just now. maybe: machines it may be running on
// (→ its folder there). restoring: a pane is being brought back, not a conversation picked up
// on purpose (then only one running somewhere holds it back).
func elsewhere(sid, session string, ms []*model.Machine, seen map[string]place, answers map[string][]Session, maybe map[string]string, restoring bool) *Elsewhere {
	known := map[string]*model.Machine{}
	for _, m := range ms {
		known[m.Name] = m
	}
	// Running now: in another session here, or on a machine.
	for _, name := range elsewhereKeys(answers) {
		if !IsLocal(name) && known[name] == nil {
			continue
		}
		for _, s := range answers[name] {
			if s.SID == sid && runsClaude(s) && !(IsLocal(name) && s.Name == session) {
				return &Elsewhere{SID: sid, Machine: name, Session: s.Name, Path: s.Path, Flags: s.Flags, Live: true}
			}
		}
	}
	if !restoring {
		return nil
	}
	// Last seen running on a machine at least as late as here: it went on there.
	here := seen[LocalMachine].At
	best := ""
	for _, name := range elsewhereKeys(seen) {
		p := seen[name]
		if IsLocal(name) || known[name] == nil || known[name].Status == model.StatusMissing || p.At < here-placesSlack {
			continue
		}
		if best == "" || p.At > seen[best].At {
			best = name
		}
	}
	if best != "" {
		p := seen[best]
		w := &Elsewhere{SID: sid, Machine: best, Session: p.Session, Path: p.Path, Flags: p.Flags, At: p.At}
		list, answered := answers[best]
		for _, s := range list {
			// Its session there runs another conversation now: not the place to show it.
			if s.Name == p.Session && s.Claude && isClaudeCommand(s.Command) && s.SID != sid {
				w.Session = ""
			}
		}
		w.Unsure = !answered && known[best].Status != model.StatusStopped
		return w
	}
	// A machine it may be running on didn't answer.
	for _, name := range elsewhereKeys(maybe) {
		if _, ok := answers[name]; !ok {
			return &Elsewhere{SID: sid, Machine: name, Path: maybe[name], Unsure: true}
		}
	}
	return nil
}

// localWouldMake: opening the session would make it (and so start Claude): it isn't there,
// and it wasn't ended on purpose (the attach script's "[gone]" rule, see AttachOptions.Seen).
func localWouldMake(ctx context.Context, session string, seen int64) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, running, err := localTmuxRun(ctx, "has-session", "-t", "="+session)
	switch {
	case !running:
		return err == nil // no server yet: it is made (no tmux at all: nothing is)
	case err == nil:
		return false // there: it is only attached to
	}
	if seen > 0 {
		out, ok, err := localTmuxRun(ctx, "display-message", "-p", "#{start_time}")
		if st, perr := strconv.ParseInt(strings.TrimSpace(out), 10, 64); ok && err == nil && perr == nil && st < seen-120 {
			return false
		}
	}
	return true
}

// latestConversation is the conversation `claude --continue` would pick up in dir: the one
// written to last.
func latestConversation(dir string) string {
	root := os.Getenv("CLAUDE_CONFIG_DIR")
	if root == "" {
		root = filepath.Join(paths.Home(), ".claude")
	}
	ents, err := os.ReadDir(filepath.Join(root, "projects", encodeProject(dir)))
	if err != nil {
		return ""
	}
	best, at := "", time.Time{}
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok || e.IsDir() {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().After(at) {
			best, at = name, fi.ModTime()
		}
	}
	return best
}

// resumeClaim: a session on this computer resuming a conversation, since when (unix seconds).
type resumeClaim struct {
	Session string `json:"session"`
	At      int64  `json:"at"`
}

// claimResume notes that session resumes sid here now, unless another session here does
// already (claimed a moment ago, or still there since): then that one is where it is.
func claimResume(ctx context.Context, sid, session string, now time.Time) *Elsewhere {
	if err := os.MkdirAll(paths.State(), 0o700); err != nil {
		return nil
	}
	lk := flock.New(claimsFile() + ".lock")
	if lk.Lock() == nil {
		defer lk.Unlock()
	}
	claims := map[string]resumeClaim{}
	if b, err := os.ReadFile(claimsFile()); err == nil {
		_ = json.Unmarshal(b, &claims)
	}
	if c, ok := claims[sid]; ok && c.Session != session {
		age := now.Unix() - c.At
		if age < int64(claimNew/time.Second) || (age < int64(claimFor/time.Second) && localHas(ctx, c.Session)) {
			return &Elsewhere{SID: sid, Machine: LocalMachine, Session: c.Session, Live: true}
		}
	}
	claims[sid] = resumeClaim{Session: session, At: now.Unix()}
	for k, c := range claims {
		if now.Unix()-c.At >= int64(claimFor/time.Second) {
			delete(claims, k)
		}
	}
	if b, err := json.Marshal(claims); err == nil {
		_, _ = paths.WriteFile(claimsFile(), b, 0o600)
	}
	return nil
}

// localHas: the session is there in this computer's tmux.
func localHas(ctx context.Context, session string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, running, err := localTmuxRun(ctx, "has-session", "-t", "="+session)
	return running && err == nil
}
