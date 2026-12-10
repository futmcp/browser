package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
)

// main serves MCP over stdio and watches the futmcp browser for empty Dock windows (reopen.go). With the single argument --install it is the detached install child:
// it downloads and prepares the pinned browser, writes nothing to stdout and exits.
func main() {
	if len(os.Args) > 2 || (len(os.Args) == 2 && os.Args[1] != "--install") {
		fmt.Fprintln(os.Stderr, "unknown argument:", os.Args[1])
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	arch := HostArch(runtime.GOARCH, realSysctl)
	env := Env{
		Home:    home,
		AppPath: func() (string, error) { return PinnedAppPath(home, arch) },
		Start:   startDetached,
	}
	if len(os.Args) == 2 {
		if err := RunInstall(RealIEnv(env, arch)); err != nil && !errors.Is(err, ErrInstallRunning) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// The watcher lives as long as the server: when the host stops the server, nothing watches.
	go watchReopen(context.Background(), env, reopenPoll)
	if err := Serve(Tools(env), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
