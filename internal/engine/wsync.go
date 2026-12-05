package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"skybuild/internal/osx"
	"skybuild/internal/paths"
	"skybuild/internal/sshx"
	"skybuild/internal/wsync"
)

// Synced folders: a folder on this computer and its twin on a machine, kept the same both
// ways as they change — the code, its git history and the Claude conversations that ran in it
// (internal/wsync). A small agent (cmd/sky-agent) does the machine's side over ssh.

// SyncedFolder is one pair.
type SyncedFolder struct {
	ID      string    `json:"id"`
	Machine string    `json:"machine"`
	Local   string    `json:"local"`  // absolute, here
	Remote  string    `json:"remote"` // absolute, on the machine
	Created time.Time `json:"created"`
}

func syncedFile() string { return filepath.Join(paths.State(), "synced.json") }

// SyncedFolders lists the pairs.
func SyncedFolders() ([]SyncedFolder, error) {
	b, err := os.ReadFile(syncedFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SyncedFolder
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func editSynced(fn func([]SyncedFolder) ([]SyncedFolder, error)) error {
	if err := os.MkdirAll(paths.State(), 0o700); err != nil {
		return err
	}
	lk := flock.New(syncedFile() + ".lock")
	if err := lk.Lock(); err != nil {
		return err
	}
	defer lk.Unlock()
	list, err := SyncedFolders()
	if err != nil {
		return err
	}
	if list, err = fn(list); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(list, "", "  ")
	_, err = paths.WriteFile(syncedFile(), b, 0o600)
	return err
}

func syncedID(machine, local string) string {
	s := sha256.Sum256([]byte(machine + "\x00" + local))
	return machine + "-" + hex.EncodeToString(s[:4])
}

// AddSyncedFolder pairs a folder here with the same place under the machine's home (or remote,
// when given). It doesn't copy anything: a running sync (KeepSynced) does.
func (e *Engine) AddSyncedFolder(ctx context.Context, machine, local, remote string) (SyncedFolder, error) {
	if IsLocal(machine) {
		return SyncedFolder{}, errors.New("pick a machine to keep it in sync with")
	}
	if _, err := e.Machine(machine); err != nil {
		return SyncedFolder{}, err
	}
	abs, err := filepath.Abs(paths.Expand(local))
	if err != nil {
		return SyncedFolder{}, err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		return SyncedFolder{}, fmt.Errorf("there is no folder %s here", abs)
	}
	home := paths.Home()
	if abs == home || abs == "/" {
		return SyncedFolder{}, errors.New("that is a whole home folder; pick a project folder inside it")
	}
	if remote == "" {
		toHome, _, err := e.homeAndPath(ctx, machine, "~")
		if err != nil {
			return SyncedFolder{}, err
		}
		remote = abs
		if rest, ok := strings.CutPrefix(abs, home+"/"); ok {
			remote = toHome + "/" + rest
		}
	}
	f := SyncedFolder{ID: syncedID(machine, abs), Machine: machine, Local: abs, Remote: remote, Created: time.Now()}
	err = editSynced(func(list []SyncedFolder) ([]SyncedFolder, error) {
		for _, x := range list {
			if x.ID == f.ID {
				f = x
				return list, nil
			}
			if x.Machine == machine && (strings.HasPrefix(abs+"/", x.Local+"/") || strings.HasPrefix(x.Local+"/", abs+"/")) {
				return nil, fmt.Errorf("%s is already kept in sync with %s (as %s)", x.Local, machine, x.ID)
			}
		}
		return append(list, f), nil
	})
	return f, err
}

// RemoveSyncedFolder stops keeping a pair in sync (both folders stay as they are).
func RemoveSyncedFolder(id string) error {
	return editSynced(func(list []SyncedFolder) ([]SyncedFolder, error) {
		out := list[:0]
		found := false
		for _, x := range list {
			if x.ID == id {
				found = true
				continue
			}
			out = append(out, x)
		}
		if !found {
			return nil, fmt.Errorf("no synced folder %q", id)
		}
		for _, ext := range []string{".base", ".logs", ".lock", ".status.json"} {
			os.Remove(filepath.Join(paths.State(), "wsync", id+ext))
		}
		return out, nil
	})
}

// SyncedFolderFor is the pair a folder here (or under it) is in with a machine, if any.
func SyncedFolderFor(machine, dir string) (SyncedFolder, bool) {
	list, _ := SyncedFolders()
	for _, f := range list {
		if (machine == "" || f.Machine == machine) && (dir == f.Local || strings.HasPrefix(dir, f.Local+"/")) {
			return f, true
		}
	}
	return SyncedFolder{}, false
}

// ---------- the agent ----------

// agentBinary is the agent built for a system: shipped in the app (Contents/Resources/agents),
// next to this program, in ~/.skybuild/agent, or built here from source when Go and the source
// are at hand (development).
func agentBinary(goos, goarch string) (string, error) {
	name := "sky-agent-" + goos + "-" + goarch
	var dirs []string
	if d := os.Getenv("SKY_AGENT_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		d := filepath.Dir(exe)
		dirs = append(dirs, filepath.Join(d, "..", "Resources", "agents"), d)
	}
	cache := filepath.Join(paths.Root(), "agent")
	dirs = append(dirs, cache)
	for _, d := range dirs {
		if fi, err := os.Stat(filepath.Join(d, name)); err == nil && fi.Mode().IsRegular() {
			return filepath.Join(d, name), nil
		}
	}
	src := sourceRoot()
	if src == "" {
		return "", fmt.Errorf("no %s here (it comes with Lungo)", name)
	}
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(cache, name)
	c := exec.Command(osx.Which("go"), "build", "-trimpath", "-ldflags=-s -w", "-o", out, "./cmd/sky-agent")
	c.Dir = src
	c.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch)
	if goos != runtime.GOOS {
		c.Env = append(c.Env, "CGO_ENABLED=0")
	}
	if b, err := c.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building %s: %v %s", name, err, firstWords(string(b), err))
	}
	return out, nil
}

