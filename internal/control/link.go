package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"skybuild/internal/osx"
	"skybuild/internal/paths"
	"skybuild/internal/sshx"
	"skybuild/internal/wsync"
)

// On a machine: the socket the bridge reaches the Mac through, the bridge's launcher, and the
// tool list it answers with while the Mac is away (so a Claude started then still has them).
const (
	RemoteSocket = ".skybuild/control.sock"
	RemoteTools  = ".skybuild/control-tools.json"
	launcher     = ".skybuild/bin/lungo-control"
	launchMark   = "lungo-control: written by sky"
)

// Hello is the first line a bridge sends: which session the agent runs in.
type Hello struct {
	Session string `json:"session"`
}

// ServeMachine lets the agents on a machine use the tools while ctx lasts (r is the link's
// connection to the machine's agent, home its home folder). Each machine has a socket of its
// own here, so the Mac knows which machine asks.
func (c *Control) ServeMachine(ctx context.Context, r wsync.Endpoint, home, machine string, log func(level, msg string)) error {
	if log == nil {
		log = func(string, string) {}
	}
	dir := filepath.Join(paths.Root(), "control")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	local := filepath.Join(dir, machine+".sock")
	os.Remove(local) // ours from before: only one link per machine runs (engine.ShareClipboard's lock)
	ln, err := net.Listen("unix", local)
	if err != nil {
		return err
	}
	os.Chmod(local, 0o600)
	defer os.Remove(local)
	defer ln.Close()
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go c.serveConn(ctx, conn, machine)
		}
	}()
	if err := c.install(ctx, r, home, machine); err != nil {
		log("warn", fmt.Sprintf("setting up lungo-control on %s: %v", machine, err))
	}
	// The machine reaches the socket through a forward of its own, made again when it drops.
	remote := home + "/" + RemoteSocket
	wait := 3 * time.Second
	for ctx.Err() == nil {
		r.Remove(ctx, home+"/.skybuild", remote) // a socket left from before stops the forward
		m, err := c.eng.Machine(machine)
		if err != nil {
			return err
		}
		t := c.eng.Target(m)
		cmd := exec.CommandContext(ctx, osx.Which("ssh"), append(t.TunnelOptions(), "-N", "-o", "ExitOnForwardFailure=yes",
			"-R", remote+":"+local, t.Dest())...)
		var eb bytes.Buffer
		cmd.Stderr = &eb
		started := time.Now()
		err = cmd.Run()
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) > time.Minute {
			wait = 3 * time.Second
		}
		msg := strings.TrimSpace(eb.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		log("warn", fmt.Sprintf("lungo-control's way from %s to here dropped (%s); again in %s", machine, lastLine(msg+" "), wait))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
	c2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.Remove(c2, home+"/.skybuild", remote)
	return ctx.Err()
}

func (c *Control) serveConn(ctx context.Context, conn net.Conn, machine string) {
	defer conn.Close()
	br := bufio.NewReaderSize(conn, 1<<16)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var h Hello
	_ = json.Unmarshal(line, &h)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-cctx.Done()
		conn.Close()
	}()
	Serve(cctx, br, conn, c.version, Instructions, c.For(Caller{Machine: machine, Session: strings.TrimSpace(h.Session)}))
}

// install puts the bridge's launcher on the machine, registers it with Claude Code there, and
// leaves the tool list for when the Mac is away.
func (c *Control) install(ctx context.Context, r wsync.Endpoint, home, machine string) error {
	rel, err := c.eng.AgentPath(ctx, machine)
	if err != nil {
		return err
	}
	script := "#!/bin/sh\n# " + launchMark + ": Claude Code's way to the person's computers, through the Mac (kept current by the Mac's link).\nexec \"$HOME/" + rel + "\" mcp \"$@\"\n"
	if err := putIfChanged(ctx, r, home+"/"+launcher, script, 0o755); err != nil {
		return err
	}
	tools, _ := json.Marshal(Tools())
	if err := putIfChanged(ctx, r, home+"/"+RemoteTools, string(tools), 0o600); err != nil {
		return err
	}
	cmd := home + "/" + launcher
	if registered(ctx, r, home) == cmd {
		return nil
	}
	cfg, _ := json.Marshal(map[string]any{"type": "stdio", "command": cmd, "args": []string{}})
	d, err := c.device(machine, Caller{})
	if err != nil {
		return err
	}
	// Over ssh: the link's agent only runs git.
	_, err = c.shOut(ctx, d, `command -v claude >/dev/null || exit 0
claude mcp remove -s user `+ServerName+` >/dev/null 2>&1
claude mcp add-json -s user `+ServerName+` `+sshx.Quote(string(cfg))+` >/dev/null`, nil)
	return err
}

// registered is the command lungo-control runs as on the machine, if it's set up there.
func registered(ctx context.Context, r wsync.Endpoint, home string) string {
	b, err := r.Read(ctx, home+"/.claude.json", 0, 64<<20)
	if err != nil {
		return ""
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return ""
	}
	return cfg.MCPServers[ServerName].Command
}

func putIfChanged(ctx context.Context, r wsync.Endpoint, p, content string, mode uint32) error {
	if b, err := r.Read(ctx, p, 0, int64(len(content))+1); err == nil && string(b) == content {
		return nil
	}
	return r.Put(ctx, p, 0, []byte(content), &wsync.Meta{Mode: mode, Mtime: time.Now().UnixNano()})
}
