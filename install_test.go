package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeRev = "1700001"

var fakeZipBytes = []byte("fake chromium zip")

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// fakeInstall records what RunInstall asked of its injected tools.
type fakeInstall struct {
	mu        sync.Mutex
	payload   []byte
	fail      []error // results of the first Download attempts; nil means success
	downloads []string
	unzips    int
	plist     []string
	signed    []string
	onSign    func(app string)
	onDL      func(dst string)
}

func (h *harness) browserDir() string { return filepath.Join(h.home, ".futmcp", "browser") }

func fakeBuild() Build {
	return Build{Revision: fakeRev, Zip: "z-arm64.zip", SHA256: sha(fakeZipBytes)}
}

// installEnv is an IEnv whose download, unzip, plist and codesign are all fakes over the harness home.
func (h *harness) installEnv() (IEnv, *fakeInstall) {
	f := &fakeInstall{payload: fakeZipBytes}
	ie := IEnv{
		Env:  h.env,
		Arch: "arm64",
		Builds: map[string]Build{
			"arm64": fakeBuild(),
			"amd64": {Revision: "1700002", Zip: "z-x64.zip", SHA256: sha(fakeZipBytes)},
		},
		Download: func(url, dst string, progress func(int)) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.downloads = append(f.downloads, url)
			if f.onDL != nil {
				f.onDL(dst)
			}
			if len(f.fail) > 0 {
				err := f.fail[0]
				f.fail = f.fail[1:]
				if err != nil {
					_ = os.WriteFile(dst, []byte("half"), 0o600)
					return err
				}
			}
			progress(50)
			progress(100)
			return os.WriteFile(dst, f.payload, 0o600)
		},
		Unzip: func(_ context.Context, zip, dst string) error {
			f.unzips++
			makeFakeChromium(h.t, filepath.Join(dst, "chrome-mac"))
			return nil
		},
		Plist: func(_ context.Context, app, key, value string) error {
			f.plist = append(f.plist, filepath.Base(app)+":"+key+"="+value)
			return nil
		},
		Codesign: func(_ context.Context, app string) error {
			f.signed = append(f.signed, app)
			if f.onSign != nil {
				f.onSign(app)
			}
			return nil
		},
	}
	return ie, f
}

