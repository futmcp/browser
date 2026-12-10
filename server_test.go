package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var eaWebAppTab = fakeTarget{"P1", "page", "https://www.ea.com/ea-sports-fc/ultimate-team/web-app/#/home"}

const signIn = "https://signin.ea.com/p/juno/login?execution=e1s1"

func init() { os.Setenv("FUTMCP_QUIET", "1") }

// harness is one test's world: a fake CDP, a temp home, and a record of started browsers.
type harness struct {
	t       *testing.T
	fake    *fakeCDP
	home    string
	started [][]string
	env     Env
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, fake: newFakeCDP(t), home: t.TempDir()}
	h.fake.setTargets(eaWebAppTab)
	h.env = Env{
		Home:          h.home,
		AppPath:       func() (string, error) { return "/fake/futmcp.app", nil },
		ProfileLocked: func(string) bool { return false },
		SystemBrowser: func() (string, string) { return "", "" },
		Start:         func(args []string) error { h.started = append(h.started, args); h.browserRunning(); return nil },
		Sleep:         func(time.Duration) {},
	}
	return h
}

func (h *harness) profile() string { return filepath.Join(h.home, ".futmcp", "profile") }

// browserRunning writes DevToolsActivePort as a running browser would.
func (h *harness) browserRunning() {
	if err := os.MkdirAll(h.profile(), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.profile(), "DevToolsActivePort"), []byte(h.fake.Port+"\n/devtools/browser/b1\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// rpcClient serves tools over in-memory pipes and returns a request function.
func rpcClient(t *testing.T, tools map[string]Tool) func(method string, params any) map[string]any {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = Serve(tools, inR, outW); outW.Close() }()
	t.Cleanup(func() { inW.Close() })
	sc := bufio.NewScanner(outR)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	id := 0
	return func(method string, params any) map[string]any {
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		inW.Write(append(b, '\n'))
		if !sc.Scan() {
			t.Fatal("no answer")
		}
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
}

// call runs a tool through the RPC layer and returns the result object.
func (h *harness) call(name string, args map[string]any) map[string]any {
	rpc := rpcClient(h.t, Tools(h.env))
	return rpc("tools/call", map[string]any{"name": name, "arguments": args})["result"].(map[string]any)
}

func text(r map[string]any) string {
	return r["content"].([]any)[0].(map[string]any)["text"].(string)
}

func isError(r map[string]any) bool { b, _ := r["isError"].(bool); return b }

func eq[T comparable](t *testing.T, got, want T, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func ok(t *testing.T, cond bool, what string) {
	t.Helper()
	if !cond {
		t.Fatal(what)
	}
}

func hasArg(args []string, a string) bool {
	for _, x := range args {
		if x == a {
			return true
		}
	}
	return false
}

func TestRPCAnswersInitializeAndListsTheFourTools(t *testing.T) {
	h := newHarness(t)
	rpc := rpcClient(t, Tools(h.env))
	init := rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})["result"].(map[string]any)
	eq(t, init["serverInfo"].(map[string]any)["name"].(string), "futmcp-browser", "server name")
	eq(t, init["protocolVersion"].(string), "2025-06-18", "echoed version")
	ok(t, init["capabilities"].(map[string]any)["tools"] != nil, "tools capability")
	list := rpc("tools/list", nil)["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, x := range list {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	eq(t, strings.Join(names, ","), "open,resize,run_js,screenshot", "tool names")
	for _, x := range list {
		tool := x.(map[string]any)
		ok(t, !strings.Contains(strings.ToLower(tool["description"].(string)), "chrome"), "description says Chrome")
		ok(t, tool["inputSchema"].(map[string]any)["type"] == "object", "schema type")
	}
	eq(t, len(rpc("ping", nil)["result"].(map[string]any)), 0, "ping result")
	eq(t, rpc("nope", nil)["error"].(map[string]any)["code"].(float64), -32601.0, "method not found")
	eq(t, rpc("initialize", map[string]any{})["result"].(map[string]any)["protocolVersion"].(string), "2025-06-18", "default version")
}

func TestUnknownToolIsAnError(t *testing.T) {
	h := newHarness(t)
	r := h.call("nope", nil)
	ok(t, isError(r), "isError")
	eq(t, text(r), "unknown tool nope", "text")
}

func TestRunJSReturnsTheValueOfAnAwaitedPromise(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": 42}})
	r := h.call("run_js", map[string]any{"code": "Promise.resolve(42)"})
	eq(t, text(r), `{"result":42}`, "answer")
	sent := h.fake.find("Runtime.evaluate")
	eq(t, sent.Params["awaitPromise"], any(true), "awaitPromise")
	eq(t, sent.Params["returnByValue"], any(true), "returnByValue")
	eq(t, sent.Params["expression"], any("Promise.resolve(42)"), "expression")
	ok(t, strings.HasPrefix(sent.Path, "/devtools/page/P1"), "page path")
}

func TestRunJSReturnsErrorOnException(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", map[string]any{"exceptionDetails": map[string]any{"text": "Uncaught", "exception": map[string]any{"description": "Error: boom"}}})
	eq(t, text(h.call("run_js", map[string]any{"code": "throw 1"})), `{"error":"Error: boom"}`, "exception")
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": "ok"}})
	eq(t, text(h.call("run_js", map[string]any{"code": `"ok"`})), `{"result":"ok"}`, "ok after")
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{}})
	eq(t, text(h.call("run_js", map[string]any{"code": "undefined"})), `{"result":null}`, "undefined is null")
}

