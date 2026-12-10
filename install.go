package main

import (
	"context"
	"crypto/sha256"
	"debug/macho"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// appIcon is the futmcp icon (made with iconutil from the site icon). It replaces Chromium's app.icns.
//
//go:embed assets/app.icns
var appIcon []byte

// ErrInstallRunning is what RunInstall returns when another process holds the install lock. It is not
// a failure: that process does the download, and open reports its progress.
var ErrInstallRunning = errors.New("another futmcp browser install is running")

const (
	// releaseBase is the futmcp/browser release that holds our copy of each pinned zip.
	releaseBase = "https://github.com/futmcp/browser/releases/download/"
	// zipURLEnv overrides the download URL (file:// is accepted). It exists for tests and the manual
	// test; the sha256 check still applies.
	zipURLEnv = "FUTMCP_BROWSER_ZIP_URL"
	// idleTimeout stops a download that receives no bytes for this long (sleep, lost Wi-Fi).
	idleTimeout = 60 * time.Second
	// installTimeout bounds a whole install run; toolTimeout bounds one ditto, plutil or codesign call.
	installTimeout = 30 * time.Minute
	toolTimeout    = 10 * time.Minute
	// stuckAfter is how long open accepts a held lock whose progress does not move.
	stuckAfter = 15 * time.Minute
	// startWait bounds how long an open call waits for another open call that starts the browser.
	startWait = 30 * time.Second
)

// Files in ~/.futmcp/browser. The lock files are never deleted: a flock on the file is what holds
// the lock, and the kernel drops it when the holder exits, so the pid of a dead process left in the
// file never blocks anyone.
const (
	lockFile      = ".lock"
	startLockFile = ".start-lock"
	progressFile  = ".progress"
	errorFile     = ".error"
	partDir       = ".part"
)

// IEnv is the environment of the install child. Download, Unzip, Plist and Codesign wrap the
// network and the macOS tools, so tests can replace them.
type IEnv struct {
	Env
	// Arch is the GOARCH whose Chromium build is installed.
	Arch string
	// Builds is the table of pinned builds; nil means Pinned.
	Builds map[string]Build
	// Download writes url to dst and reports progress from 0 to 100.
	Download func(url, dst string, progress func(int)) error
	// Unzip unpacks zip into the folder dst, keeping symlinks and modes. ctx carries the install
	// deadline; a tool still running at the deadline is killed.
	Unzip func(ctx context.Context, zip, dst string) error
	// Plist sets key in the app's Info.plist to the string value; an empty value removes the key.
	Plist func(ctx context.Context, app, key, value string) error
	// Codesign signs the app ad-hoc.
	Codesign func(ctx context.Context, app string) error
	// Timeout bounds the whole install; zero means installTimeout.
	Timeout time.Duration
}

// RealIEnv is the IEnv of the --install child: the real network and the real macOS tools.
func RealIEnv(env Env, arch string) IEnv {
	return IEnv{Env: env, Arch: arch, Download: realDownload, Unzip: realUnzip, Plist: realPlist, Codesign: realCodesign}
}

func (e Env) browserDir() string { return filepath.Join(e.futmcpDir(), "browser") }

// zipURL is the download address of a build: our release copy, or the test override.
func zipURL(b Build) string {
	if u := os.Getenv(zipURLEnv); u != "" {
		return u
	}
	return releaseBase + "chromium-" + b.Revision + "/" + b.Zip
}

// appPath returns ~/.futmcp/browser/<revision>/futmcp.app of the highest complete revision that is
// not lower than the pin of b, else ErrNotInstalled. The install moves the folder into place last, so a
// folder there is a finished install, and a futmcp server checked its sha256 before it installed it.
// The Claude and the ChatGPT plugin each ship their own server and update at different times: the
// older one uses the browser that the newer one installed, so it neither downloads again nor starts an
// older Chromium on a profile that a newer one has already used. A revision lower than the pin is
// never used. A folder counts only when its executable is a Mach-O for arch (thin, or universal with an
// arch slice): a folder copied from a Mac of the other CPU type (Migration Assistant) is ignored, so the
// right build is still installed. The pick deletes nothing.
func appPath(home string, b Build, arch string) (string, error) {
	pin, err := strconv.ParseUint(b.Revision, 10, 64)
	if err != nil {
		return "", ErrNotInstalled
	}
	dir := filepath.Join(home, ".futmcp", "browser")
	entries, _ := os.ReadDir(dir)
	best, found := uint64(0), ""
	for _, e := range entries {
		if !isRevision(e.Name()) {
			continue
		}
		rev, err := strconv.ParseUint(e.Name(), 10, 64)
		if err != nil || rev < pin || (found != "" && rev <= best) {
			continue
		}
		app := filepath.Join(dir, e.Name(), "futmcp.app")
		if st, err := os.Stat(filepath.Join(app, executableRel)); err != nil || st.IsDir() || !machoFor(filepath.Join(app, executableRel), arch) {
			continue
		}
		best, found = rev, app
	}
	if found == "" {
		return "", ErrNotInstalled
	}
	return found, nil
}

// PinnedAppPath is the real Env.AppPath: the installed app of the pinned build for arch.
func PinnedAppPath(home, arch string) (string, error) {
	b, ok := Pinned[arch]
	if !ok {
		return "", ErrNotInstalled
	}
	return appPath(home, b, arch)
}

// machoCPU maps GOARCH to the Mach-O CPU type of a build for it.
var machoCPU = map[string]macho.Cpu{"arm64": macho.CpuArm64, "amd64": macho.CpuAmd64}

// machoFor says whether exe is a Mach-O file that runs natively on arch: a thin file of that CPU type, or a
// universal file with a slice for it. Anything else (another CPU type, not a Mach-O file) is false.
func machoFor(exe, arch string) bool {
	cpu, ok := machoCPU[arch]
	if !ok {
		return false
	}
	if f, err := macho.OpenFat(exe); err == nil {
		defer f.Close()
		for _, a := range f.Arches {
			if a.Cpu == cpu {
				return true
			}
		}
		return false
	}
	f, err := macho.Open(exe)
	if err != nil {
		return false
	}
	defer f.Close()
	return f.Cpu == cpu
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

// installStatus reads the install files: whether an install runs now, its progress, whether that
// progress has not moved for stuckAfter, and the error line of the last failed install.
func installStatus(env Env) (running bool, percent int, stuck bool, errLine string) {
	dir := env.browserDir()
	if lockHeld(filepath.Join(dir, lockFile)) {
		if st, err := os.Stat(filepath.Join(dir, progressFile)); err == nil && env.now().Sub(st.ModTime()) > stuckAfter {
			stuck = true
		}
		data, _ := os.ReadFile(filepath.Join(dir, progressFile))
		p, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || p < 0 {
			p = 0
		}
		return true, min(p, 100), stuck, ""
	}
	data, err := os.ReadFile(filepath.Join(dir, errorFile))
	if err != nil {
		return false, 0, false, ""
	}
	return false, 0, false, strings.TrimSpace(string(data))
}

// InstallState reports whether the pinned browser is installed, the progress of a running install,
// and the error of the last failed install (only while no install runs). It changes nothing.
func InstallState(env Env) (installed bool, percent int, err error) {
	if _, err := env.AppPath(); err == nil {
		return true, 100, nil
	} else if !errors.Is(err, ErrNotInstalled) {
		return false, 0, err
	}
	running, percent, _, line := installStatus(env)
	if running {
		return false, percent, nil
	}
	if line != "" {
		return false, 0, errors.New(line)
	}
	return false, 0, nil
}

// downloadSizeMb is the size the user hears before agreeing to the download.
const downloadSizeMb = 180

// needsDownloadAnswer asks the model to get the user's yes before the download starts.
type needsDownloadAnswer struct {
	NeedsDownload bool `json:"needsDownload"`
	SizeMb        int  `json:"sizeMb"`
}

// installAnswer is the open answer while neither the futmcp browser nor a browser of the user is
// there: the progress of a running install, the error code of a failed one (said once, then cleared;
// the detail stays out of the answer, because it can hold the home path), a new install started in a
// child when download is true, else needsDownload: the download starts only after the user said yes.
// An install whose progress has not moved for stuckAfter answers futmcp-install-stuck; its process is
// left alone, and its own deadline ends it.
func installAnswer(env Env, download bool) (any, error) {
	running, percent, stuck, line := installStatus(env)
	if stuck {
		return errorAnswer{Error: "futmcp-install-stuck"}, nil
	}
	if running {
		return downloadingAnswer{Downloading: true, Percent: percent}, nil
	}
	if line != "" {
		_ = os.Remove(filepath.Join(env.browserDir(), errorFile))
		code, _, _ := strings.Cut(line, ":")
		return errorAnswer{Error: code}, nil
	}
	if !download {
		return needsDownloadAnswer{NeedsDownload: true, SizeMb: downloadSizeMb}, nil
	}
	if err := StartInstallChild(env); err != nil {
		return nil, hidden("The futmcp browser download did not start.", err)
	}
	return downloadingAnswer{Downloading: true, Percent: 0}, nil
}

// StartInstallChild starts this same binary with --install through env.Start, which detaches it in
// its own session with no stdio. The child outlives the server, which a host may stop after every
// call, and writes nothing to the server's stdout.
func StartInstallChild(env Env) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return env.Start([]string{exe, "--install"})
}

// progress writes the .progress file, atomically and only when the value changes.
type progress struct {
	dir  string
	last int
}

func (p *progress) set(v int) {
	if v == p.last {
		return
	}
	p.last = v
	tmp := filepath.Join(p.dir, progressFile+".tmp")
	if os.WriteFile(tmp, []byte(strconv.Itoa(v)), 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(p.dir, progressFile))
	}
}

