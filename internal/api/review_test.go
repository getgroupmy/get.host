package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

// remoteServer adds a server reached over SSH and returns its uuid.
func (c *client) remoteServer(name, host string, port int, user string) string {
	c.h.t.Helper()
	key := c.do("POST", "/api/keys", map[string]string{"name": "key-" + name}).want(201).object()["uuid"]
	sv := c.do("POST", "/api/servers", map[string]any{"name": name, "host": host, "port": port, "user": user, "key_uuid": key}).want(201).object()
	return sv["uuid"].(string)
}

// The wildcard domain points at one machine. An application on another server must not get a
// name under it: that name would lead to the wrong machine.
func TestWildcardDomainIsForTheServerItPointsAt(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	c.do("PUT", "/api/settings", map[string]string{"wildcard_domain": "*.apps.example.com"}).want(200)
	byAddress := c.remoteServer("vps", "203.0.113.7", 22, "root")
	byName := c.remoteServer("box", "box.example.net", 22, "root")
	create := func(name, server string) string {
		t.Helper()
		body := map[string]any{
			"kind": "application", "name": name, "generate_domain": true,
			"config": map[string]any{"source": "image", "image": "nginx:alpine"},
		}
		if server != "" {
			body["server_uuid"] = server
		}
		o := c.do("POST", "/api/environments/"+h.env+"/resources", body).want(201).object()
		urls, _ := o["urls"].([]any)
		if len(urls) != 1 {
			t.Fatalf("%s: urls %v", name, o["urls"])
		}
		return urls[0].(string)
	}
	wildcardAt := "198.51.100.1" // the Mac
	lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "gethost-check.apps.example.com":
			return []net.IPAddr{{IP: net.ParseIP(wildcardAt)}}, nil
		case "box.example.net":
			return []net.IPAddr{{IP: net.ParseIP("203.0.113.8")}}, nil
		}
		return nil, errors.New("no such host")
	}
	if got := create("shop", ""); !strings.HasPrefix(got, "https://shop-") || !strings.HasSuffix(got, ".apps.example.com") {
		t.Errorf("on this machine: %q", got)
	}
	if got := create("api", byAddress); !strings.HasPrefix(got, "http://api-") || !strings.HasSuffix(got, ".203.0.113.7.sslip.io") {
		t.Errorf("on a server the wildcard does not point at: %q", got)
	}
	if got := create("jobs", byName); !strings.HasPrefix(got, "http://jobs-") || !strings.HasSuffix(got, ".203.0.113.8.sslip.io") {
		t.Errorf("on a named server the wildcard does not point at: %q", got)
	}
	// the wildcard is pointed at the remote server: now it is that server's
	wildcardAt = "203.0.113.7"
	if got := create("docs", byAddress); !strings.HasPrefix(got, "https://docs-") || !strings.HasSuffix(got, ".apps.example.com") {
		t.Errorf("on the server the wildcard points at: %q", got)
	}
	wildcardAt = "203.0.113.8"
	if got := create("wiki", byName); !strings.HasPrefix(got, "https://wiki-") || !strings.HasSuffix(got, ".apps.example.com") {
		t.Errorf("on the named server the wildcard points at: %q", got)
	}
}

// abandoned sends a request and gives up on it once the server is busy with it.
func (c *client) abandoned(method, path string, busy <-chan struct{}) {
	c.h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, method, c.h.ts.URL+path, nil)
	if err != nil {
		c.h.t.Fatal(err)
	}
	req.Header.Set("X-GetHost", c.headerValue())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := c.http.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	select {
	case <-busy:
	case <-time.After(10 * time.Second):
		c.h.t.Fatal("the server never started on the request")
	}
	cancel() // the tab is closed
	<-done
	time.Sleep(50 * time.Millisecond) // the server notices
}

