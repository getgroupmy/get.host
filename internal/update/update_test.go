package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

func TestReleaseOfAndNewer(t *testing.T) {
	for _, c := range []struct {
		in, rel string
		exact   bool
	}{
		{"v0.2.0", "0.2.0", true}, {"0.2.0", "0.2.0", true}, {"v0.2.0-3-gabc1234", "0.2.0", false},
		{"v0.2.0-dirty", "0.2.0", false}, {"16bd054", "", false}, {"dev", "", false}, {"", "", false},
	} {
		if rel, exact := ReleaseOf(c.in); rel != c.rel || exact != c.exact {
			t.Errorf("ReleaseOf(%q) = %q, %v", c.in, rel, exact)
		}
	}
	for _, c := range []struct {
		release, current  string
		newer, comparable bool
	}{
		{"0.2.0", "v0.1.0", true, true},
		{"0.2.0", "0.2.0", false, true},
		{"0.2.0", "v0.2.0-4-gabc", false, true}, // built after the tag: ahead of it
		{"0.2.0", "v0.1.9-4-gabc", true, true},
		{"0.10.0", "v0.9.0", true, true},
		{"0.1.0", "v0.2.0", false, true},
		{"0.2.0", "16bd054", true, false},
		{"0.2.0", "dev", true, false},
		{"0.2.0-rc1", "v0.1.0", false, true}, // not a release GET.host installs
	} {
		newer, comparable := Newer(c.release, c.current)
		if newer != c.newer || comparable != c.comparable {
			t.Errorf("Newer(%q, %q) = %v, %v; want %v, %v", c.release, c.current, newer, comparable, c.newer, c.comparable)
		}
	}
}

// fakeGitHub serves a release the way GitHub does: the API's answer, the binary and SHA256SUMS.
type fakeGitHub struct {
	*httptest.Server
	mu      sync.Mutex
	tag     string
	binary  []byte
	sums    string // "" makes one from binary
	status  int    // of the API; 0 is 200
	asked   int
	pre     bool
	noAsset bool
}

func newFakeGitHub(t *testing.T, tag string, binary []byte) *fakeGitHub {
	f := &fakeGitHub{tag: tag, binary: binary}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/repos/" + DefaultRepo + "/releases/latest":
			f.asked++
			if r.Header.Get("User-Agent") == "" {
				http.Error(w, "GitHub wants a User-Agent", 403)
				return
			}
			if f.status != 0 {
				w.WriteHeader(f.status)
				return
			}
			assets := []map[string]string{{"name": "SHA256SUMS", "browser_download_url": f.URL + "/dl/SHA256SUMS"}}
			if !f.noAsset {
				assets = append(assets, map[string]string{"name": AssetName("linux", "amd64"), "browser_download_url": f.URL + "/dl/bin"})
			}
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": f.tag, "body": "### Added\n- things", "html_url": "https://github.com/x/releases/" + f.tag,
				"published_at": "2026-12-20T10:00:00Z", "prerelease": f.pre, "assets": assets,
			})
		case "/dl/bin":
			w.Write(f.binary)
		case "/dl/SHA256SUMS":
			sums := f.sums
			if sums == "" {
				sum := sha256.Sum256(f.binary)
				sums = "0000000000000000000000000000000000000000000000000000000000000000  gethost-darwin-arm64\n" +
					hex.EncodeToString(sum[:]) + "  " + AssetName("linux", "amd64") + "\n"
			}
			fmt.Fprint(w, sums)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// script is a stand-in binary: it answers "version" the way gethost does.
func script(version string) []byte {
	return []byte("#!/bin/sh\necho gethost " + version + "\n")
}

