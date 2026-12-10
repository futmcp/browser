//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// downloadSupported is false on Windows: the futmcp browser is a Chromium snapshot for macOS. Edge
// ships with Windows, so the user's own Edge or Chrome on its own futmcp profile is the browser here.
const downloadSupported = false

// Process creation flags (winbase.h).
const (
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000
)

// startDetached is the real Env.Start on Windows: it runs args[0] in its own process group with no
// console and no stdio, and does not wait for it. It first asks to leave the host's job object, so
// the browser stays open when the host stops this server; a job that forbids that gets the start
// without the breakaway flag. A goroutine waits for the child so that its handle is released.
func startDetached(args []string) error {
	start := func(flags uint32) error {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
	base := uint32(createNewProcessGroup | detachedProcess)
	if err := start(base | createBreakawayFromJob); err == nil {
		return nil
	}
	return start(base)
}

// openExclusive opens path with no sharing. Two processes cannot both hold such a handle, and
// Windows closes it when its process exits, so it works as a lock that a crash never leaves behind.
func openExclusive(path string, access, mode uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(p, access, 0, nil, mode, syscall.FILE_ATTRIBUTE_NORMAL, 0)
}

// errSharingViolation is ERROR_SHARING_VIOLATION: another process holds the file open.
const errSharingViolation = syscall.Errno(32)

// tryLock takes the lock on path without waiting: an exclusive handle. On success the caller holds the
// lock until it closes the file; the file then holds the caller's pid, for people who look at it.
func tryLock(path string) (*os.File, bool, error) {
	h, err := openExclusive(path, syscall.GENERIC_READ|syscall.GENERIC_WRITE, syscall.OPEN_ALWAYS)
	if err != nil {
		if errors.Is(err, errSharingViolation) {
			return nil, false, nil
		}
		return nil, false, err
	}
	f := os.NewFile(uintptr(h), path)
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return f, true, nil
}

// lockHeld says whether a live process holds path open with no sharing for us. It writes nothing.
func lockHeld(path string) bool {
	h, err := openExclusive(path, syscall.GENERIC_READ, syscall.OPEN_EXISTING)
	if err != nil {
		return errors.Is(err, errSharingViolation)
	}
	_ = syscall.CloseHandle(h)
	return false
}

// profileLocked is the real Env.ProfileLocked on Windows. A running Chrome or Edge keeps the file
// "lockfile" in its profile folder open for writing, so a handle with no sharing fails while it runs.
func profileLocked(dir string) bool { return lockHeld(filepath.Join(dir, "lockfile")) }

// findSystemBrowser returns the executable of the first installed browser of systemBrowsers and its
// profile folder name, or two empty strings. It looks in the user's Local AppData, then in both
// Program Files folders. home and root are not used on Windows.
func findSystemBrowser(_, _ string) (string, string) {
	return findWindowsBrowser(os.Getenv)
}

// findWindowsBrowser is findSystemBrowser with the environment injected, for tests.
func findWindowsBrowser(getenv func(string) string) (string, string) {
	for _, b := range systemBrowsers {
		for _, v := range []string{"LOCALAPPDATA", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432"} {
			root := getenv(v)
			if root == "" {
				continue
			}
			exe := filepath.Join(root, b.win)
			if st, err := os.Stat(exe); err == nil && st.Mode().IsRegular() {
				return exe, b.profile
			}
		}
	}
	return "", ""
}
