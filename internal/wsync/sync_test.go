package wsync

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A pair of folders on this computer, the "machine" one reached through the agent's protocol,
// each with a home folder of its own and at a different path (so paths are translated).
type rig struct {
	t                *testing.T
	base, hl, hr     string
	lws, rws, origin string
	s                *Syncer
	cancel           func()
	done             chan error
	wrapL, wrapR     func(Endpoint) Endpoint // stand between the sync and each side
	tune             func(*Syncer)           // before it runs
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command(args[0], args[1:]...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newRig(t *testing.T) *rig {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	r := &rig{t: t, base: base, hl: filepath.Join(base, "hl"), hr: filepath.Join(base, "hr")}
	r.lws = filepath.Join(r.hl, "code", "proj")
	r.rws = filepath.Join(r.hr, "work", "proj")
	r.origin = filepath.Join(base, "origin.git")
	run(t, base, "git", "init", "-q", "--bare", "-b", "main", r.origin)
	run(t, base, "git", "clone", "-q", r.origin, r.lws)
	write(t, filepath.Join(r.lws, "a.txt"), "a1\n")
	write(t, filepath.Join(r.lws, "sub", "b.txt"), "b1\n")
	write(t, filepath.Join(r.lws, ".gitignore"), "node_modules/\n")
	run(t, r.lws, "git", "add", "-A")
	run(t, r.lws, "git", "commit", "-q", "-m", "one")
	// A submodule entry with its (empty) folder.
	run(t, r.lws, "git", "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(run(t, r.lws, "git", "rev-parse", "HEAD"))+",vendor/mod")
	os.MkdirAll(filepath.Join(r.lws, "vendor", "mod"), 0o755)
	run(t, r.lws, "git", "commit", "-q", "-m", "submodule")
	run(t, r.lws, "git", "push", "-q", "origin", "HEAD:main")
	// Work the origin doesn't have: a commit, a change, something staged, something new.
	write(t, filepath.Join(r.lws, "c.txt"), "c1\n")
	run(t, r.lws, "git", "add", "c.txt")
	run(t, r.lws, "git", "commit", "-q", "-m", "local only")
	write(t, filepath.Join(r.lws, "a.txt"), "a2 changed\n")
	write(t, filepath.Join(r.lws, "d.txt"), "d staged\n")
	run(t, r.lws, "git", "add", "d.txt")
	write(t, filepath.Join(r.lws, "e.txt"), "e new\n")
	write(t, filepath.Join(r.lws, "node_modules", "x.js"), "built here\n")
	// A worktree inside the folder, with a change of its own.
	run(t, r.lws, "git", "worktree", "add", "-q", "-b", "w1", filepath.Join(r.lws, ".claude", "worktrees", "w1"))
	write(t, filepath.Join(r.lws, ".claude", "worktrees", "w1", "sub", "b.txt"), "b in worktree\n")
	// HEAD on a branch other than any `git init` default, and settings of this side's own:
	// the machine's fresh repository must not replace them (it did once: HEAD went to master).
	run(t, r.lws, "git", "checkout", "-q", "-b", "trunk")
	run(t, r.lws, "git", "config", "branch.trunk.note", "mine")
	// A conversation that ran here.
	conv := filepath.Join(r.hl, ".claude", "projects", ClaudeProjectName(r.lws))
	write(t, filepath.Join(conv, "s1.jsonl"),
		`{"cwd":"`+r.lws+`","n":1}`+"\n"+`{"cwd":"`+r.lws+`","n":2,"file":"`+r.lws+`/a.txt"}`+"\n")
	write(t, filepath.Join(conv, "memory", "MEMORY.md"), "lives at "+r.lws+"\n")
	os.MkdirAll(r.hr, 0o755)
	return r
}

// gitFiles is a repository's HEAD and config, to check they are as they were.
func gitFiles(dir string) string {
	return read(filepath.Join(dir, ".git", "HEAD")) + read(filepath.Join(dir, ".git", "config"))
}

func (r *rig) start() {
	t := r.t
	// The "machine": an agent over pipes, as over ssh.
	toAgentR, toAgentW := io.Pipe()
	fromAgentR, fromAgentW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		ServeAs(ctx, Local{Home: r.hr}, toAgentR, fromAgentW)
		fromAgentW.Close()
	}()
	var remote Endpoint = NewRemote("box", fromAgentR, toAgentW, func() error { toAgentW.Close(); return nil })
	var local Endpoint = Local{Home: r.hl}
	if r.wrapL != nil {
		local = r.wrapL(local)
	}
	if r.wrapR != nil {
		remote = r.wrapR(remote)
	}
	r.s = NewSyncer(Pair{ID: "t", Local: r.lws, Remote: r.rws}, local, remote, Options{
		StateDir:    filepath.Join(r.base, "state"),
		ConflictDir: filepath.Join(r.base, "conflicts"),
		Log:         func(level, msg string) { t.Logf("%s: %s", level, msg) },
		RemoteName:  "box",
	})
	if r.tune != nil {
		r.tune(r.s)
	}
	r.done = make(chan error, 1)
	r.cancel = func() {
		cancel()
		toAgentW.Close()
		<-r.done
	}
	go func() { r.done <- r.s.Run(ctx) }()
	waitFor(t, "the first sync", func() bool {
		st := r.s.Status()
		if st.State == "error" {
			t.Fatalf("sync failed: %s", st.Error)
		}
		return st.State == "watching"
	})
}

func TestPairFirstSyncAndLive(t *testing.T) {
	r := newRig(t)
	before := gitFiles(r.lws)
	r.start()
	defer func() { r.cancel() }()
	if got := gitFiles(r.lws); got != before {
		t.Fatalf("this side's HEAD/config changed:\n%s\nwas:\n%s", got, before)
	}
	if got := read(filepath.Join(r.rws, ".git", "HEAD")); got != "ref: refs/heads/trunk\n" {
		t.Errorf("HEAD there = %q", got)
	}

	// The first sync: the work, git and all, and the conversation with its paths translated.
	for name, want := range map[string]string{"a.txt": "a2 changed\n", "sub/b.txt": "b1\n", "c.txt": "c1\n", "d.txt": "d staged\n", "e.txt": "e new\n",
		".claude/worktrees/w1/sub/b.txt": "b in worktree\n"} {
		if got := read(filepath.Join(r.rws, name)); got != want {
			t.Errorf("%s there = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(r.rws, "node_modules")); err == nil {
		t.Error("node_modules went across")
	}
	if got, want := run(t, r.rws, "git", "status", "--porcelain"), run(t, r.lws, "git", "status", "--porcelain"); got != want {
		t.Errorf("git status there:\n%s\nhere:\n%s", got, want)
	}
	if fi, err := os.Stat(filepath.Join(r.rws, "vendor", "mod")); err != nil || !fi.IsDir() {
		t.Errorf("the submodule's folder isn't there: %v", err)
	}
	if got := run(t, r.rws, "git", "log", "--format=%s"); got != "local only\nsubmodule\none\n" {
		t.Errorf("history there: %q", got)
	}
	wtR := filepath.Join(r.rws, ".claude", "worktrees", "w1")
	if got := run(t, wtR, "git", "status", "--porcelain"); got != " M sub/b.txt\n" {
		t.Errorf("worktree there: %q", got)
	}
	convR := filepath.Join(r.hr, ".claude", "projects", ClaudeProjectName(r.rws))
	convL := filepath.Join(r.hl, ".claude", "projects", ClaudeProjectName(r.lws))
	if got := read(filepath.Join(convR, "s1.jsonl")); !strings.Contains(got, `"cwd":"`+r.rws+`"`) || strings.Contains(got, r.lws) {
		t.Errorf("conversation there: %s", got)
	}
	if got := read(filepath.Join(convR, "memory", "MEMORY.md")); got != "lives at "+r.rws+"\n" {
		t.Errorf("memory there: %q", got)
	}

	// Claude goes on there: its new lines come here, translated, appended to the same file.
	f, _ := os.OpenFile(filepath.Join(convR, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"cwd":"` + r.rws + `","n":3}` + "\n")
	f.Close()
	waitFor(t, "the new line here", func() bool {
		return strings.Contains(read(filepath.Join(convL, "s1.jsonl")), `{"cwd":"`+r.lws+`","n":3}`)
	})
	if n := strings.Count(read(filepath.Join(convL, "s1.jsonl")), "\n"); n != 3 {
		t.Errorf("conversation here has %d lines, want 3", n)
	}
	// And here: lines go there.
	f, _ = os.OpenFile(filepath.Join(convL, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"cwd":"` + r.lws + `","n":4}` + "\n")
	f.Close()
	waitFor(t, "the new line there", func() bool {
		return strings.Contains(read(filepath.Join(convR, "s1.jsonl")), `{"cwd":"`+r.rws+`","n":4}`)
	})
	// A new conversation there shows up here.
	write(t, filepath.Join(convR, "s2.jsonl"), `{"cwd":"`+r.rws+`"}`+"\n")
	waitFor(t, "a new conversation here", func() bool {
		return read(filepath.Join(convL, "s2.jsonl")) == `{"cwd":"`+r.lws+`"}`+"\n"
	})

	// A file made here goes there; one deleted here goes away there.
	write(t, filepath.Join(r.lws, "f.txt"), "f here\n")
	os.Remove(filepath.Join(r.lws, "e.txt"))
	waitFor(t, "f.txt there and e.txt gone", func() bool {
		_, err := os.Stat(filepath.Join(r.rws, "e.txt"))
		return read(filepath.Join(r.rws, "f.txt")) == "f here\n" && os.IsNotExist(err)
	})

	// A commit there: the history, the branch and the index come here.
	run(t, r.rws, "git", "add", "f.txt")
	run(t, r.rws, "git", "commit", "-q", "-m", "made there")
	waitFor(t, "the commit here", func() bool {
		out, _ := exec.Command("git", "-C", r.lws, "log", "-1", "--format=%s").Output()
		return string(out) == "made there\n"
	})
	waitFor(t, "the same status here", func() bool {
		a, _ := exec.Command("git", "-C", r.lws, "status", "--porcelain").Output()
		b, _ := exec.Command("git", "-C", r.rws, "status", "--porcelain").Output()
		return string(a) == string(b)
	})
}

func TestPairConflictAfterRestart(t *testing.T) {
	r := newRig(t)
	r.start()
	r.cancel()
	// Both sides change the same file while nothing syncs: the newer wins, the other is kept.
	write(t, filepath.Join(r.lws, "e.txt"), "here's version\n")
	time.Sleep(20 * time.Millisecond)
	write(t, filepath.Join(r.rws, "e.txt"), "there's newer version\n")
	// And lines are added on both sides of the conversation: both keep all of them.
	convR := filepath.Join(r.hr, ".claude", "projects", ClaudeProjectName(r.rws))
	convL := filepath.Join(r.hl, ".claude", "projects", ClaudeProjectName(r.lws))
	f, _ := os.OpenFile(filepath.Join(convR, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"there":1}` + "\n")
	f.Close()
	r.start()
	defer r.cancel()
	if got := read(filepath.Join(r.lws, "e.txt")); got != "there's newer version\n" {
		t.Errorf("e.txt here = %q", got)
	}
	kept, _ := filepath.Glob(filepath.Join(r.base, "conflicts", "t", "*", "e.txt.*"))
	if len(kept) != 1 || read(kept[0]) != "here's version\n" {
		t.Errorf("kept aside: %v", kept)
	}
	if !strings.Contains(read(filepath.Join(convL, "s1.jsonl")), `{"there":1}`) {
		t.Errorf("the line from there didn't come")
	}
	if n := strings.Count(read(filepath.Join(convR, "s1.jsonl")), "\n"); n != 3 {
		t.Errorf("conversation there has %d lines, want 3 (nothing twice)", n)
	}
}

// Paired again with no record of the last sync (a new pair over old copies): what changed on
// either side since wins, nothing of it is lost.
func TestPairAgainNewerWins(t *testing.T) {
	r := newRig(t)
	r.start()
	r.cancel()
	os.RemoveAll(filepath.Join(r.base, "state")) // the pair was removed and made again
	write(t, filepath.Join(r.lws, "sub", "b.txt"), "older here\n")
	time.Sleep(20 * time.Millisecond)
	write(t, filepath.Join(r.rws, "sub", "b.txt"), "newer there\n")
	write(t, filepath.Join(r.lws, "e.txt"), "newer here\n")
	r.start()
	defer r.cancel()
	if got := read(filepath.Join(r.lws, "sub", "b.txt")); got != "newer there\n" {
		t.Errorf("b.txt here = %q, want the newer copy from there", got)
	}
	if got := read(filepath.Join(r.rws, "e.txt")); got != "newer here\n" {
		t.Errorf("e.txt there = %q", got)
	}
}

// The same conversation named twice in one batch (its file and its folder changed) is
// appended to once.
func TestReconcileOncePerFile(t *testing.T) {
	r := newRig(t)
	r.start()
	defer r.cancel()
	convR := filepath.Join(r.hr, ".claude", "projects", ClaudeProjectName(r.rws))
	convL := filepath.Join(r.hl, ".claude", "projects", ClaudeProjectName(r.lws))
	f, _ := os.OpenFile(filepath.Join(convR, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"twice?":1}` + "\n")
	f.Close()
	key := "c/" + ClaudeProjectName(r.lws) + "/s1.jsonl"
	st, _ := r.s.statKeys(context.Background(), sideR, []string{key})
	lt, _ := r.s.statKeys(context.Background(), sideL, []string{key})
	it := item{key: key, l: lt[0], r: st[0]}
	if err := r.s.reconcile(context.Background(), []item{it, it, it}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(read(filepath.Join(convL, "s1.jsonl")), `{"twice?":1}`); n != 1 {
		t.Errorf("the new line is here %d times", n)
	}
}

func TestDeletionTravels(t *testing.T) {
	for k, want := range map[string]bool{"w/a.txt": true, "c/x/s.jsonl": false, "w/.git/worktrees/w1/gitdir": false, "w/.git/index": true} {
		if got := deletionTravels(k); got != want {
			t.Errorf("deletionTravels(%q) = %v", k, got)
		}
	}
}

func TestSkipped(t *testing.T) {
	for p, want := range map[string]bool{
		"a/node_modules/x": true, ".git/objects/ab/cd": true, ".git/refs/heads/main": true, ".git/index.lock": true,
		".git/HEAD": false, ".git/index": false, "x/.git": false, ".git/worktrees/w/HEAD": false, "src/a.ts": false,
		"f.sky-part": true, ".git/packed-refs": true, "a/.venv/bin/python": true,
		".git/logs/HEAD": true, ".git/worktrees/w/logs/HEAD": true, "logs/app.log": false,
	} {
		if got := Skipped(p); got != want {
			t.Errorf("Skipped(%q) = %v", p, got)
		}
	}
}

// A leftover worktree entry naming a commit this side never got (a worktree made and removed
// on the machine before its commit came over; the removal doesn't travel) stopped git objects
// going either way: packing "everything" here failed on it, before the other side's turn.
func TestGitLeftoverWorktreeHead(t *testing.T) {
	r := newRig(t)
	r.start()
	r.cancel()
	wt := filepath.Join(r.lws, ".git", "worktrees", "gone")
	write(t, filepath.Join(wt, "HEAD"), "068dcadc76309a9a3809ef8cdac11d57e8ef19e8\n")
	write(t, filepath.Join(wt, "gitdir"), filepath.Join(r.base, "nowhere", ".git")+"\n")
	write(t, filepath.Join(wt, "commondir"), "../..\n")
	commit := func(dir, ref, msg string) string {
		sha := strings.TrimSpace(run(t, dir, "git", "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", msg))
		run(t, dir, "git", "update-ref", ref, sha)
		return sha
	}
	here := commit(r.lws, "refs/heads/from-here", "here")
	there := commit(r.rws, "refs/heads/from-there", "there")
	r.start()
	defer r.cancel()
	has := func(dir, sha string) bool {
		return exec.Command("git", "-C", dir, "cat-file", "-e", sha+"^{commit}").Run() == nil
	}
	waitFor(t, "the machine's commit here and this side's there", func() bool {
		return has(r.lws, there) && has(r.rws, here)
	})
}