// Installing Docker runs a package manager on the server. A browser tab that is closed meanwhile
// must not cut it off half-way; and it is not started a second time while it runs.
func TestInstallDockerOutlivesItsRequest(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.remoteServer("vps", "203.0.113.7", 22, "root")
	entered, release := make(chan struct{}, 4), make(chan struct{})
	var mu sync.Mutex
	finished := 0
	h.ex.answer(func(cmd string) (string, error) {
		if strings.Contains(cmd, "get.docker.com") {
			entered <- struct{}{}
			<-release
			mu.Lock()
			finished++
			mu.Unlock()
			return "Docker version 29.0.0\n", nil
		}
		return "", nil
	})
	c.abandoned("POST", "/api/servers/"+uuid+"/install-docker", entered)

	// asked again while it runs: told to wait
	second := c.do("POST", "/api/servers/"+uuid+"/install-docker", nil)
	if !strings.Contains(string(second.Body), "already being installed") {
		t.Errorf("a second installation was started next to the first: %d %s", second.Code, second.Body)
	}
	close(release)
	until(t, "the installation to finish", func() bool { mu.Lock(); defer mu.Unlock(); return finished == 1 })
	until(t, "the installation to be over", func() bool {
		return !strings.Contains(string(c.do("POST", "/api/servers/"+uuid+"/install-docker", nil).Body), "already being installed")
	})
	h.ex.mu.Lock()
	interrupted := h.ex.interrupted
	h.ex.mu.Unlock()
	if interrupted != 0 {
		t.Errorf("the installation was cut off when its browser tab went away (%d commands interrupted)", interrupted)
	}
}

// A check that is cut short by a closed tab must not write down that the server is unreachable.
func TestValidateOutlivesItsRequest(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	h.ex.answer(func(cmd string) (string, error) {
		switch {
		case cmd == "uname -sm":
			return "Linux x86_64\n", nil
		case strings.HasPrefix(cmd, "docker version"):
			return "29.0.0\n", nil
		}
		return "", nil
	})
	uuid := c.remoteServer("vps", "203.0.113.7", 22, "root")
	// the check that is started when a server is added
	until(t, "the first check to finish", func() bool {
		sv, _ := h.st.ServerByUUID(uuid)
		return sv.Status == "ready" && sv.DockerVersion == "29.0.0"
	})

	// a new one, abandoned half-way
	entered, release := make(chan struct{}, 4), make(chan struct{})
	h.ex.answer(func(cmd string) (string, error) {
		switch {
		case cmd == "uname -sm":
			entered <- struct{}{}
			<-release
			return "Linux x86_64\n", nil
		case strings.HasPrefix(cmd, "docker version"):
			return "29.1.0\n", nil
		}
		return "", nil
	})
	c.abandoned("POST", "/api/servers/"+uuid+"/validate", entered)
	close(release)
	until(t, "the abandoned check to finish", func() bool {
		sv, _ := h.st.ServerByUUID(uuid)
		return sv.DockerVersion == "29.1.0"
	})
	if sv, _ := h.st.ServerByUUID(uuid); sv.Status != "ready" {
		t.Errorf("after an abandoned check the server is %q, want ready", sv.Status)
	}
}