// makeFakeChromium writes a tiny Chromium.app the way the Google zip holds it: an Info.plist,
// Assets.car, the Google icon, a framework symlink and the executable.
func makeFakeChromium(t *testing.T, dir string) {
	t.Helper()
	app := filepath.Join(dir, "Chromium.app", "Contents")
	for _, d := range []string{"MacOS", "Resources", "Frameworks/X.framework/Versions/A"} {
		if err := os.MkdirAll(filepath.Join(app, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"Info.plist": `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Chromium</string>
<key>CFBundleIdentifier</key><string>org.chromium.Chromium</string>
<key>CFBundleIconName</key><string>AppIcon</string>
<key>CFBundleExecutable</key><string>Chromium</string>
</dict></plist>
`,
		"Resources/Assets.car":                "car",
		"Resources/app.icns":                  "google icon",
		"Frameworks/X.framework/Versions/A/X": "lib",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(app, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "MacOS", "Chromium"), machoFat(macho.CpuArm64, macho.CpuAmd64), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("A", filepath.Join(app, "Frameworks/X.framework/Versions/Current")); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// deadPid returns the pid of a process that has already exited.
func deadPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func plistValue(t *testing.T, app, key string) (string, bool) {
	t.Helper()
	out, err := exec.Command("/usr/bin/plutil", "-extract", key, "raw", "-o", "-", filepath.Join(app, "Contents", "Info.plist")).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// The one integration test: real ditto and plutil on a tiny fake app; codesign stays a fake.
func TestInstallRenamesRemovesAssetsCarAndCFBundleIconNameCopiesTheIconSignsThenMovesIntoPlace(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("ditto and plutil exist only on macOS")
	}
	h := newHarness(t)
	src := t.TempDir()
	makeFakeChromium(t, filepath.Join(src, "chrome-mac"))
	zip := filepath.Join(t.TempDir(), "chrome-mac.zip")
	if out, err := exec.Command("/usr/bin/ditto", "-c", "-k", "--keepParent", filepath.Join(src, "chrome-mac"), zip).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	zipBytes, _ := os.ReadFile(zip)
	ie, f := h.installEnv()
	ie.Builds["arm64"] = Build{Revision: fakeRev, Zip: "z.zip", SHA256: sha(zipBytes)}
	f.payload = zipBytes
	ie.Unzip = realUnzip
	ie.Plist = realPlist
	final := filepath.Join(h.browserDir(), fakeRev, "futmcp.app")
	f.onSign = func(app string) {
		eq(t, filepath.Base(app), "futmcp.app", "signed bundle name")
		ok(t, !exists(final), "signed before the move into place")
		v, _ := plistValue(t, app, "CFBundleName")
		eq(t, v, "futmcp", "CFBundleName at signing")
		ok(t, !exists(filepath.Join(app, "Contents/Resources/Assets.car")), "Assets.car at signing")
		ok(t, bytes.Equal([]byte(readFile(t, filepath.Join(app, "Contents/Resources/app.icns"))), appIcon), "icon at signing")
	}
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.signed), 1, "signed once")
	for key, want := range map[string]string{"CFBundleName": "futmcp", "CFBundleDisplayName": "futmcp", "CFBundleIdentifier": "com.futmcp.browser", "CFBundleExecutable": "Chromium"} {
		v, found := plistValue(t, final, key)
		ok(t, found, "missing "+key)
		eq(t, v, want, key)
	}
	_, found := plistValue(t, final, "CFBundleIconName")
	ok(t, !found, "CFBundleIconName still there")
	ok(t, !exists(filepath.Join(final, "Contents/Resources/Assets.car")), "Assets.car still there")
	ok(t, bytes.Equal([]byte(readFile(t, filepath.Join(final, "Contents/Resources/app.icns"))), appIcon), "icon not replaced")
	link, err := os.Readlink(filepath.Join(final, "Contents/Frameworks/X.framework/Versions/Current"))
	ok(t, err == nil && link == "A", "framework symlink lost")
	st, err := os.Stat(filepath.Join(final, executableRel))
	ok(t, err == nil && st.Mode()&0o111 != 0, "executable lost its mode")
	ok(t, !exists(filepath.Join(h.browserDir(), ".part")), ".part left behind")
	ok(t, !exists(filepath.Join(h.browserDir(), ".progress")), ".progress left behind")
	ok(t, !exists(filepath.Join(h.browserDir(), ".error")), ".error written")
	app, err := appPath(h.home, ie.Builds["arm64"], "arm64")
	ok(t, err == nil && app == final, "appPath")
	// plutil -remove of a key that is already gone is not an error.
	ok(t, realPlist(context.Background(), final, "CFBundleIconName", "") == nil, "second remove")
}

func TestInstallRefusesAWrongSha256AndLeavesNothingBehind(t *testing.T) {
	h := newHarness(t)
	ie, f := h.installEnv()
	b := ie.Builds["arm64"]
	b.SHA256 = sha([]byte("something else"))
	ie.Builds["arm64"] = b
	err := RunInstall(ie)
	ok(t, err != nil, "no error")
	eq(t, f.unzips, 0, "unzipped")
	eq(t, len(f.signed), 0, "signed")
	ok(t, !exists(filepath.Join(h.browserDir(), ".part")), ".part left behind")
	ok(t, !exists(filepath.Join(h.browserDir(), fakeRev)), "revision folder left behind")
	ok(t, !exists(filepath.Join(h.browserDir(), ".progress")), ".progress left behind")
	ok(t, strings.HasPrefix(readFile(t, filepath.Join(h.browserDir(), ".error")), "futmcp-download-checksum"), "error line")
	ok(t, !strings.Contains(readFile(t, filepath.Join(h.browserDir(), ".error")), "\n"), "error is one line")
}

func TestADownloadThatFailsIsRetriedOnceThenReported(t *testing.T) {
	h := newHarness(t)
	ie, f := h.installEnv()
	f.fail = []error{errors.New("wifi gone")}
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.downloads), 2, "attempts")

	h2 := newHarness(t)
	ie2, f2 := h2.installEnv()
	f2.fail = []error{errors.New("wifi gone"), errors.New("still gone")}
	ok(t, RunInstall(ie2) != nil, "no error")
	eq(t, len(f2.downloads), 2, "attempts")
	ok(t, strings.HasPrefix(readFile(t, filepath.Join(h2.browserDir(), ".error")), "futmcp-download-failed"), "error line")
	ok(t, !exists(filepath.Join(h2.browserDir(), ".part")), ".part left behind")
}

