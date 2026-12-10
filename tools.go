package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// WebAppURL is the EA FC Web App, the page the browser window shows.
const WebAppURL = "https://www.ea.com/ea-sports-fc/ultimate-team/web-app/"

const (
	targetW = 1440
	targetH = 900
)

// Tool error texts that hold no local path; the cause goes to stderr.
const (
	errFolder     = "The futmcp folder in the home folder could not be written."
	errNotStarted = "The futmcp browser did not start."
	errNoApp      = "The futmcp browser could not be found on disk."
)

// openHosts are the only hosts that open sends the window to: the EA Web App, the EA sign-in pages
// and futmcp. The match is exact and needs https with no port and no user info.
var openHosts = map[string]bool{"www.ea.com": true, "signin.ea.com": true, "accounts.ea.com": true, "futmcp.com": true}

// allowedOpenURL says whether open may load raw.
func allowedOpenURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return false
	}
	return openHosts[u.Host]
}

// webAppPath is the path of the Web App on www.ea.com, with an optional locale ("/en-gb") in front.
var webAppPath = regexp.MustCompile(`^(/[a-z]{2}(-[a-z]{2})?)?/ea-sports-fc/ultimate-team/web-app(/|$)`)

// isWebApp is true for a Web App page: https on the exact host www.ea.com, with the Web App path.
func isWebApp(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "www.ea.com" {
		return false
	}
	return webAppPath.MatchString(u.Path)
}

// isEaSignIn is true for an EA sign-in page (exact host): the login takes the Web App tab there,
// and it is still the Web App tab.
func isEaSignIn(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "signin.ea.com" || h == "accounts.ea.com"
}

// webAppPage picks the Web App tab. While the user logs in, the tab sits on an EA sign-in page and
// still counts (otherwise open would create a second window during the login). A real Web App page wins
// over a sign-in page; among equal pages the first one wins. Any other tab is never touched.
func webAppPage(list []Page) *Page {
	for i := range list {
		if isWebApp(list[i].URL) {
			return &list[i]
		}
	}
	for i := range list {
		if isEaSignIn(list[i].URL) {
			return &list[i]
		}
	}
	return nil
}

func requirePage(env Env) (int, *Page, error) {
	port := activePort(env)
	if port == 0 {
		return 0, nil, errors.New("The futmcp browser is not running: call open first")
	}
	list, err := listPages(env, port)
	if err != nil {
		return 0, nil, err
	}
	page := webAppPage(list)
	if page == nil {
		return 0, nil, errors.New("No Web App page is open: call open first")
	}
	return port, page, nil
}

// prefixTitle puts the prefix "futmcp (middle dot) " in the title of the Web App tab if it exists. The title is
// decoration: a failure must not break open.
func prefixTitle(env Env, port int) {
	list, err := listPages(env, port)
	if err != nil {
		return
	}
	if page := webAppPage(list); page != nil {
		_, _ = CDPCall(page.WebSocketDebuggerURL, "Runtime.evaluate", map[string]any{"expression": TitleScript}, 30*time.Second)
	}
}

type okAnswer struct {
	OK      bool `json:"ok"`
	Started bool `json:"started"`
}

type downloadingAnswer struct {
	Downloading bool `json:"downloading"`
	Percent     int  `json:"percent"`
}

type errorAnswer struct {
	Error string `json:"error"`
}

type resizeAnswer struct {
	OK        bool `json:"ok"`
	Maximized bool `json:"maximized"`
}

type jsAnswer struct {
	Result json.RawMessage `json:"result"`
}

const emptyObjectSchema = `{"type":"object","properties":{}}`