// RunInstall is the --install child. It takes the install lock (or returns ErrInstallRunning),
// downloads the pinned zip into .part, checks its sha256, unpacks it, renames the app to futmcp,
// signs it, and moves <revision>/futmcp.app into place last. On failure it deletes .part and
// writes one line to .error, which the next open reports.
func RunInstall(ie IEnv) error {
	env := ie.Env
	dir := env.browserDir()
	if err := os.MkdirAll(env.futmcpDir(), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(env.futmcpDir(), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// A few tries: an open call may hold the lock for a moment to read it.
	var lock *os.File
	for i := 0; i < 3 && lock == nil; i++ {
		f, got, err := tryLock(filepath.Join(dir, lockFile))
		if err != nil {
			return err
		}
		if got {
			lock = f
		} else {
			env.sleep(100 * time.Millisecond)
		}
	}
	if lock == nil {
		return ErrInstallRunning
	}
	defer lock.Close()

	builds := ie.Builds
	if builds == nil {
		builds = Pinned
	}
	b, ok := builds[ie.Arch]
	if !ok {
		return installFailed(dir, "futmcp-unsupported-cpu", fmt.Errorf("no Chromium build for %s", ie.Arch))
	}
	if _, err := appPath(env.Home, b, ie.Arch); err == nil {
		_ = os.Remove(filepath.Join(dir, errorFile))
		_ = os.Remove(filepath.Join(dir, progressFile))
		return nil
	}
	_ = os.Remove(filepath.Join(dir, errorFile))
	// The whole install has a deadline, so a hung tool or a stalled read can never hold the lock
	// forever: the run ends in .error, the lock is released, and the next open starts again.
	ctx, cancel := context.WithTimeout(context.Background(), ie.timeout())
	defer cancel()
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := installSteps(ctx, ie, dir, b)
		done <- result{code, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return installFailed(dir, r.code, r.err)
		}
		_ = os.RemoveAll(filepath.Join(dir, partDir))
		_ = os.Remove(filepath.Join(dir, progressFile))
		return nil
	case <-ctx.Done():
		return installFailed(dir, "futmcp-install-timeout", fmt.Errorf("the install took longer than %s", ie.timeout()))
	}
}

func (ie IEnv) timeout() time.Duration {
	if ie.Timeout > 0 {
		return ie.Timeout
	}
	return installTimeout
}

// installSteps does the work of RunInstall inside .part and returns the error code of a failure.
// It stops before each step once ctx is done, so a run that RunInstall gave up on changes nothing more.
func installSteps(ctx context.Context, ie IEnv, dir string, b Build) (string, error) {
	const failed = "futmcp-install-failed"
	timedOut := func() bool { return ctx.Err() != nil }
	part := filepath.Join(dir, partDir)
	// A run that stopped halfway (quit, sleep, lost Wi-Fi) left .part: start again from nothing.
	if err := os.RemoveAll(part); err != nil {
		return failed, err
	}
	if err := os.MkdirAll(part, 0o700); err != nil {
		return failed, err
	}
	prog := &progress{dir: dir, last: -1}
	prog.set(0)

	zip := filepath.Join(part, "chromium.zip")
	src := zipURL(b)
	report := func(p int) {
		if !timedOut() {
			prog.set(max(0, min(p, 100)) * 90 / 100)
		}
	}
	err := ie.Download(src, zip, report)
	if err != nil && !timedOut() {
		_ = os.Remove(zip)
		err = ie.Download(src, zip, report)
	}
	if err != nil {
		return "futmcp-download-failed", err
	}
	if timedOut() {
		return failed, ctx.Err()
	}
	sum, err := fileSHA256(zip)
	if err != nil {
		return "futmcp-download-failed", err
	}
	if !strings.EqualFold(sum, b.SHA256) {
		return "futmcp-download-checksum", fmt.Errorf("sha256 %s, want %s", sum, b.SHA256)
	}
	prog.set(92)

	unpacked := filepath.Join(part, "unpacked")
	if err := ie.Unzip(ctx, zip, unpacked); err != nil {
		return failed, err
	}
	if timedOut() {
		return failed, ctx.Err()
	}
	_ = os.Remove(zip)
	stage := filepath.Join(part, b.Revision)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return failed, err
	}
	app := filepath.Join(stage, "futmcp.app")
	if err := os.Rename(filepath.Join(unpacked, "chrome-mac", "Chromium.app"), app); err != nil {
		return failed, err
	}
	prog.set(95)
	if err := renameApp(ctx, ie, app); err != nil {
		return failed, err
	}
	if err := ie.Codesign(ctx, app); err != nil {
		return failed, fmt.Errorf("codesign: %w", err)
	}
	if timedOut() {
		return failed, ctx.Err()
	}
	prog.set(99)

	final := filepath.Join(dir, b.Revision)
	if err := os.RemoveAll(final); err != nil {
		return failed, err
	}
	if err := os.Rename(stage, final); err != nil {
		return failed, err
	}
	return "", nil
}

