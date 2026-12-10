package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// seenCall is one CDP method call the fake received.
type seenCall struct {
	Path   string
	Method string
	Params map[string]any
}

// never is a handler value: the fake reads the call and does not answer.
type never struct{}

// fakeTarget is a tab in the fake's /json/list.
type fakeTarget struct{ ID, Type, URL string }

// fakeCDP is a fake DevTools endpoint: /json/version, /json/list and WebSocket calls.
type fakeCDP struct {
	srv  *httptest.Server
	Port string

	mu       sync.Mutex
	seen     []seenCall
	handlers map[string]any // method -> result map, func(params) any, or never{}
	targets  []fakeTarget
	browsers []*websocket.Conn // open connections to /devtools/browser/, for emit
	discover bool              // the answer to Target.setDiscoverTargets went out
}

func newFakeCDP(t *testing.T) *fakeCDP {
	f := &fakeCDP{handlers: map[string]any{}}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	u, _ := url.Parse(f.srv.URL)
	f.Port = u.Port()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"Browser": "Fake/1", "webSocketDebuggerUrl": "ws://localhost:" + f.Port + "/devtools/browser/b1"})
	})
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []map[string]any{}
		for _, tg := range f.targets {
			out = append(out, map[string]any{"id": tg.ID, "type": tg.Type, "url": tg.URL, "webSocketDebuggerUrl": "ws://localhost:" + f.Port + "/devtools/page/" + tg.ID})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/devtools/", f.serveWS)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCDP) serveWS(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	if strings.HasPrefix(r.URL.Path, "/devtools/browser/") {
		f.mu.Lock()
		f.browsers = append(f.browsers, c)
		f.mu.Unlock()
	}
	for {
		_, data, err := c.Read(context.Background())
		if err != nil {
			return
		}
		var msg struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(data, &msg)
		f.mu.Lock()
		f.seen = append(f.seen, seenCall{r.URL.Path, msg.Method, msg.Params})
		h := f.handlers[msg.Method]
		f.mu.Unlock()
		// Like Chromium: the existing targets come as targetCreated before the answer.
		if msg.Method == "Target.setDiscoverTargets" {
			for _, tg := range f.currentTargets() {
				f.write(c, "Target.targetCreated", map[string]any{"targetInfo": map[string]any{"targetId": tg.ID, "type": tg.Type, "url": tg.URL}})
			}
		}
		if fn, ok := h.(func(map[string]any) any); ok {
			h = fn(msg.Params)
		}
		if _, ok := h.(never); ok {
			continue
		}
		if h == nil {
			h = map[string]any{}
		}
		out, _ := json.Marshal(map[string]any{"id": msg.ID, "result": h})
		if c.Write(context.Background(), websocket.MessageText, out) != nil {
			return
		}
		if msg.Method == "Target.setDiscoverTargets" {
			f.mu.Lock()
			f.discover = true
			f.mu.Unlock()
		}
	}
}

func (f *fakeCDP) write(c *websocket.Conn, method string, params any) {
	out, _ := json.Marshal(map[string]any{"method": method, "params": params})
	_ = c.Write(context.Background(), websocket.MessageText, out)
}

func (f *fakeCDP) currentTargets() []fakeTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTarget(nil), f.targets...)
}

// emit sends a CDP event to every open browser connection.
func (f *fakeCDP) emit(method string, params any) {
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.browsers...)
	f.mu.Unlock()
	for _, c := range conns {
		f.write(c, method, params)
	}
}

// watching says whether a client turned on target discovery and got the answer.
func (f *fakeCDP) watching() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.discover
}

func (f *fakeCDP) handle(method string, h any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

func (f *fakeCDP) setTargets(t ...fakeTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets = t
}

func (f *fakeCDP) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = nil
}

func (f *fakeCDP) calls() []seenCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenCall(nil), f.seen...)
}

// find returns the first call of a method, or nil.
func (f *fakeCDP) find(method string) *seenCall {
	for _, c := range f.calls() {
		if c.Method == method {
			c := c
			return &c
		}
	}
	return nil
}

func (f *fakeCDP) index(method string) int {
	for i, c := range f.calls() {
		if c.Method == method {
			return i
		}
	}
	return -1
}