// Tools builds the four tools (open, resize, run_js, screenshot) over an injected environment.
// It exists so tests, and later the installer, can supply their own home folder and browser.
func Tools(env Env) map[string]Tool {
	tools := map[string]Tool{
		"open": {
			Description: `Open the EA FC Web App in a separate browser window (own profile, 1440x900). Use it for the step "open the Web App". When no browser is on this Mac it answers needsDownload: ask the user, then call it again with download true.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Defaults to the EA FC Web App."},"download":{"type":"boolean","description":"true only after the user agreed to download the futmcp browser."}}}`),
			Run: func(args map[string]any) (any, error) {
				target := WebAppURL
				if s, ok := args["url"].(string); ok && s != "" {
					target = s
				}
				if !allowedOpenURL(target) {
					return errorAnswer{Error: "futmcp-url-not-allowed"}, nil
				}
				download, _ := args["download"].(bool)
				return runOpen(env, target, download)
			},
		},
		"resize": {
			Description: `Set the Web App page area to 1440x900. Use it when a futmcp skill says "set the 1440x900 viewport" or the Web App shows "Resize Window".`,
			InputSchema: json.RawMessage(emptyObjectSchema),
			Run:         func(map[string]any) (any, error) { return runResize(env) },
		},
		"run_js": {
			Description: `Run JavaScript in the Web App page (the page's own scope) and return the result as JSON. Promises are awaited. This is the "run JavaScript" tool of the futmcp skills.`,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"},"timeoutMs":{"type":"number","description":"Defaults to 600000, at most 900000."}},"required":["code"]}`),
			Run: func(args map[string]any) (any, error) {
				code, _ := args["code"].(string)
				timeoutMs := 600000.0
				if n, ok := args["timeoutMs"].(float64); ok {
					timeoutMs = clampTimeout(n)
				}
				return runJS(env, code, timeoutMs)
			},
		},
		"screenshot": {
			Description: `Take a JPEG screenshot of the Web App page.`,
			InputSchema: json.RawMessage(emptyObjectSchema),
			Run:         func(map[string]any) (any, error) { return runScreenshot(env) },
		},
	}
	for name, t := range tools {
		t.Run = withoutHome(env, t.Run)
		tools[name] = t
	}
	return tools
}

// withoutHome is a last guard on what reaches the model: an error text that still holds the home
// folder (the user's name is in it) gets "~" in its place. The full text goes to stderr.
func withoutHome(env Env, run func(map[string]any) (any, error)) func(map[string]any) (any, error) {
	return func(args map[string]any) (any, error) {
		res, err := run(args)
		if err != nil && env.Home != "" && strings.Contains(err.Error(), env.Home) {
			err = hidden(strings.ReplaceAll(err.Error(), env.Home, "~"), err)
		}
		return res, err
	}
}

// runOpen opens target in a browser of our own profiles. The order: a browser that already runs on
// one of them; the futmcp browser if it is on disk (users of 0.4.0 keep their EA login there); the
// user's own Chrome or Edge on its own futmcp profile; else the futmcp browser download, which starts
// only when download is true (the user said yes).
func runOpen(env Env, target string, download bool) (any, error) {
	if port := activePort(env); port != 0 {
		return reuseBrowser(env, port, target)
	}
	exe, profile, removeOld := "", "", ""
	app, err := env.AppPath()
	switch {
	case err == nil:
		exe, profile, removeOld = filepath.Join(app, executableRel), env.profileDir(), app
	case errors.Is(err, ErrNotInstalled):
		sys, name := env.systemBrowser()
		if sys == "" {
			return installAnswer(env, download)
		}
		exe, profile = sys, filepath.Join(env.futmcpDir(), name)
	default:
		return nil, hidden(errNoApp, err)
	}
	// Two calls may arrive together with no browser running: only the holder of the start lock starts
	// one, and a call that waited for the lock finds the browser the other call started.
	unlock, err := lockStart(env)
	if err != nil {
		return nil, err
	}
	if port := activePort(env); port != 0 {
		unlock()
		return reuseBrowser(env, port, target)
	}
	// A window opened from the Dock on our profile holds it without a debug port: a second start would only open one more window in it.
	if env.locked(profile) {
		unlock()
		return errorAnswer{Error: "futmcp-window-not-controlled"}, nil
	}
	if err := os.MkdirAll(env.futmcpDir(), 0o700); err != nil {
		unlock()
		return nil, hidden(errFolder, err)
	}
	if err := prepareProfile(profile); err != nil {
		unlock()
		return nil, hidden(errFolder, err)
	}
	// --app= gives a separate window without tabs and without an address bar.
	port, err := startBrowser(env, exe, profile, []string{"--window-size=1440,900", "--app=" + target})
	unlock()
	if err != nil {
		return nil, err
	}
	if removeOld != "" {
		removeOldRevisions(env, removeOld)
	}
	prefixTitle(env, port)
	return okAnswer{OK: true, Started: true}, nil
}

