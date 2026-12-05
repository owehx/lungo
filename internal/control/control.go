package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"skybuild/internal/engine"
	"skybuild/internal/model"
	"skybuild/internal/osx"
	"skybuild/internal/paths"
	"skybuild/internal/sshx"
)

// Mac is what agents call the person's Mac.
const Mac = "mac"

// Control answers the tools, with the engine's reach to every device.
type Control struct {
	eng     *engine.Engine
	version string

	logMu sync.Mutex
	board string // the pasteboard: "" is the person's clipboard (tests use one of their own)
}

// New makes one.
func New(eng *engine.Engine, version string) *Control { return &Control{eng: eng, version: version} }

// Caller is the agent asking: the device it runs on (engine's name) and its tmux session.
type Caller struct {
	Machine string
	Session string
}

func (w Caller) device() string {
	if w.Machine == "" || engine.IsLocal(w.Machine) {
		return Mac
	}
	return w.Machine
}

func (w Caller) String() string {
	if w.Session == "" {
		return w.device()
	}
	return w.device() + "/" + w.Session
}

// Instructions are what Claude Code is told about the server.
const Instructions = `Lungo: the person's computers as one. They sit at their Mac, where Lungo shows their sessions as panes, and they have cloud machines; you may be on either. These tools reach every device as if it were this one:
- devices: what there is (the Mac is "mac"; machines go by name), what runs where, synced folders.
- run: a command on any device, with its output; background: true starts it in a session of its own (servers, builds, long test runs) that outlives the call.
- read_file / write_file / copy: files anywhere; read_file shows pictures too and lists folders; copy moves files or folders between devices.
- sessions, session_start (a new Claude or shell, or a conversation resumed, on any device and folder), session_read (its screen and, for Claude, its conversation), session_send (type a message), session_pause (Esc / Ctrl-C), session_stop.
- contacts, messages_read, messages_send: the person's Contacts and Messages (iMessage and SMS) on their Mac, from any device. Sending is a real text from the person's own number: only send what they asked you to, to whom they named.
- clipboard, clipboard_set, screenshot, notify: the Mac's clipboard (read it, or put text or a picture there for the person to paste), a look at its screen, and a notification to the person there (when something they wait for is done, or you need them).
- panes, pane_open, pane_move, pane_group, pane_close, pane_focus: Lungo's windows on the Mac, where the person sees sessions as panes. See which sessions are open where (tabs, splits), show a session as a tab or beside another pane, put sessions side by side, move a pane, close one (its session keeps running), bring one to the front. Changes happen quietly unless you ask for focus; leave the person's own layout alone unless they asked.
The Mac may be away (asleep, off, or out of reach): the tools then say so. Carry on with what doesn't need it, and try again later; it works again as soon as the Mac is back.
Paths starting with ~ are that device's home; relative paths start there too. The Mac is the person's own computer: don't change or delete things there they didn't ask for, and don't stop sessions you didn't start unless asked.`

// For is the handler for one caller.
func (c *Control) For(who Caller) Handler { return handler{c, who} }

type handler struct {
	c   *Control
	who Caller
}

func (h handler) Tools() []Tool { return Tools() }

func (h handler) Call(ctx context.Context, name string, raw json.RawMessage) Result {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return errResult("bad arguments: " + err.Error())
		}
	}
	h.c.logf(h.who, name, raw)
	res, err := h.c.call(ctx, h.who, name, a)
	if err != nil {
		return errResult(err.Error())
	}
	return res
}

type args struct {
	Device     string   `json:"device"`
	Command    string   `json:"command"`
	Folder     string   `json:"folder"`
	Timeout    float64  `json:"timeout_seconds"`
	Background bool     `json:"background"`
	Name       string   `json:"name"`
	Path       string   `json:"path"`
	Offset     int      `json:"offset"`
	Limit      int      `json:"limit"`
	Content    string   `json:"content"`
	Append     bool     `json:"append"`
	From       string   `json:"from_device"`
	To         string   `json:"to_device"`
	ToFolder   string   `json:"to_folder"`
	Session    string   `json:"session"`
	Lines      int      `json:"lines"`
	Messages   int      `json:"messages"`
	Text       string   `json:"text"`
	Keys       []string `json:"keys"`
	Enter      *bool    `json:"enter"`
	Claude     *bool    `json:"claude"`
	Prompt     string   `json:"prompt"`
	Resume     string   `json:"resume"`
	Mode       string   `json:"mode"`
	All        bool     `json:"all"`
	Query      string   `json:"query"`
	With       string   `json:"with"`
	Recipient  string   `json:"to"`
	Service    string   `json:"service"`
	ImagePath  string   `json:"image_path"`
	Display    float64  `json:"display"`
	Title      string   `json:"title"`
	Pane       string   `json:"pane"`
	Panes      []string `json:"panes"`
	Window     string   `json:"window"`
	NextTo     string   `json:"next_to"`
	Tab        string   `json:"tab"`
	Side       string   `json:"side"`
	Focus      bool     `json:"focus"`
	New        string   `json:"new"`
}

