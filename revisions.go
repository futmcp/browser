package main

// Build is one pinned Chromium snapshot for one CPU type.
type Build struct {
	// Revision is the Chromium snapshot revision; it is also the folder name in ~/.futmcp/browser.
	Revision string
	// Zip is the asset name in the futmcp/browser release chromium-<Revision>.
	Zip string
	// SHA256 is the hex sha256 of the zip. Every download is checked against it.
	SHA256 string
	// GoogleURL is the source of the unchanged zip, so anyone can compare the sha256.
	GoogleURL string
}

// Pinned maps GOARCH to the Chromium snapshot the server installs. tools/pin-chromium.sh writes
// these values. The Stable revision on 2026-12-09 was 1739869 (159.0.8154.59); it has no snapshot
// zip for either CPU type, so each entry is the nearest earlier revision that has one.
var Pinned = map[string]Build{
	"arm64": {Revision: "1739833", Zip: "futmcp-chromium-1739833-mac-arm64.zip", SHA256: "9c87ffa8c5812db60e92c62e181da69151e764aef21a63718fb3f62a7c7bfe9e", GoogleURL: "https://storage.googleapis.com/chromium-browser-snapshots/Mac_Arm/1739833/chrome-mac.zip"},
	"amd64": {Revision: "1739842", Zip: "futmcp-chromium-1739842-mac-x64.zip", SHA256: "c5f7e11243aeb1e8445b56de8ce60437531c8732dc04722d372187e109e14871", GoogleURL: "https://storage.googleapis.com/chromium-browser-snapshots/Mac/1739842/chrome-mac.zip"},
}