// sourceRoot is sky's source tree, when this runs from it (SKY_SRC, or the folder above).
func sourceRoot() string {
	cands := []string{os.Getenv("SKY_SRC")}
	if wd, err := os.Getwd(); err == nil {
		for d := wd; d != "/" && d != "."; d = filepath.Dir(d) {
			cands = append(cands, d)
		}
	}
	for _, d := range cands {
		if d == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, "go.mod"))
		if err == nil && bytes.HasPrefix(b, []byte("module skybuild\n")) {
			if _, err := os.Stat(filepath.Join(d, "cmd", "sky-agent")); err == nil {
				if _, err := exec.LookPath(osx.Which("go")); err == nil {
					return d
				}
			}
		}
	}
	return ""
}

var agentReady sync.Map // machine → remote path of its agent, once there

// agentTurn lets one caller at a time put the agent on a machine: every synced folder, the
// clipboard link and the first pane ask at once when sky starts, and on a slow line six copies
// of the same upload (into the same file) took minutes.
var agentTurn sync.Map // machine → chan struct{} (1 slot)

// AgentPath puts the agent on a machine if it isn't there yet and says where it is (relative
// to the machine's home).
func (e *Engine) AgentPath(ctx context.Context, machine string) (string, error) {
	return e.ensureAgent(ctx, machine)
}

// ensureAgent puts the agent on a machine (once per version) and says where it is.
func (e *Engine) ensureAgent(ctx context.Context, machine string) (string, error) {
	turn, _ := agentTurn.LoadOrStore(machine, make(chan struct{}, 1))
	select {
	case turn.(chan struct{}) <- struct{}{}:
		defer func() { <-turn.(chan struct{}) }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	out, err := e.shOn(ctx, machine, "uname -sm")
	if err != nil {
		return "", err
	}
	f := strings.Fields(out)
	if len(f) < 2 {
		return "", fmt.Errorf("%s didn't say what system it is", machine)
	}
	goos := strings.ToLower(f[0])
	goarch := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[f[1]]
	if goarch == "" {
		return "", fmt.Errorf("%s is %s: no agent for it", machine, f[1])
	}
	bin, err := agentBinary(goos, goarch)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	rel := ".cache/sky/agent/" + hex.EncodeToString(sum[:6]) + "/sky-agent"
	if v, ok := agentReady.Load(machine); ok && v.(string) == rel {
		return rel, nil
	}
	if out, _ := e.shOn(ctx, machine, `[ -x "$HOME/`+rel+`" ] && echo ok; true`); strings.TrimSpace(out) != "ok" {
		var gz bytes.Buffer
		w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		w.Write(data)
		w.Close()
		m, err := e.Machine(machine)
		if err != nil {
			return "", err
		}
		dir := filepath.Dir(rel)
		script := `set -e; mkdir -p "$HOME/` + dir + `"; t="$HOME/` + rel + `.tmp.$$"; gzip -dc > "$t"; chmod +x "$t"; mv "$t" "$HOME/` + rel + `"`
		if _, err := sshx.RunInput(ctx, e.Target(m), script, &gz); err != nil {
			return "", fmt.Errorf("putting the sync agent on %s: %w", machine, err)
		}
	}
	agentReady.Store(machine, rel)
	return rel, nil
}

// backgroundCommand runs a program whose network traffic should give way to the person's own.
// On a Mac it runs in the background state (taskpolicy -b): its sockets become background
// ones, which macOS sends with LEDBAT++ (keeping the queue they add under ~40 ms) and holds
// back while foreground traffic flows. On a slow or shared uplink (a phone's hotspot), a sync
// pushing megabytes would otherwise sit in front of every keystroke typed into a machine.
func backgroundCommand(name string, args ...string) *exec.Cmd {
	const taskpolicy = "/usr/sbin/taskpolicy"
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(taskpolicy); err == nil {
			return exec.Command(taskpolicy, append([]string{"-b", name}, args...)...)
		}
	}
	return exec.Command(name, args...)
}

