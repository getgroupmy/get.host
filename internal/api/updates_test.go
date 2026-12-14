package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/update"
)

func TestTheChangelogIsServedToWhoeverIsSignedIn(t *testing.T) {
	h := newHarness(t)
	h.client().do("GET", "/api/changelog", nil).want(401)
	l := h.signedIn(false).do("GET", "/api/changelog", nil).want(200).list()
	if len(l) == 0 || l[0]["version"] == "" || l[0]["date"] == "" || l[0]["notes"] == "" {
		t.Fatalf("changelog: %v", l)
	}
	for _, e := range l {
		if e["version"] == "Unreleased" {
			t.Fatal("the Unreleased section is shown")
		}
	}
}

// updatesRig gives the harness an updater that finds GET.host 0.2.0 on a stand-in for GitHub.
type updatesRig struct {
	exe       string
	idle      atomic.Bool
	restarted atomic.Int32
}

func withUpdates(t *testing.T, h *harness) *updatesRig {
	newBin := []byte("#!/bin/sh\necho gethost v0.2.0\n")
	sum := sha256.Sum256(newBin)
	name := update.AssetName("linux", "amd64")
	var gh *httptest.Server
	gh = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + update.DefaultRepo + "/releases/latest":
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0", "body": "### Added\n- more", "html_url": "https://example.com/v0.2.0",
				"assets": []map[string]string{
					{"name": name, "browser_download_url": gh.URL + "/bin"},
					{"name": "SHA256SUMS", "browser_download_url": gh.URL + "/sums"},
				},
			})
		case "/bin":
			w.Write(newBin)
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), name)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)
	rig := &updatesRig{exe: filepath.Join(t.TempDir(), "gethost")}
	rig.idle.Store(true)
	if err := os.WriteFile(rig.exe, []byte("#!/bin/sh\necho gethost v0.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.api.Version = "v0.1.0"
	h.api.Updates = &update.Auto{
		Updater: &update.Updater{
			Current: "v0.1.0", API: gh.URL, Exe: rig.exe, GOOS: "linux", GOARCH: "amd64",
			Getenv: func(k string) string {
				if k == "INVOCATION_ID" {
					return "x"
				}
				return ""
			},
			Stat: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		},
		Store:   h.st,
		Idle:    rig.idle.Load,
		Restart: func() { rig.restarted.Add(1) },
		Notify:  func(string, string, string) {},
	}
	return rig
}

func TestUpdatesAreCheckedAndInstalledByAnAdmin(t *testing.T) {
	h := newHarness(t)
	rig := withUpdates(t, h)
	user, admin := h.signedIn(false), h.signedIn(true)

	s := user.do("GET", "/api/updates", nil).want(200).object()
	if s["current"] != "v0.1.0" || s["mode"] != "notify" || s["hour"] != float64(update.DefaultHour) || s["available"] != false || s["checked_at"] != nil {
		t.Fatalf("before a check: %v", s)
	}
	user.do("POST", "/api/updates/check", nil).want(403)
	user.do("POST", "/api/updates/install", nil).want(403)

	s = admin.do("POST", "/api/updates/check", nil).want(200).object()
	latest, _ := s["latest"].(map[string]any)
	if s["available"] != true || latest["version"] != "0.2.0" || latest["notes"] != "### Added\n- more" || s["reason"] != nil {
		t.Fatalf("after a check: %v", s)
	}

	rig.idle.Store(false)
	if msg := admin.do("POST", "/api/updates/install", nil).want(409).errorText(); !strings.Contains(msg, "running") {
		t.Fatalf("while busy: %q", msg)
	}
	rig.idle.Store(true)
	if got := admin.do("POST", "/api/updates/install", nil).want(200).object(); got["version"] != "0.2.0" {
		t.Fatalf("install: %v", got)
	}
	if b, _ := os.ReadFile(rig.exe); !strings.Contains(string(b), "v0.2.0") {
		t.Fatalf("the binary is %q", b)
	}
	deadline := time.Now().Add(5 * time.Second)
	for rig.restarted.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("GET.host was not restarted")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.st.Setting("update_pending", "") != "0.2.0" {
		t.Fatal("the next start cannot report on the update")
	}
	log, _ := h.st.AuditLog(10)
	found := false
	for _, e := range log {
		if e.Action == "update GET.host" && e.Target == "v0.1.0 → v0.2.0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("not in the audit log: %+v", log)
	}
}

func TestUpdateSettings(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	admin.do("PUT", "/api/settings", map[string]string{"updates": "auto", "update_hour": "03"}).want(200)
	s := admin.do("GET", "/api/settings", nil).want(200).object()
	if s["updates"] != "auto" || s["update_hour"] != "3" || s["notify_update"] != "1" {
		t.Fatalf("settings: %v", s)
	}
	if m, hour := update.Mode(h.st); m != "auto" || hour != 3 {
		t.Fatalf("the loop reads %s at %d", m, hour)
	}
	for _, bad := range []map[string]string{{"updates": "sometimes"}, {"update_hour": "24"}, {"update_hour": "-1"}, {"update_hour": "four"}} {
		admin.do("PUT", "/api/settings", bad).want(400)
	}
	admin.do("PUT", "/api/settings", map[string]string{"updates": "off"}).want(200)
	if s := admin.do("GET", "/api/updates", nil).want(200).object(); s["mode"] != "off" {
		t.Fatalf("updates: %v", s)
	}
}

func TestWithoutAnUpdaterTheDashboardSaysSo(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	if s := admin.do("GET", "/api/updates", nil).want(200).object(); s["reason"] == nil || s["available"] != false {
		t.Fatalf("updates: %v", s)
	}
	admin.do("POST", "/api/updates/check", nil).want(503)
	admin.do("POST", "/api/updates/install", nil).want(503)
}
