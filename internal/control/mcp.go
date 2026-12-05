// Package control gives agents the person's computers as one: an MCP server (lungo-control)
// whose tools see every device (this Mac and the machines), run commands and read, write and
// copy files on any of them, and start, read, steer, pause and stop sessions anywhere.
//
// On the Mac, `sky mcp` serves it in-process. A machine's agents reach the Mac through the
// link sky keeps to each machine (engine.ShareClipboard): a socket here, forwarded to the
// machine's ~/.skybuild/control.sock, where `sky-agent mcp` bridges Claude Code to it. Every
// action runs on the Mac, which holds the keys to every device.
package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
)

// ServerName is the name the tools have in Claude Code (mcp__lungo-control__…).
const ServerName = "lungo-control"

// Tool is one tool as MCP lists it.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Content is a piece of a result: text, or an image (base64).
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// Result is what a tool call answers.
type Result struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

func textResult(s string) Result { return Result{Content: []Content{{Type: "text", Text: s}}} }
func errResult(s string) Result {
	return Result{Content: []Content{{Type: "text", Text: s}}, IsError: true}
}

// Handler is what a server serves.
type Handler interface {
	Tools() []Tool
	Call(ctx context.Context, name string, args json.RawMessage) Result
}

// Serve speaks MCP (JSON-RPC, one message a line) on in and out until in ends. Calls run side
// by side; answers go out as they finish.
func Serve(ctx context.Context, in io.Reader, out io.Writer, version, instructions string, h Handler) error {
	var wmu sync.Mutex
	write := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		b, _ := json.Marshal(v)
		wmu.Lock()
		out.Write(append(b, '\n'))
		wmu.Unlock()
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil || len(req.ID) == 0 {
			continue // a notification
		}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			pv := p.ProtocolVersion
			if pv == "" {
				pv = "2025-06-18"
			}
			write(map[string]any{"id": req.ID, "result": map[string]any{
				"protocolVersion": pv,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
				"serverInfo":      map[string]any{"name": ServerName, "title": "Lungo: your computers as one", "version": version},
				"instructions":    instructions,
			}})
		case "ping":
			write(map[string]any{"id": req.ID, "result": map[string]any{}})
		case "tools/list":
			write(map[string]any{"id": req.ID, "result": map[string]any{"tools": h.Tools()}})
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(req.Params, &p) != nil {
				write(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "bad params"}})
				continue
			}
			wg.Add(1)
			go func(id json.RawMessage) {
				defer wg.Done()
				write(map[string]any{"id": id, "result": h.Call(cctx, p.Name, p.Arguments)})
			}(req.ID)
		case "resources/list":
			write(map[string]any{"id": req.ID, "result": map[string]any{"resources": []any{}}})
		case "prompts/list":
			write(map[string]any{"id": req.ID, "result": map[string]any{"prompts": []any{}}})
		default:
			write(map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found: " + req.Method}})
		}
	}
	return sc.Err()
}
