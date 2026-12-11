package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// executableRel is the browser binary inside futmcp.app.
const executableRel = "Contents/MacOS/Chromium"

// Page is one browser tab as /json/list reports it.
type Page struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// systemBrowsers are the browsers of the user that the server may start when the futmcp browser is
// not on disk, in order of preference. Each gets its own profile folder in ~/.futmcp, because a
// profile must not move between browsers of different versions.
// On macOS app and exe name the bundle and its binary; on Windows win is the path of the executable
// under a program folder (Program Files, Program Files (x86) or the user's Local AppData).
var systemBrowsers = []struct{ app, exe, win, profile string }{
	{"Google Chrome.app", "Google Chrome", `Google\Chrome\Application\chrome.exe`, "chrome-profile"},
	{"Microsoft Edge.app", "Microsoft Edge", `Microsoft\Edge\Application\msedge.exe`, "edge-profile"},
}

// activePort returns the debug port of a browser that runs on one of our profiles, or 0. A stale
// DevToolsActivePort file left by a dead browser also gives 0.
func activePort(env Env) int {
	for _, dir := range env.profileDirs() {
		if port := profilePort(env, dir); port != 0 {
			return port
		}
	}
	return 0
}

// profilePort returns the debug port of the browser that runs on the profile dir, or 0.
func profilePort(env Env, dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0]))
	if err != nil || port <= 0 {
		return 0
	}
	resp, err := env.httpClient().Get(fmt.Sprintf("http://localhost:%d/json/version", port))
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	return port
}

// firstStartWait bounds the wait for the debug port of a browser that was just started. The first
// start of a freshly signed app on an Intel Mac can take more than 10 seconds (Gatekeeper checks it).
const firstStartWait = 30 * time.Second

// startBrowser starts a browser on the profile dir as a separate process and waits up to
// firstStartWait for its debug port. Its errors hold no local path: they reach the model.
func startBrowser(env Env, exe, dir string, extra []string) (int, error) {
	// The profile holds the EA session, so the folders stay private.
	for _, d := range []string{env.futmcpDir(), dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return 0, hidden(errFolder, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return 0, hidden(errFolder, err)
		}
	}
	args := append([]string{
		exe,
		"--user-data-dir=" + dir,
		"--remote-debugging-port=0",
		"--use-mock-keychain",
		"--no-first-run",
		"--no-default-browser-check",
	}, extra...)
	if err := env.Start(args); err != nil {
		return 0, hidden(errNotStarted, err)
	}
	deadline := env.now().Add(firstStartWait)
	for {
		if port := profilePort(env, dir); port != 0 {
			return port, nil
		}
		if env.now().After(deadline) {
			return 0, errors.New(errNotStarted)
		}
		env.sleep(200 * time.Millisecond)
	}
}

// listPages returns the tabs (type=page) of the running browser with their WebSocket addresses.
func listPages(env Env, port int) ([]Page, error) {
	resp, err := env.httpClient().Get(fmt.Sprintf("http://localhost:%d/json/list", port))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var all []Page
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, err
	}
	pages := all[:0]
	for _, p := range all {
		if p.Type == "page" {
			pages = append(pages, p)
		}
	}
	return pages, nil
}

// browserWS returns the WebSocket address of the browser itself, for Target.* and Browser.* calls.
func browserWS(env Env, port int) (string, error) {
	resp, err := env.httpClient().Get(fmt.Sprintf("http://localhost:%d/json/version", port))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", err
	}
	return v.WS, nil
}

// prepareProfile writes the profile name "FUTMCP" and its own theme color before the first start,
// so the window looks like a separate app from the start. If Local State exists it changes nothing,
// so it never overwrites the user's own edits.
func prepareProfile(dir string) error {
	localState := filepath.Join(dir, "Local State")
	if _, err := os.Stat(localState); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "Default"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(localState, []byte(`{"profile":{"info_cache":{"Default":{"name":"FUTMCP","is_using_default_name":false}}}}`), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "Default", "Preferences"), []byte(`{"browser":{"theme":{"user_color":-16744320,"color_variant":1}}}`), 0o600)
}

// TitleScript is a page expression that puts the prefix "futmcp (middle dot) " in the window title and keeps it
// with a MutationObserver on <title>. It also gives the page the futmcp icon: the Web App has no favicon (no
// <link rel=icon>, /favicon.ico is 404), so a Chrome --app window on Windows shows a grey globe in its title bar
// and in the taskbar. It can run many times in one document (open and every run_js): one observer, one icon.
var TitleScript = `(() => {
  const P = 'FUTMCP \u00b7 ';
  const fix = () => { const t = P + document.title.replace(/^(futmcp \u00b7 )+/i, ''); if (document.title !== t) document.title = t; };
  fix();
  if (!window.__futmcpTitle) {
    window.__futmcpTitle = true;
    const t = document.querySelector('title') ?? document.head.appendChild(document.createElement('title'));
    new MutationObserver(fix).observe(t, { childList: true, characterData: true, subtree: true });
  }
  if (!document.querySelector('link[data-futmcp-icon]')) {
    const l = document.createElement('link');
    l.rel = 'icon';
    l.type = 'image/png';
    l.dataset.futmcpIcon = '1';
    l.href = '` + iconDataURL() + `';
    document.head.appendChild(l);
  }
})()`

// iconDataURL is the 64 px PNG of the futmcp icon (entry ic12 of assets/app.icns) as a data URL. If the entry
// is missing, the answer is empty and the page keeps its own icon.
func iconDataURL() string {
	b := appIcon
	for i := 8; i+8 <= len(b); {
		n := int(binary.BigEndian.Uint32(b[i+4 : i+8]))
		if n < 8 || i+n > len(b) {
			break
		}
		if string(b[i:i+4]) == "ic12" {
			return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b[i+8:i+n])
		}
		i += n
	}
	return ""
}
