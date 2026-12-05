package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"skybuild/internal/wsync"
)

// The stand-in open on a machine, answered by the Mac. Both sides are folders here (the
// machine's home, the Mac's), the agent is this process (wsync.Local), and nothing is
// opened: what the Mac would run is recorded.
func TestShowOnMac(t *testing.T) {
	real := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	H, M := real(t.TempDir()), real(t.TempDir()) // the machine's home; the Mac
	DL := filepath.Join(M, "Downloads")
	write := func(p, s string, mtime time.Time) {
		t.Helper()
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, mtime, mtime)
	}
	old := time.Now().Add(-time.Hour)
	// A synced folder, with a file the sync has brought over and one it leaves out.
	write(H+"/proj/a.txt", "same", old)
	write(M+"/proj/a.txt", "same", old)
	write(H+"/proj/node_modules/x/index.js", "dep", old)
	write(H+"/proj/late.md", "not on the Mac yet", old)
	// Elsewhere on the machine.
	write(H+"/out/report.pdf", "%PDF one", old)
	write(H+"/out/run.sh", "echo hi", old)
	write(H+"/out/notes.txt", "from the machine", old)
	write(H+"/out/dir/a.md", "# a", old)
	write(H+"/out/dir/sub/b.png", "png", old)
	write(H+"/out/dir/node_modules/big.js", "dep", old)
	write(DL+"/mach/notes.txt", "the person's own", old) // not brought: kept
	write(H+"/.local/bin/xdg-open", "#!/bin/sh\necho a real one\n", old)

	var mu sync.Mutex
	var opened [][]string
	var forwards [][2]int
	o := ClipOptions{
		Downloads: DL,
		Opener: func(args ...string) error {
			mu.Lock()
			opened = append(opened, args)
			mu.Unlock()
			return nil
		},
		Folders: func() []SyncedFolder {
			return []SyncedFolder{{Machine: "mach", Remote: H + "/proj", Local: M + "/proj"}, {Machine: "other", Remote: H + "/out", Local: M + "/x"}}
		},
		Forward: func(remote, local int) (int, error) {
			mu.Lock()
			forwards = append(forwards, [2]int{remote, local})
			mu.Unlock()
			if local == 0 {
				return remote + 1, nil // the same number is taken here
			}
			return local, nil
		},
		Log: func(l, m string) { t.Logf("%s: %s", l, m) },
	}
	defer func(w time.Duration) { openSyncWait = w }(openSyncWait)
	openSyncWait = time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New().ShowOnMac(ctx, wsync.Local{Home: H}, H, "mach", o) }()
	defer func() {
		cancel()
		<-done
		if _, err := os.Stat(H + "/.cache/sky/open/alive"); err == nil {
			t.Error("still says the Mac is linked after it stopped")
		}
	}()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(H + "/.cache/sky/open/alive"); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the Mac never linked")
		}
	}

	run := func(env []string, args ...string) (string, bool) {
		t.Helper()
		c := exec.Command("/bin/sh", append([]string{H + "/.local/bin/open"}, args...)...)
		c.Dir = H
		c.Env = append([]string{"HOME=" + H, "PATH=/usr/bin:/bin"}, env...)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err == nil
	}
	last := func() []string {
		mu.Lock()
		defer mu.Unlock()
		if len(opened) == 0 {
			return nil
		}
		a := opened[len(opened)-1]
		opened = nil
		return a
	}
	expect := func(what string, args []string, out string, ok bool, want []string, says string) {
		t.Helper()
		if !ok {
			t.Fatalf("%s: failed: %s", what, out)
		}
		if got := last(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the Mac ran open %q, want %q (said %q)", what, got, want, out)
		}
		if !strings.Contains(out, says) {
			t.Errorf("%s: said %q, want it to say %q", what, out, says)
		}
	}
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return string(b)
	}

	// The stand-ins and the skill.
	if b := read(H + "/.local/bin/open"); b != openShim {
		t.Fatal("no stand-in open")
	}
	if read(H+"/.local/bin/xdg-open") != "#!/bin/sh\necho a real one\n" {
		t.Error("a real xdg-open was replaced")
	}
	if s := read(H + "/.claude/skills/" + openSkill + "/SKILL.md"); !strings.Contains(s, "`"+H+"/proj` here is `"+M+"/proj` on the Mac") || strings.Contains(s, "/out") {
		t.Errorf("the skill doesn't list this machine's synced folders:\n%s", s)
	}

	// A document elsewhere: brought over, marked as downloaded, opened.
	out, ok := run(nil, "out/report.pdf")
	dest := DL + "/mach/report.pdf"
	expect("document", []string{dest}, out, ok, []string{dest}, "Opened report.pdf on the Mac: "+dest)
	if read(dest) != "%PDF one" {
		t.Error("not brought over")
	}
	if sourceOf(dest) != "mach:"+H+"/out/report.pdf" || !quarantined(dest) {
		t.Errorf("not marked: source %q, quarantined %v", sourceOf(dest), quarantined(dest))
	}
	// Made again there, opened again: the same copy, updated.
	write(H+"/out/report.pdf", "%PDF two, longer", time.Now())
	out, ok = run(nil, "out/report.pdf")
	expect("again", nil, out, ok, []string{dest}, dest)
	if read(dest) != "%PDF two, longer" {
		t.Error("the copy wasn't updated")
	}
	// A file of the person's own with the same name stays.
	out, ok = run(nil, H+"/out/notes.txt")
	expect("name taken", nil, out, ok, []string{DL + "/mach/notes 2.txt"}, "notes 2.txt")
	if read(DL+"/mach/notes.txt") != "the person's own" {
		t.Error("the person's own file was overwritten")
	}
	// A script is shown, not run.
	out, ok = run(nil, "out/run.sh")
	expect("script", nil, out, ok, []string{"-R", DL + "/mach/run.sh"}, "not opened")
	// In a synced folder: the Mac's own copy, nothing brought.
	out, ok = run(nil, "-R", "proj/a.txt")
	expect("synced", nil, out, ok, []string{"-R", M + "/proj/a.txt"}, "Shown in Finder")
	if _, err := os.Stat(DL + "/mach/a.txt"); err == nil {
		t.Error("a synced file was copied too")
	}
	// Synced, but the sync hasn't brought it: a copy.
	out, ok = run(nil, "proj/late.md")
	expect("late", nil, out, ok, []string{DL + "/mach/late.md"}, "hadn't brought it")
	// In a folder the sync leaves out: a copy.
	out, ok = run(nil, "-R", "proj/node_modules/x/index.js")
	expect("left out", nil, out, ok, []string{"-R", DL + "/mach/index.js"}, "leaves out")
	// A folder: brought over without its dependencies, opened in Finder.
	out, ok = run(nil, "out/dir")
	expect("folder", nil, out, ok, []string{DL + "/mach/dir"}, "Opened the folder in Finder")
	if read(DL+"/mach/dir/sub/b.png") != "png" || read(DL+"/mach/dir/a.md") != "# a" {
		t.Error("the folder wasn't brought over")
	}
	if _, err := os.Stat(DL + "/mach/dir/node_modules"); err == nil {
		t.Error("node_modules came too")
	}
	// The machine's dev server: forwarded, opened at the port here.
	out, ok = run(nil, "http://localhost:3000/x?y=1")
	expect("localhost", nil, out, ok, []string{"http://localhost:3001/x?y=1"}, "port 3000 here is localhost:3001")
	out, ok = run(nil, "localhost:8080")
	expect("bare localhost", nil, out, ok, []string{"http://localhost:8081"}, "Opened")
	// A sign-in returning to a port there: that port forwarded as it is.
	login := "https://example.com/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A5555%2Fcallback"
	mu.Lock()
	forwards = nil
	mu.Unlock()
	out, ok = run(nil, login)
	expect("sign-in", nil, out, ok, []string{login}, "forwarded")
	if !reflect.DeepEqual(forwards, [][2]int{{5555, 5555}}) {
		t.Errorf("forwards %v", forwards)
	}
	// What can't be opened.
	if out, ok := run(nil, "nothing.txt"); ok || !strings.Contains(out, "no such file") {
		t.Errorf("a missing file: %v %q", ok, out)
	}
	if out, ok := run(nil, "ftp://example.com"); ok || last() != nil {
		t.Errorf("ftp: %v %q", ok, out)
	}
	if out, ok := run([]string{"SKY_OPEN_DIR=" + t.TempDir()}, "out/report.pdf"); ok || !strings.Contains(out, "isn't linked") {
		t.Errorf("no Mac: %v %q", ok, out)
	}
	if ents, _ := os.ReadDir(H + "/.cache/sky/open/done"); len(ents) != 0 {
		t.Errorf("answers left behind: %v", ents)
	}
}
