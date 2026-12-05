package control

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"skybuild/internal/engine"
)

type fakeHandler struct{}

func (fakeHandler) Tools() []Tool {
	return []Tool{{Name: "echo", InputSchema: map[string]any{"type": "object"}}}
}
func (fakeHandler) Call(ctx context.Context, name string, a json.RawMessage) Result {
	if name == "slow" {
		time.Sleep(200 * time.Millisecond)
	}
	return textResult(name + ":" + string(a))
}

// mcpSession runs Serve and gives a way to ask and read answers by id.
func mcpSession(t *testing.T, h Handler) (ask func(line string), answer func() map[string]any) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		Serve(context.Background(), inR, outW, "test", "be good", h)
		outW.Close()
		close(done)
	}()
	t.Cleanup(func() { inW.Close(); <-done })
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	ask = func(line string) {
		if _, err := inW.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	answer = func() map[string]any {
		t.Helper()
		if !sc.Scan() {
			t.Fatal("no answer")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("answer %q: %v", sc.Text(), err)
		}
		return m
	}
	return ask, answer
}

func TestServe(t *testing.T) {
	ask, answer := mcpSession(t, fakeHandler{})
	ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	m := answer()
	r := m["result"].(map[string]any)
	if r["protocolVersion"] != "2025-03-26" || r["instructions"] != "be good" || r["serverInfo"].(map[string]any)["name"] != ServerName {
		t.Fatalf("initialize: %v", m)
	}
	ask(`{"jsonrpc":"2.0","method":"notifications/initialized"}`) // no answer
	ask(`{"jsonrpc":"2.0","id":"two","method":"tools/list"}`)
	m = answer()
	if m["id"] != "two" || len(m["result"].(map[string]any)["tools"].([]any)) != 1 {
		t.Fatalf("tools/list: %v", m)
	}
	// Calls run side by side: a quick one answers before a slow one asked first.
	ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`)
	first, second := answer(), answer()
	if first["id"].(float64) != 4 || second["id"].(float64) != 3 {
		t.Fatalf("order: %v then %v", first["id"], second["id"])
	}
	if txt := first["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]; txt != `echo:{"x":1}` {
		t.Fatalf("echo: %v", txt)
	}
	ask(`{"jsonrpc":"2.0","id":5,"method":"nope"}`)
	if m = answer(); m["error"] == nil {
		t.Fatalf("unknown method: %v", m)
	}
}

func TestRenderTranscript(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"user","message":{"content":"fix the login page"}}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta stuff"}}`,
		`{"type":"user","message":{"content":"<command-name>/clear</command-name>"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Looking at it."},{"type":"tool_use","name":"Bash","input":{"command":"npm   test"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"a subagent"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Fixed."}]}}`,
		`not json`,
	}, "\n")
	got := renderTranscript(raw, 10)
	want := "person: fix the login page\nclaude: Looking at it.\n  → Bash npm test\nclaude: Fixed.\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := renderTranscript(raw, 1); got != "claude: Fixed.\n" {
		t.Fatalf("last one: %q", got)
	}
	if got := renderTranscript("", 5); got != "(nothing said yet)\n" {
		t.Fatalf("empty: %q", got)
	}
}

// The tools on the Mac itself (a device needing no machine): run, files and copy.
func TestMacTools(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SKYBUILD_HOME", filepath.Join(root, "sky"))
	dir := filepath.Join(root, "work")
	os.MkdirAll(dir, 0o755)
	c := New(engine.New(), "test")
	h := c.For(Caller{Machine: engine.LocalMachine})
	ctx := context.Background()
	call := func(name string, a map[string]any) Result {
		raw, _ := json.Marshal(a)
		return h.Call(ctx, name, raw)
	}
	text := func(r Result) string {
		var b strings.Builder
		for _, c := range r.Content {
			b.WriteString(c.Text)
		}
		return b.String()
	}

	r := call("run", map[string]any{"command": "echo hi from $(basename \"$PWD\"); exit 3", "folder": dir})
	if r.IsError || !strings.HasPrefix(text(r), "exit 3 · mac · "+dir) || !strings.HasSuffix(text(r), "\nhi from work") {
		t.Fatalf("run: %+v", r)
	}
	if r = call("run", map[string]any{"command": "true", "folder": filepath.Join(root, "nope")}); !r.IsError || !strings.Contains(text(r), "no such folder") {
		t.Fatalf("run in a missing folder: %+v", r)
	}
	if r = call("run", map[string]any{"command": "sleep 30", "timeout_seconds": 1}); r.IsError || !strings.Contains(text(r), "stopped after 1s") {
		t.Fatalf("run past its time: %+v", r)
	}

	f := filepath.Join(dir, "sub", "notes.txt")
	if r = call("write_file", map[string]any{"device": "mac", "path": f, "content": "one\ntwo\n"}); r.IsError {
		t.Fatalf("write: %+v", r)
	}
	call("write_file", map[string]any{"path": f, "content": "three\n", "append": true})
	if r = call("read_file", map[string]any{"path": f, "offset": 2}); r.IsError || text(r) != "     2\ttwo\n     3\tthree\n" {
		t.Fatalf("read: %q", text(r))
	}
	if r = call("read_file", map[string]any{"path": filepath.Join(dir, "sub")}); !strings.Contains(text(r), "notes.txt") {
		t.Fatalf("read a folder: %q", text(r))
	}
	if r = call("read_file", map[string]any{"path": filepath.Join(dir, "gone.txt")}); !r.IsError {
		t.Fatalf("read a missing file: %+v", r)
	}
	png := []byte("\x89PNG\r\n\x1a\nfake")
	os.WriteFile(filepath.Join(dir, "pic.png"), png, 0o644)
	if r = call("read_file", map[string]any{"path": filepath.Join(dir, "pic.png")}); len(r.Content) != 2 || r.Content[1].Type != "image" || r.Content[1].Data != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("read a picture: %+v", r)
	}
	os.WriteFile(filepath.Join(dir, "bin"), []byte{0, 1, 2}, 0o644)
	if r = call("read_file", map[string]any{"path": filepath.Join(dir, "bin")}); !strings.Contains(text(r), "binary") {
		t.Fatalf("read a binary: %q", text(r))
	}

	to := filepath.Join(root, "copied")
	if r = call("copy", map[string]any{"path": filepath.Join(dir, "sub"), "to_folder": to}); r.IsError {
		t.Fatalf("copy: %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(to, "sub", "notes.txt")); string(b) != "one\ntwo\nthree\n" {
		t.Fatalf("copied: %q", b)
	}
	if r = call("run", map[string]any{"device": "nowhere", "command": "true"}); !r.IsError || !strings.Contains(text(r), "there's no device") {
		t.Fatalf("unknown device: %+v", r)
	}
	if log, _ := os.ReadFile(filepath.Join(root, "sky", "logs", "control.log")); !strings.Contains(string(log), "write_file") {
		t.Fatalf("the log: %q", log)
	}
}
