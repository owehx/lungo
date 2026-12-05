package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type client struct {
	t   *testing.T
	in  *io.PipeWriter
	sc  *bufio.Scanner
	ans chan map[string]any
}

func start(t *testing.T, home string) *client {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("TMUX", "")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		Run(context.Background(), inR, outW)
		outW.Close()
		close(done)
	}()
	c := &client{t: t, in: inW, sc: bufio.NewScanner(outR), ans: make(chan map[string]any, 16)}
	go func() {
		for c.sc.Scan() {
			var m map[string]any
			json.Unmarshal(c.sc.Bytes(), &m)
			c.ans <- m
		}
	}()
	t.Cleanup(func() { inW.Close(); <-done })
	return c
}

func (c *client) ask(line string) map[string]any {
	c.t.Helper()
	c.in.Write([]byte(line + "\n"))
	select {
	case m := <-c.ans:
		return m
	case <-time.After(5 * time.Second):
		c.t.Fatalf("no answer to %s", line)
	}
	return nil
}

func text(m map[string]any) (string, bool) {
	r, _ := m["result"].(map[string]any)
	if r == nil {
		return "", false
	}
	c, _ := r["content"].([]any)
	if len(c) == 0 {
		return "", false
	}
	isErr, _ := r["isError"].(bool)
	return c[0].(map[string]any)["text"].(string), isErr
}

// With no Mac, the bridge still answers: the tools it last saw, each saying the Mac is away.
func TestAlone(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".skybuild"), 0o700)
	os.WriteFile(filepath.Join(home, ".skybuild", "control-tools.json"), []byte(`[{"name":"run","inputSchema":{"type":"object"}}]`), 0o600)
	c := start(t, home)
	m := c.ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if r := m["result"].(map[string]any); r["serverInfo"].(map[string]any)["name"] != "lungo-control" {
		t.Fatalf("initialize: %v", m)
	}
	c.in.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	m = c.ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if tools := m["result"].(map[string]any)["tools"].([]any); len(tools) != 1 {
		t.Fatalf("tools/list: %v", m)
	}
	m = c.ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run","arguments":{}}}`)
	if txt, isErr := text(m); !isErr || !strings.Contains(txt, "isn't linked") {
		t.Fatalf("call: %v", m)
	}
}

// fakeMac is the Mac's end of the socket: it answers each request with its method and the
// session the hello named, and can hang up.
type fakeMac struct {
	ln    net.Listener
	conns chan net.Conn
	seen  chan string // methods, in order, as they come
}

func newMac(t *testing.T, sock string) *fakeMac {
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeMac{ln: ln, conns: make(chan net.Conn, 4), seen: make(chan string, 64)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.conns <- conn
			go func() {
				sc := bufio.NewScanner(conn)
				sc.Scan()
				var hello struct{ Session string }
				json.Unmarshal(sc.Bytes(), &hello)
				for sc.Scan() {
					var m struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
					}
					json.Unmarshal(sc.Bytes(), &m)
					f.seen <- m.Method
					if len(m.ID) == 0 {
						continue
					}
					var result any = map[string]any{"from": "mac", "method": m.Method}
					if m.Method == "tools/list" {
						result = map[string]any{"tools": []any{map[string]any{"name": "devices"}, map[string]any{"name": "run"}}}
					}
					if m.Method == "tools/call" {
						result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "done on mac"}}}
					}
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
					conn.Write(append(b, '\n'))
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func TestThroughTheMac(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".skybuild"), 0o700)
	sock := filepath.Join(home, ".skybuild", "control.sock")
	c := start(t, home)

	// Started while the Mac is away…
	c.ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	m := c.ask(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run"}}`)
	if _, isErr := text(m); !isErr {
		t.Fatalf("with no Mac: %v", m)
	}

	// …then the Mac comes: the next call gets there, introduced as the session began.
	mac := newMac(t, sock)
	m = c.ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"run"}}`)
	if txt, isErr := text(m); isErr || txt != "done on mac" {
		t.Fatalf("through the Mac: %v", m)
	}
	for _, want := range []string{"initialize", "notifications/initialized", "tools/call"} {
		if got := <-mac.seen; got != want {
			t.Fatalf("the Mac saw %s, want %s", got, want)
		}
	}
	// The list it gave is kept for when it's away.
	if m = c.ask(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`); len(m["result"].(map[string]any)["tools"].([]any)) != 2 {
		t.Fatalf("tools/list: %v", m)
	}
	<-mac.seen
	if b, _ := os.ReadFile(filepath.Join(home, ".skybuild", "control-tools.json")); !strings.Contains(string(b), "devices") {
		t.Fatalf("kept tools: %s", b)
	}

	// The Mac goes: the next call says so instead of hanging.
	conn := <-mac.conns
	mac.ln.Close()
	os.Remove(sock)
	conn.Close()
	time.Sleep(100 * time.Millisecond)
	m = c.ask(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"run"}}`)
	if txt, isErr := text(m); !isErr || !strings.Contains(txt, "isn't linked") {
		t.Fatalf("after the Mac left: %v", m)
	}
}