// installed makes a running "binary" in a folder of its own and an Updater for it, on a Linux run by
// systemd.
func installed(t *testing.T, current string, gh *fakeGitHub) *Updater {
	dir := t.TempDir()
	exe := filepath.Join(dir, "gethost")
	if err := os.WriteFile(exe, script(current), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Updater{
		Current: current, API: gh.URL, Exe: exe, GOOS: "linux", GOARCH: "amd64",
		Getenv: func(k string) string {
			if k == "INVOCATION_ID" {
				return "abc"
			}
			return ""
		},
		Stat: func(p string) (os.FileInfo, error) { return nil, os.ErrNotExist },
	}
}

func filesIn(t *testing.T, dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestCheckFindsTheNewestRelease(t *testing.T) {
	gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	u := installed(t, "v0.1.0", gh)
	if s := u.Status(); s.CheckedAt != nil || s.Latest != nil || s.Available {
		t.Fatalf("before a check: %+v", s)
	}
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := u.Status()
	if !s.Available || s.Latest.Version != "0.2.0" || s.Latest.Notes != "### Added\n- things" || !s.ReleaseBuild || s.Reason != "" || s.CheckedAt == nil {
		t.Fatalf("status: %+v", s)
	}

	gh.mu.Lock()
	gh.status = 404 // no release published yet
	gh.mu.Unlock()
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := u.Status(); s.Latest != nil || s.Available {
		t.Fatalf("without releases: %+v", s)
	}

	gh.mu.Lock()
	gh.status, gh.pre = 0, true
	gh.mu.Unlock()
	if err := u.Check(context.Background()); err == nil || u.Status().CheckError == "" {
		t.Fatal("a pre-release was taken")
	}
}

func TestInstallReplacesTheBinaryAndKeepsTheOneBefore(t *testing.T) {
	gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	u := installed(t, "v0.1.0", gh)
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, err := u.Install(context.Background())
	if err != nil || v != "0.2.0" {
		t.Fatalf("Install = %q, %v", v, err)
	}
	if got, _ := os.ReadFile(u.Exe); string(got) != string(script("v0.2.0")) {
		t.Fatalf("the binary is %q", got)
	}
	if got, _ := os.ReadFile(u.Exe + ".previous"); string(got) != string(script("v0.1.0")) {
		t.Fatalf("the binary before is %q", got)
	}
	if fi, _ := os.Stat(u.Exe); fi.Mode().Perm()&0o111 == 0 {
		t.Fatal("the new binary cannot be run")
	}
	if files := filesIn(t, filepath.Dir(u.Exe)); len(files) != 2 {
		t.Fatalf("left behind: %v", files)
	}
}

func TestInstallChangesNothingWhenTheDownloadIsWrong(t *testing.T) {
	for name, spoil := range map[string]func(*fakeGitHub){
		"checksum differs": func(f *fakeGitHub) {
			f.sums = strings.Repeat("ab", 32) + "  " + AssetName("linux", "amd64") + "\n"
		},
		"no checksum for this system": func(f *fakeGitHub) {
			f.sums = strings.Repeat("ab", 32) + "  gethost-darwin-arm64\n"
		},
		"binary of another version":  func(f *fakeGitHub) { f.binary = script("v0.3.0") },
		"binary that does not start": func(f *fakeGitHub) { f.binary = []byte("#!/bin/sh\nexit 3\n") },
		"no binary for this system":  func(f *fakeGitHub) { f.noAsset = true },
	} {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
			spoil(gh)
			u := installed(t, "v0.1.0", gh)
			if err := u.Check(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := u.Install(context.Background()); err == nil {
				t.Fatal("installed")
			}
			if got, _ := os.ReadFile(u.Exe); string(got) != string(script("v0.1.0")) {
				t.Fatalf("the binary was changed: %q", got)
			}
			if files := filesIn(t, filepath.Dir(u.Exe)); len(files) != 1 {
				t.Fatalf("left behind: %v", files)
			}
			if u.Status().InstallError == "" {
				t.Fatal("the failure is not shown")
			}
		})
	}
}

func TestInstallOnlyWhatIsNewer(t *testing.T) {
	gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	for _, current := range []string{"v0.2.0", "v0.3.0", "v0.2.0-5-gabc"} {
		u := installed(t, current, gh)
		u.Check(context.Background())
		if _, err := u.Install(context.Background()); err == nil {
			t.Errorf("%s was replaced by 0.2.0", current)
		}
	}
	// a build that is no release cannot be compared: installing is left to whoever clicks
	u := installed(t, "16bd054", gh)
	u.Check(context.Background())
	if v, err := u.Install(context.Background()); err != nil || v != "0.2.0" {
		t.Errorf("Install over a commit build = %q, %v", v, err)
	}
}

func TestReason(t *testing.T) {
	gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	env := map[string]string{}
	u := installed(t, "v0.1.0", gh)
	u.Getenv = func(k string) string { return env[k] }
	if r := u.Reason(); !strings.Contains(r, "systemd") {
		t.Errorf("Linux without systemd: %q", r)
	}
	env["INVOCATION_ID"] = "x"
	if r := u.Reason(); r != "" {
		t.Errorf("Linux under systemd: %q", r)
	}
	u.GOOS = "darwin"
	env["XPC_SERVICE_NAME"] = "0" // what a Terminal window has
	if r := u.Reason(); !strings.Contains(r, "launchd") {
		t.Errorf("Mac outside launchd: %q", r)
	}
	env["XPC_SERVICE_NAME"] = LaunchdLabel
	if r := u.Reason(); r != "" {
		t.Errorf("Mac under launchd: %q", r)
	}
	u.Stat = func(p string) (os.FileInfo, error) {
		if p == "/.dockerenv" {
			return os.Stat(".")
		}
		return nil, os.ErrNotExist
	}
	if r := u.Reason(); !strings.Contains(r, "container") {
		t.Errorf("in a container: %q", r)
	}
	u.Stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	u.GOOS = "freebsd"
	if r := u.Reason(); r == "" {
		t.Error("FreeBSD can update")
	}
	// the API and the loop refuse as well
	gh2 := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	u2 := installed(t, "v0.1.0", gh2)
	u2.Getenv = func(string) string { return "" }
	u2.Check(context.Background())
	if _, err := u2.Install(context.Background()); err == nil || !strings.Contains(err.Error(), "systemd") {
		t.Errorf("Install without systemd: %v", err)
	}
}

func TestOneInstallAtATime(t *testing.T) {
	gh := newFakeGitHub(t, "v0.2.0", script("v0.2.0"))
	block := make(chan struct{})
	gh.Config.Handler = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/dl/bin" {
				<-block
			}
			next.ServeHTTP(w, r)
		})
	}(gh.Config.Handler)
	u := installed(t, "v0.1.0", gh)
	u.Check(context.Background())
	done := make(chan error)
	go func() { _, err := u.Install(context.Background()); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for !u.Status().Installing {
		if time.Now().After(deadline) {
			t.Fatal("never installing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := u.Install(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("second install: %v", err)
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------- the background loop

type autoRig struct {
	*Auto
	gh        *fakeGitHub
	notes     []string
	restarted int
	idle      bool
	now       time.Time
}

func newAutoRig(t *testing.T, current string) *autoRig {
	st, err := store.Open(filepath.Join(t.TempDir(), "gethost.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	r := &autoRig{gh: newFakeGitHub(t, "v0.2.0", script("v0.2.0")), idle: true,
		now: time.Date(2026, 12, 21, DefaultHour, 5, 0, 0, time.Local)}
	r.Auto = &Auto{
		Updater: installed(t, current, r.gh), Store: st,
		Idle:    func() bool { return r.idle },
		Restart: func() { r.restarted++ },
		Notify:  func(event, title, msg string) { r.notes = append(r.notes, event+": "+title+": "+msg) },
		Now:     func() time.Time { return r.now },
	}
	return r
}

func (r *autoRig) asked() int {
	r.gh.mu.Lock()
	defer r.gh.mu.Unlock()
	return r.gh.asked
}

func TestOffAsksNobody(t *testing.T) {
	r := newAutoRig(t, "v0.1.0")
	r.Store.SetSetting(SettingMode, "off")
	r.tick(context.Background())
	if r.asked() != 0 || len(r.notes) != 0 || r.restarted != 0 {
		t.Fatalf("asked %d, notes %v, restarted %d", r.asked(), r.notes, r.restarted)
	}
}

func TestNotifyTellsOnceAndInstallsNothing(t *testing.T) {
	r := newAutoRig(t, "v0.1.0") // the default is "notify"
	for i := 0; i < 3; i++ {
		r.tick(context.Background())
		r.now = r.now.Add(7 * time.Hour)
	}
	if r.asked() != 3 {
		t.Errorf("GitHub was asked %d times in 21 hours", r.asked())
	}
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "0.2.0 is available") {
		t.Errorf("notes: %v", r.notes)
	}
	if r.restarted != 0 {
		t.Error("restarted")
	}
	if got, _ := os.ReadFile(r.Updater.Exe); string(got) != string(script("v0.1.0")) {
		t.Error("installed without being asked to")
	}
}

func TestAutoInstallsAtItsHourWhenNothingRuns(t *testing.T) {
	r := newAutoRig(t, "v0.1.0")
	r.Store.SetSetting(SettingMode, "auto")
	r.now = r.now.Add(-2 * time.Hour) // not the hour
	r.tick(context.Background())
	if r.restarted != 0 || len(r.notes) != 1 || !strings.Contains(r.notes[0], fmt.Sprintf("installed at %02d:00", DefaultHour)) {
		t.Fatalf("before the hour: restarted %d, notes %v", r.restarted, r.notes)
	}
	r.now = r.now.Add(2 * time.Hour)
	r.idle = false // a deployment runs
	r.tick(context.Background())
	if r.restarted != 0 {
		t.Fatal("restarted during a deployment")
	}
	r.idle = true
	r.tick(context.Background())
	if r.restarted != 1 {
		t.Fatal("not installed at its hour")
	}
	if got, _ := os.ReadFile(r.Updater.Exe); string(got) != string(script("v0.2.0")) {
		t.Fatal("the binary was not replaced")
	}
	if r.Store.Setting(settingPending, "") != "0.2.0" {
		t.Fatal("the next start cannot tell what was installed")
	}
	if r.asked() != 1 {
		t.Errorf("GitHub was asked %d times within an hour", r.asked())
	}
}

func TestAutoLeavesBuildsThatAreNoRelease(t *testing.T) {
	r := newAutoRig(t, "16bd054")
	r.Store.SetSetting(SettingMode, "auto")
	r.tick(context.Background())
	if r.restarted != 0 || len(r.notes) != 1 {
		t.Fatalf("restarted %d, notes %v", r.restarted, r.notes)
	}
}

func TestAFailedAutoInstallIsToldOnceAndTriedOnceADay(t *testing.T) {
	r := newAutoRig(t, "v0.1.0")
	r.Store.SetSetting(SettingMode, "auto")
	r.gh.mu.Lock()
	r.gh.binary = script("v9.9.9")
	r.gh.mu.Unlock()
	r.tick(context.Background())
	r.now = r.now.Add(10 * time.Minute)
	r.tick(context.Background())
	failed := 0
	for _, n := range r.notes {
		if strings.Contains(n, "could not be installed") {
			failed++
		}
	}
	if failed != 1 || r.restarted != 0 {
		t.Fatalf("notes %v, restarted %d", r.notes, r.restarted)
	}
	if got := r.Updater.Status().InstallError; got == "" {
		t.Error("the failure is not shown")
	}
}

func TestTheNextStartSaysWhetherTheUpdateRuns(t *testing.T) {
	r := newAutoRig(t, "v0.2.0")
	r.Installed("0.2.0")
	r.Started()
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "0.2.0 is running") {
		t.Fatalf("notes: %v", r.notes)
	}
	r.Started() // once only
	if len(r.notes) != 1 {
		t.Fatalf("told twice: %v", r.notes)
	}

	r2 := newAutoRig(t, "v0.1.0")
	r2.Installed("0.2.0")
	r2.Started()
	if len(r2.notes) != 1 || !strings.Contains(r2.notes[0], "did not start") {
		t.Fatalf("notes: %v", r2.notes)
	}
}

func TestMode(t *testing.T) {
	r := newAutoRig(t, "v0.1.0")
	if m, h := Mode(r.Store); m != DefaultMode || h != DefaultHour {
		t.Errorf("defaults: %s %d", m, h)
	}
	r.Store.SetSetting(SettingMode, "weird")
	r.Store.SetSetting(SettingHour, "25")
	if m, h := Mode(r.Store); m != DefaultMode || h != DefaultHour {
		t.Errorf("nonsense: %s %d", m, h)
	}
	r.Store.SetSetting(SettingMode, "auto")
	r.Store.SetSetting(SettingHour, "0")
	if m, h := Mode(r.Store); m != "auto" || h != 0 {
		t.Errorf("auto at midnight: %s %d", m, h)
	}
}

func TestAFailedCheckIsTriedAgainAfterAnHour(t *testing.T) {
	r := newAutoRig(t, "v0.1.0")
	r.gh.mu.Lock()
	r.gh.status = 502
	r.gh.mu.Unlock()
	r.tick(context.Background())
	r.now = r.now.Add(20 * time.Minute)
	r.tick(context.Background())
	if r.asked() != 1 {
		t.Fatalf("asked %d times in 20 minutes", r.asked())
	}
	r.now = r.now.Add(45 * time.Minute)
	r.tick(context.Background())
	if r.asked() != 2 {
		t.Fatalf("asked %d times after an hour", r.asked())
	}
	if r.Updater.Status().CheckError == "" {
		t.Error("the failure is not shown")
	}
}
