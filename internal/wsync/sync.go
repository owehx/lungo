package wsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pair is a folder here and its twin on a machine.
type Pair struct {
	ID     string `json:"id"`
	Local  string `json:"local"`  // absolute, on this computer
	Remote string `json:"remote"` // absolute, on the machine
}

// Options are how a Syncer reports and where it keeps things.
type Options struct {
	Log         func(level, msg string) // level: "step", "info", "warn"
	StateDir    string                  // where the base is kept ("" keeps it in memory)
	ConflictDir string                  // where losing copies go, on this computer
	RemoteName  string                  // the machine's name, for messages
}

// Status is how a pair is doing, for a page to show.
type Status struct {
	State     string    `json:"state"` // "starting", "copying", "watching", "stopped", "error"
	Step      string    `json:"step,omitempty"`
	Error     string    `json:"error,omitempty"`
	Synced    time.Time `json:"synced"` // last time both sides were the same
	Up        int64     `json:"up"`     // bytes sent to the machine
	Down      int64     `json:"down"`   // bytes brought here
	Files     int       `json:"files"`  // files kept the same
	Conflicts []string  `json:"conflicts,omitempty"`
}

// Syncer keeps a Pair the same on both sides.
type Syncer struct {
	P    Pair
	L, R Endpoint
	opt  Options

	homeL, homeR string
	tr           *Translate // the folder's path, from here to there
	convL, convR string     // ~/.claude/projects on each side
	nameL, nameR string     // the folder's name there (conversations)

	base     *Base
	verified sync.Map // logs whose matched ends were checked this run
	seeded   sync.Map // repository (relative) → the side it was brought from, this run

	fullEvery time.Duration // everything is looked over this often
	convEvery time.Duration // the conversations are looked over this often (a cheap look)
	longPass  time.Duration // a pass longer than this is followed by a look at everything

	stMu sync.Mutex
	st   Status
}

const (
	sideL = 0
	sideR = 1
)

// NewSyncer prepares a pair; Run starts it.
func NewSyncer(p Pair, l, r Endpoint, opt Options) *Syncer {
	if opt.Log == nil {
		opt.Log = func(string, string) {}
	}
	if opt.RemoteName == "" {
		opt.RemoteName = r.Name()
	}
	return &Syncer{P: p, L: l, R: r, opt: opt, st: Status{State: "starting"},
		fullEvery: 20 * time.Minute, convEvery: 2 * time.Minute, longPass: time.Minute}
}

// Status says how it is doing.
func (s *Syncer) Status() Status {
	s.stMu.Lock()
	defer s.stMu.Unlock()
	st := s.st
	st.Conflicts = append([]string(nil), s.st.Conflicts...)
	if s.base != nil {
		st.Files = s.base.Len()
	}
	return st
}

func (s *Syncer) setState(state, step string) {
	s.stMu.Lock()
	s.st.State, s.st.Step = state, step
	if state != "error" {
		s.st.Error = ""
	}
	s.stMu.Unlock()
	if step != "" {
		s.opt.Log("step", step)
	}
}

func (s *Syncer) count(to int, n int64) {
	s.stMu.Lock()
	if to == sideR {
		s.st.Up += n
	} else {
		s.st.Down += n
	}
	s.stMu.Unlock()
}

func (s *Syncer) ep(side int) Endpoint {
	if side == sideL {
		return s.L
	}
	return s.R
}

func (s *Syncer) sideName(side int) string {
	if side == sideL {
		return "this computer"
	}
	return s.opt.RemoteName
}

// trFor is the translation for what goes to a side.
func (s *Syncer) trFor(to int) *Translate {
	if to == sideR {
		return s.tr
	}
	return s.tr.Reverse()
}

// ClaudeProjectName is the folder Claude Code keeps a working folder's conversations in.
func ClaudeProjectName(dir string) string { return nonAlnum.ReplaceAllString(dir, "-") }

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

func (s *Syncer) prepare(ctx context.Context) error {
	var err error
	if s.homeL, _, err = s.L.Info(ctx); err != nil {
		return err
	}
	if s.homeR, _, err = s.R.Info(ctx); err != nil {
		return err
	}
	// The folder as its real path (no symlinks): what Claude records, and what the Mac's file
	// events name.
	if real, err := filepath.EvalSymlinks(s.P.Local); err == nil {
		s.P.Local = real
	}
	if real, err := filepath.EvalSymlinks(s.homeL); err == nil {
		s.homeL = real
	}
	s.tr = &Translate{From: s.P.Local, To: s.P.Remote}
	s.convL = filepath.Join(s.homeL, ".claude", "projects")
	s.convR = path.Join(s.homeR, ".claude", "projects")
	s.nameL, s.nameR = ClaudeProjectName(s.P.Local), ClaudeProjectName(s.P.Remote)
	statePath := ""
	if s.opt.StateDir != "" {
		statePath = filepath.Join(s.opt.StateDir, s.P.ID)
	}
	base, err := LoadBase(statePath)
	if err != nil {
		return fmt.Errorf("reading what was in sync: %w", err)
	}
	s.stMu.Lock() // Status reads it
	s.base = base
	s.stMu.Unlock()
	return nil
}

// ---------- keys: a file's name in the pair ----------
//
// "w/<path>" is a file of the folder; "c/<conversation folder>/<path>" a file of its Claude
// conversations, the conversation folder named as it is here.

func (s *Syncer) abs(side int, key string) string {
	switch {
	case strings.HasPrefix(key, "w/"):
		if side == sideL {
			return join(s.P.Local, key[2:])
		}
		return join(s.P.Remote, key[2:])
	case strings.HasPrefix(key, "c/"):
		rel := key[2:]
		if side == sideL {
			return join(s.convL, rel)
		}
		return join(s.convR, s.nameR+strings.TrimPrefix(rel, s.nameL))
	}
	return ""
}

// convDirKey is a conversation folder's name here, from its name on a side ("" if not ours).
func (s *Syncer) convDirKey(side int, dir string) string {
	name := s.nameL
	if side == sideR {
		name = s.nameR
	}
	if dir == name || strings.HasPrefix(dir, name+"-") {
		return s.nameL + dir[len(name):]
	}
	return ""
}

func (s *Syncer) keyOf(side int, p string) (string, bool) {
	root, conv := s.P.Local, s.convL
	if side == sideR {
		root, conv = s.P.Remote, s.convR
	}
	if rel, ok := relUnder(root, p); ok {
		return "w/" + rel, true
	}
	if rel, ok := relUnder(conv, p); ok && rel != "" {
		dir, rest, _ := strings.Cut(rel, "/")
		if k := s.convDirKey(side, dir); k != "" {
			if rest == "" {
				return "c/" + k, true
			}
			return "c/" + k + "/" + rest, true
		}
	}
	return "", false
}

// relOf is a key's path within its domain (for Skipped).
func relOf(key string) string { return key[2:] }

type class int

const (
	cCode class = iota // newest wins, the other kept aside
	cGit               // .git's own files: newest wins
	cLink              // a worktree's link to its repository: paths translated
	cConv              // a conversation's other files: paths translated, newest wins
	cLog               // a conversation: lines appended
)

func classOf(key string, e Entry) class {
	if strings.HasPrefix(key, "c/") {
		if strings.HasSuffix(key, ".jsonl") {
			return cLog
		}
		return cConv
	}
	rel := relOf(key)
	if isWorktreeLink(rel, e) {
		return cLink
	}
	if _, ok := gitDirOf(rel); ok {
		return cGit
	}
	return cCode
}

func (c class) translated() bool { return c == cLink || c == cConv || c == cLog }

// ---------- running ----------

// Run keeps the pair the same until ctx ends or the connection drops.
func (s *Syncer) Run(ctx context.Context) error {
	err := s.run(ctx)
	if s.base != nil {
		if serr := s.base.Save(true); serr != nil && err == nil {
			err = serr
		}
	}
	s.stMu.Lock()
	if err != nil && ctx.Err() == nil {
		s.st.State, s.st.Error = "error", err.Error()
	} else {
		s.st.State = "stopped"
	}
	s.stMu.Unlock()
	return err
}