func TestAStaleLockWithADeadPidIsTakenOver(t *testing.T) {
	h := newHarness(t)
	if err := os.MkdirAll(h.browserDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.browserDir(), ".lock"), []byte(itoa(deadPid(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	ie, f := h.installEnv()
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.downloads), 1, "downloads")
	ok(t, exists(filepath.Join(h.browserDir(), fakeRev, "futmcp.app", executableRel)), "installed")
}

func TestALiveLockAnswersDownloadingWithTheProgressOfTheOtherProcess(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	if err := os.MkdirAll(h.browserDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	held, got, err := tryLock(filepath.Join(h.browserDir(), ".lock"))
	ok(t, err == nil && got, "test could not take the lock")
	defer held.Close()
	if err := os.WriteFile(filepath.Join(h.browserDir(), ".progress"), []byte("42"), 0o600); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"downloading":true,"percent":42}`, "answer")
	eq(t, len(h.started), 0, "a second install or a browser started")
	installed, percent, ierr := InstallState(h.env)
	ok(t, !installed && percent == 42 && ierr == nil, "InstallState")
	ie, f := h.installEnv()
	ok(t, errors.Is(RunInstall(ie), ErrInstallRunning), "second install did not stop")
	eq(t, len(f.downloads), 0, "second download")
}

func TestLeftoverPartFromAnInterruptedRunIsRemovedBeforeANewDownload(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	part := filepath.Join(h.browserDir(), ".part")
	half := filepath.Join(part, fakeRev, "futmcp.app", "Contents", "MacOS")
	if err := os.MkdirAll(half, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(part, "junk"), filepath.Join(half, "Chromium")} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(h.browserDir(), ".progress"), []byte("63"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A half-built app never looks installed, and a dead install with old progress starts again from 0.
	_, err := h.env.AppPath()
	ok(t, errors.Is(err, ErrNotInstalled), "half app looks installed")
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"downloading":true,"percent":0}`, "answer")

	ie, f := h.installEnv()
	f.onDL = func(string) {
		ok(t, !exists(filepath.Join(part, "junk")), "old .part still there at download")
		ok(t, !exists(half), "old half app still there at download")
	}
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	ok(t, !exists(part), ".part left behind")
	_, err = h.env.AppPath()
	ok(t, err == nil, "not installed")
}