// connectAgent starts the agent on a machine over a connection of its own.
func (e *Engine) connectAgent(ctx context.Context, machine string) (*wsync.Remote, error) {
	m, err := e.Machine(machine)
	if err != nil {
		return nil, err
	}
	if err := e.Ready(m); err != nil {
		return nil, err
	}
	rel, err := e.ensureAgent(ctx, machine)
	if err != nil {
		return nil, err
	}
	t := e.Target(m)
	args := append(t.BulkOptions(), t.Dest(), "--", `exec "$HOME/`+rel+`" serve`)
	c := backgroundCommand(osx.Which("ssh"), args...)
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	var once sync.Once
	closer := func() error {
		once.Do(func() {
			in.Close()
			done := make(chan struct{})
			go func() { c.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				c.Process.Kill()
				<-done
			}
		})
		return nil
	}
	r := wsync.NewRemote(machine, out, in, closer)
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, _, err := r.Info(hctx); err != nil {
		closer()
		if s := strings.TrimSpace(cleanSSHNoise(stderr.String())); s != "" {
			return nil, fmt.Errorf("the sync agent on %s: %s", machine, s)
		}
		return nil, fmt.Errorf("the sync agent on %s: %w", machine, err)
	}
	return r, nil
}

// ---------- keeping pairs in sync ----------

type syncRun struct {
	f      SyncedFolder
	cancel context.CancelFunc
	mu     sync.Mutex
	s      *wsync.Syncer
	status wsync.Status
	done   chan struct{}
}

var (
	syncRunsMu sync.Mutex
	syncRuns   = map[string]*syncRun{}
)

// SyncedStatus is a pair with how its sync is doing.
type SyncedStatus struct {
	SyncedFolder
	Running bool         `json:"running"`
	Status  wsync.Status `json:"status"`
}

func (r *syncRun) current() wsync.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.status
	if r.s != nil {
		if live := r.s.Status(); live.State != "stopped" || st.State == "" {
			st = live
		}
	}
	return st
}

func statusFile(id string) string { return filepath.Join(paths.State(), "wsync", id+".status.json") }

// publishedStatus is what the process keeping a pair in sync last wrote about it: any process
// (another window, sky) can read it. Stale after a while: nothing keeps it in sync then.
type publishedStatus struct {
	wsync.Status
	At time.Time `json:"at"`
}

func readPublished(id string) (wsync.Status, bool) {
	b, err := os.ReadFile(statusFile(id))
	if err != nil {
		return wsync.Status{}, false
	}
	var p publishedStatus
	if json.Unmarshal(b, &p) != nil || time.Since(p.At) > 15*time.Second {
		return wsync.Status{}, false
	}
	return p.Status, true
}

// SyncStatuses lists the pairs with how each is doing (in this process, or as another one
// keeping it in sync says).
func SyncStatuses() []SyncedStatus {
	list, _ := SyncedFolders()
	out := make([]SyncedStatus, 0, len(list))
	for _, f := range list {
		st := SyncedStatus{SyncedFolder: f}
		syncRunsMu.Lock()
		r := syncRuns[f.ID]
		syncRunsMu.Unlock()
		if r != nil {
			st.Running, st.Status = true, r.current()
		} else if p, ok := readPublished(f.ID); ok {
			st.Running, st.Status = true, p
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Local < out[j].Local })
	return out
}