// Whoever resets a password on the command line gets in with it at once, whatever was guessed before.
func TestPasswordResetForgivesEarlierFailures(t *testing.T) {
	h := newHarness(t)
	h.user("owner@example.com", "owner-password", true)
	owner := map[string]string{"email": "owner@example.com", "password": "owner-password"}
	browser := h.client()
	fail := func() {
		t.Helper()
		for i := 0; i < loginMaxFailures; i++ {
			browser.do("POST", "/api/auth/login", map[string]string{"email": "owner@example.com", "password": "not-it"}).want(401)
		}
		browser.do("POST", "/api/auth/login", owner).want(429)
	}
	fail()
	// what "gethost reset-password" writes down
	if err := h.st.SetSetting(store.SettingPasswordReset, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	browser.do("POST", "/api/auth/login", owner).want(200)
	// guesses made after the reset count as before
	browser.do("POST", "/api/auth/logout", nil).want(200)
	stranger := h.client()
	for i := 0; i < loginMaxFailures; i++ {
		stranger.do("POST", "/api/auth/login", map[string]string{"email": "owner@example.com", "password": "not-it"}).want(401)
	}
	stranger.do("POST", "/api/auth/login", owner).want(429)
}

func TestLimiterForgetBefore(t *testing.T) {
	var l loginLimiter
	for i := 0; i < loginMaxFailures; i++ {
		l.fail("a")
	}
	l.fail("b")
	if !l.blocked("a") {
		t.Fatal("not blocked after the failures")
	}
	time.Sleep(2 * time.Millisecond)
	reset := time.Now()
	time.Sleep(2 * time.Millisecond)
	l.fail("b") // after the reset
	l.forgetBefore(reset)
	if l.blocked("a") {
		t.Error("still blocked after the reset")
	}
	l.mu.Lock()
	if _, known := l.fails["a"]; known {
		t.Error("an emptied entry was kept")
	}
	if n := len(l.fails["b"]); n != 1 {
		t.Errorf("failures after the reset: %d kept, want 1", n)
	}
	l.mu.Unlock()
	// an older reset time changes nothing
	for i := 0; i < loginMaxFailures; i++ {
		l.fail("a")
	}
	l.forgetBefore(reset)
	l.forgetBefore(reset.Add(-time.Hour))
	if !l.blocked("a") {
		t.Error("failures after the reset were forgiven too")
	}
}

func TestRevokingATokenThatIsNotThere(t *testing.T) {
	h := newHarness(t)
	c, other := h.signedIn(true), h.signedIn(true)
	c.do("POST", "/api/tokens", map[string]string{"name": "ci"}).want(201)
	list := c.do("GET", "/api/tokens", nil).want(200).list()
	if len(list) != 1 {
		t.Fatalf("tokens: %v", list)
	}
	id := int64(list[0]["id"].(float64))
	path := "/api/tokens/" + itoa(id)
	other.do("DELETE", path, nil).want(404) // somebody else's
	c.do("DELETE", "/api/tokens/abc", nil).want(404)
	c.do("DELETE", "/api/tokens/"+itoa(id+1000), nil).want(404)
	if left := c.do("GET", "/api/tokens", nil).want(200).list(); len(left) != 1 {
		t.Fatalf("the token is gone: %v", left)
	}
	c.do("DELETE", path, nil).want(200)
	c.do("DELETE", path, nil).want(404)
	// only what happened is in the audit log
	entries, err := h.st.AuditLog(100)
	if err != nil {
		t.Fatal(err)
	}
	revoked := 0
	for _, e := range entries {
		if e.Action == "revoke API token" {
			revoked++
		}
	}
	if revoked != 1 {
		t.Errorf("%d revocations in the audit log, want 1", revoked)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// An update that names only what changes leaves the rest alone: the server is not turned into
// root@host:22 behind the caller's back, and its pinned host key stays.
func TestServerUpdateKeepsWhatItDoesNotMention(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.remoteServer("vps", "203.0.113.10", 2222, "deploy")
	stored, _ := h.st.ServerByUUID(uuid)
	keyID := *stored.KeyID
	if err := h.st.SetServerHostKey(stored.ID, testHostKey(t)); err != nil {
		t.Fatal(err)
	}
	c.do("PUT", "/api/servers/"+uuid, map[string]any{"name": "vps-1", "description": "the first one"}).want(200)
	got, _ := h.st.ServerByUUID(uuid)
	if got.Name != "vps-1" || got.Description != "the first one" || got.Host != "203.0.113.10" || got.Port != 2222 || got.User != "deploy" || got.KeyID == nil || *got.KeyID != keyID {
		t.Errorf("after an update of the name: %+v", got)
	}
	if got.HostKey == "" {
		t.Error("the pinned host key was forgotten by an update that changed no address")
	}
	// what is mentioned changes
	c.do("PUT", "/api/servers/"+uuid, map[string]any{"name": "vps-1", "port": 22}).want(200)
	if got, _ = h.st.ServerByUUID(uuid); got.Port != 22 || got.User != "deploy" || got.HostKey != "" {
		t.Errorf("after an update of the port: %+v", got)
	}
	// and a new server still needs all of it
	c.do("POST", "/api/servers", map[string]any{"name": "new"}).want(400)
}

// The connection to a server is shared by everything that runs there — a deployment, for one.
// Giving the server another name or description must not cut it.
func TestServerUpdateKeepsTheConnection(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.remoteServer("vps", "203.0.113.10", 2222, "deploy")
	stored, _ := h.st.ServerByUUID(uuid)
	cfg := executor.SSHConfig{ID: stored.ID, Host: stored.Host, Port: stored.Port, User: stored.User, PrivateKey: []byte("a key")}
	conn := executor.SSHFor(cfg) // nothing connects before a command is run
	t.Cleanup(func() { executor.Forget(stored.ID) })

	c.do("PUT", "/api/servers/"+uuid, map[string]any{"name": "vps-1", "description": "renamed"}).want(200)
	if executor.SSHFor(cfg) != conn {
		t.Error("the connection was dropped by an update that changed nothing about it")
	}
	// another address is another machine
	c.do("PUT", "/api/servers/"+uuid, map[string]any{"name": "vps-1", "host": "203.0.113.11"}).want(200)
	if executor.SSHFor(cfg) == conn {
		t.Error("the connection to the old address was kept")
	}
}

func TestAutoDeployCanBeSwitchedOffAtCreation(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	if got := config(c.gitApp(map[string]any{"auto_deploy": false}))["auto_deploy"]; got != false {
		t.Errorf("auto_deploy: %v, want false as asked", got)
	}
	if got := config(c.gitApp(nil))["auto_deploy"]; got != true {
		t.Errorf("auto_deploy: %v, want true when nothing is said", got)
	}
	if got := config(c.gitApp(map[string]any{"auto_deploy": true}))["auto_deploy"]; got != true {
		t.Errorf("auto_deploy: %v, want true as asked", got)
	}
}

// Limits are counted in characters, as the messages say — not in bytes.
func TestLimitsCountCharacters(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	c.do("POST", "/api/projects", map[string]string{"name": strings.Repeat("店", 100)}).want(201)
	c.do("POST", "/api/projects", map[string]string{"name": strings.Repeat("店", 101)}).want(400)
	c.do("POST", "/api/projects", map[string]string{"name": "p", "description": strings.Repeat("é", 500)}).want(201)
	c.do("POST", "/api/projects", map[string]string{"name": "q", "description": strings.Repeat("é", 501)}).want(400)
	c.do("POST", "/api/tokens", map[string]string{"name": strings.Repeat("ö", 100)}).want(201)
	c.do("POST", "/api/tokens", map[string]string{"name": strings.Repeat("ö", 101)}).want(400)

	for p, want := range map[string]bool{
		"12345678":              true,
		"1234567":               false,
		strings.Repeat("密", 8):  true,  // eight characters
		strings.Repeat("密", 3):  false, // nine bytes, but three characters
		strings.Repeat("a", 72): true,
		strings.Repeat("a", 73): false,
		strings.Repeat("密", 24): true,  // 72 bytes: all of it is read
		strings.Repeat("密", 25): false, // more than bcrypt reads
		"correct horse battery": true,
		strings.Repeat("é", 36): true,
		strings.Repeat("é", 37): false,
		"éééé":                  false, // four characters
	} {
		if got := validPassword(p); got != want {
			t.Errorf("validPassword(%q) = %v, want %v", p, got, want)
		}
	}
}

// What the database refuses because of the request is the caller's mistake; a database that
// cannot be read or written is not.
func TestDatabaseFailureIsNotABadRequest(t *testing.T) {
	h := newHarness(t)
	h.user("taken@example.com", "a-fine-password", false)
	_, taken := h.st.CreateUser("taken@example.com", "x", false)
	if taken == nil {
		t.Fatal("the same email was stored twice")
	}
	rec := httptest.NewRecorder()
	fail(rec, taken)
	if rec.Code != 400 {
		t.Errorf("a violated rule of the data is answered with %d, want 400", rec.Code)
	}
	_, broken := h.st.DB.Exec(`INSERT INTO no_such_table VALUES (1)`)
	if broken == nil {
		t.Fatal("a statement on a missing table worked")
	}
	rec = httptest.NewRecorder()
	fail(rec, broken)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "no_such_table") {
		t.Errorf("a database that fails is answered with %d %s, want 500 without details", rec.Code, rec.Body)
	}
}

// Browsers honour the opener policy only on HTTPS and on the machine itself. Sent to a dashboard
// that is opened by its plain-http address in the local network, it does nothing but make every
// page load log an error.
func TestOpenerPolicyOnlyWhereBrowsersHonourIt(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	const name = "Cross-Origin-Opener-Policy"
	cases := []struct {
		headers []string
		want    bool
	}{
		{nil, true}, // the test server itself: 127.0.0.1
		{[]string{"Host", "localhost:8000"}, true},
		{[]string{"Host", "[::1]:8000"}, true},
		{[]string{"Host", "dash.localhost"}, true},
		{[]string{"Host", "mac-mini.local:8000"}, false},
		{[]string{"Host", "192.168.1.20:8000"}, false},
		{[]string{"Host", "notlocalhost"}, false},
		{[]string{"Host", "deploy.example.com"}, false},
		{[]string{"Host", "deploy.example.com", "X-Forwarded-Proto", "https"}, true},
	}
	for _, tc := range cases {
		r := c.do("GET", "/", nil, tc.headers...).want(200)
		if got := r.Header.Get(name) != ""; got != tc.want {
			t.Errorf("%v: header sent %v, want %v", tc.headers, got, tc.want)
		}
		if r.Header.Get("X-Frame-Options") != "DENY" || r.Header.Get("Content-Security-Policy") == "" {
			t.Errorf("%v: the other headers are missing: %v", tc.headers, r.Header)
		}
	}
}