func TestOpenAnswersDownloadingThenOkAfterTheInstallFinishes(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	start := h.env.Start
	var children [][]string
	h.env.Start = func(args []string) error {
		if len(args) > 1 && args[1] == "--install" {
			children = append(children, args)
			return nil
		}
		return start(args)
	}
	eq(t, text(h.call("open", nil)), `{"needsDownload":true,"sizeMb":180}`, "first answer")
	eq(t, len(children), 0, "install without consent")
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"downloading":true,"percent":0}`, "answer after consent")
	eq(t, len(children), 1, "install children")
	exe, _ := os.Executable()
	eq(t, strings.Join(children[0], " "), exe+" --install", "child argv")
	eq(t, len(h.started), 0, "browser started before install")

	ie, _ := h.installEnv()
	ie.Env = h.env
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "second answer")
	eq(t, h.started[0][0], filepath.Join(h.browserDir(), fakeRev, "futmcp.app", executableRel), "executable")
	eq(t, len(children), 1, "install children after install")
}

func TestAnInstallErrorIsReportedOnceByOpenAndCleared(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	ie, f := h.installEnv()
	f.fail = []error{errors.New("boom"), errors.New("boom")}
	ok(t, RunInstall(ie) != nil, "install did not fail")
	_, _, ierr := InstallState(h.env)
	ok(t, ierr != nil && strings.HasPrefix(ierr.Error(), "futmcp-download-failed"), "InstallState error")
	// Only the code goes to the model; the detail (it can hold the home path) stays in the file.
	eq(t, text(h.call("open", nil)), `{"error":"futmcp-download-failed"}`, "error answer")
	eq(t, len(h.started), 0, "started with an error pending")
	ok(t, !exists(filepath.Join(h.browserDir(), ".error")), ".error not cleared")
	eq(t, text(h.call("open", nil)), `{"needsDownload":true,"sizeMb":180}`, "after the error")
	eq(t, len(h.started), 0, "an install started without consent")
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"downloading":true,"percent":0}`, "after consent")
	eq(t, len(h.started), 1, "a new install did not start")
	eq(t, h.started[0][1], "--install", "child flag")
}

func TestArm64AndAmd64PickTheirOwnZip(t *testing.T) {
	arm, x64 := Pinned["arm64"], Pinned["amd64"]
	ok(t, strings.HasSuffix(arm.Zip, "-mac-arm64.zip") && strings.Contains(arm.GoogleURL, "/Mac_Arm/"+arm.Revision+"/chrome-mac.zip"), "arm64 entry")
	ok(t, strings.HasSuffix(x64.Zip, "-mac-x64.zip") && strings.Contains(x64.GoogleURL, "/Mac/"+x64.Revision+"/chrome-mac.zip"), "amd64 entry")
	eq(t, arm.Zip, "futmcp-chromium-"+arm.Revision+"-mac-arm64.zip", "arm64 zip name")
	eq(t, x64.Zip, "futmcp-chromium-"+x64.Revision+"-mac-x64.zip", "amd64 zip name")
	for _, b := range []Build{arm, x64} {
		eq(t, len(b.SHA256), 64, "sha256 length")
	}
	t.Setenv("FUTMCP_BROWSER_ZIP_URL", "")
	eq(t, zipURL(arm), "https://github.com/futmcp/browser/releases/download/chromium-"+arm.Revision+"/futmcp-chromium-"+arm.Revision+"-mac-arm64.zip", "arm64 url")
	eq(t, zipURL(x64), "https://github.com/futmcp/browser/releases/download/chromium-"+x64.Revision+"/futmcp-chromium-"+x64.Revision+"-mac-x64.zip", "amd64 url")
	t.Setenv("FUTMCP_BROWSER_ZIP_URL", "file:///tmp/x.zip")
	eq(t, zipURL(arm), "file:///tmp/x.zip", "override")
	t.Setenv("FUTMCP_BROWSER_ZIP_URL", "")

	h := newHarness(t)
	ie, f := h.installEnv()
	ie.Arch = "amd64"
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	ok(t, strings.HasSuffix(f.downloads[0], "/chromium-1700002/z-x64.zip"), f.downloads[0])
	ok(t, exists(filepath.Join(h.browserDir(), "1700002", "futmcp.app")), "amd64 revision folder")
	ok(t, !exists(filepath.Join(h.browserDir(), fakeRev)), "arm64 revision folder")

	ie.Arch = "riscv64"
	ok(t, RunInstall(ie) != nil, "unknown CPU accepted")
	ok(t, strings.HasPrefix(readFile(t, filepath.Join(h.browserDir(), ".error")), "futmcp-unsupported-cpu"), "error line")
}