func TestRunJSTimesOut(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", never{})
	r := h.call("run_js", map[string]any{"code": "new Promise(() => {})", "timeoutMs": 200})
	ok(t, isError(r), "isError")
	eq(t, text(r), "cdp timeout Runtime.evaluate", "text")
}

func TestRunJSWithoutARunningBrowserAsksToCallOpen(t *testing.T) {
	h := newHarness(t)
	r := h.call("run_js", map[string]any{"code": "1"})
	ok(t, isError(r), "isError")
	ok(t, strings.Contains(text(r), "call open first"), text(r))
}

func TestOpenReusesARunningBrowser(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	url := WebAppURL + "#/sbc"
	eq(t, text(h.call("open", map[string]any{"url": url})), `{"ok":true,"started":false}`, "answer")
	eq(t, len(h.started), 0, "started")
	nav := h.fake.find("Page.navigate")
	ok(t, strings.HasPrefix(nav.Path, "/devtools/page/P1"), "nav path")
	eq(t, nav.Params["url"], any(url), "nav url")
}

func TestOpenOpensANewWindowWhenNoWebAppPageExists(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"N1", "page", "about:blank"})
	h.call("open", nil)
	create := h.fake.find("Target.createTarget")
	ok(t, strings.HasPrefix(create.Path, "/devtools/browser/"), "browser path")
	eq(t, create.Params["url"], any(WebAppURL), "url")
	eq(t, len(h.started), 0, "started")
}

func TestOpenStartsTheBrowserWithARandomDebuggingPortAndTheFutmcpProfile(t *testing.T) {
	h := newHarness(t)
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	args := h.started[0]
	eq(t, args[0], "/fake/futmcp.app/Contents/MacOS/Chromium", "executable")
	for _, want := range []string{
		"--user-data-dir=" + h.profile(),
		"--remote-debugging-port=0",
		"--use-mock-keychain",
		"--no-first-run",
		"--no-default-browser-check",
		"--window-size=1440,900",
		"--app=" + WebAppURL,
	} {
		ok(t, hasArg(args, want), "missing flag "+want)
	}
	for _, a := range args {
		ok(t, !strings.HasPrefix(a, "--app-id=") && !strings.Contains(a, "futmcp.com"), "foreign flag "+a)
	}
	_, err := os.Stat(filepath.Join(h.profile(), "Local State"))
	ok(t, err == nil, "profile prepared")
	_, err = os.Stat(filepath.Join(h.home, ".futmcp", "state.json"))
	ok(t, err != nil, "no state file")
	eq(t, h.fake.find("Runtime.evaluate").Params["expression"], any(TitleScript), "title script")
}

func TestOpenWithNoBrowserAsksBeforeTheDownload(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	eq(t, text(h.call("open", nil)), `{"needsDownload":true,"sizeMb":180}`, "answer")
	eq(t, len(h.started), 0, "nothing started without consent")
	_, err := os.Stat(h.profile())
	ok(t, err != nil, "nothing written")
}

