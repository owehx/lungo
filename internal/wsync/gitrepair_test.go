package wsync

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A repository here missing a commit its own history needs (the Mac's rubi repository on
// 2026-12-03: packing failed on it every round, the other way brought the same pack every
// time, 1029 of them) gets it from the machine, and then everything goes both ways.
func TestGitMissingObjectRepaired(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	base, _ := filepath.EvalSymlinks(t.TempDir())
	lroot, rroot := filepath.Join(base, "l"), filepath.Join(base, "r")
	l, r := filepath.Join(lroot, "proj"), filepath.Join(rroot, "proj")
	run(t, base, "git", "init", "-q", "-b", "main", l)
	write(t, filepath.Join(l, "a.txt"), "a\n")
	run(t, l, "git", "add", "-A")
	run(t, l, "git", "commit", "-q", "-m", "one")
	run(t, base, "git", "clone", "-q", l, r)
	run(t, r, "git", "checkout", "-q", "-b", "feat")
	commit := func(dir, file, msg string) string {
		write(t, filepath.Join(dir, file), msg+"\n")
		run(t, dir, "git", "add", "-A")
		run(t, dir, "git", "commit", "-q", "-m", msg)
		return strings.TrimSpace(run(t, dir, "git", "rev-parse", "HEAD"))
	}
	a := commit(r, "b.txt", "parent")
	b := commit(r, "c.txt", "child")
	b2 := commit(r, "d.txt", "grandchild")
	// Here: the child on a branch of its own, without its parent.
	run(t, r, "git", "branch", "copy", b)
	run(t, l, "git", "-c", "fetch.unpackLimit=1000", "fetch", "-q", r, "copy:copy")
	run(t, r, "git", "branch", "-D", "copy")
	if err := os.Remove(filepath.Join(l, ".git", "objects", a[:2], a[2:])); err != nil {
		t.Fatal(err)
	}
	has := func(dir, sha string) bool {
		return exec.Command("git", "-C", dir, "cat-file", "-e", sha).Run() == nil
	}
	if has(l, a) || !has(l, b) {
		t.Fatal("setup: the parent should be missing here and the child here")
	}

	var err error
	s := NewSyncer(Pair{ID: "t", Local: lroot, Remote: rroot}, Local{Home: filepath.Join(base, "hl")}, Local{Home: filepath.Join(base, "hr")},
		Options{Log: func(level, msg string) { t.Logf("%s: %s", level, msg) }, RemoteName: "box"})
	ctx := context.Background()
	if s.base, err = LoadBase(""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncRepo(ctx, "proj"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !has(l, a) || !has(l, b2) {
		t.Fatal("the missing parent (or the machine's commit) didn't come here")
	}
	if out, err := exec.Command("git", "-C", l, "fsck", "--connectivity-only").CombinedOutput(); err != nil {
		t.Fatalf("still broken here: %s", out)
	}
	if !has(r, "refs/heads/copy") {
		t.Fatal("this side's branch didn't go there")
	}

	// The same objects don't go twice.
	packs := func(dir string) int {
		m, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.pack"))
		return len(m)
	}
	in := []byte(b2 + "\n")
	before := packs(l)
	for i := 0; i < 3; i++ {
		if err := s.sendPack(ctx, sideR, r, l, in); err != nil {
			t.Fatal(err)
		}
	}
	if got := packs(l) - before; got != 1 {
		t.Fatalf("sent the same pack %d times", got)
	}
}