func TestOldRevisionsAreDeletedAfterTheNewOneStarts(t *testing.T) {
	h := newHarness(t)
	current := filepath.Join(h.browserDir(), fakeRev, "futmcp.app")
	newer := filepath.Join(h.browserDir(), "1800000", "futmcp.app") // the other host's newer plugin
	for _, d := range []string{current, newer, filepath.Join(h.browserDir(), "1600000", "futmcp.app"), filepath.Join(h.browserDir(), "1650000"), filepath.Join(h.browserDir(), "notes")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.env.AppPath = func() (string, error) { return current, nil }
	// Reusing a running browser starts nothing, so nothing is deleted.
	h.browserRunning()
	h.call("open", nil)
	ok(t, exists(filepath.Join(h.browserDir(), "1600000")), "deleted without a start")
	if err := os.Remove(filepath.Join(h.profile(), "DevToolsActivePort")); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	ok(t, !exists(filepath.Join(h.browserDir(), "1600000")), "old revision kept")
	ok(t, !exists(filepath.Join(h.browserDir(), "1650000")), "old revision kept")
	ok(t, exists(current), "current revision deleted")
	ok(t, exists(newer), "a newer revision of the other plugin was deleted")
	ok(t, exists(filepath.Join(h.browserDir(), "notes")), "a folder that is not a revision was deleted")
}

func TestOldV1FoldersAreLeftAlone(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Join(h.home, ".futmcp")
	if err := os.MkdirAll(filepath.Join(dir, "chrome-profile", "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{"state.json": `{"v":1}`, "chrome-profile/Default/Preferences": "{}"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	ie, _ := h.installEnv()
	ie.Env = h.env
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, readFile(t, filepath.Join(dir, "state.json")), `{"v":1}`, "state.json")
	eq(t, readFile(t, filepath.Join(dir, "chrome-profile/Default/Preferences")), "{}", "chrome-profile")
}

func TestTwoConcurrentOpensStartOnlyOneBrowser(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	starts := 0
	h.env.Start = func(args []string) error {
		time.Sleep(100 * time.Millisecond) // the browser takes a moment to write its port
		mu.Lock()
		starts++
		mu.Unlock()
		h.browserRunning()
		return nil
	}
	open := Tools(h.env)["open"].Run
	var wg sync.WaitGroup
	answers := make([]string, 2)
	for i := range answers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := open(map[string]any{})
			if err != nil {
				answers[i] = err.Error()
				return
			}
			answers[i] = jsonText(out)
		}(i)
	}
	wg.Wait()
	eq(t, starts, 1, "browsers started")
	got := answers[0] + answers[1]
	ok(t, strings.Contains(got, `{"ok":true,"started":true}`) && strings.Contains(got, `{"ok":true,"started":false}`), got)
}