func TestOpenWithDownloadTrueStartsTheInstallChild(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"downloading":true,"percent":0}`, "answer")
	eq(t, len(h.started), 1, "install child started")
	eq(t, h.started[0][len(h.started[0])-1], "--install", "only the install child, no browser")
	_, err := os.Stat(h.profile())
	ok(t, err != nil, "nothing written")
}

// systemHarness is a harness with no futmcp browser on disk and the user's own Chrome installed.
func systemHarness(t *testing.T) *harness {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	h.env.SystemBrowser = func() (string, string) { return "/Apps/Chrome.app/Contents/MacOS/Google Chrome", "chrome-profile" }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); h.systemRunning(); return nil }
	return h
}

func (h *harness) systemProfile() string { return filepath.Join(h.home, ".futmcp", "chrome-profile") }

// systemRunning writes DevToolsActivePort into the profile of the user's own browser.
func (h *harness) systemRunning() {
	if err := os.MkdirAll(h.systemProfile(), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.systemProfile(), "DevToolsActivePort"), []byte(h.fake.Port+"\n/devtools/browser/b1\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func TestOpenUsesTheUsersOwnBrowserWithItsOwnProfileBeforeAnyDownload(t *testing.T) {
	h := systemHarness(t)
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, len(h.started), 1, "started")
	args := h.started[0]
	eq(t, args[0], "/Apps/Chrome.app/Contents/MacOS/Google Chrome", "executable")
	for _, want := range []string{"--user-data-dir=" + h.systemProfile(), "--remote-debugging-port=0", "--app=" + WebAppURL, "--window-size=1440,900"} {
		ok(t, hasArg(args, want), "missing flag "+want)
	}
	_, err := os.Stat(filepath.Join(h.systemProfile(), "Local State"))
	ok(t, err == nil, "profile prepared")
	_, err = os.Stat(h.profile())
	ok(t, err != nil, "the futmcp browser profile was touched")
	ok(t, !exists(filepath.Join(h.home, ".futmcp", "browser", ".lock")), "an install started")
}

func TestRunJSAndOpenFindTheUsersOwnBrowserThatRuns(t *testing.T) {
	h := systemHarness(t)
	h.systemRunning()
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":false}`, "open answer")
	eq(t, len(h.started), 0, "started again")
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": 7}})
	eq(t, text(h.call("run_js", map[string]any{"code": "7"})), `{"result":7}`, "run_js answer")
}

func TestAnInstalledFutmcpBrowserWinsOverTheUsersOwnBrowser(t *testing.T) {
	h := systemHarness(t)
	h.env.AppPath = func() (string, error) { return "/fake/futmcp.app", nil }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); h.browserRunning(); return nil }
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, h.started[0][0], "/fake/futmcp.app/Contents/MacOS/Chromium", "executable")
}

func TestOpenRefusesWhenALiveWindowOfTheUsersBrowserProfileHasNoDebugPort(t *testing.T) {
	h := systemHarness(t)
	h.env.ProfileLocked = func(dir string) bool { return dir == h.systemProfile() }
	eq(t, text(h.call("open", nil)), `{"error":"futmcp-window-not-controlled"}`, "answer")
	eq(t, len(h.started), 0, "started")
}

func TestFindSystemBrowserPicksChromeThenEdgeInBothApplicationsFolders(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	mk := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe, prof := findSystemBrowser(home, root)
	eq(t, exe+prof, "", "nothing installed")
	edge := filepath.Join(root, "Applications", "Microsoft Edge.app", "Contents", "MacOS", "Microsoft Edge")
	mk(edge)
	exe, prof = findSystemBrowser(home, root)
	eq(t, exe, edge, "edge exe")
	eq(t, prof, "edge-profile", "edge profile")
	chrome := filepath.Join(home, "Applications", "Google Chrome.app", "Contents", "MacOS", "Google Chrome")
	mk(chrome)
	exe, prof = findSystemBrowser(home, root)
	eq(t, exe, chrome, "chrome in ~/Applications wins")
	eq(t, prof, "chrome-profile", "chrome profile")
	if err := os.Chmod(chrome, 0o644); err != nil {
		t.Fatal(err)
	}
	exe, _ = findSystemBrowser(home, root)
	eq(t, exe, edge, "a file that is not executable does not count")
}

