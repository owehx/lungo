package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"sort"
	"strings"
	"time"

	"skybuild/internal/engine"
	"skybuild/internal/sshx"
)

// allSessions are the sessions on every device: the Mac's own and every machine's.
func (c *Control) allSessions(ctx context.Context) ([]engine.Session, map[string]string) {
	var local []engine.Session
	var lerr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		local, lerr = c.eng.LocalSessions(ctx)
	}()
	list, errs := c.eng.AllSessions(ctx)
	<-done
	if errs == nil {
		errs = map[string]string{}
	}
	if lerr != nil {
		errs[engine.LocalMachine] = lerr.Error()
	}
	for _, s := range local {
		if s.Machine == "" {
			s.Machine = engine.LocalMachine
		}
		list = append(list, s)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Created.After(list[j].Created) })
	return list, errs
}

func sessionKey(s engine.Session) string { return devName(s.Machine) + "/" + s.Name }

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func describe(s engine.Session) string {
	var parts []string
	if s.Claude {
		st := s.State
		if st == "" {
			st = "running"
		}
		c := "Claude, " + st
		if s.Title != "" {
			c += ": " + s.Title
		}
		parts = append(parts, c)
		if s.Message != "" && s.State == "waiting" {
			parts = append(parts, "asks: "+s.Message)
		}
	} else if s.Command != "" {
		parts = append(parts, s.Command)
	}
	if s.Path != "" {
		parts = append(parts, s.Path)
	}
	if s.Branch != "" {
		parts = append(parts, "branch "+s.Branch)
	}
	if a := ago(s.Activity); a != "" {
		parts = append(parts, "last output "+a)
	}
	if s.Attached > 0 {
		parts = append(parts, "open in Lungo")
	}
	return strings.Join(parts, " · ")
}

func (c *Control) sessions(ctx context.Context, a args) (string, error) {
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, errs := c.allSessions(sctx)
	only := ""
	if a.Device != "" {
		only = a.Device
		if isMacName(only) {
			only = Mac
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if di, dj := devName(list[i].Machine), devName(list[j].Machine); di != dj {
			return di == Mac || (dj != Mac && di < dj)
		}
		return list[i].Activity.After(list[j].Activity)
	})
	var b strings.Builder
	n := 0
	for _, s := range list {
		if only != "" && devName(s.Machine) != only {
			continue
		}
		if !a.All && !s.Claude && s.Attached == 0 && time.Since(s.Activity) > 24*time.Hour {
			continue // an old shell nobody looks at
		}
		fmt.Fprintf(&b, "- %s: %s\n", sessionKey(s), describe(s))
		n++
	}
	for m, e := range errs {
		fmt.Fprintf(&b, "(%s couldn't be asked: %s)\n", devName(m), e)
	}
	if n == 0 {
		b.WriteString("No sessions.\n")
	}
	return b.String(), nil
}