func TestAStaleStartLockWithADeadPidIsTakenOver(t *testing.T) {
	h := newHarness(t)
	if err := os.MkdirAll(h.browserDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.browserDir(), ".start-lock"), []byte(itoa(deadPid(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, len(h.started), 1, "started")
}

func TestAPanicInAToolBecomesAnErrorAndTheServerKeepsRunning(t *testing.T) {
	tools := map[string]Tool{
		"boom": {InputSchema: []byte(emptyObjectSchema), Run: func(map[string]any) (any, error) { panic("kaput") }},
		"fine": {InputSchema: []byte(emptyObjectSchema), Run: func(map[string]any) (any, error) { return map[string]any{"ok": true}, nil }},
	}
	rpc := rpcClient(t, tools)
	r := rpc("tools/call", map[string]any{"name": "boom"})["result"].(map[string]any)
	ok(t, isError(r), "isError")
	ok(t, strings.Contains(text(r), "kaput"), text(r))
	r = rpc("tools/call", map[string]any{"name": "fine"})["result"].(map[string]any)
	eq(t, text(r), `{"ok":true}`, "after the panic")
}

func TestRunJSClampsTimeoutMs(t *testing.T) {
	eq(t, clampTimeout(0), 1.0, "zero")
	eq(t, clampTimeout(-5), 1.0, "negative")
	eq(t, clampTimeout(250), 250.0, "inside")
	eq(t, clampTimeout(5e9), 900000.0, "too big")
	h := newHarness(t)
	h.browserRunning()
	h.fake.handle("Runtime.evaluate", map[string]any{"result": map[string]any{"value": 1}})
	h.call("run_js", map[string]any{"code": "1", "timeoutMs": 5e9})
	eq(t, h.fake.find("Runtime.evaluate").Params["timeout"], any(900000.0), "sent timeout")
}

func TestRealDownloadReadsFileAndHTTPURLsWithProgress(t *testing.T) {
	body := bytes.Repeat([]byte("z"), 100000)
	src := filepath.Join(t.TempDir(), "src.zip")
	if err := os.WriteFile(src, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "out.zip")
	last := -1
	if err := realDownload("file://"+src, dst, func(p int) { last = p }); err != nil {
		t.Fatal(err)
	}
	eq(t, last, 100, "file progress")
	eq(t, readFile(t, dst), string(body), "file body")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok.zip" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	last = -1
	if err := realDownload(srv.URL+"/ok.zip", dst, func(p int) { last = p }); err != nil {
		t.Fatal(err)
	}
	eq(t, last, 100, "http progress")
	eq(t, readFile(t, dst), string(body), "http body")
	ok(t, realDownload(srv.URL+"/missing.zip", dst, func(int) {}) != nil, "404 accepted")
}

func TestAHungToolEndsInATimeoutErrorAndReleasesTheLock(t *testing.T) {
	for _, step := range []string{"unzip", "codesign"} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t)
			h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
			ie, _ := h.installEnv()
			ie.Env = h.env
			ie.Timeout = 200 * time.Millisecond
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			hang := func() { <-release }
			if step == "unzip" {
				ie.Unzip = func(context.Context, string, string) error { hang(); return errors.New("released") }
			} else {
				ie.Codesign = func(context.Context, string) error { hang(); return nil }
			}
			startAt := time.Now()
			err := RunInstall(ie)
			ok(t, err != nil && time.Since(startAt) < 5*time.Second, "no timeout")
			ok(t, strings.HasPrefix(readFile(t, filepath.Join(h.browserDir(), ".error")), "futmcp-install-timeout"), "error line")
			ok(t, !exists(filepath.Join(h.browserDir(), ".part")), ".part left behind")
			ok(t, !lockHeld(filepath.Join(h.browserDir(), ".lock")), "lock still held")
			h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
			eq(t, text(h.call("open", nil)), `{"error":"futmcp-install-timeout"}`, "open answer")
		})
	}
}

