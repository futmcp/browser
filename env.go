// Package main is the futmcp browser server: a stdio MCP server that drives the user's own
// futmcp Chromium window through the Chrome DevTools Protocol. It keeps no state in memory
// between calls, because a host may restart it many times in a minute.
package main

import (
	"errors"
	"net/http"
	"path/filepath"
	"time"
)

// ErrNotInstalled is what Env.AppPath returns while the futmcp browser app is not on disk.
// The open tool turns it into a "downloading" answer instead of a failure.
var ErrNotInstalled = errors.New("futmcp browser is not installed")

// Env is the injectable environment of the server. Tests replace every field so that nothing
// touches the real home folder, the real browser, the network or the clock.
type Env struct {
	// Home is the user's home folder; everything the server writes lives in Home/.futmcp.
	Home string
	// AppPath returns the path of the installed futmcp.app, or ErrNotInstalled.
	AppPath func() (string, error)
	// Start launches the browser detached. args[0] is the executable, the rest are its flags.
	Start func(args []string) error
	// ProfileLocked reports whether a live process outside our control holds the profile folder.
	// A nil value means the real check (see ProfileLocked in chromium.go).
	ProfileLocked func(profile string) bool
	// HTTP is the client for the local DevTools HTTP endpoints. A nil value means a client with a short timeout.
	HTTP *http.Client
	// Now is the clock; a nil value means time.Now.
	Now func() time.Time
	// Sleep pauses between polls while the browser starts; a nil value means time.Sleep.
	Sleep func(time.Duration)
}

// futmcpDir is the private folder of the server inside the home folder.
func (e Env) futmcpDir() string { return filepath.Join(e.Home, ".futmcp") }

// profileDir is the browser profile folder, kept apart from the user's own browser.
func (e Env) profileDir() string { return filepath.Join(e.futmcpDir(), "profile") }

func (e Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e Env) sleep(d time.Duration) {
	if e.Sleep != nil {
		e.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (e Env) httpClient() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (e Env) locked(profile string) bool {
	if e.ProfileLocked != nil {
		return e.ProfileLocked(profile)
	}
	return ProfileLocked(profile, pidAlive)
}
