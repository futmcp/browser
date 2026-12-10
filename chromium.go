package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

// ProfileLocked reports whether a live process holds the profile folder: its SingletonLock is a
// symlink to "<host>-<pid>" and that pid is alive. Such a browser (opened from the Dock) has no debug
// port, and a second start would only open one more window in it. A dead pid left by a crash does not count.
func ProfileLocked(dir string, alive func(pid int) bool) bool {
	target, err := os.Readlink(filepath.Join(dir, "SingletonLock"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(target[strings.LastIndex(target, "-")+1:])
	return err == nil && pid > 0 && alive(pid)
}

// pidAlive says whether a process exists; EPERM means it exists and belongs to someone else.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// startDetached is the real Env.Start: it runs args[0] with the other args in its own session, with no
// stdio, and does not wait for it to finish. A goroutine waits for it in the background, so a child
// that exits while this server still runs (a crash, Force Quit) is reaped at once. Without that, the
// dead browser stays a zombie whose pid still answers kill(pid, 0), its SingletonLock looks held, and
// open answers futmcp-window-not-controlled until the host restarts the server. When the server exits
// first, launchd adopts and reaps the child.
func startDetached(args []string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// systemBrowsers are the browsers of the user that the server may start when the futmcp browser is
// not on disk, in order of preference. Each gets its own profile folder in ~/.futmcp, because a
// profile must not move between browsers of different versions.
var systemBrowsers = []struct{ app, exe, profile string }{
	{"Google Chrome.app", "Google Chrome", "chrome-profile"},
	{"Microsoft Edge.app", "Microsoft Edge", "edge-profile"},
}

// findSystemBrowser returns the executable of the first installed browser of systemBrowsers and its
// profile folder name, or two empty strings. It looks in ~/Applications, then in <root>/Applications.
// Only a regular file with an execute bit counts.
func findSystemBrowser(home, root string) (string, string) {
	for _, b := range systemBrowsers {
		for _, apps := range []string{filepath.Join(home, "Applications"), filepath.Join(root, "Applications")} {
			exe := filepath.Join(apps, b.app, "Contents", "MacOS", b.exe)
			if st, err := os.Stat(exe); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
				return exe, b.profile
			}
		}
	}
	return "", ""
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

// prepareProfile writes the profile name "futmcp" and its own theme color before the first start,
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
	if err := os.WriteFile(localState, []byte(`{"profile":{"info_cache":{"Default":{"name":"futmcp","is_using_default_name":false}}}}`), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "Default", "Preferences"), []byte(`{"browser":{"theme":{"user_color":-16744320,"color_variant":1}}}`), 0o600)
}

// TitleScript is a page expression that puts the prefix "futmcp (middle dot) " in the window title and keeps it
// with a MutationObserver on <title>.
const TitleScript = `(() => {
  const P = 'futmcp \u00b7 ';
  const fix = () => { if (!document.title.startsWith(P)) document.title = P + document.title; };
  fix();
  const t = document.querySelector('title') ?? document.head.appendChild(document.createElement('title'));
  new MutationObserver(fix).observe(t, { childList: true, characterData: true, subtree: true });
})()`