func TestOpenReusesARunningBrowserEvenWhenNotInstalled(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":false}`, "answer")
}

func TestOpenReusesTheBrowserOnRepeatedStarts(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 3; i++ {
		h.call("open", nil) // each call is a fresh server over the same disk, as a host restarts it
	}
	eq(t, len(h.started), 1, "browsers started")
}

func TestResizeMakesThePageArea1440x900(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": `{"iw":1440,"ih":813,"avail":1200}`}})
	h.fake.handle("Browser.getWindowForTarget", map[string]any{"windowId": 7, "bounds": map[string]any{"width": 1440, "height": 900}})
	h.call("resize", nil)
	var sets []seenCall
	for _, c := range h.fake.calls() {
		if c.Method == "Browser.setWindowBounds" {
			sets = append(sets, c)
		}
	}
	eq(t, len(sets), 2, "set calls")
	got, _ := json.Marshal([]any{sets[0].Params, sets[1].Params})
	eq(t, string(got), `[{"bounds":{"windowState":"normal"},"windowId":7},{"bounds":{"height":987,"width":1440},"windowId":7}]`, "bounds")
	for _, s := range sets {
		ok(t, strings.HasPrefix(s.Path, "/devtools/browser/"), "browser path")
	}
	eq(t, h.fake.find("Browser.getWindowForTarget").Params["targetId"], any("P1"), "target")
}

func TestResizeMaximizesWhenTheScreenIsSmallerThanTheTarget(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": `{"iw":1440,"ih":813,"avail":800}`}})
	h.fake.handle("Browser.getWindowForTarget", map[string]any{"windowId": 7, "bounds": map[string]any{"width": 1440, "height": 900}})
	eq(t, text(h.call("resize", nil)), `{"ok":true,"maximized":true}`, "answer")
	calls := h.fake.calls()
	last := calls[len(calls)-1]
	eq(t, last.Method, "Browser.setWindowBounds", "last method")
	eq(t, last.Params["bounds"].(map[string]any)["windowState"], any("maximized"), "state")
}

func TestScreenshotReturnsAnImageItem(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Page.captureScreenshot", map[string]any{"data": "AAA"})
	r := h.call("screenshot", nil)
	item := r["content"].([]any)[0].(map[string]any)
	got, _ := json.Marshal(item)
	eq(t, string(got), `{"data":"AAA","mimeType":"image/jpeg","type":"image"}`, "item")
	sent := h.fake.find("Page.captureScreenshot")
	got, _ = json.Marshal(sent.Params)
	eq(t, string(got), `{"format":"jpeg","quality":80}`, "params")
}

func TestRunJSAndScreenshotDoNotFallBackToAForeignPage(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"N1", "page", "https://example.com/"})
	for name, args := range map[string]map[string]any{"run_js": {"code": "1"}, "screenshot": {}} {
		r := h.call(name, args)
		ok(t, isError(r), name+" isError")
		ok(t, strings.Contains(text(r), "call open first"), text(r))
	}
	eq(t, len(h.fake.calls()), 0, "cdp calls")
}

func TestOnTheEASignInPageRunJSRunsThereAndOpenDoesNotCreateASecondWindow(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"S1", "page", signIn})
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": 1}})
	eq(t, text(h.call("run_js", map[string]any{"code": "1"})), `{"result":1}`, "answer")
	ok(t, strings.HasPrefix(h.fake.find("Runtime.evaluate").Path, "/devtools/page/S1"), "sign-in page")
	h.fake.reset()
	r := h.call("open", nil)
	ok(t, strings.Contains(text(r), `"ok":true`), text(r))
	ok(t, h.fake.find("Target.createTarget") == nil, "second window during the login")
	ok(t, h.fake.find("Page.navigate") == nil, "the sign-in tab was navigated away")
}

func TestAWebAppPageWinsOverASignInPageAndAccountsEaComCountsAsSignIn(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"S1", "page", "https://accounts.ea.com/connect/auth"}, eaWebAppTab)
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": 1}})
	h.call("run_js", map[string]any{"code": "1"})
	ok(t, strings.HasPrefix(h.fake.find("Runtime.evaluate").Path, "/devtools/page/P1"), "web app wins")
	h.fake.reset()
	h.fake.setTargets(fakeTarget{"S1", "page", "https://accounts.ea.com/connect/auth"})
	h.call("run_js", map[string]any{"code": "1"})
	ok(t, strings.HasPrefix(h.fake.find("Runtime.evaluate").Path, "/devtools/page/S1"), "sign-in alone")
}

