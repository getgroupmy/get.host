// Package update finds new releases of GET.host on GitHub and installs them.
//
// A release carries a binary per system (gethost-darwin-arm64, gethost-linux-amd64, …) and SHA256SUMS.
// Installing one downloads the binary for this machine next to the running one, checks it against
// SHA256SUMS, makes sure it starts and names the release's version, keeps the running binary as
// gethost.previous and puts the new one in its place. GET.host then stops, and the service that
// started it (launchd on a Mac, systemd on Linux) starts the new binary.
package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getgroupmy/get.host/internal/changelog"
)

const (
	// DefaultRepo is where releases are published.
	DefaultRepo = "getgroupmy/get.host"
	// DefaultAPI is GitHub's API.
	DefaultAPI = "https://api.github.com"
	// LaunchdLabel is the label of the launchd agent scripts/install-macos.sh writes.
	LaunchdLabel = "host.get.gethost"

	maxBinary = 256 << 20 // a release binary is around 20 MB
	maxSums   = 64 << 10
	maxAPI    = 4 << 20
)

// Release is a published version.
type Release struct {
	Version   string            `json:"version"` // "0.2.0"
	Tag       string            `json:"tag"`     // "v0.2.0"
	Notes     string            `json:"notes"`   // Markdown, the version's CHANGELOG.md section
	URL       string            `json:"url"`     // the release's page
	Published time.Time         `json:"published_at"`
	Assets    map[string]string `json:"-"` // file name -> download address
}

// Updater knows the running version and the newest release, and installs that.
type Updater struct {
	Current string // the version of the running binary, as built in ("0.1.0", "v0.1.0-3-gabc", "dev")
	Repo    string // owner/name; DefaultRepo when empty
	API     string // DefaultAPI when empty
	Client  *http.Client

	// Exe is the binary to replace; the running one when empty.
	Exe string
	// Getenv and Stat stand in for os.Getenv and os.Stat in tests.
	Getenv func(string) string
	Stat   func(string) (os.FileInfo, error)
	GOOS   string
	GOARCH string

	mu         sync.Mutex
	latest     *Release
	checked    time.Time
	checkErr   string
	installing bool
	installErr string
}

// Status is what the dashboard shows.
type Status struct {
	Current string   `json:"current"`
	Latest  *Release `json:"latest"`
	// Available: Latest is newer than what runs (or what runs is no release and cannot be compared).
	Available bool `json:"available"`
	// ReleaseBuild: what runs is a release, or built from one; only such a build updates by itself.
	ReleaseBuild bool       `json:"release_build"`
	CheckedAt    *time.Time `json:"checked_at"`
	CheckError   string     `json:"check_error,omitempty"`
	// Reason says why this installation cannot install updates itself; empty when it can.
	Reason       string `json:"reason,omitempty"`
	Installing   bool   `json:"installing"`
	InstallError string `json:"install_error,omitempty"`
}

