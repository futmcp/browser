package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const newTabURL = "chrome://newtab/"

// startWatch runs the reopen watcher over the harness for the length of the test.
func (h *harness) startWatch() {
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	go watchReopen(ctx, h.env, 10*time.Millisecond)
}

// windows answers Browser.getWindowForTarget from a map of target id to window id; ids in min are minimized.
func (h *harness) windows(win map[string]int, min ...string) {
	h.fake.handle("Browser.getWindowForTarget", func(p map[string]any) any {
		id, _ := p["targetId"].(string)
		state := "normal"
		for _, m := range min {
			if m == id {
				state = "minimized"
			}
		}
		return map[string]any{"windowId": win[id], "bounds": map[string]any{"windowState": state}}
	})
}

func (h *harness) waitFor(what string, ok func() bool) {
	h.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	h.t.Fatal("timed out waiting for " + what)
}

func (h *harness) created(id, url string) {
	h.fake.emit("Target.targetCreated", map[string]any{"targetInfo": map[string]any{"targetId": id, "type": "page", "url": url}})
}

func (h *harness) closed(id string) bool {
	for _, c := range h.fake.calls() {
		if c.Method == "Target.closeTarget" && c.Params["targetId"] == id {
			return true
		}
	}
	return false
}

func TestADockWindowIsClosedAndTheWebAppWindowComesToTheFront(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.windows(map[string]int{"P1": 1, "N1": 2})
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.setTargets(eaWebAppTab, fakeTarget{"N1", "page", newTabURL})
	h.created("N1", newTabURL)
	h.waitFor("close of N1", func() bool { return h.closed("N1") })
	act := h.fake.find("Target.activateTarget")
	if act == nil || act.Params["targetId"] != "P1" {
		t.Fatalf("activate: %+v", act)
	}
	if h.fake.index("Target.activateTarget") > h.fake.index("Target.closeTarget") {
		t.Fatal("the Web App window must come to the front before the empty window closes")
	}
	if h.fake.find("Browser.setWindowBounds") != nil {
		t.Fatal("a window that is not minimized keeps its bounds")
	}
}

func TestAMinimizedWebAppWindowIsRestored(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.windows(map[string]int{"P1": 7, "N1": 2}, "P1")
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.setTargets(eaWebAppTab, fakeTarget{"N1", "page", newTabURL})
	h.created("N1", newTabURL)
	h.waitFor("close of N1", func() bool { return h.closed("N1") })
	set := h.fake.find("Browser.setWindowBounds")
	if set == nil || set.Params["windowId"] != float64(7) || set.Params["bounds"].(map[string]any)["windowState"] != "normal" {
		t.Fatalf("setWindowBounds: %+v", set)
	}
}

func TestAPageThatTurnsIntoANewTabCounts(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.windows(map[string]int{"P1": 1, "N1": 2})
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.setTargets(eaWebAppTab, fakeTarget{"N1", "page", newTabURL})
	h.created("N1", "about:blank")
	h.fake.emit("Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{"targetId": "N1", "type": "page", "url": newTabURL}})
	h.waitFor("close of N1", func() bool { return h.closed("N1") })
}

func TestAnEmptyWindowThatWasOpenBeforeTheWatchStays(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.windows(map[string]int{"P1": 1, "N1": 2})
	h.fake.setTargets(eaWebAppTab, fakeTarget{"N1", "page", newTabURL})
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.emit("Target.targetInfoChanged", map[string]any{"targetInfo": map[string]any{"targetId": "N1", "type": "page", "url": newTabURL}})
	time.Sleep(100 * time.Millisecond)
	if h.closed("N1") || h.fake.find("Target.activateTarget") != nil {
		t.Fatal("a page that existed before the watch must not be touched")
	}
}

func TestANewTabInAWindowThatIsAlreadyOpenStays(t *testing.T) {
	h := newHarness(t)
	h.browserRunning()
	h.windows(map[string]int{"P1": 1, "T2": 2, "N1": 2})
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.setTargets(eaWebAppTab, fakeTarget{"T2", "page", "https://futmcp.com/"}, fakeTarget{"N1", "page", newTabURL})
	h.created("N1", newTabURL)
	h.waitFor("window lookups", func() bool { return len(h.fake.calls()) >= 3 })
	time.Sleep(100 * time.Millisecond)
	if h.closed("N1") {
		t.Fatal("the user's new tab in an open window must stay")
	}
}

func TestWithoutAWebAppWindowTheDockWindowLoadsTheWebApp(t *testing.T) {
	h := newHarness(t)
	h.fake.setTargets()
	h.browserRunning()
	h.windows(map[string]int{"N1": 2})
	h.startWatch()
	h.waitFor("discovery", h.fake.watching)
	h.fake.setTargets(fakeTarget{"N1", "page", newTabURL})
	h.created("N1", newTabURL)
	h.waitFor("navigation", func() bool { return h.fake.find("Page.navigate") != nil })
	nav := h.fake.find("Page.navigate")
	if nav.Path != "/devtools/page/N1" || nav.Params["url"] != WebAppURL {
		t.Fatalf("navigate: %+v", nav)
	}
	if h.closed("N1") {
		t.Fatal("the only window must not close")
	}
}

func TestTheUsersOwnBrowserIsNotWatched(t *testing.T) {
	h := newHarness(t)
	dir := filepath.Join(h.home, ".futmcp", "chrome-profile")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte(h.fake.Port+"\n/devtools/browser/b1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.startWatch()
	time.Sleep(100 * time.Millisecond)
	if h.fake.watching() {
		t.Fatal("a Dock click on the user's own Chrome or Edge is theirs")
	}
}

func TestTheWatchStartsAgainWhenTheBrowserStartsLater(t *testing.T) {
	h := newHarness(t)
	h.startWatch()
	time.Sleep(50 * time.Millisecond)
	if h.fake.watching() {
		t.Fatal("no browser runs yet")
	}
	h.browserRunning()
	h.waitFor("discovery", h.fake.watching)
}