func TestOpenAnswersStuckWhenTheProgressOfALiveInstallDoesNotMove(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	if err := os.MkdirAll(h.browserDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	held, got, err := tryLock(filepath.Join(h.browserDir(), ".lock"))
	ok(t, err == nil && got, "test could not take the lock")
	defer held.Close()
	prog := filepath.Join(h.browserDir(), ".progress")
	if err := os.WriteFile(prog, []byte("95"), 0o600); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"downloading":true,"percent":95}`, "fresh progress")
	old := time.Now().Add(-16 * time.Minute)
	if err := os.Chtimes(prog, old, old); err != nil {
		t.Fatal(err)
	}
	eq(t, text(h.call("open", nil)), `{"error":"futmcp-install-stuck"}`, "stuck progress")
	eq(t, len(h.started), 0, "started")
	ok(t, lockHeld(filepath.Join(h.browserDir(), ".lock")), "the other process lost its lock")
}

func TestHostArchPicksArm64UnderRosetta(t *testing.T) {
	sysctl := func(val string, err error) func(string) (string, error) {
		return func(name string) (string, error) {
			eq(t, name, "hw.optional.arm64", "sysctl name")
			return val, err
		}
	}
	eq(t, HostArch("amd64", sysctl("1", nil)), "arm64", "translated on Apple Silicon")
	eq(t, HostArch("amd64", sysctl("", errors.New("unknown oid"))), "amd64", "Intel")
	eq(t, HostArch("amd64", sysctl("0", nil)), "amd64", "arm64 = 0")
	eq(t, HostArch("arm64", sysctl("1", nil)), "arm64", "native arm64")
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		eq(t, HostArch("amd64", realSysctl), "arm64", "real sysctl on this Mac")
	}
}

func makeInstalledApp(t *testing.T, browserDir, rev string) string {
	t.Helper()
	return makeInstalledAppWith(t, browserDir, rev, machoThin(macho.CpuArm64))
}

// machoThin is the smallest Mach-O file debug/macho reads: a 64-bit header for cpu with no load commands.
func machoThin(cpu macho.Cpu) []byte {
	b := make([]byte, 32)
	binary.LittleEndian.PutUint32(b[0:], macho.Magic64)
	binary.LittleEndian.PutUint32(b[4:], uint32(cpu))
	binary.LittleEndian.PutUint32(b[12:], uint32(macho.TypeExec))
	return b
}

// machoFat is a universal file with one thin slice per cpu.
func machoFat(cpus ...macho.Cpu) []byte {
	head := 8 + 20*len(cpus)
	b := make([]byte, head)
	binary.BigEndian.PutUint32(b[0:], macho.MagicFat)
	binary.BigEndian.PutUint32(b[4:], uint32(len(cpus)))
	for i, cpu := range cpus {
		off := len(b)
		e := b[8+20*i:]
		binary.BigEndian.PutUint32(e[0:], uint32(cpu))
		binary.BigEndian.PutUint32(e[8:], uint32(off))
		binary.BigEndian.PutUint32(e[12:], 32)
		b = append(b, machoThin(cpu)...)
	}
	return b
}

func makeInstalledAppWith(t *testing.T, browserDir, rev string, exe []byte) string {
	t.Helper()
	app := filepath.Join(browserDir, rev, "futmcp.app")
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, executableRel), exe, 0o755); err != nil {
		t.Fatal(err)
	}
	return app
}

// Review fix 2: the server of an older plugin uses the newer browser the other plugin installed,
// with no second download, and never an installed revision lower than its own pin.
func TestANewerInstalledRevisionIsUsedWithoutADownload(t *testing.T) {
	h := newHarness(t)
	newer := makeInstalledApp(t, h.browserDir(), "1800000")
	makeInstalledApp(t, h.browserDir(), "1750000")
	if err := os.MkdirAll(filepath.Join(h.browserDir(), "1900000", "futmcp.app"), 0o700); err != nil { // not complete
		t.Fatal(err)
	}
	app, err := appPath(h.home, fakeBuild(), "arm64")
	ok(t, err == nil && app == newer, "app path: "+app)
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, len(h.started), 1, "starts")
	eq(t, h.started[0][0], filepath.Join(newer, executableRel), "executable")
	ok(t, exists(newer), "the newer revision was deleted")
	ok(t, !exists(filepath.Join(h.browserDir(), "1750000")), "a revision lower than the started one was kept")
	ie, f := h.installEnv()
	ie.Env = h.env
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.downloads), 0, "downloads")
}

func TestARevisionLowerThanThePinIsNotUsed(t *testing.T) {
	h := newHarness(t)
	makeInstalledApp(t, h.browserDir(), "1600000")
	_, err := appPath(h.home, fakeBuild(), "arm64")
	ok(t, errors.Is(err, ErrNotInstalled), "a lower revision counts as installed")
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"downloading":true,"percent":0}`, "answer")
	eq(t, h.started[0][len(h.started[0])-1], "--install", "install child")
	pinned := makeInstalledApp(t, h.browserDir(), fakeRev)
	app, err := appPath(h.home, fakeBuild(), "arm64")
	ok(t, err == nil && app == pinned, "pinned revision")
}

