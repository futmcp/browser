//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// downloadSupported says whether this OS can install the futmcp browser (a Chromium snapshot for
// macOS). Only the macOS build ships one.
const downloadSupported = true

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

// tryLock takes an exclusive flock on path without waiting. On success the caller holds the lock
// until it closes the file; the file then holds the caller's pid, for people who look at it.
func tryLock(path string) (*os.File, bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return f, true, nil
}

// lockHeld says whether a live process holds the flock on path. It writes nothing.
func lockHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	return false
}

// profileLocked is the real Env.ProfileLocked on macOS.
func profileLocked(dir string) bool { return ProfileLocked(dir, pidAlive) }