func (s *Syncer) run(ctx context.Context) error {
	s.setState("starting", "")
	if err := s.prepare(ctx); err != nil {
		return err
	}
	for _, d := range []string{s.convL} {
		os.MkdirAll(d, 0o755)
	}
	// Watching starts first, so nothing that changes while everything is looked over is missed.
	evL, err := s.L.Watch(ctx, []string{s.P.Local, s.convL})
	if err != nil {
		return fmt.Errorf("watching here: %w", err)
	}
	if _, _, err := s.R.Exec(ctx, s.homeR, []string{"git", "--version"}, nil, "", ""); err != nil {
		return fmt.Errorf("%s: %w", s.opt.RemoteName, err)
	}
	if err := s.ensureDirR(ctx); err != nil {
		return err
	}
	evR, err := s.R.Watch(ctx, []string{s.P.Remote, s.convR})
	if err != nil {
		return fmt.Errorf("watching on %s: %w", s.opt.RemoteName, err)
	}
	started := time.Now()
	if err := s.full(ctx); err != nil {
		return err
	}
	s.setState("watching", "")
	s.markSynced()

	keys := map[string]bool{}
	repos := map[string]bool{}
	rescan := false // look everything over
	convs := false  // look the conversations over
	again := false  // the look at everything to come follows a long pass
	var timer <-chan time.Time
	arm := func() {
		if timer == nil {
			timer = time.After(250 * time.Millisecond)
		}
	}
	// A long pass (the first copy of a big folder takes many minutes) is followed at once by a
	// look at everything: what changed meanwhile is caught even if news of it was lost. Not
	// after the look that follows one (that would go on for ever on a slow connection).
	afterLong := func(took time.Duration) {
		if took > s.longPass && !rescan {
			s.opt.Log("info", fmt.Sprintf("that took %s: looking everything over again", took.Round(time.Second)))
			rescan, again = true, true
			arm()
		}
	}
	afterLong(time.Since(started))
	saveT := time.NewTicker(2 * time.Second)
	defer saveT.Stop()
	fullT := time.NewTicker(s.fullEvery)
	defer fullT.Stop()
	convT := time.NewTicker(s.convEvery)
	defer convT.Stop()
	lastAll := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b, ok := <-evL:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return errors.New("watching here stopped")
			}
			s.note(sideL, b, keys, repos, &rescan)
			arm()
		case b, ok := <-evR:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("the connection to %s ended", s.opt.RemoteName)
			}
			s.note(sideR, b, keys, repos, &rescan)
			arm()
		case <-fullT.C:
			rescan = true
			arm()
		case <-convT.C:
			convs = true
			arm()
		case <-saveT.C:
			all := time.Since(lastAll) > time.Minute
			if all {
				lastAll = time.Now()
			}
			if err := s.base.Save(all); err != nil {
				s.opt.Log("warn", "saving what's in sync: "+err.Error())
			}
		case <-timer:
			timer = nil
			t0 := time.Now()
			follows := again // this is the look after a long pass
			if rescan {
				rescan, convs, again = false, false, false
				keys, repos = map[string]bool{}, map[string]bool{}
				if err := s.full(ctx); err != nil {
					return err
				}
			} else {
				ks, rs := keys, repos
				keys, repos = map[string]bool{}, map[string]bool{}
				err := s.batch(ctx, ks, rs)
				if err == nil && convs {
					convs = false
					err = s.lookAtConversations(ctx)
				}
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					s.opt.Log("warn", err.Error())
					rescan = true // look everything over in a moment
					timer = time.After(5 * time.Second)
				}
			}
			if !follows {
				afterLong(time.Since(t0))
			}
			if !rescan {
				s.setState("watching", "")
				s.markSynced()
			}
		}
	}
}

func (s *Syncer) markSynced() {
	s.stMu.Lock()
	s.st.Synced = time.Now()
	s.stMu.Unlock()
}

// note takes changed paths from a side's watcher into what to look at.
func (s *Syncer) note(side int, batch []string, keys, repos map[string]bool, rescan *bool) {
	if batch == nil {
		*rescan = true
		return
	}
	for _, p := range batch {
		k, ok := s.keyOf(side, p)
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "w/") {
			if repo, ok := gitDirOf(relOf(k)); ok {
				repos[repo] = true
			}
		}
		if k == "w/" || Skipped(relOf(k)) {
			continue
		}
		keys[k] = true
	}
}

// ensureDirR makes the folder on the machine if it isn't there.
func (s *Syncer) ensureDirR(ctx context.Context) error {
	st, err := s.R.Stat(ctx, s.P.Remote, []string{""})
	if err != nil {
		return err
	}
	if len(st) == 1 && st[0].Kind == KDir {
		return nil
	}
	if len(st) == 1 && st[0].Exists() {
		return fmt.Errorf("%s on %s is a file, not a folder", s.P.Remote, s.opt.RemoteName)
	}
	mark := join(s.P.Remote, ".sky-mkdir")
	if err := s.R.Put(ctx, mark, 0, nil, nil); err != nil { // makes the folders on the way
		return err
	}
	return s.R.Remove(ctx, s.P.Remote, mark+partSuffix)
}

// ---------- looking everything over ----------

type item struct {
	key  string
	l, r Entry
}

// scanSide lists a side's files: the folder's, and its conversations'.
func (s *Syncer) scanSide(ctx context.Context, side int) (map[string]Entry, error) {
	ep := s.ep(side)
	root := s.P.Local
	if side == sideR {
		root = s.P.Remote
	}
	out := map[string]Entry{}
	ents, err := ep.Scan(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("looking at %s on %s: %w", root, s.sideName(side), err)
	}
	for _, e := range ents {
		out["w/"+e.Path] = e
	}
	if err := s.scanConvs(ctx, side, out); err != nil {
		return nil, err
	}
	return out, nil
}

// scanConvs adds a side's conversation files (the folder's, and its folders') to out.
func (s *Syncer) scanConvs(ctx context.Context, side int, out map[string]Entry) error {
	ep := s.ep(side)
	conv, name, folder := s.convL, s.nameL, s.P.Local
	if side == sideR {
		conv, name, folder = s.convR, s.nameR, s.P.Remote
	}
	dirs, err := ep.ConvDirs(ctx, name, folder)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		k := s.convDirKey(side, d)
		if k == "" {
			continue
		}
		ents, err := ep.Scan(ctx, join(conv, d))
		if err != nil {
			return err
		}
		for _, e := range ents {
			out["c/"+k+"/"+e.Path] = e
		}
	}
	return nil
}

// lookAtConversations is a cheap look (sizes and times) at the conversations on both sides,
// between looks at everything: lines news of which was lost go across in minutes. Only files
// not as last agreed are looked at further.
func (s *Syncer) lookAtConversations(ctx context.Context) error {
	sides := [2]map[string]Entry{{}, {}}
	for side := sideL; side <= sideR; side++ {
		if err := s.scanConvs(ctx, side, sides[side]); err != nil {
			return fmt.Errorf("looking at the conversations on %s: %w", s.sideName(side), err)
		}
	}
	keys := map[string]bool{}
	for _, m := range sides {
		for k := range m {
			keys[k] = true
		}
	}
	for _, k := range s.base.Keys("c") {
		keys[k] = true
	}
	var items []item
	for k := range keys {
		l, r := orAbsent(sides[sideL], k), orAbsent(sides[sideR], k)
		if b, ok := s.base.Get(k); ok && !differs(l, b.L) && !differs(r, b.R) &&
			(!isLogKey(k) || (b.L.Off == b.L.Size && b.R.Off == b.R.Size)) {
			continue // as agreed
		}
		items = append(items, item{key: k, l: l, r: r})
	}
	if len(items) == 0 {
		return nil
	}
	return s.reconcile(ctx, items)
}

// reposIn lists the repositories in a scan (folders with a .git folder of their own).
func reposIn(m map[string]Entry) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		if !strings.HasPrefix(k, "w/") {
			continue
		}
		rel := relOf(k)
		if i := strings.Index("/"+rel, "/.git/"); i >= 0 {
			out[strings.TrimSuffix(rel[:max(0, i-1)], "/")] = true
		}
	}
	return out
}

func (s *Syncer) full(ctx context.Context) error {
	s.setState("copying", "Looking at "+filepath.Base(s.P.Local)+" here")
	left, err := s.scanSide(ctx, sideL)
	if err != nil {
		return err
	}
	s.setState("copying", "Looking at it on "+s.opt.RemoteName)
	right, err := s.scanSide(ctx, sideR)
	if err != nil {
		return err
	}
	if err := s.guardDeletes(left, right); err != nil {
		return err
	}
	// Repositories first: one missing on a side is brought there from its origin, and the files
	// git has are written there from git, which is most of a big folder.
	repos := reposIn(left)
	for r := range reposIn(right) {
		repos[r] = true
	}
	seeded := false
	for _, repo := range sortedKeys(repos) {
		did, err := s.syncRepo(ctx, repo)
		if err != nil {
			s.opt.Log("warn", fmt.Sprintf("git in %s: %v", orDot(repo), err))
		}
		seeded = seeded || did
	}
	if seeded {
		if right, err = s.scanSide(ctx, sideR); err != nil {
			return err
		}
		if left, err = s.scanSide(ctx, sideL); err != nil {
			return err
		}
	}
	keys := map[string]bool{}
	for k := range left {
		keys[k] = true
	}
	for k := range right {
		keys[k] = true
	}
	for _, k := range s.base.Keys("") {
		keys[k] = true
	}
	items := make([]item, 0, len(keys))
	for k := range keys {
		if Skipped(relOf(k)) {
			continue
		}
		items = append(items, item{key: k, l: orAbsent(left, k), r: orAbsent(right, k)})
	}
	s.setState("copying", fmt.Sprintf("Matching %d files", len(items)))
	if err := s.reconcile(ctx, items); err != nil {
		return err
	}
	return s.base.Save(true)
}

func orDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

func orAbsent(m map[string]Entry, k string) Entry {
	if e, ok := m[k]; ok {
		return e
	}
	return Entry{Path: k}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// guardDeletes refuses to go on when a side lost most of what was in sync: a folder that
// vanished or a disk that isn't there must not delete everything on the other side.
func (s *Syncer) guardDeletes(left, right map[string]Entry) error {
	n := 0
	goneL, goneR := 0, 0
	for _, k := range s.base.Keys("w") {
		n++
		if _, ok := left[k]; !ok {
			goneL++
		}
		if _, ok := right[k]; !ok {
			goneR++
		}
	}
	if n < 50 {
		return nil
	}
	if goneL*2 > n {
		return fmt.Errorf("%d of %d files in sync are gone here: not deleting them on %s. If that's meant, remove the sync and add it again", goneL, n, s.opt.RemoteName)
	}
	if goneR*2 > n {
		return fmt.Errorf("%d of %d files in sync are gone on %s: not deleting them here. If that's meant, remove the sync and add it again", goneR, n, s.opt.RemoteName)
	}
	return nil
}

// ---------- what changed ----------

func (s *Syncer) batch(ctx context.Context, keys, repos map[string]bool) error {
	for _, repo := range sortedKeys(repos) {
		if _, err := s.syncRepo(ctx, repo); err != nil {
			s.opt.Log("warn", fmt.Sprintf("git in %s: %v", orDot(repo), err))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	list := sortedKeys(keys)
	l, err := s.statKeys(ctx, sideL, list)
	if err != nil {
		return err
	}
	r, err := s.statKeys(ctx, sideR, list)
	if err != nil {
		return err
	}
	var items []item
	var dirs []string
	for i, k := range list {
		if l[i].Kind == KDir || r[i].Kind == KDir {
			dirs = append(dirs, k)
			continue
		}
		items = append(items, item{key: k, l: l[i], r: r[i]})
	}
	for _, d := range dirs {
		more, err := s.treeItems(ctx, d)
		if err != nil {
			return err
		}
		items = append(items, more...)
	}
	return s.reconcile(ctx, items)
}

// statKeys looks at files on a side, by key.
func (s *Syncer) statKeys(ctx context.Context, side int, keys []string) ([]Entry, error) {
	out := make([]Entry, len(keys))
	abs := make([]string, len(keys))
	for i, k := range keys {
		abs[i] = s.abs(side, k)
	}
	// One call for all: the paths are absolute, relative to "/".
	rels := make([]string, len(abs))
	for i, a := range abs {
		rels[i] = strings.TrimPrefix(a, "/")
	}
	ents, err := s.ep(side).Stat(ctx, "/", rels)
	if err != nil {
		return nil, err
	}
	for i := range keys {
		if i < len(ents) {
			out[i] = ents[i]
		}
		out[i].Path = keys[i]
	}
	return out, nil
}

// treeItems is everything under a folder that appeared or changed on either side.
func (s *Syncer) treeItems(ctx context.Context, key string) ([]item, error) {
	sides := [2]map[string]Entry{{}, {}}
	for side := sideL; side <= sideR; side++ {
		ents, err := s.ep(side).Scan(ctx, s.abs(side, key))
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			sides[side][key+"/"+e.Path] = e
		}
	}
	keys := map[string]bool{}
	for k := range sides[0] {
		keys[k] = true
	}
	for k := range sides[1] {
		keys[k] = true
	}
	for _, k := range s.base.Keys(key) {
		keys[k] = true
	}
	var out []item
	for k := range keys {
		if Skipped(relOf(k)) {
			continue
		}
		out = append(out, item{key: k, l: orAbsent(sides[0], k), r: orAbsent(sides[1], k)})
	}
	return out, nil
}

// differs says whether a file is not as last agreed.
func differs(e Entry, b Side) bool {
	if !e.Exists() {
		return b.Kind != 0
	}
	if e.Kind != b.Kind || e.Size != b.Size || e.Mtime != b.Mtime || e.Link != b.Link {
		return true
	}
	return e.Kind == KFile && (e.Mode&0o111 != 0) != (b.Mode&0o111 != 0)
}

// ---------- deciding and doing ----------

type copyJob struct {
	key  string
	from int
	src  Entry
}

type rmJob struct {
	key  string
	side int
}

// decision is what to do with one file: copy it one way, remove it on a side, or match its
// lines (a conversation). Nothing set: nothing to do (or the base was updated).
type decision struct {
	copy   *copyJob
	remove *rmJob
	log    bool
}

func (s *Syncer) decide(ctx context.Context, it item) decision {
	b, hasBase := s.base.Get(it.key)
	l, r := it.l, it.r
	cls := classOf(it.key, firstExisting(l, r))
	if cls == cLog && l.Exists() && r.Exists() {
		return decision{log: true}
	}
	cp := func(from int) decision { return decision{copy: &copyJob{it.key, from, pick(from, l, r)}} }
	if !hasBase {
		if from, ok := s.seededFrom(it.key); ok && pick(from, l, r).Exists() {
			return cp(from)
		}
		switch {
		case !l.Exists() && !r.Exists():
			return decision{}
		case l.Exists() && !r.Exists():
			return cp(sideL)
		case r.Exists() && !l.Exists():
			return cp(sideR)
		}
		if from, ok := s.firstTime(ctx, it.key, cls, l, r); ok {
			return cp(from)
		}
		return decision{}
	}
	cl, cr := differs(l, b.L), differs(r, b.R)
	switch {
	case !cl && !cr:
		return decision{}
	case cl && !cr:
		if l.Exists() {
			return cp(sideL)
		}
		if r.Exists() {
			return decision{remove: &rmJob{it.key, sideR}}
		}
		s.base.Delete(it.key)
		return decision{}
	case cr && !cl:
		if r.Exists() {
			return cp(sideR)
		}
		if l.Exists() {
			return decision{remove: &rmJob{it.key, sideL}}
		}
		s.base.Delete(it.key)
		return decision{}
	}
	// Changed on both sides.
	switch {
	case !l.Exists() && !r.Exists():
		s.base.Delete(it.key)
		return decision{}
	case !l.Exists():
		return cp(sideR)
	case !r.Exists():
		return cp(sideL)
	case same(cls, l, r):
		s.base.Set(it.key, Rec{L: sideOf(l), R: sideOf(r)})
		return decision{}
	}
	if eq, _ := s.sameContent(ctx, it.key, cls, l, r); eq {
		s.base.Set(it.key, Rec{L: sideOf(l), R: sideOf(r)})
		return decision{}
	}
	from := sideL
	if r.Mtime > l.Mtime {
		from = sideR
	}
	if cls == cCode {
		s.keepAside(ctx, it.key, 1-from, pick(1-from, l, r))
	}
	return cp(from)
}

// reconcile decides each file (many at once: some decisions read both sides) and does it.
// A file is decided once per call, however many times it was named (a file and its folder
// changing together): two at once would both append a conversation's new lines.
func (s *Syncer) reconcile(ctx context.Context, items []item) error {
	seen := make(map[string]bool, len(items))
	uniq := items[:0:0]
	for _, it := range items {
		if !seen[it.key] {
			seen[it.key] = true
			uniq = append(uniq, it)
		}
	}
	items = uniq
	var copies []copyJob
	var removes []rmJob
	var logs []item
	var mu sync.Mutex
	work := make(chan item)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range work {
				d := s.decide(ctx, it)
				mu.Lock()
				switch {
				case d.copy != nil:
					copies = append(copies, *d.copy)
				case d.remove != nil:
					removes = append(removes, *d.remove)
				case d.log:
					logs = append(logs, it)
				}
				mu.Unlock()
			}
		}()
	}
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		work <- it
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, rm := range removes {
		if !deletionTravels(rm.key) {
			continue // kept on the other side (and the base stays: it isn't asked again)
		}
		if err := s.ep(rm.side).Remove(ctx, s.rootFor(rm.side, rm.key), s.abs(rm.side, rm.key)); err != nil {
			s.opt.Log("warn", fmt.Sprintf("removing %s on %s: %v", relOf(rm.key), s.sideName(rm.side), err))
			continue
		}
		s.base.Delete(rm.key)
	}
	if err := s.copyAll(ctx, copies); err != nil {
		return err
	}
	// Conversations side by side (matching one reads it whole on both sides, the first time).
	sem := make(chan struct{}, 4)
	var lw sync.WaitGroup
	for _, it := range logs {
		lw.Add(1)
		sem <- struct{}{}
		go func(it item) {
			defer lw.Done()
			defer func() { <-sem }()
			if err := s.syncLog(ctx, it); err != nil {
				s.opt.Log("warn", fmt.Sprintf("conversation %s: %v", path.Base(it.key), err))
			}
		}(it)
	}
	lw.Wait()
	return nil
}

