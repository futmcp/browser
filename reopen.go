package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// reopenPoll is how often the watcher looks for a running futmcp browser while it watches none.
const reopenPoll = 3 * time.Second

// isNewTab is true for the empty page Chromium opens in a new window (chrome://newtab/).
func isNewTab(raw string) bool { return strings.HasPrefix(raw, "chrome://newtab") }

// watchReopen keeps the Dock icon of the futmcp browser from opening an empty window. The Web App
// window is an --app window, and Chromium does not count it as a browser window: a click on the Dock
// icon (the macOS reopen event) opens a new window with an empty tab. While this server runs, the
// watcher closes such a window and brings the Web App window to the front; with no Web App window it
// loads the Web App in the new window. It watches only the futmcp browser (Home/.futmcp/profile):
// a Dock click on the user's own Chrome or Edge stays theirs. It returns when ctx ends.
func watchReopen(ctx context.Context, env Env, poll time.Duration) {
	for {
		if port := profilePort(env, env.profileDir()); port != 0 {
			if ws, err := browserWS(env, port); err == nil {
				watchBrowser(ctx, env, port, ws)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// watchBrowser follows the targets of one running browser until the connection or ctx ends. The
// pages that exist when the watch starts are never touched: only a page created later counts.
func watchBrowser(ctx context.Context, env Env, port int, ws string) {
	conn, _, err := websocket.Dial(ctx, ws, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxCDPMessage)
	req, _ := json.Marshal(map[string]any{"id": 1, "method": "Target.setDiscoverTargets", "params": map[string]any{"discover": true}})
	if conn.Write(ctx, websocket.MessageText, req) != nil {
		return
	}
	// Chromium sends targetCreated for every existing target before its answer to the call.
	ready := false
	seen := map[string]bool{}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				TargetInfo struct {
					TargetID string `json:"targetId"`
					Type     string `json:"type"`
					URL      string `json:"url"`
				} `json:"targetInfo"`
			} `json:"params"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.ID == 1 {
			ready = true
			continue
		}
		if m.Method != "Target.targetCreated" && m.Method != "Target.targetInfoChanged" {
			continue
		}
		t := m.Params.TargetInfo
		if t.Type != "page" || seen[t.TargetID] {
			continue
		}
		if !ready {
			seen[t.TargetID] = true
			continue
		}
		if isNewTab(t.URL) {
			seen[t.TargetID] = true
			answerReopen(env, port, t.TargetID)
		}
	}
}

// answerReopen handles one new empty page. A new tab in a window that was already open is the user's
// own and stays. Errors end the attempt quietly: the window is then just one more window.
func answerReopen(env Env, port int, newID string) {
	browser, err := browserWS(env, port)
	if err != nil {
		return
	}
	list, err := listPages(env, port)
	if err != nil {
		return
	}
	window := func(id string) (int, string, bool) {
		raw, err := CDPCall(browser, "Browser.getWindowForTarget", map[string]any{"targetId": id}, 10*time.Second)
		if err != nil {
			return 0, "", false
		}
		var w struct {
			WindowID int `json:"windowId"`
			Bounds   struct {
				WindowState string `json:"windowState"`
			} `json:"bounds"`
		}
		if json.Unmarshal(raw, &w) != nil {
			return 0, "", false
		}
		return w.WindowID, w.Bounds.WindowState, true
	}
	newWin, _, ok := window(newID)
	if !ok {
		return
	}
	var newPage *Page
	for i := range list {
		if list[i].ID == newID {
			newPage = &list[i]
			continue
		}
		if w, _, ok := window(list[i].ID); ok && w == newWin {
			return
		}
	}
	web := webAppPage(list)
	if web == nil {
		if newPage != nil {
			_, _ = CDPCall(newPage.WebSocketDebuggerURL, "Page.navigate", map[string]any{"url": WebAppURL}, 30*time.Second)
		}
		return
	}
	if webWin, state, ok := window(web.ID); ok && state == "minimized" {
		_, _ = CDPCall(browser, "Browser.setWindowBounds", map[string]any{"windowId": webWin, "bounds": map[string]any{"windowState": "normal"}}, 10*time.Second)
	}
	_, _ = CDPCall(browser, "Target.activateTarget", map[string]any{"targetId": web.ID}, 10*time.Second)
	_, _ = CDPCall(browser, "Target.closeTarget", map[string]any{"targetId": newID}, 10*time.Second)
}