var versionRe = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(.*)$`)

// ReleaseOf returns the X.Y.Z a version starts with ("v0.2.0-3-gabc" → "0.2.0"), and whether it is
// exactly that release: built from its tag, with nothing after it.
func ReleaseOf(v string) (release string, exact bool) {
	m := versionRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return "", false
	}
	return m[1], m[2] == ""
}

// Newer reports whether the release is newer than the running version, and whether the two could be
// compared at all: a build that is not from a release ("dev", a bare commit) cannot be.
func Newer(release, current string) (newer, comparable bool) {
	r, exact := ReleaseOf(release)
	if r == "" || !exact {
		return false, true
	}
	c, _ := ReleaseOf(current)
	if c == "" {
		return true, false
	}
	// a build after a tag ("0.2.0-3-gabc") is ahead of that release, so only a later one is newer
	return changelog.Compare(r, c) > 0, true
}

func (u *Updater) getenv(k string) string {
	if u.Getenv != nil {
		return u.Getenv(k)
	}
	return os.Getenv(k)
}

func (u *Updater) stat(p string) (os.FileInfo, error) {
	if u.Stat != nil {
		return u.Stat(p)
	}
	return os.Stat(p)
}

func (u *Updater) goos() string {
	if u.GOOS != "" {
		return u.GOOS
	}
	return runtime.GOOS
}

func (u *Updater) goarch() string {
	if u.GOARCH != "" {
		return u.GOARCH
	}
	return runtime.GOARCH
}

func (u *Updater) client() *http.Client {
	if u.Client != nil {
		return u.Client
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (u *Updater) exe() (string, error) {
	p := u.Exe
	if p == "" {
		var err error
		if p, err = os.Executable(); err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(p)
}

// AssetName is the file of a release that holds the binary for a system.
func AssetName(goos, goarch string) string { return "gethost-" + goos + "-" + goarch }

// Reason says why this installation cannot replace its own binary, or "" when it can: something has to
// start GET.host again once it stopped, and the binary's folder has to be writable.
func (u *Updater) Reason() string {
	for _, f := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := u.stat(f); err == nil {
			return "GET.host runs in a container: update it by pulling the new image and creating the container again."
		}
	}
	switch u.goos() {
	case "darwin":
		// launchd gives the jobs it starts their label in XPC_SERVICE_NAME
		if u.getenv("XPC_SERVICE_NAME") != LaunchdLabel {
			return "GET.host was not started by its launchd agent, which would start it again after an update: run it through scripts/install-macos.sh, or update with the installer."
		}
	case "linux":
		// systemd gives every service it starts an INVOCATION_ID
		if u.getenv("INVOCATION_ID") == "" {
			return "GET.host was not started by systemd, which would start it again after an update: run it through scripts/install-linux.sh, or update with the installer."
		}
	default:
		return "Updates are installed by GET.host itself only on macOS and Linux."
	}
	exe, err := u.exe()
	if err != nil {
		return "The running binary cannot be found: " + err.Error()
	}
	if err := syscall.Access(filepath.Dir(exe), 2 /* W_OK */); err != nil {
		return fmt.Sprintf("GET.host cannot write to %s, where its binary is.", filepath.Dir(exe))
	}
	return ""
}

// Status returns what is known; it does not ask GitHub.
func (u *Updater) Status() Status {
	u.mu.Lock()
	s := Status{Current: u.Current, Latest: u.latest, CheckError: u.checkErr, Installing: u.installing, InstallError: u.installErr}
	if !u.checked.IsZero() {
		t := u.checked
		s.CheckedAt = &t
	}
	u.mu.Unlock()
	rel, _ := ReleaseOf(u.Current)
	s.ReleaseBuild = rel != ""
	if s.Latest != nil {
		s.Available, _ = Newer(s.Latest.Version, u.Current)
	}
	s.Reason = u.Reason()
	return s
}

// Check asks GitHub for the newest release.
func (u *Updater) Check(ctx context.Context) error {
	rel, err := u.fetchLatest(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checked = time.Now()
	if err != nil {
		u.checkErr = err.Error()
		return err
	}
	u.checkErr = ""
	u.latest = rel
	return nil
}

// CheckedAt is when GitHub was last asked; zero before the first time.
func (u *Updater) CheckedAt() time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.checked
}

func (u *Updater) fetchLatest(ctx context.Context) (*Release, error) {
	api, repo := u.API, u.Repo
	if api == "" {
		api = DefaultAPI
	}
	if repo == "" {
		repo = DefaultRepo
	}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(api, "/")+"/repos/"+repo+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "GET.host")
	res, err := u.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not ask GitHub for releases: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil // no release published yet
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s when asked for the newest release", res.Status)
	}
	var body struct {
		Tag       string    `json:"tag_name"`
		Body      string    `json:"body"`
		URL       string    `json:"html_url"`
		Published time.Time `json:"published_at"`
		Draft     bool      `json:"draft"`
		Pre       bool      `json:"prerelease"`
		Assets    []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAPI)).Decode(&body); err != nil {
		return nil, fmt.Errorf("could not read GitHub's answer: %w", err)
	}
	v, exact := ReleaseOf(body.Tag)
	if v == "" || !exact || body.Draft || body.Pre {
		return nil, fmt.Errorf("the newest release, %q, is not a version GET.host installs", body.Tag)
	}
	rel := &Release{Version: v, Tag: body.Tag, Notes: body.Body, URL: body.URL, Published: body.Published, Assets: map[string]string{}}
	for _, a := range body.Assets {
		rel.Assets[a.Name] = a.URL
	}
	return rel, nil
}

// ErrBusy means an installation is already under way.
var ErrBusy = errors.New("an update is already being installed")

// Install puts the newest known release in place of the running binary and returns its version. The
// caller then stops GET.host so that its service starts the new binary.
func (u *Updater) Install(ctx context.Context) (string, error) {
	u.mu.Lock()
	if u.installing {
		u.mu.Unlock()
		return "", ErrBusy
	}
	u.installing = true
	rel := u.latest
	u.mu.Unlock()
	version, err := u.install(ctx, rel)
	u.mu.Lock()
	u.installing = false
	u.installErr = ""
	if err != nil {
		u.installErr = err.Error()
	}
	u.mu.Unlock()
	return version, err
}

func (u *Updater) install(ctx context.Context, rel *Release) (string, error) {
	if rel == nil {
		return "", errors.New("no release is known yet: check for updates first")
	}
	if newer, _ := Newer(rel.Version, u.Current); !newer {
		return "", fmt.Errorf("GET.host %s is not newer than what runs (%s)", rel.Version, u.Current)
	}
	if reason := u.Reason(); reason != "" {
		return "", errors.New(reason)
	}
	name := AssetName(u.goos(), u.goarch())
	binURL, sumsURL := rel.Assets[name], rel.Assets["SHA256SUMS"]
	if binURL == "" || sumsURL == "" {
		return "", fmt.Errorf("release %s has no %s with its checksum", rel.Tag, name)
	}
	exe, err := u.exe()
	if err != nil {
		return "", err
	}
	want, err := u.checksum(ctx, sumsURL, name)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".gethost-update-*")
	if err != nil {
		return "", err
	}
	placed := false
	defer func() {
		if !placed {
			os.Remove(tmp.Name())
		}
	}()
	got, err := u.download(ctx, binURL, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("the download of %s does not match its checksum in SHA256SUMS: nothing was changed", name)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return "", err
	}
	// it has to start on this machine and be the version it claims to be
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, tmp.Name(), "version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("the new binary does not start on this machine (%v): nothing was changed", err)
	}
	if fields := strings.Fields(string(out)); len(fields) < 2 || strings.TrimPrefix(fields[1], "v") != rel.Version {
		return "", fmt.Errorf("the new binary says it is %q, not %s: nothing was changed", strings.TrimSpace(string(out)), rel.Version)
	}
	// keep the running binary, to go back by hand if the new one misbehaves
	prev := exe + ".previous"
	os.Remove(prev)
	if err := os.Link(exe, prev); err != nil {
		if err := copyFile(exe, prev); err != nil {
			return "", fmt.Errorf("could not keep the running binary as %s: %w", prev, err)
		}
	}
	// a rename replaces the file in one step: there is never a moment without a binary
	if err := os.Rename(tmp.Name(), exe); err != nil {
		return "", err
	}
	placed = true
	return rel.Version, nil
}

func (u *Updater) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "GET.host")
	res, err := u.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("download failed: %s answered %s", req.URL.Host, res.Status)
	}
	return res, nil
}

// checksum reads the SHA-256 of one file from a SHA256SUMS list ("<hex>  <name>" per line).
func (u *Updater) checksum(ctx context.Context, url, name string) (string, error) {
	res, err := u.get(ctx, url)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(io.LimitReader(res.Body, maxSums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			if _, err := hex.DecodeString(f[0]); err == nil {
				return strings.ToLower(f[0]), nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("SHA256SUMS of the release lists no checksum for %s", name)
}

func (u *Updater) download(ctx context.Context, url string, to io.Writer) (string, error) {
	res, err := u.get(ctx, url)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(to, h), io.LimitReader(res.Body, maxBinary+1))
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	if n > maxBinary {
		return "", errors.New("the download is larger than any GET.host binary: nothing was changed")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