// deletionTravels says whether removing a file on one side removes it on the other. Not for
// conversations (Claude tidies old ones away on its own schedule on each side; history is
// never lost to that), nor for git's records of worktrees (one side's git may prune a
// worktree that lives outside the folder and only exists on the other).
func deletionTravels(key string) bool {
	if strings.HasPrefix(key, "c/") {
		return false
	}
	return !strings.Contains("/"+relOf(key), "/.git/worktrees/")
}

func (s *Syncer) rootFor(side int, key string) string {
	if strings.HasPrefix(key, "w/") {
		if side == sideL {
			return s.P.Local
		}
		return s.P.Remote
	}
	if side == sideL {
		return s.convL
	}
	return s.convR
}

func firstExisting(a, b Entry) Entry {
	if a.Exists() {
		return a
	}
	return b
}

func pick(side int, l, r Entry) Entry {
	if side == sideL {
		return l
	}
	return r
}

// same says whether two files are the same by what a look tells (no reading).
func same(cls class, l, r Entry) bool {
	if l.Kind != r.Kind {
		return false
	}
	if l.Kind == KLink {
		return l.Link == r.Link
	}
	return !cls.translated() && l.Size == r.Size && l.Mtime == r.Mtime
}

// sameContent reads both files (on their own sides) to tell whether they are the same.
func (s *Syncer) sameContent(ctx context.Context, key string, cls class, l, r Entry) (bool, error) {
	if l.Kind != r.Kind {
		return false, nil
	}
	if l.Kind == KLink {
		return l.Link == r.Link, nil
	}
	if !cls.translated() && l.Size != r.Size {
		return false, nil
	}
	var tr *Translate
	if cls.translated() {
		tr = s.tr
	}
	var hl, hr string
	var el, er error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); hl, el = s.L.Hash(ctx, s.abs(sideL, key), tr) }()
	go func() { defer wg.Done(); hr, er = s.R.Hash(ctx, s.abs(sideR, key), nil) }()
	wg.Wait()
	if el != nil || er != nil {
		return false, errors.Join(el, er)
	}
	return hl == hr, nil
}

// seededFrom says, for a file in the .git folder of a repository brought to one side in this
// run, the side it came from.
func (s *Syncer) seededFrom(key string) (int, bool) {
	if !strings.HasPrefix(key, "w/") {
		return 0, false
	}
	repo, ok := gitDirOf(relOf(key))
	if !ok {
		return 0, false
	}
	v, ok := s.seeded.Load(repo)
	if !ok {
		return 0, false
	}
	return v.(int), true
}

// firstTime decides a file both sides have that was never in sync: the same, or different.
// Different, the newer one wins (work done on either side since the copies parted is kept),
// and a code file's other copy is kept aside.
func (s *Syncer) firstTime(ctx context.Context, key string, cls class, l, r Entry) (int, bool) {
	if same(cls, l, r) {
		s.base.Set(key, Rec{L: sideOf(l), R: sideOf(r)})
		return 0, false
	}
	if eq, _ := s.sameContent(ctx, key, cls, l, r); eq {
		s.base.Set(key, Rec{L: sideOf(l), R: sideOf(r)})
		return 0, false
	}
	from := sideL
	if r.Mtime > l.Mtime {
		from = sideR
	}
	if cls == cCode {
		s.keepAside(ctx, key, 1-from, pick(1-from, l, r))
	}
	return from, true
}

// keepAside copies the losing side's file into the conflicts folder here.
func (s *Syncer) keepAside(ctx context.Context, key string, side int, e Entry) {
	if !e.Exists() || e.Kind != KFile || s.opt.ConflictDir == "" {
		return
	}
	stamp := time.Now().Format("20060102-150405")
	where := "here"
	if side == sideR {
		where = s.opt.RemoteName
	}
	dst := filepath.Join(s.opt.ConflictDir, s.P.ID, stamp, filepath.FromSlash(relOf(key))+"."+safeName(where))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return
	}
	data, err := s.readAll(ctx, side, s.abs(side, key), e.Size)
	if err != nil {
		return
	}
	if os.WriteFile(dst, data, 0o644) != nil {
		return
	}
	msg := fmt.Sprintf("%s changed on both sides: kept the newer, the copy from %s is in %s", relOf(key), where, dst)
	s.opt.Log("warn", msg)
	s.stMu.Lock()
	s.st.Conflicts = append(s.st.Conflicts, dst)
	if len(s.st.Conflicts) > 50 {
		s.st.Conflicts = s.st.Conflicts[len(s.st.Conflicts)-50:]
	}
	s.stMu.Unlock()
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' || r == '\\' {
			return '-'
		}
		return r
	}, s)
}

const chunk = 4 << 20

func (s *Syncer) readAll(ctx context.Context, side int, p string, size int64) ([]byte, error) {
	var out []byte
	for off := int64(0); ; off += chunk {
		b, err := s.ep(side).Read(ctx, p, off, chunk)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
		if int64(len(b)) < chunk {
			return out, nil
		}
	}
}

// isText says whether data looks like text (no NUL in its start): only text is translated.
func isText(b []byte) bool {
	n := min(len(b), 8192)
	return bytes.IndexByte(b[:n], 0) < 0
}

// copyAll sends files across: small ones many at a time, big ones in pieces, a few at once.
func (s *Syncer) copyAll(ctx context.Context, jobs []copyJob) error {
	if len(jobs) == 0 {
		return nil
	}
	var total int64
	for _, j := range jobs {
		total += j.src.Size
	}
	if len(jobs) > 20 {
		s.setState("copying", fmt.Sprintf("Copying %d files (%s)", len(jobs), byteSize(total)))
	}
	var small [2][]copyJob
	var big []copyJob
	for _, j := range jobs {
		switch {
		case j.src.Kind == KLink:
			if err := s.copyLink(ctx, j); err != nil {
				s.opt.Log("warn", fmt.Sprintf("%s: %v", relOf(j.key), err))
			}
		case j.src.Size <= smallFile:
			small[j.from] = append(small[j.from], j)
		default:
			big = append(big, j)
		}
	}
	errc := make(chan error, 64)
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	var done int64
	var doneMu sync.Mutex
	progress := func(n int64) {
		doneMu.Lock()
		done += n
		d := done
		doneMu.Unlock()
		if total > 32<<20 {
			s.setState("copying", fmt.Sprintf("Copying %d files: %s of %s", len(jobs), byteSize(d), byteSize(total)))
		}
	}
	for from := sideL; from <= sideR; from++ {
		list := small[from]
		for len(list) > 0 {
			n, size := 0, int64(0)
			for n < len(list) && n < 2000 && size < chunk {
				size += list[n].src.Size
				n++
			}
			part := list[:n]
			list = list[n:]
			wg.Add(1)
			sem <- struct{}{}
			go func(part []copyJob) {
				defer wg.Done()
				defer func() { <-sem }()
				n, err := s.copySmall(ctx, part)
				progress(n)
				if err != nil {
					errc <- err
				}
			}(part)
		}
	}
	for _, j := range big {
		wg.Add(1)
		sem <- struct{}{}
		go func(j copyJob) {
			defer wg.Done()
			defer func() { <-sem }()
			n, err := s.copyBig(ctx, j)
			progress(n)
			if err != nil {
				errc <- fmt.Errorf("%s: %w", relOf(j.key), err)
			}
		}(j)
	}
	wg.Wait()
	close(errc)
	var errs []error
	for err := range errc {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for _, e := range errs[:min(3, len(errs))] {
			s.opt.Log("warn", e.Error())
		}
		if len(errs) > 3 {
			s.opt.Log("warn", fmt.Sprintf("…and %d more files didn't go", len(errs)-3))
		}
	}
	return nil
}

