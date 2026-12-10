//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestAnInstalledFutmcpBrowserWinsOverTheUsersOwnBrowser(t *testing.T) {
	h := systemHarness(t)
	h.env.AppPath = func() (string, error) { return "/fake/futmcp.app", nil }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); h.browserRunning(); return nil }
	eq(t, text(h.call("open", nil)), `{"ok":true,"started":true}`, "answer")
	eq(t, h.started[0][0], "/fake/futmcp.app/Contents/MacOS/Chromium", "executable")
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