// Review fix 12: the pinned table has the shape the release and the download depend on.
func TestPinnedBuildsAreWellFormed(t *testing.T) {
	zipName := regexp.MustCompile(`^futmcp-chromium-([0-9]+)-mac-(arm64|x64)\.zip$`)
	hexSum := regexp.MustCompile(`^[0-9a-f]{64}$`)
	ok(t, len(Pinned) == 2, "two CPU types")
	for arch, b := range Pinned {
		ok(t, isRevision(b.Revision), arch+": revision is not all digits")
		m := zipName.FindStringSubmatch(b.Zip)
		ok(t, m != nil && m[1] == b.Revision, arch+": zip name "+b.Zip)
		ok(t, hexSum.MatchString(b.SHA256), arch+": sha256 "+b.SHA256)
		u, err := url.Parse(b.GoogleURL)
		ok(t, err == nil && u.Scheme == "https" && u.Host == "storage.googleapis.com", arch+": google url "+b.GoogleURL)
	}
	eq(t, strings.HasSuffix(Pinned["arm64"].Zip, "-mac-arm64.zip"), true, "arm64 zip")
	eq(t, strings.HasSuffix(Pinned["amd64"].Zip, "-mac-x64.zip"), true, "amd64 zip")
}

// Review fix 8: a tool run of the install ends when the install deadline passes.
func TestRunToolStopsAtTheInstallDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	startAt := time.Now()
	err := runTool(ctx, "/bin/sleep", "10")
	ok(t, err != nil && time.Since(startAt) < 5*time.Second, "the tool outlived the install deadline")
}

func TestTheInstallToolsGetTheInstallDeadline(t *testing.T) {
	h := newHarness(t)
	ie, _ := h.installEnv()
	ie.Timeout = 100 * time.Millisecond
	cancelled := make(chan bool, 1)
	ie.Codesign = func(ctx context.Context, _ string) error {
		select {
		case <-ctx.Done():
			cancelled <- true
		case <-time.After(5 * time.Second):
			cancelled <- false
		}
		return ctx.Err()
	}
	ok(t, RunInstall(ie) != nil, "no timeout")
	ok(t, <-cancelled, "codesign did not see the install deadline")
}

// Re-review 2026-12-09: a revision folder counts only when its executable is a Mach-O for the host CPU.
// A folder copied from a Mac of the other CPU type (Migration Assistant) is ignored, not deleted.
func TestOnlyARevisionForTheHostCPUCounts(t *testing.T) {
	h := newHarness(t)
	x64 := makeInstalledAppWith(t, h.browserDir(), "1800000", machoThin(macho.CpuAmd64))
	makeInstalledAppWith(t, h.browserDir(), "1900000", []byte("#!/bin/sh\n"))
	_, err := appPath(h.home, fakeBuild(), "arm64")
	ok(t, errors.Is(err, ErrNotInstalled), "an amd64-only or non-Mach-O folder counts on arm64")
	app, err := appPath(h.home, fakeBuild(), "amd64")
	ok(t, err == nil && app == x64, "the amd64 folder on amd64")
	// The own pin is installed on arm64 despite the newer amd64 folder, and nothing is deleted by the pick.
	ie, f := h.installEnv()
	if err := RunInstall(ie); err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.downloads), 1, "downloads")
	app, err = appPath(h.home, fakeBuild(), "arm64")
	ok(t, err == nil && app == filepath.Join(h.browserDir(), fakeRev, "futmcp.app"), "own pin after install: "+app)
	ok(t, exists(x64), "the amd64 folder was deleted")
	// A newer arm64 folder and a newer universal folder with an arm64 slice are used.
	arm := makeInstalledAppWith(t, h.browserDir(), "1750000", machoThin(macho.CpuArm64))
	app, _ = appPath(h.home, fakeBuild(), "arm64")
	eq(t, app, arm, "newer arm64 folder")
	fat := makeInstalledAppWith(t, h.browserDir(), "1760000", machoFat(macho.CpuAmd64, macho.CpuArm64))
	app, _ = appPath(h.home, fakeBuild(), "arm64")
	eq(t, app, fat, "newer universal folder")
	// After a start only lower revisions go; the higher wrong-CPU folders stay.
	h.env.AppPath = func() (string, error) { return appPath(h.home, fakeBuild(), "arm64") }
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	ok(t, !exists(arm) && !exists(filepath.Join(h.browserDir(), fakeRev)), "lower revisions kept")
	ok(t, exists(x64) && exists(filepath.Join(h.browserDir(), "1900000")), "a higher wrong-CPU folder was deleted")
}