func (c *Control) call(ctx context.Context, who Caller, name string, a args) (Result, error) {
	text := func(s string, err error) (Result, error) {
		if err != nil {
			return Result{}, err
		}
		return textResult(s), nil
	}
	switch name {
	case "devices":
		return text(c.devices(ctx))
	case "run":
		return text(c.run(ctx, who, a))
	case "read_file":
		return c.readFile(ctx, who, a)
	case "write_file":
		return text(c.writeFile(ctx, who, a))
	case "copy":
		return text(c.copy(ctx, who, a))
	case "sessions":
		return text(c.sessions(ctx, a))
	case "session_start":
		return text(c.sessionStart(ctx, who, a))
	case "session_read":
		return text(c.sessionRead(ctx, who, a))
	case "session_send":
		return text(c.sessionSend(ctx, who, a))
	case "session_pause":
		return text(c.sessionPause(ctx, who, a))
	case "session_stop":
		return text(c.sessionStop(ctx, who, a))
	case "contacts":
		return text(c.contacts(ctx, a))
	case "messages_read":
		return text(c.messagesRead(ctx, a))
	case "messages_send":
		return text(c.messagesSend(ctx, who, a))
	case "clipboard":
		return c.clipboard(ctx)
	case "clipboard_set":
		return text(c.clipboardSet(ctx, who, a))
	case "screenshot":
		return c.screenshot(ctx, a)
	case "notify":
		return text(c.notify(ctx, who, a))
	case "panes":
		return text(c.panesList(ctx, who))
	case "pane_open":
		return text(c.paneOpen(ctx, who, a))
	case "pane_move":
		return text(c.paneMove(ctx, who, a))
	case "pane_group":
		return text(c.paneGroup(ctx, who, a))
	case "pane_close":
		return text(c.paneClose(ctx, who, a))
	case "pane_focus":
		return text(c.paneFocus(ctx, who, a))
	}
	return Result{}, fmt.Errorf("there's no tool %s", name)
}

// logf keeps what agents did, for the person to look through (~/.skybuild/logs/control.log).
func (c *Control) logf(who Caller, tool string, raw json.RawMessage) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	dir := filepath.Join(paths.Root(), "logs")
	os.MkdirAll(dir, 0o700)
	f, err := os.OpenFile(filepath.Join(dir, "control.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	s := strings.Join(strings.Fields(string(raw)), " ")
	if len(s) > 600 {
		s = s[:600] + "…"
	}
	fmt.Fprintf(f, "%s %s %s %s\n", time.Now().Format("2006-01-02 15:04:05"), who, tool, s)
}

// ---------- devices ----------

// dev is a device: the Mac (m nil) or a machine.
type dev struct {
	name    string // as agents call it
	machine string // the engine's name
	m       *model.Machine
}

func macDev() dev { return dev{name: Mac, machine: engine.LocalMachine} }

func isMacName(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case Mac, "@local", "local", "this mac", "my mac", "the mac", "laptop", "macbook":
		return true
	}
	return false
}

func (c *Control) device(s string, who Caller) (dev, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = who.device()
	}
	if isMacName(s) {
		return macDev(), nil
	}
	m, err := c.eng.Machine(s)
	if err != nil {
		names := []string{Mac}
		if all, _ := c.eng.Machines(); all != nil {
			for _, x := range all {
				names = append(names, x.Name)
			}
		}
		return dev{}, fmt.Errorf("there's no device %q; there are: %s", s, strings.Join(names, ", "))
	}
	if err := c.eng.Ready(m); err != nil {
		return dev{}, err
	}
	return dev{name: m.Name, machine: m.Name, m: m}, nil
}

func devName(machine string) string {
	if engine.IsLocal(machine) {
		return Mac
	}
	return machine
}