// transform is what a file's content becomes on the side it goes to.
func (s *Syncer) transform(key string, to int, src Entry, data []byte) []byte {
	if classOf(key, src).translated() && isText(data) {
		return s.trFor(to).Apply(data)
	}
	return data
}

func (s *Syncer) copySmall(ctx context.Context, jobs []copyJob) (int64, error) {
	from := jobs[0].from
	to := 1 - from
	paths := make([]string, len(jobs))
	for i, j := range jobs {
		paths[i] = s.abs(from, j.key)
	}
	files, err := s.ep(from).ReadMany(ctx, paths)
	if err != nil {
		return 0, err
	}
	var out []FileData
	var recs []struct {
		key  string
		l, r Side
	}
	var n int64
	for i, f := range files {
		if i >= len(jobs) || f.Meta.Mtime < 0 {
			continue // gone since: the next look sees it
		}
		j := jobs[i]
		data := s.transform(j.key, to, j.src, f.Data)
		out = append(out, FileData{Path: s.abs(to, j.key), Data: data, Meta: f.Meta})
		src := Side{Kind: KFile, Size: int64(len(f.Data)), Mtime: f.Meta.Mtime, Mode: f.Meta.Mode}
		dst := Side{Kind: KFile, Size: int64(len(data)), Mtime: f.Meta.Mtime, Mode: f.Meta.Mode}
		if isLogKey(j.key) {
			src.Off, dst.Off = src.Size, dst.Size
		}
		if from == sideL {
			recs = append(recs, struct {
				key  string
				l, r Side
			}{j.key, src, dst})
		} else {
			recs = append(recs, struct {
				key  string
				l, r Side
			}{j.key, dst, src})
		}
		n += int64(len(data))
	}
	if len(out) == 0 {
		return 0, nil
	}
	if err := s.ep(to).PutMany(ctx, out); err != nil {
		return 0, err
	}
	s.count(to, n)
	for _, r := range recs {
		s.base.Set(r.key, Rec{L: r.l, R: r.r})
	}
	return n, nil
}

func (s *Syncer) copyBig(ctx context.Context, j copyJob) (int64, error) {
	from, to := j.from, 1-j.from
	src, dst := s.abs(from, j.key), s.abs(to, j.key)
	translated := classOf(j.key, j.src).translated()
	var sent int64
	if translated {
		data, err := s.readAll(ctx, from, src, j.src.Size)
		if err != nil {
			return 0, err
		}
		data = s.transform(j.key, to, j.src, data)
		for off := int64(0); off < int64(len(data)) || off == 0; off += chunk {
			end := min(off+chunk, int64(len(data)))
			var final *Meta
			if end == int64(len(data)) {
				final = &Meta{Mode: j.src.Mode, Mtime: j.src.Mtime}
			}
			if err := s.ep(to).Put(ctx, dst, off, data[off:end], final); err != nil {
				return sent, err
			}
			sent += end - off
			if final != nil {
				break
			}
		}
		s.count(to, sent)
		s.recordCopy(j, Side{Kind: KFile, Size: int64(len(data)), Mtime: j.src.Mtime, Mode: j.src.Mode})
		return sent, nil
	}
	for off := int64(0); ; off += chunk {
		b, err := s.ep(from).Read(ctx, src, off, chunk)
		if err != nil {
			return sent, err
		}
		last := int64(len(b)) < chunk || off+int64(len(b)) >= j.src.Size
		var final *Meta
		if last {
			final = &Meta{Mode: j.src.Mode, Mtime: j.src.Mtime}
		}
		if err := s.ep(to).Put(ctx, dst, off, b, final); err != nil {
			return sent, err
		}
		sent += int64(len(b))
		s.count(to, int64(len(b)))
		if last {
			break
		}
	}
	// Changed while it went? Then don't call it agreed: the next look sends it again.
	if now, err := s.statKeys(ctx, from, []string{j.key}); err == nil && (now[0].Size != j.src.Size || now[0].Mtime != j.src.Mtime) {
		return sent, nil
	}
	s.recordCopy(j, Side{Kind: KFile, Size: sent, Mtime: j.src.Mtime, Mode: j.src.Mode})
	return sent, nil
}

func (s *Syncer) recordCopy(j copyJob, dst Side) {
	src := sideOf(j.src)
	if isLogKey(j.key) { // a copied conversation matches the other to its end
		src.Off, dst.Off = src.Size, dst.Size
	}
	if j.from == sideL {
		s.base.Set(j.key, Rec{L: src, R: dst})
	} else {
		s.base.Set(j.key, Rec{L: dst, R: src})
	}
}

