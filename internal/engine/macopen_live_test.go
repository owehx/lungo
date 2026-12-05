package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// SKY_LIVE_OPEN=<machine> go test ./internal/engine -run TestShowOnMacLive
//
// The stand-in open on a real machine, answered over its agent, in a folder of the test's own
// there (.cache/sky/open-test). Nothing opens on this Mac: what would is recorded.
func TestShowOnMacLive(t *testing.T) {
	machine := os.Getenv("SKY_LIVE_OPEN")
	if machine == "" {
		t.Skip("SKY_LIVE_OPEN=<machine> runs it")
	}
	const dir = ".cache/sky/open-test"
	e := New()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	r, err := e.connectAgent(ctx, machine)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	home, _, err := r.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	DL := t.TempDir()
	var mu sync.Mutex
	var opened [][]string
	o := ClipOptions{OpenDir: dir, Downloads: DL,
		Opener: func(args ...string) error {
			mu.Lock()
			opened = append(opened, args)
			mu.Unlock()
			return nil
		},
		Log: func(l, m string) { t.Logf("%s: %s", l, m) }}
	lctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- e.ShowOnMac(lctx, r, home, machine, o) }()
	defer func() { stop(); <-done }()

	sh := func(script string) (string, error) {
		out, err := e.shOn(ctx, machine, `export SKY_OPEN_DIR="$HOME/`+dir+`"; `+script)
		return strings.TrimSpace(out), err
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		if out, _ := sh(`find "$SKY_OPEN_DIR/alive" -mmin -2`); out != "" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("never linked")
		}
	}
	if _, err := sh(`rm -rf /tmp/sky-open-live && mkdir -p /tmp/sky-open-live/dir/sub && printf '%%PDF live' > /tmp/sky-open-live/report.pdf && echo x > /tmp/sky-open-live/dir/sub/a.md`); err != nil {
		t.Fatal(err)
	}
	defer sh(`rm -rf /tmp/sky-open-live`)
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

	start := time.Now()
	out, err := sh(`open /tmp/sky-open-live/report.pdf`)
	t.Logf("open report.pdf: %s (%s)", out, time.Since(start).Round(time.Millisecond))
	dest := filepath.Join(DL, machine, "report.pdf")
	if err != nil || !reflect.DeepEqual(last(), []string{dest}) {
		t.Fatalf("report: %v %q", err, out)
	}
	if b, _ := os.ReadFile(dest); string(b) != "%PDF live" {
		t.Errorf("brought %q", b)
	}
	out, err = sh(`cd /tmp/sky-open-live && xdg-open dir`)
	if err != nil || !reflect.DeepEqual(last(), []string{filepath.Join(DL, machine, "dir")}) {
		t.Fatalf("folder: %v %q", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(DL, machine, "dir/sub/a.md")); string(b) != "x\n" {
		t.Errorf("folder brought %q", b)
	}
	// A synced folder's root: the Mac's own.
	if list, _ := SyncedFolders(); len(list) > 0 {
		for _, f := range list {
			if f.Machine != machine {
				continue
			}
			out, err = sh(`open -R ` + f.Remote)
			if err != nil || !reflect.DeepEqual(last(), []string{"-R", f.Local}) {
				t.Errorf("synced %s: %v %q", f.Remote, err, out)
			}
			break
		}
	}
	out, err = sh(`open https://example.com/`)
	if err != nil || !reflect.DeepEqual(last(), []string{"https://example.com/"}) {
		t.Errorf("web page: %v %q", err, out)
	}
	if s, _ := sh(`cat ~/.claude/skills/` + openSkill + `/SKILL.md`); !strings.Contains(s, "name: "+openSkill) {
		t.Errorf("no skill there: %q", s)
	}
}