// sh runs a POSIX shell script on a device, starting in its home folder. bulk gives a remote
// one a connection of its own (big transfers).
func (c *Control) sh(ctx context.Context, d dev, script string, stdin io.Reader, stdout io.Writer, bulk bool) (string, error) {
	var cmd *exec.Cmd
	if d.m == nil {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", script)
		cmd.Dir = paths.Home()
		ownGroup(cmd)
	} else {
		t := c.eng.Target(d.m)
		opts := t.Options(true)
		if bulk {
			opts = t.BulkOptions()
		}
		cmd = exec.CommandContext(ctx, osx.Which("ssh"), append(opts, t.Dest(), "--", sshx.RemotePath+"sh -c "+sshx.Quote(script))...)
	}
	if !bulk {
		// A command that leaves something running in the background (holding its output
		// open) doesn't hold the answer up. A transfer waits for its last byte.
		cmd.WaitDelay = 3 * time.Second
	}
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var eb bytes.Buffer
	cmd.Stderr = &eb
	err := cmd.Run()
	return eb.String(), err
}

// shOut is sh with the output collected.
func (c *Control) shOut(ctx context.Context, d dev, script string, stdin io.Reader) (string, error) {
	var b bytes.Buffer
	se, err := c.sh(ctx, d, script, stdin, &b, false)
	if err != nil {
		if msg := strings.TrimSpace(se); msg != "" {
			return b.String(), fmt.Errorf("on %s: %s", d.name, lastLine(msg))
		}
		return b.String(), fmt.Errorf("on %s: %v", d.name, err)
	}
	return b.String(), nil
}

// pathExpr is a path as a device's shell should read it: ~ is its home, and a relative path is
// in its home (scripts start there).
func pathExpr(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case p == "" || p == "~":
		return `"$HOME"`
	case strings.HasPrefix(p, "~/"):
		return `"$HOME"/` + sshx.Quote(p[2:])
	}
	return sshx.Quote(p)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// clip keeps the start and (more of) the end of long output.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head, tail := max/4, max-max/4
	return s[:head] + fmt.Sprintf("\n… %d bytes left out …\n", len(s)-head-tail) + s[len(s)-tail:]
}