func TestALookalikeHostIsNotASignInPage(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"X1", "page", "https://signin.ea.com.evil.example/"})
	ok(t, isError(h.call("run_js", map[string]any{"code": "1"})), "isError")
}

func TestOpenRefusesWhenALiveFutmcpWindowWithoutADebugPortHoldsTheProfile(t *testing.T) {
	h := newHarness(t)
	h.env.ProfileLocked = func(string) bool { return true }
	eq(t, text(h.call("open", nil)), `{"error":"futmcp-window-not-controlled"}`, "answer")
	eq(t, len(h.started), 0, "started")
}

func TestProfileLockedReadsTheSingletonLockSymlink(t *testing.T) {
	dir := t.TempDir()
	eq(t, ProfileLocked(dir, func(int) bool { return true }), false, "no lock")
	lock := filepath.Join(dir, "SingletonLock")
	if err := os.Symlink("somehost-4242", lock); err != nil {
		t.Fatal(err)
	}
	eq(t, ProfileLocked(dir, func(pid int) bool { return pid == 4242 }), true, "live pid")
	eq(t, ProfileLocked(dir, func(int) bool { return false }), false, "a crash left the lock")
	os.Remove(lock)
	if err := os.Symlink("my-host-"+itoa(os.Getpid()), lock); err != nil {
		t.Fatal(err)
	}
	eq(t, ProfileLocked(dir, pidAlive), true, "this process is alive (host names may hold dashes)")
}

func TestOpenCreatesFutmcpPrivate(t *testing.T) {
	h := newHarness(t)
	h.call("open", nil)
	for _, p := range []string{filepath.Join(h.home, ".futmcp"), h.profile()} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, st.Mode().Perm(), os.FileMode(0o700), p)
	}
}

func TestRPCIgnoresLinesThatAreNullOrNotObjects(t *testing.T) {
	h := newHarness(t)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { _ = Serve(Tools(h.env), inR, outW); outW.Close() }()
	go inW.Write([]byte("null\n5\n\"x\"\n[]\n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n"))
	line, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(line), &m)
	eq(t, len(m["result"].(map[string]any)), 0, "ping result")
	inW.Close()
}

func TestABrowserStartFailureBecomesAToolError(t *testing.T) {
	h := newHarness(t)
	h.env.Start = func([]string) error { return errors.New("spawn ENOENT") }
	r := h.call("open", nil)
	ok(t, isError(r), "isError")
	eq(t, text(r), "The futmcp browser did not start.", "text")
}

func TestTitleScript(t *testing.T) {
	ok(t, strings.Contains(TitleScript, `futmcp \u00b7 `), "prefix")
	ok(t, strings.Contains(TitleScript, "MutationObserver"), "observer")
}

func TestOpenPrefixesTheTitleAfterNavigation(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.call("open", map[string]any{"url": WebAppURL + "#/sbc"})
	ok(t, h.fake.index("Runtime.evaluate") > h.fake.index("Page.navigate"), "title after navigate")
	eq(t, h.fake.find("Runtime.evaluate").Params["expression"], any(TitleScript), "script")
}

func TestOpenStartsWithTheWindowSizeAndNoForeignAppFlag(t *testing.T) { // window test: --app= and size
	h := newHarness(t)
	r, err := runOpen(h.env, WebAppURL, false)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.(okAnswer), okAnswer{OK: true, Started: true}, "answer")
	ok(t, hasArg(h.started[0], "--app="+WebAppURL), "--app=")
	ok(t, hasArg(h.started[0], "--window-size=1440,900"), "size")
}

func TestOpenWithARunningBrowserAndNoWebAppTabCreatesATargetWithTheWebAppURL(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.fake.setTargets(fakeTarget{"N1", "page", "about:blank"})
	r, err := runOpen(h.env, WebAppURL, false)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.(okAnswer), okAnswer{OK: true, Started: false}, "answer")
	eq(t, h.fake.find("Target.createTarget").Params["url"], any(WebAppURL), "url")
	eq(t, len(h.started), 0, "started")
}

func TestPrepareProfileWritesNameAndColorOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profile")
	if err := prepareProfile(dir); err != nil {
		t.Fatal(err)
	}
	var ls struct {
		Profile struct {
			InfoCache map[string]struct {
				Name               string `json:"name"`
				IsUsingDefaultName bool   `json:"is_using_default_name"`
			} `json:"info_cache"`
		} `json:"profile"`
	}
	b, _ := os.ReadFile(filepath.Join(dir, "Local State"))
	if err := json.Unmarshal(b, &ls); err != nil {
		t.Fatal(err)
	}
	eq(t, ls.Profile.InfoCache["Default"].Name, "futmcp", "name")
	eq(t, ls.Profile.InfoCache["Default"].IsUsingDefaultName, false, "default name flag")
	var pr struct {
		Browser struct {
			Theme struct {
				UserColor    int `json:"user_color"`
				ColorVariant int `json:"color_variant"`
			} `json:"theme"`
		} `json:"browser"`
	}
	b, _ = os.ReadFile(filepath.Join(dir, "Default", "Preferences"))
	_ = json.Unmarshal(b, &pr)
	eq(t, pr.Browser.Theme.UserColor, -16744320, "color")
	eq(t, pr.Browser.Theme.ColorVariant, 1, "variant")
	os.WriteFile(filepath.Join(dir, "Local State"), []byte(`{"mine":1}`), 0o600)
	os.WriteFile(filepath.Join(dir, "Default", "Preferences"), []byte(`{"mine":2}`), 0o600)
	if err := prepareProfile(dir); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "Local State"))
	eq(t, string(b), `{"mine":1}`, "Local State kept")
	b, _ = os.ReadFile(filepath.Join(dir, "Default", "Preferences"))
	eq(t, string(b), `{"mine":2}`, "Preferences kept")
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// Review fix 1: a started process that exits is reaped while the server lives, so a crashed browser
// leaves no zombie whose pid still answers kill(pid, 0) and keeps its SingletonLock looking held.
func TestAStartedProcessThatExitsIsReapedAndFreesTheProfile(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	if err := startDetached([]string{"/bin/sh", "-c", `echo $$ > "$0"`, pidFile}); err != nil {
		t.Fatal(err)
	}
	var pid string
	for i := 0; i < 250 && pid == ""; i++ {
		b, _ := os.ReadFile(pidFile)
		pid = strings.TrimSpace(string(b))
		time.Sleep(20 * time.Millisecond)
	}
	ok(t, pid != "", "the child did not write its pid")
	if err := os.Symlink("somehost-"+pid, filepath.Join(dir, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	freed := false
	for i := 0; i < 250 && !freed; i++ {
		freed = !ProfileLocked(dir, pidAlive)
		time.Sleep(20 * time.Millisecond)
	}
	ok(t, freed, "the exited child is still a zombie: the profile looks held")
}

// Review fix 3: open goes only to EA Web App, EA sign-in and futmcp pages.
func TestOpenRefusesURLsOutsideEAAndFutmcp(t *testing.T) {
	for _, u := range []string{
		"file:///etc/passwd",
		"http://www.ea.com/ea-sports-fc/ultimate-team/web-app/",
		"https://www.ea.com.evil.example/ea-sports-fc/ultimate-team/web-app/",
		"https://evil.example/ea-sports-fc/ultimate-team/web-app/",
		"https://www.ea.com" + "@" + "evil.example/", // user info; split so the text check sees no mail address
		"https://ea.com/ea-sports-fc/ultimate-team/web-app/",
		"https://www.ea.com:8443/ea-sports-fc/ultimate-team/web-app/",
		"https://futmcp.com.evil.example/",
		"javascript:alert(1)",
		"chrome://settings",
		"not a url",
	} {
		for _, running := range []bool{false, true} {
			h := newHarness(t)
			if running {
				h.browserRunning()
			}
			eq(t, text(h.call("open", map[string]any{"url": u})), `{"error":"futmcp-url-not-allowed"}`, u)
			eq(t, len(h.started), 0, "started for "+u)
			ok(t, h.fake.find("Page.navigate") == nil && h.fake.find("Target.createTarget") == nil, "navigated to "+u)
		}
	}
	for _, u := range []string{
		WebAppURL + "#/sbc",
		"https://signin.ea.com/p/juno/login",
		"https://accounts.ea.com/connect/auth",
		"https://futmcp.com/sbc",
	} {
		h := newHarness(t)
		h.browserRunning()
		eq(t, text(h.call("open", map[string]any{"url": u})), `{"ok":true,"started":false}`, u)
	}
}

// Review fix 3: the Web App tab needs the host www.ea.com and the Web App path.
func TestTheWebAppTabNeedsTheEAHostAndTheWebAppPath(t *testing.T) {
	for _, u := range []string{
		"https://evil.example/ea-sports-fc/ultimate-team/web-app/",
		"https://www.ea.com.evil.example/ea-sports-fc/ultimate-team/web-app/",
		"https://evil.example/?next=/ultimate-team/web-app",
		"https://www.ea.com/games/ea-sports-fc/",
		"http://www.ea.com/ea-sports-fc/ultimate-team/web-app/",
	} {
		h := newHarness(t)
		h.browserRunning()
		h.fake.setTargets(fakeTarget{"X1", "page", u})
		r := h.call("run_js", map[string]any{"code": "1"})
		ok(t, isError(r) && strings.Contains(text(r), "call open first"), u+": "+text(r))
	}
	for _, u := range []string{WebAppURL + "#/home", "https://www.ea.com/en-gb/ea-sports-fc/ultimate-team/web-app/"} {
		ok(t, webAppPage([]Page{{ID: "W", Type: "page", URL: u}}) != nil, u)
	}
}

// Review fix 6: no error text that reaches the model holds the home folder.
func TestNoErrorReturnedToTheModelHoldsTheHomeFolder(t *testing.T) {
	check := func(h *harness, r map[string]any, what string) {
		t.Helper()
		ok(t, !strings.Contains(text(r), h.home), what+": "+text(r))
	}
	// The browser does not start.
	h := newHarness(t)
	h.env.Start = func(args []string) error { return errors.New("fork/exec " + args[0] + ": no such file") }
	h.env.AppPath = func() (string, error) { return filepath.Join(h.home, ".futmcp/browser/1/futmcp.app"), nil }
	r := h.call("open", nil)
	ok(t, isError(r), "isError")
	check(h, r, "start")
	// ~/.futmcp is a file, so no folder can be made in it.
	h = newHarness(t)
	if err := os.WriteFile(filepath.Join(h.home, ".futmcp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = h.call("open", nil)
	ok(t, isError(r), "isError")
	check(h, r, "mkdir")
	// The install child does not start.
	h = newHarness(t)
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	h.env.Start = func(args []string) error {
		return errors.New("fork/exec " + h.home + "/Library/x/futmcp-browser: denied")
	}
	r = h.call("open", map[string]any{"download": true})
	ok(t, isError(r), "isError")
	check(h, r, "install child")
	// AppPath fails with a path in its error.
	h = newHarness(t)
	h.env.AppPath = func() (string, error) {
		return "", errors.New("stat " + h.home + "/.futmcp/browser: permission denied")
	}
	r = h.call("open", nil)
	ok(t, isError(r), "isError")
	check(h, r, "app path")
}

// Review fix 14: the first start of a freshly signed app can take more than 10 seconds on Intel.
func TestTheFirstStartWaitsUpTo30SecondsForTheDebugPort(t *testing.T) {
	for _, tc := range []struct {
		after  time.Duration
		answer bool
	}{{20 * time.Second, true}, {35 * time.Second, false}} {
		h := newHarness(t)
		clock := time.Unix(1_800_000_000, 0)
		start := clock
		h.env.Now = func() time.Time { return clock }
		launched := false
		h.env.Sleep = func(d time.Duration) {
			clock = clock.Add(d)
			if launched && clock.Sub(start) >= tc.after {
				h.browserRunning()
			}
		}
		h.env.Start = func(args []string) error { h.started = append(h.started, args); launched = true; return nil }
		r := h.call("open", nil)
		eq(t, !isError(r), tc.answer, "port after "+tc.after.String()+": "+text(r))
	}
}
