package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
)

// Image is a tool result that becomes an MCP image item instead of JSON text.
type Image struct {
	// Data is the base64 payload.
	Data string
	// MimeType defaults to image/png when empty.
	MimeType string
}

// Tool is one MCP tool: its public description, its JSON schema (kept as written, so the
// key order is stable) and the function that runs it.
type Tool struct {
	Description string
	InputSchema json.RawMessage
	// Run returns a value that is marshalled to JSON text, or an Image. An error becomes an isError answer.
	Run func(args map[string]any) (any, error)
}

// defaultProtocolVersion answers initialize when the client names no version.
const defaultProtocolVersion = "2025-06-18"

type textItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type imageItem struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// jsonText marshals like JSON.stringify: no HTML escaping, no trailing newline.
func jsonText(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return string(bytes.TrimRight(b.Bytes(), "\n"))
}

// toContent turns a tool result into MCP content items.
func toContent(out any) []any {
	if img, ok := out.(Image); ok {
		mt := img.MimeType
		if mt == "" {
			mt = "image/png"
		}
		return []any{imageItem{"image", img.Data, mt}}
	}
	return []any{textItem{"text", jsonText(out)}}
}

// Serve reads JSON-RPC lines from in and writes replies to out until in ends. It is the only entry
// point of the server. Calls run concurrently, because run_js may take minutes; Serve returns after
// every started call has answered.
func Serve(tools map[string]Tool, in io.Reader, out io.Writer) error {
	var mu sync.Mutex
	var wg sync.WaitGroup
	send := func(id json.RawMessage, key string, v any) {
		line := jsonText(map[string]any{"jsonrpc": "2.0", "id": id, key: v})
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(out, line+"\n")
	}
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			wg.Add(1)
			go func(line []byte) {
				defer wg.Done()
				handle(tools, line, send)
			}(line)
		}
		if err != nil {
			wg.Wait()
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func handle(tools map[string]Tool, line []byte, send func(json.RawMessage, string, any)) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Name            string         `json:"name"`
			Arguments       map[string]any `json:"arguments"`
		} `json:"params"`
	}
	// null, a number, a string or an array is not a request; a bad params shape falls back to empty.
	if json.Unmarshal(line, &msg) != nil {
		var loose struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(line, &loose) != nil {
			return
		}
		msg.ID, msg.Method = loose.ID, loose.Method
	}
	if msg.ID == nil {
		return
	}
	id, p := msg.ID, msg.Params
	switch msg.Method {
	case "initialize":
		ver := p.ProtocolVersion
		if ver == "" {
			ver = defaultProtocolVersion
		}
		send(id, "result", map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "futmcp-browser", "version": "1.0.0"},
		})
	case "tools/list":
		names := make([]string, 0, len(tools))
		for n := range tools {
			names = append(names, n)
		}
		sort.Strings(names)
		list := make([]any, 0, len(names))
		for _, n := range names {
			t := tools[n]
			list = append(list, map[string]any{"name": n, "description": t.Description, "inputSchema": t.InputSchema})
		}
		send(id, "result", map[string]any{"tools": list})
	case "tools/call":
		t, ok := tools[p.Name]
		if !ok {
			send(id, "result", map[string]any{"isError": true, "content": []any{textItem{"text", "unknown tool " + p.Name}}})
			return
		}
		args := p.Arguments
		if args == nil {
			args = map[string]any{}
		}
		res, err := callTool(t, args)
		if err != nil {
			if os.Getenv("FUTMCP_QUIET") == "" {
				fmt.Fprintf(os.Stderr, "[futmcp-browser] %s: %s\n", p.Name, errorDetail(err))
			}
			send(id, "result", map[string]any{"isError": true, "content": []any{textItem{"text", err.Error()}}})
			return
		}
		send(id, "result", map[string]any{"content": toContent(res)})
	case "ping":
		send(id, "result", map[string]any{})
	default:
		send(id, "error", map[string]any{"code": -32601, "message": "method not found"})
	}
}

// hiddenError is an error whose text, which the model reads, holds no local path (the home folder
// holds the user's name). The cause, with its paths, goes only to stderr.
type hiddenError struct {
	msg   string
	cause error
}

func (e *hiddenError) Error() string { return e.msg }
func (e *hiddenError) Unwrap() error { return e.cause }

// hidden returns an error with the text msg for the model that keeps cause for stderr.
func hidden(msg string, cause error) error { return &hiddenError{msg: msg, cause: cause} }

// errorDetail is the stderr text of an error: the text of a hidden error with its cause.
func errorDetail(err error) string {
	var h *hiddenError
	if errors.As(err, &h) && h.cause != nil {
		return h.msg + " (" + h.cause.Error() + ")"
	}
	return err.Error()
}

// callTool runs a tool and turns a panic into an error, so one bad call never stops the server.
func callTool(t Tool, args map[string]any) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, fmt.Errorf("internal error: %v", r)
		}
	}()
	return t.Run(args)
}