// findSession finds a session by its id (device/name), its name, or its title.
func (c *Control) findSession(ctx context.Context, who Caller, s string) (engine.Session, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return engine.Session{}, errors.New("say which session (session: its id from sessions, like heaven/claude-api)")
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	list, _ := c.allSessions(sctx)
	if d, n, ok := strings.Cut(s, "/"); ok {
		if isMacName(d) {
			d = Mac
		}
		for _, x := range list {
			if devName(x.Machine) == d && x.Name == n {
				return x, nil
			}
		}
	}
	var hits []engine.Session
	for _, x := range list {
		if x.Name == s {
			hits = append(hits, x)
		}
	}
	if len(hits) > 1 { // the same name on several devices: the caller's own
		for _, x := range hits {
			if devName(x.Machine) == who.device() {
				return x, nil
			}
		}
	}
	if len(hits) == 0 {
		for _, x := range list {
			if strings.EqualFold(x.Title, s) {
				hits = append(hits, x)
			}
		}
	}
	if len(hits) == 0 {
		low := strings.ToLower(s)
		for _, x := range list {
			if strings.Contains(strings.ToLower(x.Title+" "+x.Name), low) {
				hits = append(hits, x)
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return engine.Session{}, fmt.Errorf("there's no session %q (sessions lists them)", s)
	}
	var keys []string
	for _, x := range hits {
		keys = append(keys, sessionKey(x))
	}
	return engine.Session{}, fmt.Errorf("%q could be %s; say which", s, strings.Join(keys, ", "))
}

// tmux runs tmux on a session's device (sky's own server on the Mac).
func (c *Control) tmux(ctx context.Context, machine, stdin string, targs ...string) (string, error) {
	if engine.IsLocal(machine) {
		tm := engine.LocalTmux()
		if tm == "" {
			return "", engine.ErrNoLocalTmux
		}
		cmd := exec.CommandContext(ctx, tm, append([]string{"-L", localSocket()}, targs...)...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("tmux %s: %s", targs[0], strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	d, err := c.device(machine, Caller{})
	if err != nil {
		return "", err
	}
	q := make([]string, len(targs))
	for i, x := range targs {
		q[i] = sshx.Quote(x)
	}
	var in *strings.Reader
	if stdin != "" {
		in = strings.NewReader(stdin)
	}
	if in == nil {
		return c.shOut(ctx, d, "tmux "+strings.Join(q, " "), nil)
	}
	return c.shOut(ctx, d, "tmux "+strings.Join(q, " "), in)
}

func target(name string) string { return "=" + name + ":" }

// ---------- starting ----------

// modeFlags are Claude's flags for a permission mode.
func modeFlags(mode string) (string, error) {
	switch strings.TrimSpace(mode) {
	case "":
		return "", nil
	case "bypassPermissions", "bypass", "yolo":
		return "--dangerously-skip-permissions", nil
	case "default", "acceptEdits", "plan", "auto", "dontAsk":
		return "--permission-mode " + mode, nil
	}
	return "", fmt.Errorf("mode is one of default, acceptEdits, plan, auto, bypassPermissions (not %q)", mode)
}

func (c *Control) sessionStart(ctx context.Context, who Caller, a args) (string, error) {
	d, name, what, folder, err := c.startSession(ctx, who, a)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started %s/%s: %s in %s. The person sees it in Lungo. Follow it with session_read; send it messages with session_send.", d.name, name, what, folder), nil
}

// startSession starts a session as session_start asks: on which device, under what name,
// running what, in which folder.
func (c *Control) startSession(ctx context.Context, who Caller, a args) (d dev, name, what, folder string, err error) {
	d, err = c.device(a.Device, who)
	if err != nil {
		return
	}
	folder = strings.TrimSpace(a.Folder)
	if folder == "" && d.name == who.device() && who.Session != "" {
		if me, err := c.findSession(ctx, who, who.String()); err == nil {
			folder = me.Path
		}
	}
	if folder == "" {
		folder = "~"
	}
	claude := (a.Claude == nil || *a.Claude) && strings.TrimSpace(a.Command) == ""
	resume := strings.TrimSpace(a.Resume)
	if resume != "" && !claude {
		err = errors.New("resume picks a Claude conversation up again: leave out command")
		return
	}
	flags, err := modeFlags(a.Mode)
	if err != nil {
		return
	}
	base := a.Name
	if base == "" {
		where := path.Base(strings.TrimRight(folder, "/"))
		if where == "~" || where == "." || where == "/" {
			where = "home"
		}
		kind := "shell-"
		if claude {
			kind = "claude-"
		}
		base = kind + where
	}
	if name, err = c.freeName(ctx, d, base); err != nil {
		return
	}
	o := engine.AttachOptions{Dir: engineDir(folder), Claude: claude, Resume: resume, Prompt: a.Prompt, Run: strings.TrimSpace(a.Command), Flags: flags}
	if claude && resume == "" && strings.TrimSpace(a.Prompt) == "" {
		o.Prompt = ""
	}
	if err = c.eng.StartSession(ctx, d.machine, name, o); err != nil {
		return
	}
	what = "a shell"
	switch {
	case resume == "continue":
		what = "Claude, picking up the latest conversation there"
	case resume != "":
		what = "Claude, picking up conversation " + resume
	case claude:
		what = "Claude"
	case o.Run != "":
		what = "a shell running " + o.Run
	}
	return
}

// ---------- reading ----------

func (c *Control) sessionRead(ctx context.Context, who Caller, a args) (string, error) {
	s, err := c.findSession(ctx, who, a.Session)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", sessionKey(s), describe(s))
	if s.Claude && s.SID != "" {
		fmt.Fprintf(&b, "conversation %s\n", s.SID)
	}
	if a.Messages > 0 && s.Claude && s.SID != "" {
		items, err := c.conversation(ctx, s, a.Messages)
		if err != nil {
			fmt.Fprintf(&b, "(its conversation couldn't be read: %v)\n", err)
		} else {
			b.WriteString("\n--- its latest messages ---\n")
			b.WriteString(items)
		}
	}
	lines := a.Lines
	if lines <= 0 {
		lines = 60
	}
	lines = min(lines, 3000)
	if a.Messages > 0 && a.Lines <= 0 {
		lines = 25
	}
	screen, err := c.tmux(ctx, s.Machine, "", "capture-pane", "-p", "-J", "-t", target(s.Name), "-S", fmt.Sprint(-lines))
	if err != nil {
		return "", err
	}
	b.WriteString("\n--- its screen now ---\n")
	b.WriteString(strings.TrimRight(screen, "\n \t"))
	b.WriteString("\n")
	return clip(b.String(), 60000), nil
}

// conversation is the last n things said and done in a Claude session, from its transcript.
func (c *Control) conversation(ctx context.Context, s engine.Session, n int) (string, error) {
	d, err := c.device(s.Machine, Caller{})
	if err != nil {
		return "", err
	}
	sid := s.SID
	for _, r := range sid {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return "", errors.New("odd conversation id")
		}
	}
	raw, err := c.shOut(ctx, d, `f=$(ls "$HOME"/.claude/projects/*/`+sid+`.jsonl 2>/dev/null | head -n 1); [ -n "$f" ] && tail -n 3000 "$f"`, nil)
	if err != nil && strings.TrimSpace(raw) == "" {
		return "", errors.New("its transcript isn't there")
	}
	return renderTranscript(raw, n), nil
}

func renderTranscript(raw string, n int) string {
	var items []string
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	short := func(s string, max int) string {
		s = strings.TrimSpace(s)
		if len(s) > max {
			return s[:max] + "…"
		}
		return s
	}
	for sc.Scan() {
		var e struct {
			Type      string `json:"type"`
			IsMeta    bool   `json:"isMeta"`
			Sidechain bool   `json:"isSidechain"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.IsMeta || e.Sidechain || (e.Type != "user" && e.Type != "assistant") {
			continue
		}
		var str string
		if json.Unmarshal(e.Message.Content, &str) == nil {
			if e.Type == "user" && !strings.HasPrefix(strings.TrimSpace(str), "<") {
				items = append(items, "person: "+short(str, 2000))
			}
			continue
		}
		var blocks []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(e.Message.Content, &blocks) != nil {
			continue
		}
		for _, bl := range blocks {
			switch {
			case bl.Type == "text" && e.Type == "assistant" && strings.TrimSpace(bl.Text) != "":
				items = append(items, "claude: "+short(bl.Text, 3000))
			case bl.Type == "text" && e.Type == "user" && !strings.HasPrefix(strings.TrimSpace(bl.Text), "<"):
				items = append(items, "person: "+short(bl.Text, 2000))
			case bl.Type == "tool_use":
				var in map[string]any
				_ = json.Unmarshal(bl.Input, &in)
				arg := ""
				for _, k := range []string{"command", "description", "file_path", "pattern", "url", "prompt"} {
					if v, ok := in[k].(string); ok && v != "" {
						arg = v
						break
					}
				}
				items = append(items, "  → "+bl.Name+" "+short(strings.Join(strings.Fields(arg), " "), 160))
			}
		}
	}
	if len(items) > n {
		items = items[len(items)-n:]
	}
	if len(items) == 0 {
		return "(nothing said yet)\n"
	}
	return strings.Join(items, "\n") + "\n"
}

// ---------- steering ----------

func (c *Control) sessionSend(ctx context.Context, who Caller, a args) (string, error) {
	s, err := c.findSession(ctx, who, a.Session)
	if err != nil {
		return "", err
	}
	text := strings.TrimRight(a.Text, "\n")
	if text == "" && len(a.Keys) == 0 {
		return "", errors.New("say what to send (text, or keys like Enter, Escape, C-c, Up)")
	}
	t := target(s.Name)
	if text != "" {
		if !strings.Contains(text, "\n") && len(text) < 1500 {
			if _, err := c.tmux(ctx, s.Machine, "", "send-keys", "-t", t, "-l", text); err != nil {
				return "", err
			}
		} else { // one paste, so its lines stay one message
			buf := fmt.Sprintf("lungo-%d", time.Now().UnixNano())
			if _, err := c.tmux(ctx, s.Machine, text, "load-buffer", "-b", buf, "-"); err != nil {
				return "", err
			}
			if _, err := c.tmux(ctx, s.Machine, "", "paste-buffer", "-p", "-d", "-b", buf, "-t", t); err != nil {
				return "", err
			}
		}
		if a.Enter == nil || *a.Enter {
			time.Sleep(180 * time.Millisecond) // the program takes the text in before the Enter
			if _, err := c.tmux(ctx, s.Machine, "", "send-keys", "-t", t, "Enter"); err != nil {
				return "", err
			}
		}
	}
	for _, k := range a.Keys {
		if _, err := c.tmux(ctx, s.Machine, "", "send-keys", "-t", t, k); err != nil {
			return "", err
		}
		time.Sleep(60 * time.Millisecond)
	}
	return "Sent to " + sessionKey(s) + ". session_read shows what it does with it.", nil
}

func (c *Control) sessionPause(ctx context.Context, who Caller, a args) (string, error) {
	s, err := c.findSession(ctx, who, a.Session)
	if err != nil {
		return "", err
	}
	key := "C-c"
	if s.Claude {
		key = "Escape"
	}
	if _, err := c.tmux(ctx, s.Machine, "", "send-keys", "-t", target(s.Name), key); err != nil {
		return "", err
	}
	if s.Claude {
		return "Paused " + sessionKey(s) + " (Esc: it stops what it's doing and waits). session_send with text, like \"go on\", carries on.", nil
	}
	return "Interrupted " + sessionKey(s) + " (Ctrl-C).", nil
}

func (c *Control) sessionStop(ctx context.Context, who Caller, a args) (string, error) {
	s, err := c.findSession(ctx, who, a.Session)
	if err != nil {
		return "", err
	}
	if devName(s.Machine) == who.device() && s.Name == who.Session {
		return "", errors.New("that's your own session")
	}
	if err := c.eng.KillSession(ctx, s.Machine, s.Name); err != nil {
		return "", err
	}
	msg := "Stopped " + sessionKey(s) + "."
	if s.Claude && s.SID != "" {
		msg += fmt.Sprintf(" Its conversation stays: session_start with device %s, folder %s and resume %s picks it up again.", devName(s.Machine), s.Path, s.SID)
	}
	return msg, nil
}