// WaitSynced waits until a pair is in sync again after since (what changed before since has
// gone across), or the timeout. It says whether it got there.
func WaitSynced(ctx context.Context, id string, since time.Time, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		for _, s := range SyncStatuses() {
			if s.ID == id && s.Running && s.Status.State == "watching" && s.Status.Synced.After(since) {
				return true
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false
}

// SyncedPlace is where a folder on one device is on the other, when the two are a synced pair:
// the pair, and the folder's path on to.
func SyncedPlace(from, to, dir string) (SyncedFolder, string, bool) {
	list, _ := SyncedFolders()
	for _, f := range list {
		switch {
		case IsLocal(from) && f.Machine == to:
			if dir == f.Local || strings.HasPrefix(dir, f.Local+"/") {
				return f, f.Remote + strings.TrimPrefix(dir, f.Local), true
			}
		case IsLocal(to) && f.Machine == from:
			if dir == f.Remote || strings.HasPrefix(dir, f.Remote+"/") {
				return f, f.Local + strings.TrimPrefix(dir, f.Remote), true
			}
		}
	}
	return SyncedFolder{}, "", false
}

// KeepSynced keeps a pair in sync until ctx ends, connecting again after the machine goes
// away (asleep, stopped, a network change). Only one process does it at a time (a lock in
// ~/.skybuild/state/wsync). log hears what happens.
func (e *Engine) KeepSynced(ctx context.Context, f SyncedFolder, log func(level, msg string)) error {
	dir := filepath.Join(paths.State(), "wsync")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lk := flock.New(filepath.Join(dir, f.ID+".lock"))
	ok, err := lk.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s is being kept in sync by another sky or Lungo already", f.Local)
	}
	defer lk.Unlock()
	run := &syncRun{f: f, done: make(chan struct{})}
	ctx, run.cancel = context.WithCancel(ctx)
	syncRunsMu.Lock()
	if old := syncRuns[f.ID]; old != nil {
		syncRunsMu.Unlock()
		run.cancel()
		return fmt.Errorf("%s is already being kept in sync", f.Local)
	}
	syncRuns[f.ID] = run
	syncRunsMu.Unlock()
	defer func() {
		syncRunsMu.Lock()
		delete(syncRuns, f.ID)
		syncRunsMu.Unlock()
		close(run.done)
	}()
	if log == nil {
		log = func(string, string) {}
	}
	go func() { // what other processes read (SyncStatuses, WaitSynced)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		defer os.Remove(statusFile(f.ID))
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			b, _ := json.Marshal(publishedStatus{Status: run.current(), At: time.Now()})
			paths.WriteFile(statusFile(f.ID), b, 0o600)
		}
	}()
	wait := 2 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := e.syncOnce(ctx, run, dir, log)
		if ctx.Err() != nil {
			return nil
		}
		msg := "stopped"
		if err != nil {
			msg = err.Error()
		}
		run.mu.Lock()
		run.status.State, run.status.Error = "error", msg
		run.mu.Unlock()
		if time.Since(started) > 2*time.Minute {
			wait = 2 * time.Second // it had been working: try again soon
		}
		log("warn", fmt.Sprintf("%s: %s; trying again in %s", f.ID, msg, wait))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
	return nil
}

func (e *Engine) syncOnce(ctx context.Context, run *syncRun, dir string, log func(level, msg string)) error {
	f := run.f
	remote, err := e.connectAgent(ctx, f.Machine)
	if err != nil {
		return err
	}
	defer remote.Close()
	s := wsync.NewSyncer(wsync.Pair{ID: f.ID, Local: f.Local, Remote: f.Remote}, wsync.Local{}, remote, wsync.Options{
		Log:         log,
		StateDir:    dir,
		ConflictDir: filepath.Join(paths.Root(), "conflicts"),
		RemoteName:  f.Machine,
	})
	run.mu.Lock()
	run.s = s
	run.mu.Unlock()
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-remote.Done():
			cancel()
		case <-sctx.Done():
		}
	}()
	err = s.Run(sctx)
	run.mu.Lock()
	run.status = s.Status()
	run.s = nil
	run.mu.Unlock()
	if err == nil || (ctx.Err() == nil && errors.Is(err, context.Canceled)) {
		if rerr := remote.Err(); rerr != nil {
			return rerr
		}
	}
	return err
}

// StopSynced stops keeping a pair in sync in this process, and waits for it.
func StopSynced(id string) {
	syncRunsMu.Lock()
	r := syncRuns[id]
	syncRunsMu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
	}
}
