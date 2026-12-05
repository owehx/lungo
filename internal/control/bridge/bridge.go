// Package bridge is lungo-control on a machine: Claude Code starts it (sky-agent mcp) and it
// passes MCP messages to the Mac through the socket the Mac forwards here. While the Mac is
// away it still answers, so Claude Code keeps the server: the tools then say the Mac isn't
// linked, and work again as soon as it is.
package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const offline = "The person's Mac isn't linked to this machine right now (Lungo, or `sky ws run`, isn't running there, or the Mac is off), so this couldn't be done. It works again as soon as the Mac is back."

type bridge struct {
	sock, tools, session string

	wmu sync.Mutex
	out io.Writer

	mu      sync.Mutex
	conn    net.Conn
	init    []byte            // the initialize request, sent again to a new connection
	pending map[string]string // id → method, sent and not answered
	swallow map[string]bool   // ids of our own requests, whose answers aren't passed on
	n       int
}

// Run bridges in/out (Claude Code) to the Mac until in ends.
func Run(ctx context.Context, in io.Reader, out io.Writer) error {
	home, _ := os.UserHomeDir()
	b := &bridge{
		sock:    filepath.Join(home, ".skybuild", "control.sock"),
		tools:   filepath.Join(home, ".skybuild", "control-tools.json"),
		session: TmuxSession(),
		out:     out,
		pending: map[string]string{},
		swallow: map[string]bool{},
	}
	if s := os.Getenv("SKY_CONTROL_SOCK"); s != "" {
		b.sock = s
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := append([]byte(nil), bytes.TrimSpace(sc.Bytes())...)
		if len(line) == 0 {
			continue
		}
		b.handle(line)
	}
	b.mu.Lock()
	if b.conn != nil {
		b.conn.Close()
	}
	b.mu.Unlock()
	return sc.Err()
}

type msg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func (b *bridge) write(v any) {
	data, _ := json.Marshal(v)
	b.writeLine(data)
}

func (b *bridge) writeLine(line []byte) {
	b.wmu.Lock()
	b.out.Write(append(line, '\n'))
	b.wmu.Unlock()
}

func (b *bridge) handle(line []byte) {
	var m msg
	if json.Unmarshal(line, &m) != nil {
		return
	}
	id := string(m.ID)
	b.mu.Lock()
	if m.Method == "initialize" {
		b.init = line
	}
	conn := b.connect()
	if conn != nil {
		if id != "" {
			b.pending[id] = m.Method
		}
		_, err := conn.Write(append(line, '\n'))
		if err == nil {
			b.mu.Unlock()
			return
		}
		delete(b.pending, id)
		b.drop(conn)
	}
	b.mu.Unlock()
	if id != "" {
		b.answerAlone(m)
	}
}

// connect is the connection to the Mac, made if there's none (b.mu held).
func (b *bridge) connect() net.Conn {
	if b.conn != nil {
		return b.conn
	}
	conn, err := net.DialTimeout("unix", b.sock, 3*time.Second)
	if err != nil {
		return nil
	}
	hello, _ := json.Marshal(map[string]string{"session": b.session})
	if _, err := conn.Write(append(hello, '\n')); err != nil {
		conn.Close()
		return nil
	}
	// A new connection is a new session to the Mac: it is introduced as the first one was.
	if b.init != nil {
		var m map[string]any
		if json.Unmarshal(b.init, &m) == nil {
			b.n++
			id := fmt.Sprintf("\"sky-%d\"", b.n)
			m["id"] = json.RawMessage(id)
			again, _ := json.Marshal(m)
			b.swallow[id] = true
			conn.Write(append(again, '\n'))
			conn.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
		}
	}
	b.conn = conn
	go b.read(conn)
	return conn
}

// drop forgets a connection that failed; what was waiting on it is answered (b.mu held).
func (b *bridge) drop(conn net.Conn) {
	if b.conn != conn {
		return
	}
	conn.Close()
	b.conn = nil
	for id, method := range b.pending {
		if method == "tools/call" {
			b.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "The link to the person's Mac broke while this ran, so whether it happened isn't known. Check before doing it again."}},
				"isError": true,
			}})
		} else {
			b.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "error": map[string]any{"code": -32000, "message": "the link to the Mac broke"}})
		}
	}
	b.pending = map[string]string{}
}

func (b *bridge) read(conn net.Conn) {
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var m msg
		_ = json.Unmarshal(line, &m)
		id := string(m.ID)
		b.mu.Lock()
		if b.swallow[id] {
			delete(b.swallow, id)
			b.mu.Unlock()
			continue
		}
		method := b.pending[id]
		delete(b.pending, id)
		b.mu.Unlock()
		if method == "tools/list" && len(m.Result) > 0 { // for when the Mac is away
			var r struct {
				Tools json.RawMessage `json:"tools"`
			}
			if json.Unmarshal(m.Result, &r) == nil && len(r.Tools) > 2 {
				os.WriteFile(b.tools, r.Tools, 0o600)
			}
		}
		b.writeLine(line)
	}
	b.mu.Lock()
	b.drop(conn)
	b.mu.Unlock()
}

// answerAlone answers what the Mac can't, while it's away.
func (b *bridge) answerAlone(m msg) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		pv := p.ProtocolVersion
		if pv == "" {
			pv = "2025-06-18"
		}
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "lungo-control", "title": "Lungo: your computers as one"},
			"instructions":    "Lungo: the person's computers as one (their Mac and their machines). " + offline,
		}})
	case "tools/list":
		tools := json.RawMessage("[]")
		if data, err := os.ReadFile(b.tools); err == nil && json.Valid(data) {
			tools = data
		}
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": offline}}, "isError": true,
		}})
	case "ping":
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
	case "resources/list":
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"resources": []any{}}})
	case "prompts/list":
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"prompts": []any{}}})
	default:
		b.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found: " + m.Method}})
	}
}

// TmuxSession is the tmux session the agent runs in, if any.
func TmuxSession() string {
	if os.Getenv("TMUX") == "" {
		return ""
	}
	args := []string{"display-message", "-p"}
	if p := os.Getenv("TMUX_PANE"); p != "" {
		args = append(args, "-t", p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", append(args, "#{session_name}")...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
