# FUTMCP browser

The browser server of the FUTMCP plugins. It is one small file, `futmcp-browser`, for macOS (Apple silicon and
Intel in one universal file). The plugin's AI agent starts it as an MCP server over stdio. The server opens the EA FC
Web App in its own browser window, "FUTMCP", and gives the agent four tools:

| Tool | What it does |
|---|---|
| `open` | Open the Web App in a separate window: the FUTMCP browser if it is installed, else your Chrome or Edge with its own profile in `~/.futmcp`. With neither, it answers `needsDownload`; `open` with `download: true` (after the user said yes) installs the FUTMCP browser. |
| `resize` | Set the page area of the Web App to 1440x900. |
| `run_js` | Run JavaScript in the Web App page and return the result as JSON. |
| `screenshot` | Take a JPEG screenshot of the Web App page. |

The server keeps no state in memory between calls and listens on no network port. It talks to the browser through
the Chrome DevTools Protocol on a local port that only this browser opens. It touches only the Web App tab and the EA
sign-in tab, never another tab. The browser profile is in `~/.futmcp/profile`.

The plugins ship the built file: the Claude plugin (`futmcp/claude-plugin`) in `plugin/futmcp-browser.mcpb`, the
ChatGPT plugin (`futmcp/chatgpt-plugin`) as `plugin/browser/futmcp-browser`. The `BROWSER.md` file of each plugin
repository gives the sha256 of the file and the tag of this repository it was built from.

Unofficial. Not affiliated with Electronic Arts or Google.

## The pinned Chromium

The FUTMCP browser is an unchanged Chromium snapshot build from Google, renamed to "futmcp" on your Mac. No Chrome
is needed.

- `revisions.go` pins one snapshot revision for each CPU type, with the sha256 of its zip and its Google source URL.
  `tools/pin-chromium.sh` picks the revisions near the current Stable release and writes these values.
- Google deletes old snapshots, so this repository keeps a copy: each zip is an asset of the release
  `chromium-<revision>`, with the same bytes as the Google file. Compare the sha256 of the two files yourself.
- When the Mac has no Chrome or Edge and the user agreed, `open` downloads the zip for your Mac from that release (about 180 MB, once). It checks the zip
  against the sha256 compiled into the server, and stops on any other value.
- It then unpacks the app to `~/.futmcp/browser/<revision>/futmcp.app`, sets the name "futmcp", the bundle id
  `com.futmcp.browser` and the FUTMCP icon (`assets/app.icns`), and signs the app ad hoc on your Mac
  (`codesign --force --deep -s -`). Chromium's own license and credits files stay in the app.

Chromium is open-source software by The Chromium Authors under a BSD-style license. The source is at
https://chromium.googlesource.com/chromium/src. The license texts are in [THIRD_PARTY.md](THIRD_PARTY.md).

## Build and check the sha256

You need macOS and exactly the Go version of the `toolchain` line in `go.mod` (set `GOTOOLCHAIN` to it; a newer Go
gives another file). The module has one dependency,
`github.com/coder/websocket`, in `vendor/`, so the build needs no network.

    export CGO_ENABLED=0 GOFLAGS=-mod=vendor GOOS=darwin
    GOARCH=arm64 go build -trimpath -ldflags=-buildid= -buildvcs=false -o futmcp-browser-arm64 .
    GOARCH=amd64 go build -trimpath -ldflags=-buildid= -buildvcs=false -o futmcp-browser-amd64 .
    lipo -create -output futmcp-browser futmcp-browser-arm64 futmcp-browser-amd64
    shasum -a 256 futmcp-browser

Two builds of the same source give the same sha256. Check out the tag `futmcp-browser--v<version>` and compare:

- with the release asset `futmcp-browser-<version>.sha256` of that tag in this repository;
- with `BROWSER.md` in the plugin repository of the same version;
- with the shipped file itself: `plugin/browser/futmcp-browser` (ChatGPT), or `server/futmcp-browser` inside
  `plugin/futmcp-browser.mcpb`, which is a zip (Claude).

The CI of this repository runs `go vet`, `go test` and this build, and prints the sha256.

## License

MIT for the code of this repository. See [LICENSE](LICENSE). Third-party licenses: [THIRD_PARTY.md](THIRD_PARTY.md).