func (s *Syncer) copyLink(ctx context.Context, j copyJob) error {
	to := 1 - j.from
	if err := s.ep(to).Symlink(ctx, s.abs(to, j.key), j.src.Link); err != nil {
		return err
	}
	now, err := s.statKeys(ctx, to, []string{j.key})
	if err != nil {
		return err
	}
	s.recordCopy(j, sideOf(now[0]))
	return nil
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// ---------- conversations: lines that only grow ----------

// tail reads a side's log from off to its last whole line.
func (s *Syncer) tail(ctx context.Context, side int, p string, off, size int64) ([]byte, error) {
	if size <= off {
		return nil, nil
	}
	var out []byte
	for at := off; at < size; at += chunk {
		b, err := s.ep(side).Read(ctx, p, at, min(chunk, size-at))
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
		if len(b) == 0 {
			break
		}
	}
	if i := bytes.LastIndexByte(out, '\n'); i >= 0 {
		return out[:i+1], nil
	}
	return nil, nil
}

// endsMatch checks that what both sides had matched up to really is the same line (the last
// bytes before the matched ends, translated): after a restart, a base a little behind would
// otherwise append lines twice.
func (s *Syncer) endsMatch(ctx context.Context, key string, b Rec) bool {
	if _, ok := s.verified.Load(key); ok {
		return true
	}
	if b.L.Off == 0 || b.R.Off == 0 {
		return b.L.Off == b.R.Off
	}
	const n = 160
	l, err1 := s.L.Read(ctx, s.abs(sideL, key), max(0, b.L.Off-n), min(n, b.L.Off))
	r, err2 := s.R.Read(ctx, s.abs(sideR, key), max(0, b.R.Off-n), min(n, b.R.Off))
	if err1 != nil || err2 != nil {
		return false
	}
	lt := s.tr.Apply(l)
	k := min(len(lt), len(r), 100)
	ok := k > 0 && bytes.Equal(lt[len(lt)-k:], r[len(r)-k:])
	if ok {
		s.verified.Store(key, true)
	}
	return ok
}

func (s *Syncer) syncLog(ctx context.Context, it item) error {
	key, l, r := it.key, it.l, it.r
	b, ok := s.base.Get(key)
	if !ok || (b.L.Off == 0 && b.R.Off == 0 && (l.Size > 0 || r.Size > 0)) || !s.endsMatch(ctx, key, b) {
		return s.pairLog(ctx, key, l, r)
	}
	cl, cr := differs(l, b.L), differs(r, b.R)
	if !cl && !cr {
		return nil
	}
	if l.Size < b.L.Off || r.Size < b.R.Off {
		return s.divergedLog(ctx, key, l, r) // rewritten, not grown
	}
	pl, pr := s.abs(sideL, key), s.abs(sideR, key)
	var lt, rt []byte
	var err error
	if l.Size > b.L.Off {
		if lt, err = s.tail(ctx, sideL, pl, b.L.Off, l.Size); err != nil {
			return err
		}
	}
	if r.Size > b.R.Off {
		if rt, err = s.tail(ctx, sideR, pr, b.R.Off, r.Size); err != nil {
			return err
		}
	}
	// Lines go to the end of the other side only when it ends with a whole line (none of its own
	// half written there).
	lPartial := l.Size != b.L.Off+int64(len(lt))
	rPartial := r.Size != b.R.Off+int64(len(rt))
	if (len(lt) > 0 && rPartial) || (len(rt) > 0 && lPartial) {
		return nil // next time
	}
	nb := Rec{L: sideOf(l), R: sideOf(r)}
	nb.L.Off, nb.R.Off = b.L.Off+int64(len(lt)), b.R.Off+int64(len(rt))
	// Both sides grew by the same lines: they reached both from a third place (another machine
	// paired with the same folder brought them here). They are matched, and go nowhere.
	nl, nr := sameLines(s.tr, lt, rt)
	lt, rt = lt[nl:], rt[nr:]
	if len(lt) > 0 {
		data := s.tr.Apply(lt)
		before, after, err := s.R.Append(ctx, pr, r.Size, data)
		if err != nil {
			return err
		}
		s.count(sideR, int64(len(data)))
		if before != r.Size {
			// More arrived there meanwhile: match the two again by their lines next time.
			s.base.Set(key, Rec{L: sideOf(l), R: sideOf(after)})
			s.verified.Delete(key)
			return nil
		}
		nb.R = appendedSide(after, before+int64(len(data)))
	}
	if len(rt) > 0 {
		data := s.tr.Reverse().Apply(rt)
		before, after, err := s.L.Append(ctx, pl, l.Size, data)
		if err != nil {
			return err
		}
		s.count(sideL, int64(len(data)))
		if before != l.Size {
			s.base.Set(key, Rec{L: sideOf(after), R: nb.R})
			s.verified.Delete(key)
			return nil
		}
		nb.L = appendedSide(after, before+int64(len(data)))
	}
	s.base.Set(key, nb)
	return nil
}

// sameLines is how far two sides' new lines are the same lines (lt as it reads there): in bytes
// of lt, and of rt.
func sameLines(tr *Translate, lt, rt []byte) (int, int) {
	nl, nr := 0, 0
	for {
		i := bytes.IndexByte(lt[nl:], '\n')
		j := bytes.IndexByte(rt[nr:], '\n')
		if i < 0 || j < 0 || !bytes.Equal(tr.Apply(lt[nl:nl+i+1]), rt[nr:nr+j+1]) {
			return nl, nr
		}
		nl, nr = nl+i+1, nr+j+1
	}
}

// appendedSide is a log as recorded after lines were appended to it, matched up to their end.
// When more came after them meanwhile (another writer), it is recorded as ending there: the next
// look sees the rest as new.
func appendedSide(after Entry, end int64) Side {
	sd := sideOf(after)
	sd.Size, sd.Off = end, end
	return sd
}

// pairLog matches a log on both sides with no reliable base: one is the start of the other
// (by their lines, translated), and the rest goes across; otherwise they went apart.
func (s *Syncer) pairLog(ctx context.Context, key string, l, r Entry) error {
	pl, pr := s.abs(sideL, key), s.abs(sideR, key)
	var li, ri LineInfo
	var e1, e2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); li, e1 = s.L.Lines(ctx, pl, -1, s.tr) }()
	go func() { defer wg.Done(); ri, e2 = s.R.Lines(ctx, pr, -1, nil) }()
	wg.Wait()
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	set := func(bl, br Side) {
		s.base.Set(key, Rec{L: bl, R: br})
		s.verified.Store(key, true)
	}
	at := func(e Entry, off int64) Side {
		sd := sideOf(e)
		sd.Off = off
		return sd
	}
	// unmatched: what was there isn't what was seen (another writer came first): match the two
	// again by their lines next time.
	unmatched := func(bl, br Side) error {
		s.base.Set(key, Rec{L: bl, R: br})
		s.verified.Delete(key)
		return nil
	}
	switch {
	case li.Lines == ri.Lines && li.Hash == ri.Hash:
		set(at(l, li.End), at(r, ri.End))
		return nil
	case li.Lines > ri.Lines:
		var start int64 // where this side's lines beyond the other's begin
		if ri.Lines > 0 {
			lk, err := s.L.Lines(ctx, pl, ri.Lines, s.tr)
			if err != nil {
				return err
			}
			if lk.Hash != ri.Hash {
				return s.divergedLog(ctx, key, l, r)
			}
			start = lk.End
		}
		if r.Size != ri.End {
			return nil // a line half written there: next time
		}
		t, err := s.tail(ctx, sideL, pl, start, li.End)
		if err != nil {
			return err
		}
		data := s.tr.Apply(t)
		before, after, err := s.R.Append(ctx, pr, ri.End, data)
		if err != nil {
			return err
		}
		s.count(sideR, int64(len(data)))
		if before != ri.End {
			return unmatched(sideOf(l), sideOf(after))
		}
		set(at(l, li.End), appendedSide(after, before+int64(len(data))))
		return nil
	case ri.Lines > li.Lines:
		var start int64
		if li.Lines > 0 {
			rk, err := s.R.Lines(ctx, pr, li.Lines, nil)
			if err != nil {
				return err
			}
			if rk.Hash != li.Hash {
				return s.divergedLog(ctx, key, l, r)
			}
			start = rk.End
		}
		if l.Size != li.End {
			return nil
		}
		t, err := s.tail(ctx, sideR, pr, start, ri.End)
		if err != nil {
			return err
		}
		data := s.tr.Reverse().Apply(t)
		before, after, err := s.L.Append(ctx, pl, li.End, data)
		if err != nil {
			return err
		}
		s.count(sideL, int64(len(data)))
		if before != li.End {
			return unmatched(sideOf(after), sideOf(r))
		}
		set(appendedSide(after, before+int64(len(data))), at(r, ri.End))
		return nil
	default:
		return s.divergedLog(ctx, key, l, r)
	}
}

// divergedLog: both sides wrote different lines (the same conversation going on in two places
// at once). The newer copy wins whole, and the other is kept aside.
func (s *Syncer) divergedLog(ctx context.Context, key string, l, r Entry) error {
	from := sideL
	if r.Mtime > l.Mtime {
		from = sideR
	}
	loser := pick(1-from, l, r)
	s.keepAside(ctx, key, 1-from, loser)
	s.opt.Log("warn", fmt.Sprintf("conversation %s went on in both places: kept %s's", path.Base(key), s.sideName(from)))
	j := copyJob{key: key, from: from, src: pick(from, l, r)}
	if _, err := s.copyBig(ctx, j); err != nil {
		return err
	}
	s.verified.Delete(key)
	b, _ := s.base.Get(key)
	b.L.Off, b.R.Off = b.L.Size, b.R.Size
	s.base.Set(key, b)
	return nil
}

// ---------- git ----------

// gitTips is a repository's refs (not symbolic ones) and the commits its worktrees are on.
func gitTips(ctx context.Context, ep Endpoint, dir string) (map[string]string, []string, []string, error) {
	out, code, err := ep.Exec(ctx, dir, []string{"git", "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)"}, nil, "", "")
	if err != nil {
		return nil, nil, nil, err
	}
	if code != 0 {
		return nil, nil, nil, fmt.Errorf("git for-each-ref: %s", firstLine(out))
	}
	refs := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) == 3 && f[2] == "" && f[0] != "" {
			refs[f[0]] = f[1]
		}
	}
	wl, _, _ := ep.Exec(ctx, dir, []string{"git", "worktree", "list", "--porcelain"}, nil, "", "")
	var heads, trees []string
	for _, line := range strings.Split(string(wl), "\n") {
		if h, ok := strings.CutPrefix(line, "HEAD "); ok && h != "" {
			heads = append(heads, h)
		}
		if w, ok := strings.CutPrefix(line, "worktree "); ok {
			trees = append(trees, w)
		}
	}
	return refs, heads, trees, nil
}

func (s *Syncer) isRepo(ctx context.Context, side int, dir string) bool {
	st, err := s.ep(side).Stat(ctx, dir, []string{".git"})
	return err == nil && len(st) == 1 && st[0].Kind == KDir
}