func (c *Control) devices(ctx context.Context) (string, error) {
	machines, _ := c.eng.Machines()
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, errs := c.allSessions(sctx)
	type count struct{ all, working, waiting int }
	counts := map[string]*count{}
	for _, s := range list {
		k := devName(s.Machine)
		if counts[k] == nil {
			counts[k] = &count{}
		}
		counts[k].all++
		switch {
		case s.Claude && s.State == "working":
			counts[k].working++
		case s.Claude && s.State == "waiting":
			counts[k].waiting++
		}
	}
	synced, _ := engine.SyncedFolders()
	say := func(k string) string {
		n := counts[k]
		if n == nil {
			return "no sessions"
		}
		s := fmt.Sprintf("%d sessions", n.all)
		if n.working > 0 || n.waiting > 0 {
			s += fmt.Sprintf(" (Claude: %d working, %d waiting for the person)", n.working, n.waiting)
		}
		return s
	}
	var b strings.Builder
	host, _ := os.Hostname()
	fmt.Fprintf(&b, "- mac: the person's Mac (%s), where Lungo runs. %s.\n", strings.TrimSuffix(host, ".local"), say(Mac))
	sort.Slice(machines, func(i, j int) bool { return machines[i].Name < machines[j].Name })
	for _, m := range machines {
		desc := []string{}
		for _, x := range []string{m.Provider, m.OS, m.Size, m.Region} {
			if x != "" {
				desc = append(desc, x)
			}
		}
		status := m.Status
		if status == "" {
			status = "on"
		}
		fmt.Fprintf(&b, "- %s: a machine (%s), %s. %s.", m.Name, strings.Join(desc, ", "), status, say(m.Name))
		if e := errs[m.Name]; e != "" {
			fmt.Fprintf(&b, " Not reachable right now: %s.", e)
		}
		var sf []string
		for _, f := range synced {
			if f.Machine == m.Name {
				sf = append(sf, fmt.Sprintf("%s here is %s on the Mac", f.Remote, paths.Tilde(f.Local)))
			}
		}
		if len(sf) > 0 {
			b.WriteString(" Synced with the Mac (kept the same both ways): " + strings.Join(sf, "; ") + ".")
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

// ---------- run ----------

func (c *Control) run(ctx context.Context, who Caller, a args) (string, error) {
	line := strings.TrimSpace(a.Command)
	if line == "" {
		return "", errors.New("say what to run (command)")
	}
	d, err := c.device(a.Device, who)
	if err != nil {
		return "", err
	}
	folder := strings.TrimSpace(a.Folder)
	if folder == "" {
		folder = "~"
	}
	if a.Background {
		return c.runBackground(ctx, d, folder, line, a.Name)
	}
	secs := int(a.Timeout)
	if secs <= 0 {
		secs = 120
	}
	secs = min(secs, 1800)
	script := "cd " + pathExpr(folder) + " 2>/dev/null || { echo " + sshx.Quote("no such folder: "+folder) + "; echo @@sky-exit:97; exit; }\n" +
		"T=; command -v timeout >/dev/null 2>&1 && T=\"timeout -k 5 " + fmt.Sprint(secs) + "\"\n" +
		"$T \"${SHELL:-/bin/sh}\" -lc " + sshx.Quote(line) + " </dev/null 2>&1\n" +
		"echo \"@@sky-exit:$?\"\n"
	limit := time.Duration(secs) * time.Second
	if d.m != nil {
		limit += 15 * time.Second // there, timeout stops it (and says so); this is for a stuck connection
	}
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	var out bytes.Buffer
	se, err := c.sh(rctx, d, script, nil, &out, false)
	took := time.Since(start).Round(10 * time.Millisecond)
	text := out.String()
	code := -1
	if i := strings.LastIndex(text, "@@sky-exit:"); i >= 0 {
		fmt.Sscan(strings.TrimSpace(text[i+len("@@sky-exit:"):]), &code)
		text = text[:i]
	}
	switch {
	case code == 97 && strings.HasPrefix(text, "no such folder"):
		return "", fmt.Errorf("on %s: %s", d.name, strings.TrimSpace(text))
	case code == -1 && rctx.Err() != nil && ctx.Err() == nil:
		code = 124 // stopped here: what it printed so far still counts
	case code == -1 && err != nil:
		msg := strings.TrimSpace(se)
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("on %s: %s", d.name, lastLine(msg))
	}
	head := fmt.Sprintf("exit %d · %s · %s · %s", code, d.name, folder, took)
	if code == 124 {
		head += fmt.Sprintf(" · stopped after %ds (use background: true for long runs)", secs)
	}
	text = strings.TrimRight(text, "\n")
	if text == "" {
		text = "(no output)"
	}
	return head + "\n" + clip(text, 40000), nil
}

// runBackground starts a command in a session of its own: it outlives the call, and the
// person can open it in Lungo.
func (c *Control) runBackground(ctx context.Context, d dev, folder, line, name string) (string, error) {
	base := name
	if base == "" {
		base = "run-" + strings.Fields(line)[0]
	}
	name, err := c.freeName(ctx, d, base)
	if err != nil {
		return "", err
	}
	typed := line
	if strings.Contains(line, "\n") { // typed lines would run one by one: it goes as a script
		file := ".skybuild/runs/" + name + ".sh"
		if _, err := c.shOut(ctx, d, `mkdir -p "$HOME/.skybuild/runs" && cat > "$HOME/`+file+`"`, strings.NewReader(line+"\n")); err != nil {
			return "", err
		}
		typed = ". ~/" + file
	}
	if err := c.eng.StartSession(ctx, d.machine, name, engine.AttachOptions{Dir: engineDir(folder), Run: typed}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Started %s/%s running it in %s. It keeps running after this; session_read %s/%s shows its output, session_send types into it, session_stop ends it. The person sees it in Lungo.", d.name, name, folder, d.name, name), nil
}

// engineDir is a folder as the engine takes it ("" home, ~/… or absolute).
func engineDir(folder string) string {
	f := strings.TrimSpace(folder)
	if f == "" || f == "~" || strings.HasPrefix(f, "~/") || strings.HasPrefix(f, "/") {
		return f
	}
	return "~/" + f
}

// freeName is a session name not taken on that device.
func (c *Control) freeName(ctx context.Context, d dev, base string) (string, error) {
	base = engine.SessionName(base)
	if base == "" {
		base = "session"
	}
	list, errs := c.allSessions(ctx)
	if e := errs[d.machine]; e != "" {
		return "", fmt.Errorf("%s: %s", d.name, e)
	}
	taken := map[string]bool{}
	for _, s := range list {
		if s.Machine == d.machine {
			taken[s.Name] = true
		}
	}
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name, nil
}
