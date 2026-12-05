package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"skybuild/internal/engine"
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

// A `sky ws run` left in Lungo's tmux server (another process) keeps its pairs while it runs:
// the app doesn't sync them as well, and takes them over by itself once it stops. A `sky ws
// run` started after that finds them taken.
func TestAppTakesPairsOverFromLeftover(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SKYBUILD_HOME", home)
	t.Setenv("SKY_HEADLESS", "1") // nothing to do with opening at login here
	f := engine.SyncedFolder{ID: "nowhere-1a2b3c4d", Machine: "nowhere", Local: t.TempDir(), Remote: "/home/t/x"}
	b, _ := json.Marshal([]engine.SyncedFolder{f})
	if err := os.MkdirAll(filepath.Join(home, "state", "wsync"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state", "synced.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(home, "state", "wsync", f.ID+".lock")

	// The leftover: this test binary again, holding the pair's lock until its input closes.
	leftover := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsLock$")
	leftover.Env = append(os.Environ(), "SKY_TEST_HOLD="+lockPath)
	in, _ := leftover.StdinPipe()
	out, _ := leftover.StdoutPipe()
	if err := leftover.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leftover.Process.Kill(); _ = leftover.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "held" {
		t.Fatalf("the leftover didn't take the lock: %q", line)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &App{ctx: ctx, eng: engine.New(), win: &window{}}
	a.win.primary.Store(true)
	p := newPoller(a)
	p.synced.clipFor = f.Machine // the clipboard isn't what this is about (it would read this Mac's)
	running := func() bool {
		p.synced.mu.Lock()
		defer p.synced.mu.Unlock()
		return p.synced.running[f.ID] != nil
	}

	p.keepSynced(ctx)
	waitFor(t, "the app to leave the leftover's pair alone", func() bool {
		p.synced.mu.Lock()
		defer p.synced.mu.Unlock()
		return p.synced.running[f.ID] == nil && strings.Contains(p.synced.failed[f.ID], "another sky or Lungo")
	})

	// The leftover stops (the Mac restarted, or it was ended): the next look takes the pair.
	in.Close()
	if err := leftover.Wait(); err != nil {
		t.Fatalf("the leftover: %v", err)
	}
	p.keepSynced(ctx)
	time.Sleep(300 * time.Millisecond)
	if !running() {
		t.Fatal("the app didn't take the pair over")
	}
	if ok, _ := flock.New(lockPath).TryLock(); ok {
		t.Fatal("the pair isn't locked while the app keeps it")
	}
	if err := engine.New().KeepSynced(ctx, f, nil); err == nil || !strings.Contains(err.Error(), "another sky or Lungo") {
		t.Fatalf("a second sync of the same pair: %v", err)
	}
	cancel()
	engine.StopSynced(f.ID)
}

// TestHelperHoldsLock is the leftover `sky ws run` of the test above, in a process of its own.
func TestHelperHoldsLock(t *testing.T) {
	path := os.Getenv("SKY_TEST_HOLD")
	if path == "" {
		t.Skip("run by TestAppTakesPairsOverFromLeftover")
	}
	lk := flock.New(path)
	if ok, _ := lk.TryLock(); !ok {
		os.Exit(3)
	}
	os.Stdout.WriteString("held\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// The installed app turns opening at login on by itself, once, when there is something to
// come back to; what you chose stands, and a development build never does it.
func TestOpenAtLoginByDefault(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	home := t.TempDir()
	t.Setenv("HOME", home) // the login item goes in this home's Library/LaunchAgents
	t.Setenv("SKYBUILD_HOME", filepath.Join(home, ".skybuild"))
	bundle := "/Applications/Lungo.app"
	was := loginBundle
	loginBundle = func() (string, bool) { return bundle, true }
	t.Cleanup(func() { loginBundle = was })
	item := filepath.Join(home, "Library", "LaunchAgents", loginLabel+".plist")
	exists := func() bool { _, err := os.Stat(item); return err == nil }
	work := false
	hasWork := func() bool { return work }

	// A development build: never.
	bundle = filepath.Join(home, "code", "desktop", "build", "bin", "Lungo.app")
	if on, decided := loginByDefault(func() bool { return true }); on || !decided || exists() {
		t.Fatalf("a development build: on=%v decided=%v item=%v", on, decided, exists())
	}
	bundle = "/Applications/Lungo.app"

	// Nothing to come back to yet: asked again later.
	if on, decided := loginByDefault(hasWork); on || decided || exists() {
		t.Fatalf("nothing yet: on=%v decided=%v item=%v", on, decided, exists())
	}
	// A synced folder or a machine: on, once.
	work = true
	if on, decided := loginByDefault(hasWork); !on || !decided || !exists() {
		t.Fatalf("with work: on=%v decided=%v item=%v", on, decided, exists())
	}
	if b, _ := os.ReadFile(item); !strings.Contains(string(b), "<string>/Applications/Lungo.app</string>") {
		t.Fatalf("the item doesn't open the app:\n%s", b)
	}
	if readPrefs()[loginChoiceKey] != "auto" {
		t.Fatalf("not noted: %v", readPrefs())
	}
	// Turned off in Settings: it stays off.
	a := &App{}
	if err := a.SetOpenAtLogin(false); err != nil || exists() {
		t.Fatalf("turning it off: %v, item=%v", err, exists())
	}
	if on, decided := loginByDefault(hasWork); on || !decided || exists() {
		t.Fatalf("after you turned it off: on=%v decided=%v item=%v", on, decided, exists())
	}

	// On already from before (turned on by hand in an earlier version): left as it is, noted.
	if _, err := writePrefs(map[string]string{loginChoiceKey: ""}); err != nil {
		t.Fatal(err)
	}
	if err := setLoginItem(true); err != nil {
		t.Fatal(err)
	}
	if on, decided := loginByDefault(hasWork); on || !decided || !exists() || readPrefs()[loginChoiceKey] != "on" {
		t.Fatalf("on from before: on=%v decided=%v item=%v pref=%q", on, decided, exists(), readPrefs()[loginChoiceKey])
	}
}