// syncRepo keeps a repository's history and refs the same on both sides: the objects one side
// lacks go as a pack, then refs move. A repository only one side has is first brought to the
// other from its origin. It says whether it brought one.
func (s *Syncer) syncRepo(ctx context.Context, repo string) (bool, error) {
	dirs := [2]string{join(s.P.Local, repo), join(s.P.Remote, repo)}
	has := [2]bool{s.isRepo(ctx, sideL, dirs[0]), s.isRepo(ctx, sideR, dirs[1])}
	if !has[0] && !has[1] {
		return false, nil
	}
	seeded := -1
	if has[0] != has[1] {
		from := sideL
		if has[1] {
			from = sideR
		}
		if err := s.seedRepo(ctx, from, repo, dirs); err != nil {
			return false, err
		}
		// What `git init` just wrote there (HEAD, config, hooks…) is no one's work: the
		// repository's own files go from where it came from, however new the others are.
		s.seeded.Store(repo, from)
		seeded = 1 - from
	}
	var refs [2]map[string]string
	var heads, trees [2][]string
	for side := sideL; side <= sideR; side++ {
		var err error
		if refs[side], heads[side], trees[side], err = gitTips(ctx, s.ep(side), dirs[side]); err != nil {
			return false, err
		}
	}
	tips := func(side int) []string {
		var out []string
		for _, v := range refs[side] {
			out = append(out, v)
		}
		return append(out, heads[side]...)
	}
	var sendErr error
	for from := sideL; from <= sideR; from++ {
		to := 1 - from
		// One way failing doesn't stop the other: what it brings may be what this side lacked.
		err := s.sendObjects(ctx, from, dirs[from], dirs[to], tips(from), tips(to), trees[from])
		// A side missing an object its own history needs (a broken repository: packing fails
		// on it every time) gets it from the other side, then packs again.
		for try := 0; err != nil && try < 3; try++ {
			sha := missingObject(err)
			if sha == "" {
				break
			}
			if ferr := s.fetchMissing(ctx, from, dirs, sha, tips(from)); ferr != nil {
				err = fmt.Errorf("%w (and getting %s from %s: %v)", err, sha[:12], s.sideName(to), ferr)
				break
			}
			s.opt.Log("info", fmt.Sprintf("git in %s: brought object %s it lacked from %s", repo, sha[:12], s.sideName(to)))
			err = s.sendObjects(ctx, from, dirs[from], dirs[to], tips(from), tips(to), trees[from])
		}
		if err != nil && sendErr == nil {
			sendErr = fmt.Errorf("sending git objects to %s: %w", s.sideName(to), err)
		}
	}
	if sendErr != nil {
		return false, sendErr
	}
	if err := s.syncRefs(ctx, repo, dirs, refs); err != nil {
		return false, err
	}
	if seeded >= 0 {
		if err := s.materialize(ctx, 1-seeded, repo, dirs, trees[1-seeded]); err != nil {
			return true, err
		}
	}
	return seeded >= 0, nil
}

// seedRepo makes a repository on the side that lacks it: from its origin (fast where that side
// is in a datacenter) or, with no origin there, empty (the objects then go as a pack).
func (s *Syncer) seedRepo(ctx context.Context, from int, repo string, dirs [2]string) error {
	to := 1 - from
	src, dst := s.ep(from), s.ep(to)
	url, _, _ := src.Exec(ctx, dirs[from], []string{"git", "config", "--get", "remote.origin.url"}, nil, "", "")
	home := s.homeL
	if to == sideR {
		home = s.homeR
	}
	if out, code, err := dst.Exec(ctx, home, []string{"git", "init", "-q", dirs[to]}, nil, "", ""); err != nil || code != 0 {
		return fmt.Errorf("git init on %s: %v %s", s.sideName(to), err, firstLine(out))
	}
	u := strings.TrimSpace(string(url))
	if u == "" {
		return nil
	}
	s.setState("copying", fmt.Sprintf("Getting %s's history on %s from %s", path.Base(dirs[to]), s.sideName(to), shortURL(u)))
	dst.Exec(ctx, dirs[to], []string{"git", "remote", "add", "origin", u}, nil, "", "")
	started := time.Now()
	out, code, err := dst.Exec(ctx, dirs[to], []string{"git", "fetch", "--quiet", "origin"}, nil, "", "")
	if err != nil || code != 0 {
		s.opt.Log("warn", fmt.Sprintf("%s couldn't fetch from %s (%v %s): the history goes from %s instead", s.sideName(to), shortURL(u), err, firstLine(out), s.sideName(from)))
		return nil
	}
	s.opt.Log("info", fmt.Sprintf("%s fetched %s's history from %s in %s", s.sideName(to), path.Base(dirs[to]), shortURL(u), time.Since(started).Round(time.Second)))
	return nil
}

func shortURL(u string) string {
	u = strings.TrimSuffix(u, ".git")
	for _, p := range []string{"https://", "git@", "ssh://"} {
		u = strings.TrimPrefix(u, p)
	}
	return strings.Replace(u, ":", "/", 1)
}

// sendObjects sends a pack of what one side's refs, worktrees and staged files reach that the
// other side's tips don't.
func (s *Syncer) sendObjects(ctx context.Context, from int, dirFrom, dirTo string, tipsFrom, tipsTo, treesFrom []string) error {
	src, dst := s.ep(from), s.ep(1-from)
	// Only tips this side has go in: its own can name a commit it never got (a worktree made
	// and removed on the other side before its commit came over: the removal doesn't travel,
	// and packing "everything" failed on it), and the other side's can only be left out if
	// they're known here.
	known := map[string]bool{}
	if all := append(append([]string{}, tipsFrom...), tipsTo...); len(all) > 0 {
		out, _, err := src.Exec(ctx, dirFrom, []string{"git", "cat-file", "--batch-check=%(objectname) %(objecttype)"}, []byte(strings.Join(all, "\n")+"\n"), "", "")
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[1] != "missing" {
				known[f[0]] = true
			}
		}
	}
	var in bytes.Buffer
	seen := map[string]bool{}
	for _, t := range tipsTo {
		if known[t] && !seen["^"+t] {
			seen["^"+t] = true
			in.WriteString("^" + t + "\n")
		}
	}
	for _, t := range tipsFrom {
		if known[t] && !seen[t] {
			seen[t] = true
			in.WriteString(t + "\n")
		}
	}
	// Staged files: their objects aren't in any commit yet.
	staged := s.stagedBlobs(ctx, src, treesFrom)
	if len(staged) > 0 {
		out, _, _ := dst.Exec(ctx, dirTo, []string{"git", "cat-file", "--batch-check=%(objectname) %(objecttype)"}, []byte(strings.Join(staged, "\n")+"\n"), "", "")
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[1] == "missing" {
				in.WriteString(f[0] + "\n")
			}
		}
	}
	return s.sendPack(ctx, from, dirFrom, dirTo, in.Bytes())
}

// sentPacks: what each pack sent was made from (side, folders → its pack-objects input), so
// the same objects don't go again. When the refs can't follow (the other way failed), the next
// round asks for the same pack: it went every 30 seconds, and a repository filled with 1029
// copies of it (3.5 GB) on 2026-12-03.
var sentPacks sync.Map

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var objectName = regexp.MustCompile(`\b[0-9a-f]{40}\b`)

// missingObject is the object a failed pack-objects said it couldn't read ("" if it didn't).
func missingObject(err error) string {
	msg := err.Error()
	if !strings.Contains(msg, "pack-objects") {
		return ""
	}
	low := strings.ToLower(msg)
	if !strings.Contains(low, "could not read") && !strings.Contains(low, "could not parse") && !strings.Contains(low, "unable to read") && !strings.Contains(low, "missing") {
		return ""
	}
	return objectName.FindString(msg)
}

// fetchMissing brings to side what the other side has of an object it lacks: for a commit, its
// history down to what side's tips already hold (those that don't contain it); for a tree or
// blob, the object with all it holds.
func (s *Syncer) fetchMissing(ctx context.Context, side int, dirs [2]string, sha string, tipsSide []string) error {
	other := 1 - side
	ep := s.ep(other)
	out, _, err := ep.Exec(ctx, dirs[other], []string{"git", "cat-file", "-t", sha}, nil, "", "")
	if err != nil {
		return err
	}
	kind := strings.TrimSpace(string(out))
	switch kind {
	case "commit", "tree", "blob", "tag":
	default:
		return errors.New("it doesn't have it either")
	}
	var in bytes.Buffer
	in.WriteString(sha + "\n")
	if kind == "commit" && len(tipsSide) > 0 {
		// side's tips the other side knows, except those that contain the commit (they'd leave
		// it out): known through the other side's refs, which are mostly the same ones.
		out, _, err := ep.Exec(ctx, dirs[other], []string{"git", "for-each-ref", "--contains", sha, "--format=%(objectname)"}, nil, "", "")
		if err != nil {
			return err
		}
		contains := map[string]bool{}
		for _, l := range strings.Fields(string(out)) {
			contains[l] = true
		}
		all, _, _ := ep.Exec(ctx, dirs[other], []string{"git", "for-each-ref", "--format=%(objectname)"}, nil, "", "")
		refs := map[string]bool{}
		for _, l := range strings.Fields(string(all)) {
			refs[l] = true
		}
		seen := map[string]bool{}
		for _, t := range tipsSide {
			if refs[t] && !contains[t] && !seen[t] {
				seen[t] = true
				in.WriteString("^" + t + "\n")
			}
		}
	}
	return s.sendPack(ctx, other, dirs[other], dirs[side], in.Bytes())
}

