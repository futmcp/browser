//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindWindowsBrowserPicksChromeThenEdgeInLocalAppDataAndProgramFiles(t *testing.T) {
	root := t.TempDir()
	local, pf, pf86 := filepath.Join(root, "local"), filepath.Join(root, "pf"), filepath.Join(root, "pf86")
	env := map[string]string{"LOCALAPPDATA": local, "ProgramFiles": pf, "ProgramFiles(x86)": pf86}
	get := func(k string) string { return env[k] }
	touch := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exe, prof := findWindowsBrowser(get)
	eq(t, exe+prof, "", "nothing installed")
	edge := filepath.Join(pf86, `Microsoft\Edge\Application\msedge.exe`)
	touch(edge)
	exe, prof = findWindowsBrowser(get)
	eq(t, exe, edge, "edge in Program Files (x86)")
	eq(t, prof, "edge-profile", "edge profile")
	chrome := filepath.Join(local, `Google\Chrome\Application\chrome.exe`)
	touch(chrome)
	exe, prof = findWindowsBrowser(get)
	eq(t, exe, chrome, "chrome wins over edge")
	eq(t, prof, "chrome-profile", "chrome profile")
}

func TestWindowsLockIsExclusiveAndFreedOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	ok(t, !lockHeld(path), "missing file is held")
	f, got, err := tryLock(path)
	ok(t, err == nil && got, "first lock")
	ok(t, lockHeld(path), "lock not seen")
	_, got2, err := tryLock(path)
	ok(t, err == nil && !got2, "second lock taken")
	f.Close()
	ok(t, !lockHeld(path), "lock still held after close")
	ok(t, !profileLocked(filepath.Dir(path)), "profile without lockfile is locked")
}

func TestOpenOnWindowsWithNoBrowserAnswersNoBrowserAndStartsNothing(t *testing.T) {
	h := newHarness(t)
	h.env.AppPath = func() (string, error) { return "", ErrNotInstalled }
	h.env.Start = func(args []string) error { h.started = append(h.started, args); return nil }
	eq(t, text(h.call("open", map[string]any{"download": true})), `{"error":"futmcp-no-browser"}`, "answer")
	eq(t, len(h.started), 0, "something started")
}