// reuseBrowser brings the Web App tab of a running browser to target, or opens a new Web App window.
func reuseBrowser(env Env, port int, target string) (any, error) {
	list, err := listPages(env, port)
	if err != nil {
		return nil, err
	}
	if page := webAppPage(list); page != nil {
		// The user may be on the sign-in page: never take the tab away from it.
		if !isEaSignIn(page.URL) && !strings.HasPrefix(page.URL, target) {
			if _, err := CDPCall(page.WebSocketDebuggerURL, "Page.navigate", map[string]any{"url": target}, 30*time.Second); err != nil {
				return nil, err
			}
		}
	} else {
		ws, err := browserWS(env, port)
		if err != nil {
			return nil, err
		}
		if _, err := CDPCall(ws, "Target.createTarget", map[string]any{"url": target}, 30*time.Second); err != nil {
			return nil, err
		}
	}
	prefixTitle(env, port)
	return okAnswer{OK: true, Started: false}, nil
}

// clampTimeout keeps a run_js timeout between 1 ms and 15 minutes.
func clampTimeout(ms float64) float64 {
	if !(ms >= 1) {
		return 1
	}
	return min(ms, 900000)
}

func runResize(env Env) (any, error) {
	port, page, err := requirePage(env)
	if err != nil {
		return nil, err
	}
	browser, err := browserWS(env, port)
	if err != nil {
		return nil, err
	}
	raw, err := CDPCall(page.WebSocketDebuggerURL, "Runtime.evaluate", map[string]any{
		"expression":    "JSON.stringify({ iw: innerWidth, ih: innerHeight, avail: screen.availHeight })",
		"returnByValue": true,
	}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var ev struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	var mm struct {
		IW    float64 `json:"iw"`
		IH    float64 `json:"ih"`
		Avail float64 `json:"avail"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(ev.Result.Value), &mm); err != nil {
		return nil, err
	}
	raw, err = CDPCall(browser, "Browser.getWindowForTarget", map[string]any{"targetId": page.ID}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var win struct {
		WindowID int `json:"windowId"`
		Bounds   struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"bounds"`
	}
	if err := json.Unmarshal(raw, &win); err != nil {
		return nil, err
	}
	set := func(bounds map[string]any) error {
		_, err := CDPCall(browser, "Browser.setWindowBounds", map[string]any{"windowId": win.WindowID, "bounds": bounds}, 30*time.Second)
		return err
	}
	if err := set(map[string]any{"windowState": "normal"}); err != nil {
		return nil, err
	}
	width := win.Bounds.Width + (targetW - mm.IW)
	height := win.Bounds.Height + (targetH - mm.IH)
	if height > mm.Avail {
		if err := set(map[string]any{"windowState": "maximized"}); err != nil {
			return nil, err
		}
		return resizeAnswer{OK: true, Maximized: true}, nil
	}
	if err := set(map[string]any{"width": int(width), "height": int(height)}); err != nil {
		return nil, err
	}
	return resizeAnswer{OK: true, Maximized: false}, nil
}

func runJS(env Env, code string, timeoutMs float64) (any, error) {
	_, page, err := requirePage(env)
	if err != nil {
		return nil, err
	}
	raw, err := CDPCall(page.WebSocketDebuggerURL, "Runtime.evaluate", map[string]any{
		"expression": code, "awaitPromise": true, "returnByValue": true, "userGesture": true, "timeout": timeoutMs,
	}, time.Duration(timeoutMs*float64(time.Millisecond)))
	if err != nil {
		return nil, err
	}
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	// A new document (a fresh start by open, a reload, the return from the EA sign-in) lost the futmcp
	// title and icon: put them back. Decoration only, so a failure is ignored.
	_, _ = CDPCall(page.WebSocketDebuggerURL, "Runtime.evaluate", map[string]any{"expression": TitleScript}, 5*time.Second)
	if d := r.ExceptionDetails; d != nil {
		if d.Exception != nil && d.Exception.Description != "" {
			return errorAnswer{Error: d.Exception.Description}, nil
		}
		return errorAnswer{Error: d.Text}, nil
	}
	if r.Result.Value == nil {
		return jsAnswer{Result: json.RawMessage("null")}, nil
	}
	return jsAnswer{Result: r.Result.Value}, nil
}

func runScreenshot(env Env) (any, error) {
	_, page, err := requirePage(env)
	if err != nil {
		return nil, err
	}
	// A full-resolution PNG is several MB on a Retina screen, so the shot is a JPEG.
	raw, err := CDPCall(page.WebSocketDebuggerURL, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 80}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	var r struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return Image{Data: r.Data, MimeType: "image/jpeg"}, nil
}