// sendPack makes a pack on one side from pack-objects input (tips, ^tips, objects) and adds it
// to the other side's repository. Input already sent once from here to there is skipped.
func (s *Syncer) sendPack(ctx context.Context, from int, dirFrom, dirTo string, input []byte) error {
	src, dst := s.ep(from), s.ep(1-from)
	key := s.sideName(from) + "\x00" + dirFrom + "\x00" + dirTo
	sum := hashBytes(input)
	if v, ok := sentPacks.Load(key); ok && v.(string) == sum {
		return nil
	}
	sent := func() { sentPacks.Store(key, sum) }
	tmpFrom := join(dirFrom, ".git/sky-tmp/out-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".pack")
	out, code, err := src.Exec(ctx, dirFrom, []string{"git", "pack-objects", "--revs", "--stdout", "-q"}, input, "", tmpFrom)
	defer src.Remove(ctx, dirFrom, tmpFrom)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git pack-objects: %s", firstLine(out))
	}
	head, err := src.Read(ctx, tmpFrom, 0, 12)
	if err != nil {
		return err
	}
	if len(head) < 12 || string(head[:4]) != "PACK" {
		return errors.New("git pack-objects made no pack")
	}
	n := int64(head[8])<<24 | int64(head[9])<<16 | int64(head[10])<<8 | int64(head[11])
	if n == 0 {
		sent()
		return nil
	}
	st, err := src.Stat(ctx, "/", []string{strings.TrimPrefix(tmpFrom, "/")})
	if err != nil || len(st) == 0 {
		return fmt.Errorf("the pack: %v", err)
	}
	size := st[0].Size
	if size > 8<<20 {
		s.setState("copying", fmt.Sprintf("Sending %d git objects (%s) to %s", n, byteSize(size), s.sideName(1-from)))
	}
	tmpTo := join(dirTo, ".git/sky-tmp/in-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".pack")
	defer dst.Remove(ctx, dirTo, tmpTo)
	for off := int64(0); off < size; off += chunk {
		b, err := src.Read(ctx, tmpFrom, off, chunk)
		if err != nil {
			return err
		}
		var final *Meta
		if off+int64(len(b)) >= size {
			final = &Meta{Mode: 0o644, Mtime: time.Now().UnixNano()}
		}
		if err := dst.Put(ctx, tmpTo, off, b, final); err != nil {
			return err
		}
		s.count(1-from, int64(len(b)))
	}
	out, code, err = dst.Exec(ctx, dirTo, []string{"git", "index-pack", "--stdin", "--fix-thin"}, nil, tmpTo, "")
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git index-pack: %s", firstLine(out))
	}
	sent()
	return nil
}

// stagedBlobs lists the objects of what is staged (and not committed) in a side's worktrees.
func (s *Syncer) stagedBlobs(ctx context.Context, ep Endpoint, trees []string) []string {
	var out []string
	for _, wt := range trees {
		b, code, err := ep.Exec(ctx, wt, []string{"git", "diff", "--cached", "--raw", "--no-abbrev", "-z", "--no-renames"}, nil, "", "")
		if err != nil || code != 0 {
			continue
		}
		// ":<mode> <mode> <old> <new> <status>\0<path>\0"
		for _, f := range bytes.Split(b, []byte{0}) {
			if len(f) > 0 && f[0] == ':' {
				p := strings.Fields(string(f))
				if len(p) >= 4 && strings.Trim(p[3], "0") != "" {
					out = append(out, p[3])
				}
			}
		}
	}
	return out
}

// syncRefs moves refs so both sides have the same: a ref that moved on one side moves on the
// other; moved on both, the one ahead wins, and when they went apart the newer commit wins and
// the other is kept as refs/sky/conflict/<side>/…
func (s *Syncer) syncRefs(ctx context.Context, repo string, dirs [2]string, refs [2]map[string]string) error {
	base := s.base.Refs(repo)
	names := map[string]bool{}
	for _, m := range []map[string]string{refs[0], refs[1], base} {
		for k := range m {
			names[k] = true
		}
	}
	var ops [2][]RefOp
	result := map[string]string{}
	for _, n := range sortedKeys(names) {
		if strings.HasPrefix(n, "refs/sky/") {
			continue
		}
		l, r, b := refs[0][n], refs[1][n], base[n]
		if l == r {
			if l != "" {
				result[n] = l
			}
			continue
		}
		cl, cr := l != b, r != b
		_, inBase := base[n]
		if !inBase && len(base) == 0 {
			cl, cr = true, true // never in sync: decide by history
		}
		win := -1
		switch {
		case cl && !cr:
			win = sideL
		case cr && !cl:
			win = sideR
		case l == "":
			win = sideR
		case r == "":
			win = sideL
		default:
			win = s.ahead(ctx, dirs, n, l, r)
		}
		v := l
		if win == sideR {
			v = r
		}
		lose := 1 - win
		old := refs[lose][n]
		if v == "" {
			ops[lose] = append(ops[lose], RefOp{Verb: "delete", Ref: n, Old: old})
			continue
		}
		if old == "" {
			ops[lose] = append(ops[lose], RefOp{Verb: "create", Ref: n, New: v})
		} else {
			ops[lose] = append(ops[lose], RefOp{Verb: "update", Ref: n, New: v, Old: old})
		}
		result[n] = v
	}
	for side := sideL; side <= sideR; side++ {
		if len(ops[side]) == 0 {
			continue
		}
		var in bytes.Buffer
		for _, o := range ops[side] {
			switch o.Verb {
			case "create":
				fmt.Fprintf(&in, "create %s %s\n", o.Ref, o.New)
			case "update":
				fmt.Fprintf(&in, "update %s %s %s\n", o.Ref, o.New, o.Old)
			case "delete":
				fmt.Fprintf(&in, "delete %s %s\n", o.Ref, o.Old)
			}
		}
		out, code, err := s.ep(side).Exec(ctx, dirs[side], []string{"git", "update-ref", "--stdin"}, in.Bytes(), "", "")
		if err != nil {
			return err
		}
		if code != 0 {
			// Something moved meanwhile: the next look sorts it out.
			return fmt.Errorf("moving refs on %s: %s", s.sideName(side), firstLine(out))
		}
	}
	s.base.SetRefs(repo, result)
	return nil
}

// ahead picks between two values of a ref: the one that has the other in its history, or when
// they went apart, the newer commit (the other is kept under refs/sky/conflict on both sides).
func (s *Syncer) ahead(ctx context.Context, dirs [2]string, ref, l, r string) int {
	isAnc := func(a, b string) bool {
		_, code, err := s.L.Exec(ctx, dirs[0], []string{"git", "merge-base", "--is-ancestor", a, b}, nil, "", "")
		return err == nil && code == 0
	}
	if isAnc(r, l) {
		return sideL
	}
	if isAnc(l, r) {
		return sideR
	}
	when := func(sha string) int64 {
		out, _, _ := s.L.Exec(ctx, dirs[0], []string{"git", "log", "-1", "--format=%ct", sha}, nil, "", "")
		n, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		return n
	}
	win, lose, loser := sideL, r, sideR
	if when(r) > when(l) {
		win, lose, loser = sideR, l, sideL
	}
	keep := "refs/sky/conflict/" + safeName(s.sideName(loser)) + "/" + strings.TrimPrefix(ref, "refs/")
	for side := sideL; side <= sideR; side++ {
		s.ep(side).Exec(ctx, dirs[side], []string{"git", "update-ref", keep, lose}, nil, "", "")
	}
	s.opt.Log("warn", fmt.Sprintf("%s went apart on both sides: kept %s's; the other is %s", ref, s.sideName(win), keep))
	return win
}

// materialize writes, on the side a repository was just brought to, the files its worktrees
// have as git has them, from git itself, with the times they have on the side they came from.
func (s *Syncer) materialize(ctx context.Context, from int, repo string, dirs [2]string, trees []string) error {
	to := 1 - from
	rootFrom, rootTo := s.P.Local, s.P.Remote
	if from == sideR {
		rootFrom, rootTo = s.P.Remote, s.P.Local
	}
	for _, wt := range trees {
		rel, ok := relUnder(rootFrom, wt)
		if !ok {
			continue // a worktree outside the folder stays where it is
		}
		blobs, err := s.ep(from).CleanTracked(ctx, wt)
		if err != nil {
			return err
		}
		var size int64
		for _, b := range blobs {
			size += b.Size
		}
		s.setState("copying", fmt.Sprintf("Writing %d files of %s from git on %s (%s)", len(blobs), orDot(rel), s.sideName(to), byteSize(size)))
		started := time.Now()
		n, err := s.ep(to).Materialize(ctx, dirs[to], join(rootTo, rel), blobs)
		if err != nil {
			return err
		}
		s.opt.Log("info", fmt.Sprintf("%s: %d files written from git on %s in %s", orDot(rel), n, s.sideName(to), time.Since(started).Round(time.Second)))
	}
	return nil
}