// renameApp gives the app our name, bundle id and icon. Assets.car and CFBundleIconName go, because
// macOS would show Chromium's icon from them instead of app.icns. All other files stay, Chromium's
// license and credits included.
func renameApp(ctx context.Context, ie IEnv, app string) error {
	for _, kv := range [][2]string{
		{"CFBundleName", "futmcp"},
		{"CFBundleDisplayName", "futmcp"},
		{"CFBundleIdentifier", "com.futmcp.browser"},
		{"CFBundleIconName", ""},
	} {
		if err := ie.Plist(ctx, app, kv[0], kv[1]); err != nil {
			return fmt.Errorf("plist %s: %w", kv[0], err)
		}
	}
	res := filepath.Join(app, "Contents", "Resources")
	if err := os.WriteFile(filepath.Join(res, "app.icns"), appIcon, 0o644); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(res, "Assets.car")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// installFailed deletes the partial files and writes the one-line error that open reports once.
func installFailed(dir, code string, cause error) error {
	_ = os.RemoveAll(filepath.Join(dir, partDir))
	_ = os.Remove(filepath.Join(dir, progressFile))
	line := code + ": " + strings.Join(strings.Fields(cause.Error()), " ")
	if len(line) > 300 {
		line = line[:300]
	}
	_ = os.WriteFile(filepath.Join(dir, errorFile), []byte(line), 0o600)
	return fmt.Errorf("%s: %w", code, cause)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// removeOldRevisions deletes the older revision folders next to app, after app has started once.
// It deletes only folders whose name is a number lower than the current revision: the Claude and the
// ChatGPT plugin each ship their own server and update at different times, and the newer one must not
// lose its browser to the older one. The files of a running install and anything else stay.
func removeOldRevisions(env Env, app string) {
	revDir := filepath.Dir(app)
	dir := filepath.Dir(revDir)
	if dir != env.browserDir() {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cur, err := strconv.ParseUint(filepath.Base(revDir), 10, 64)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !isRevision(e.Name()) {
			continue
		}
		if rev, err := strconv.ParseUint(e.Name(), 10, 64); err == nil && rev < cur {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func isRevision(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// lockStart takes the start lock, so that two open calls with no browser running start only one.
// It waits while another live process holds it; a lock left by a dead process is free at once.
func lockStart(env Env) (func(), error) {
	dir := env.browserDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, hidden(errFolder, err)
	}
	deadline := env.now().Add(startWait)
	for {
		f, got, err := tryLock(filepath.Join(dir, startLockFile))
		if err != nil {
			return nil, hidden(errFolder, err)
		}
		if got {
			return func() { f.Close() }, nil
		}
		if env.now().After(deadline) {
			return nil, errors.New("The futmcp browser did not start: another start is still running")
		}
		env.sleep(100 * time.Millisecond)
	}
}

// realDownload is the real IEnv.Download: a plain GET with the default proxy settings (or a file://
// copy). A download that receives no bytes for idleTimeout stops with an error.
func realDownload(src, dst string, progress func(int)) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	var body io.Reader
	var total int64
	if strings.HasPrefix(src, "file://") {
		u, err := url.Parse(src)
		if err != nil {
			return err
		}
		f, err := os.Open(u.Path)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		body, total = f, st.Size()
	} else {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = idleTimeout
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("HTTP %d from %s", resp.StatusCode, src)
		}
		timer := time.AfterFunc(idleTimeout, cancel)
		defer timer.Stop()
		body, total = &idleReader{r: resp.Body, timer: timer}, resp.ContentLength
	}
	buf := make([]byte, 256<<10)
	var written int64
	last := -1
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				return err
			}
			written += int64(n)
			if total > 0 {
				if p := int(written * 100 / total); p != last {
					last = p
					progress(p)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if total > 0 && written != total {
		return fmt.Errorf("download stopped at %d of %d bytes", written, total)
	}
	if last != 100 {
		progress(100)
	}
	return out.Close()
}

// idleReader restarts its timer on every read; when the timer fires, the request is cancelled.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	i.timer.Reset(idleTimeout)
	return n, err
}

// realUnzip unpacks with ditto, which keeps the framework symlinks and file modes.
func realUnzip(ctx context.Context, zip, dst string) error {
	return runTool(ctx, "/usr/bin/ditto", "-x", "-k", zip, dst)
}

// realPlist edits Contents/Info.plist with plutil. An empty value removes the key; a missing key is
// not an error.
func realPlist(ctx context.Context, app, key, value string) error {
	file := filepath.Join(app, "Contents", "Info.plist")
	if value == "" {
		if runTool(ctx, "/usr/bin/plutil", "-extract", key, "xml1", "-o", "-", file) != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil
		}
		return runTool(ctx, "/usr/bin/plutil", "-remove", key, file)
	}
	return runTool(ctx, "/usr/bin/plutil", "-replace", key, "-string", value, file)
}

// realCodesign signs the app ad-hoc, the whole bundle included.
func realCodesign(ctx context.Context, app string) error {
	return runTool(ctx, "/usr/bin/codesign", "--force", "--deep", "-s", "-", app)
}

// runTool runs one macOS tool. Its deadline comes from ctx, the install deadline, and is at most
// toolTimeout, so a hung ditto or codesign is killed when the install gives up.
func runTool(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(name), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// HostArch picks the Chromium build for this Mac. A host that runs under Rosetta starts the universal
// server as amd64 on Apple Silicon, so hw.optional.arm64 = 1 wins over GOARCH. sysctl returns the value
// of a sysctl name, or an error when the name does not exist (as on Intel).
func HostArch(goarch string, sysctl func(name string) (string, error)) string {
	if v, err := sysctl("hw.optional.arm64"); err == nil && strings.TrimSpace(v) == "1" {
		return "arm64"
	}
	return goarch
}

// realSysctl reads one sysctl value with /usr/sbin/sysctl -n.
func realSysctl(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", name).Output()
	return strings.TrimSpace(string(out)), err
}
