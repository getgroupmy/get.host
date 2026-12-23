package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
)

// ---------------- harness ----------------

// fakeExec stands in for a Docker host: it records commands and answers them with a handler.
type fakeExec struct {
	mu          sync.Mutex
	cmds        []string
	interrupted int // commands whose context had ended when they returned
	handle      func(cmd string) (string, error)
}

func (f *fakeExec) Run(ctx context.Context, cmd string, out io.Writer) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	h := f.handle
	f.mu.Unlock()
	var text string
	var err error
	if h != nil {
		text, err = h(cmd)
	}
	if err == nil && text == "" && strings.HasSuffix(cmd, " && echo yes || echo no'") {
		text = "yes\n" // a container that is asked something answers, unless a test says otherwise
	}
	if out != nil && text != "" {
		io.WriteString(out, text)
	}
	if ctx.Err() != nil {
		f.mu.Lock()
		f.interrupted++
		f.mu.Unlock()
		return ctx.Err()
	}
	return err
}

func (f *fakeExec) Output(ctx context.Context, cmd string) (string, error) {
	var b bytes.Buffer
	err := f.Run(ctx, cmd, &b)
	return strings.TrimSpace(b.String()), err
}

func (f *fakeExec) WriteFile(context.Context, string, []byte, os.FileMode) error { return nil }
func (f *fakeExec) OS(context.Context) string                                    { return "linux" }
func (f *fakeExec) BaseDir() string                                              { return "/srv/gethost" }

func (f *fakeExec) answer(h func(cmd string) (string, error)) {
	f.mu.Lock()
	f.handle = h
	f.mu.Unlock()
}

type quiet struct{}

func (quiet) Notify(string, string, string) {}

type harness struct {
	t     *testing.T
	st    *store.Store
	eng   *deploy.Engine
	api   *Server
	ts    *httptest.Server
	ex    *fakeExec
	dir   string
	local *store.Server
	env   string // uuid of an environment to create resources in
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	// no test may depend on what DNS says today
	realLookup := lookupIP
	lookupIP = func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("no DNS in tests") }
	resetSslipChecks()
	t.Cleanup(func() { lookupIP = realLookup })

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	local, err := st.CreateServer(&store.Server{Name: "this-mac", Host: "localhost", IsLocal: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(0, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, st: st, ex: &fakeExec{}, dir: t.TempDir(), local: local, env: p.Environments[0].UUID}
	h.eng = deploy.New(st, h.dir, quiet{})
	h.eng.Dial = func(*store.Server) (executor.Executor, error) { return h.ex, nil }
	h.api = &Server{
		Store: st, Engine: h.eng, Port: 8000, Version: "test",
		Web:         fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>GET.host</title>")}, "app.js": {Data: []byte("// app")}},
		ProxySecret: "proxy-secret", DeviceKey: []byte("0123456789abcdef0123456789abcdef"),
	}
	h.ts = httptest.NewServer(h.api.Handler())
	t.Cleanup(func() {
		h.ts.Close()
		if !h.eng.Wait(10 * time.Second) {
			t.Error("the engine still had work running")
		}
		st.DB.Close()
	})
	return h
}

func resetSslipChecks() {
	sslipChecks.Lock()
	sslipChecks.at, sslipChecks.result = map[string]time.Time{}, map[string]bool{}
	sslipChecks.Unlock()
}

// user creates an account with a cheap password hash.
func (h *harness) user(email, password string, admin bool) *store.User {
	h.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		h.t.Fatal(err)
	}
	u, err := h.st.CreateUser(email, string(hash), admin)
	if err != nil {
		h.t.Fatal(err)
	}
	return u
}

type client struct {
	h     *harness
	http  *http.Client
	token string // sent as a bearer token when set
	csrf  bool   // send the header the dashboard's page sends
	key   string // the key of the session, kept the way the dashboard's page keeps it
}

// headerValue is what the dashboard's page puts into its header: the key of its session, or "1"
// while it has none.
func (c *client) headerValue() string {
	if c.key != "" {
		return c.key
	}
	return "1"
}

// client is a browser that has never been here.
func (h *harness) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{h: h, csrf: true, http: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

var accounts int

// signedIn is a browser with a session of a new account.
func (h *harness) signedIn(admin bool) *client {
	h.t.Helper()
	accounts++
	u := h.user(fmt.Sprintf("user%d@example.com", accounts), "a-fine-password", admin)
	tok := store.RandomHex(32)
	if err := h.st.CreateSession(hashToken(tok), u.ID, time.Hour); err != nil {
		h.t.Fatal(err)
	}
	c := h.client()
	base, _ := url.Parse(h.ts.URL)
	c.http.Jar.SetCookies(base, []*http.Cookie{{Name: sessionCookie, Value: tok, Path: "/"}})
	c.key = h.api.sessionKey(tok)
	return c
}

// cookiesOf gives a browser the cookies of another one: what the browser hands to whatever else
// answers under the dashboard's host name.
func (c *client) cookiesOf(other *client) *client {
	base, _ := url.Parse(c.h.ts.URL)
	c.http.Jar.SetCookies(base, other.http.Jar.Cookies(base))
	return c
}

type reply struct {
	t      *testing.T
	Code   int
	Body   []byte
	Header http.Header
}

// do sends a request. body may be nil, a string or []byte (sent as they are) or anything JSON can
// encode; headers are name/value pairs.
func (c *client) do(method, path string, body any, headers ...string) reply {
	c.h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			c.h.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.h.ts.URL+path, rd)
	if err != nil {
		c.h.t.Fatal(err)
	}
	if c.csrf {
		req.Header.Set("X-GetHost", c.headerValue())
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if strings.EqualFold(headers[i], "Host") {
			req.Host = headers[i+1]
			continue
		}
		req.Header.Add(headers[i], headers[i+1])
	}
	if req.Host != "" {
		// The cookie jar keeps cookies per host name. This browser reaches the same dashboard under
		// another name and is signed in there too.
		for _, ck := range c.http.Jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode == 200 && method == "POST" {
		// what the dashboard's page does: keep the key that signing in returns, drop it on signing out
		switch path {
		case "/api/auth/setup", "/api/auth/login":
			var in struct {
				SessionKey string `json:"session_key"`
			}
			json.Unmarshal(raw, &in)
			c.key = in.SessionKey
		case "/api/auth/logout":
			c.key = ""
		}
	}
	return reply{t: c.h.t, Code: res.StatusCode, Body: raw, Header: res.Header}
}

// want fails the test unless the reply has the given status.
func (r reply) want(code int) reply {
	r.t.Helper()
	if r.Code != code {
		r.t.Fatalf("status %d, want %d — %s", r.Code, code, r.Body)
	}
	return r
}

func (r reply) object() map[string]any {
	r.t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body, &m); err != nil {
		r.t.Fatalf("not a JSON object: %v — %s", err, r.Body)
	}
	return m
}

func (r reply) list() []map[string]any {
	r.t.Helper()
	var l []map[string]any
	if err := json.Unmarshal(r.Body, &l); err != nil {
		r.t.Fatalf("not a JSON list: %v — %s", err, r.Body)
	}
	return l
}

func (r reply) errorText() string {
	var m map[string]any
	json.Unmarshal(r.Body, &m)
	s, _ := m["error"].(string)
	return s
}

func config(o map[string]any) map[string]any {
	c, _ := o["config"].(map[string]any)
	return c
}

func (h *harness) resource(uuid string) *store.Resource {
	h.t.Helper()
	res, err := h.st.ResourceByUUID(uuid)
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

func (h *harness) stored(uuid string) string { return string(h.resource(uuid).Config) }

// newest is the deployment of a resource that was made last.
func (h *harness) newest(uuid string) *store.Deployment {
	h.t.Helper()
	deps, err := h.st.Deployments(h.resource(uuid).ID, 1)
	if err != nil || len(deps) != 1 {
		h.t.Fatalf("no deployment of %s: %v", uuid, err)
	}
	return &deps[0]
}

// imageApp creates an application from an image.
func (c *client) imageApp(name string, domains ...string) reply {
	c.h.t.Helper()
	return c.do("POST", "/api/environments/"+c.h.env+"/resources", map[string]any{
		"kind": "application", "name": name,
		"config": map[string]any{"source": "image", "image": "nginx:alpine", "port": 80, "domains": domains},
	})
}

const repoWithToken = "https://deploy:tok3n-VALUE@git.example.com/acme/shop.git"

func (c *client) gitApp(extra map[string]any) map[string]any {
	c.h.t.Helper()
	cfg := map[string]any{"source": "git", "git_url": repoWithToken}
	for k, v := range extra {
		cfg[k] = v
	}
	return c.do("POST", "/api/environments/"+c.h.env+"/resources", map[string]any{"kind": "application", "config": cfg}).want(201).object()
}

func (c *client) database(engine string) map[string]any {
	c.h.t.Helper()
	return c.do("POST", "/api/environments/"+c.h.env+"/resources", map[string]any{
		"kind": "database", "config": map[string]any{"engine": engine},
	}).want(201).object()
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------- small helpers ----------------

func TestRepoName(t *testing.T) {
	cases := map[[2]string]string{
		{"https://github.com/acme/web-app.git", ""}: "web-app",
		{"git@github.com:acme/api.git", ""}:         "api",
		{"", "nginx:alpine"}:                        "nginx",
		{"", "ghcr.io/acme/worker:1.2@sha256:abc"}:  "worker",
		{"", "localhost:5000/tool"}:                 "tool",
	}
	for in, want := range cases {
		if got := repoName(in[0], in[1]); got != want {
			t.Errorf("repoName(%q,%q)=%q want %q", in[0], in[1], got, want)
		}
	}
}

func TestTemplateSecrets(t *testing.T) {
	for _, tp := range templates.All {
		s := templates.GenerateSecrets(tp.Compose)
		for k, v := range s {
			if v == "" {
				t.Errorf("%s: empty secret %s", tp.ID, k)
			}
		}
		if tp.MainService == "" || tp.Port == 0 {
			t.Errorf("%s: missing main service or port", tp.ID)
		}
		// the service the proxy is pointed at is one of the file's services
		if !strings.Contains(tp.Compose, "\n  "+tp.MainService+":\n") {
			t.Errorf("%s: the compose file has no service %q", tp.ID, tp.MainService)
		}
		// every service comes back after a restart of the machine by its own word, not by GET.host's
		if images, policies := strings.Count(tp.Compose, "\n    image: "), strings.Count(tp.Compose, "\n    restart: unless-stopped\n"); images == 0 || images != policies {
			t.Errorf("%s: %d images and %d restart policies", tp.ID, images, policies)
		}
		// An application starts once its database answers: one that starts first gives up and is
		// started again, which looks like a crash. Each database says when it answers, asked over
		// the network (its socket answers already while the image still sets the database up).
		databases := 0
		for _, image := range []string{"postgres:", "mariadb:", "mysql:"} {
			databases += strings.Count(tp.Compose, "\n    image: "+image)
		}
		checks := strings.Count(tp.Compose, "\n    healthcheck:\n      test: [\"CMD\", ")
		if overNetwork := strings.Count(tp.Compose, `"-h", "127.0.0.1"`); databases != checks || checks != overNetwork {
			t.Errorf("%s: %d databases, %d health checks, %d of them over the network", tp.ID, databases, checks, overNetwork)
		}
		if waits, healthy := strings.Count(tp.Compose, "\n    depends_on:\n"), strings.Count(tp.Compose, ":\n        condition: service_healthy\n"); waits != databases || waits != healthy {
			t.Errorf("%s: %d databases, %d services that wait for one, %d of them until it is healthy", tp.ID, databases, waits, healthy)
		}
	}
	if _, gone := templates.Get("minio"); gone {
		t.Error("the MinIO service is offered again: its images are no longer published")
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"My App!":                               "my-app",
		"":                                      "app",
		"---":                                   "app",
		"Größe & Preis":                         "gr-e-preis",
		"abcdefghijklmnopqrstuvwxyz-0123456789": "abcdefghijklmnopqrstuvwxyz-012",
	}
	for in, want := range cases {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGeneratedDomain(t *testing.T) {
	lan := net.ParseIP("192.168.1.20")
	cases := []struct {
		name, wildcard string
		ip             net.IP
		http           int
		want           string
	}{
		{"no network: only this machine", "", nil, 80, "http://shop-ab12.localhost"},
		{"address on the network", "", lan, 80, "http://shop-ab12.192.168.1.20.sslip.io"},
		{"proxy on another port", "", lan, 8080, "http://shop-ab12.192.168.1.20.sslip.io:8080"},
		{"localhost on another port", "", nil, 8080, "http://shop-ab12.localhost:8080"},
		{"public wildcard", "https://apps.example.com", lan, 80, "https://shop-ab12.apps.example.com"},
		// certificates need the standard ports: something in front of the proxy forwards them
		{"public wildcard, proxy on other ports", "https://apps.example.com", nil, 8080, "https://shop-ab12.apps.example.com"},
		{"public wildcard that names its port", "https://apps.example.com:8443", nil, 8080, "https://shop-ab12.apps.example.com:8443"},
		{"plain http wildcard", "http://apps.lan", nil, 8080, "http://shop-ab12.apps.lan:8080"},
		{"plain http wildcard that names its port", "http://apps.lan:81", nil, 8080, "http://shop-ab12.apps.lan:81"},
		{"wildcard without scheme", "apps.example.com", nil, 80, "https://shop-ab12.apps.example.com"},
		{"IPv6", "", net.ParseIP("2001:db8::7"), 80, "http://shop-ab12.2001-db8--7.sslip.io"},
		{"an address sslip.io cannot spell", "", net.ParseIP("::1"), 80, "http://shop-ab12.localhost"},
	}
	for _, c := range cases {
		got := generatedDomain("shop-ab12", c.wildcard, c.ip, c.http)
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		if err := docker.ValidateDomains([]string{got}); err != nil {
			t.Errorf("%s: %q is not a domain GET.host accepts: %v", c.name, got, err)
		}
	}
}

func TestClientIP(t *testing.T) {
	trusted, err := ParseTrustedProxies("10.0.0.0/8, 127.0.0.1, ::1")
	if err != nil || len(trusted) != 3 {
		t.Fatalf("ParseTrustedProxies: %v %v", trusted, err)
	}
	if _, err := ParseTrustedProxies("10.0.0.0/8, not-an-address"); err == nil {
		t.Error("an invalid address was accepted")
	}
	s := &Server{ProxySecret: "s3cret", TrustedProxies: trusted}
	fwd, own := "X-Forwarded-For", docker.ProxyHeader
	cases := []struct {
		name, remote string
		headers      []string
		want         string
	}{
		{"direct", "203.0.113.9:1234", nil, "203.0.113.9"},
		{"a stranger's claim is ignored", "203.0.113.9:1234", []string{fwd, "1.2.3.4"}, "203.0.113.9"},
		{"GET.host's own proxy", "172.17.0.2:5555", []string{own, "s3cret", fwd, "198.51.100.7"}, "198.51.100.7"},
		{"wrong proxy secret", "172.17.0.2:5555", []string{own, "guess", fwd, "198.51.100.7"}, "172.17.0.2"},
		{"listed proxy: its own entry counts, not the client's", "10.1.2.3:99", []string{fwd, "9.9.9.9, 198.51.100.8"}, "198.51.100.8"},
		{"listed proxy, several headers", "10.1.2.3:99", []string{fwd, "6.6.6.6", fwd, "198.51.100.9"}, "198.51.100.9"},
		{"listed proxy without the header", "10.1.2.3:99", nil, "10.1.2.3"},
		{"listed proxy, nonsense in the header", "10.1.2.3:99", []string{fwd, "unknown"}, "10.1.2.3"},
		{"IPv6 peer", "[2001:db8::1]:443", nil, "2001:db8::1"},
		{"IPv6 loopback proxy", "[::1]:443", []string{fwd, "2001:db8::2"}, "2001:db8::2"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for i := 0; i+1 < len(c.headers); i += 2 {
			r.Header.Add(c.headers[i], c.headers[i+1])
		}
		if got := s.clientIP(r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// without a secret configured, an empty header must not count as the right one
	open := &Server{}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:1"
	r.Header.Set(fwd, "1.2.3.4")
	if got := open.clientIP(r); got != "203.0.113.9" {
		t.Errorf("no secret configured: got %q", got)
	}
}

// ---------------- accounts ----------------

func TestSetupLoginLogout(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	state := c.do("GET", "/api/auth/state", nil).want(200).object()
	if state["needs_setup"] != true || state["user"] != nil {
		t.Fatalf("fresh instance: %v", state)
	}
	c.do("GET", "/api/projects", nil).want(401)
	c.do("POST", "/api/auth/setup", map[string]string{"email": "me@example.com", "password": "short"}).want(400)
	c.do("POST", "/api/auth/setup", map[string]string{"email": "not-an-address", "password": "long enough"}).want(400)
	c.do("POST", "/api/auth/setup", map[string]string{"email": " Me@Example.com ", "password": strings.Repeat("x", 73)}).want(400)
	first := c.do("POST", "/api/auth/setup", map[string]string{"email": " Me@Example.com ", "password": "correct horse"}).want(200)
	if strings.Contains(string(first.Body), "hash") {
		t.Errorf("the account was returned with its password hash: %s", first.Body)
	}

	state = c.do("GET", "/api/auth/state", nil).want(200).object()
	user, _ := state["user"].(map[string]any)
	if state["needs_setup"] != false || user["email"] != "me@example.com" || user["is_admin"] != true {
		t.Fatalf("after setup: %v", state)
	}
	if _, has := state["instance_name"]; !has {
		t.Error("a signed-in browser is not told the instance name")
	}
	// the first account is the only one that can be made this way
	h.client().do("POST", "/api/auth/setup", map[string]string{"email": "other@example.com", "password": "correct horse"}).want(403)

	c.do("POST", "/api/auth/logout", nil).want(200)
	if state = c.do("GET", "/api/auth/state", nil).object(); state["user"] != nil {
		t.Fatalf("after signing out: %v", state)
	}
	c.do("GET", "/api/projects", nil).want(401)
	c.do("POST", "/api/auth/login", map[string]string{"email": "me@example.com", "password": "wrong horse"}).want(401)
	c.do("POST", "/api/auth/login", map[string]string{"email": "nobody@example.com", "password": "correct horse"}).want(401)
	c.do("POST", "/api/auth/login", map[string]string{"email": "ME@example.com", "password": "correct horse"}).want(200)
	c.do("GET", "/api/projects", nil).want(200)
}

// Signing in, the first-run setup and signing out need the header too: a form on another website
// can neither create the first account on a fresh instance nor sign a browser in or out.
func TestSigningInNeedsTheDashboardHeader(t *testing.T) {
	h := newHarness(t)
	elsewhere := h.client()
	elsewhere.csrf = false
	account := map[string]string{"email": "intruder@example.com", "password": "correct horse"}
	elsewhere.do("POST", "/api/auth/setup", account).want(403)
	if state := elsewhere.do("GET", "/api/auth/state", nil).want(200).object(); state["needs_setup"] != true {
		t.Fatalf("an account was created by a request without the header: %v", state)
	}

	mine := h.client()
	mine.do("POST", "/api/auth/setup", map[string]string{"email": "me@example.com", "password": "correct horse"}).want(200)
	mine.csrf = false
	mine.do("POST", "/api/auth/logout", nil).want(403)
	mine.csrf = true
	mine.do("GET", "/api/projects", nil).want(200) // still signed in

	elsewhere.do("POST", "/api/auth/login", map[string]string{"email": "me@example.com", "password": "correct horse"}).want(403)
	elsewhere.do("GET", "/api/projects", nil).want(401)
	elsewhere.csrf = true
	elsewhere.do("POST", "/api/auth/login", map[string]string{"email": "me@example.com", "password": "correct horse"}).want(200)
}

func TestAPITokensNeedNoHeader(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	c.do("POST", "/api/projects", map[string]string{"name": "mine"}).want(201)

	// API tokens are not attached by browsers on their own, so they need no header
	tok, _ := c.do("POST", "/api/tokens", map[string]string{"name": "ci"}).want(201).object()["token"].(string)
	if !strings.HasPrefix(tok, "gh_") {
		t.Fatalf("token: %q", tok)
	}
	if list := string(c.do("GET", "/api/tokens", nil).want(200).Body); strings.Contains(list, tok) {
		t.Error("the token list shows a token again")
	}
	script := h.client()
	script.csrf, script.token = false, tok
	script.do("POST", "/api/projects", map[string]string{"name": "from-ci"}).want(201)
	script.token = "gh_" + strings.Repeat("0", 48)
	script.do("GET", "/api/projects", nil).want(401)
}

func TestOnlyAdministratorsManageUsersAndSettings(t *testing.T) {
	h := newHarness(t)
	admin, member := h.signedIn(true), h.signedIn(false)
	member.do("GET", "/api/users", nil).want(403)
	member.do("POST", "/api/users", map[string]any{"email": "x@example.com", "password": "long enough"}).want(403)
	member.do("PUT", "/api/settings", map[string]string{"instance_name": "mine now"}).want(403)
	member.do("POST", "/api/settings/test-notification", nil).want(403)

	created := admin.do("POST", "/api/users", map[string]any{"email": "New@Example.com", "password": "long enough", "is_admin": false}).want(201).object()
	if created["email"] != "new@example.com" {
		t.Errorf("created: %v", created)
	}
	admin.do("POST", "/api/users", map[string]any{"email": "new@example.com", "password": "long enough"}).want(400) // taken
	users := admin.do("GET", "/api/users", nil).want(200).list()
	if len(users) != 3 {
		t.Fatalf("users: %v", users)
	}
	var me float64
	for _, u := range users {
		if u["is_admin"] == true {
			me, _ = u["id"].(float64)
		}
	}
	admin.do("DELETE", fmt.Sprintf("/api/users/%.0f", me), nil).want(400) // not oneself
	admin.do("DELETE", fmt.Sprintf("/api/users/%.0f", created["id"]), nil).want(200)
	admin.do("DELETE", "/api/users/9999", nil).want(404)
}

func TestChangingThePasswordSignsOtherSessionsOut(t *testing.T) {
	h := newHarness(t)
	h.user("me@example.com", "the-old-password", true)
	login := map[string]string{"email": "me@example.com", "password": "the-old-password"}
	here, elsewhere := h.client(), h.client()
	here.do("POST", "/api/auth/login", login).want(200)
	elsewhere.do("POST", "/api/auth/login", login).want(200)

	here.do("POST", "/api/me/password", map[string]string{"current": "not it", "new": "the-new-password"}).want(400)
	here.do("POST", "/api/me/password", map[string]string{"current": "the-old-password", "new": "short"}).want(400)
	here.do("POST", "/api/me/password", map[string]string{"current": "the-old-password", "new": "the-new-password"}).want(200)
	here.do("GET", "/api/projects", nil).want(200)
	elsewhere.do("GET", "/api/projects", nil).want(401)
	elsewhere.do("POST", "/api/auth/login", login).want(401)
}

func TestLoginLimiter(t *testing.T) {
	h := newHarness(t)
	h.user("owner@example.com", "owner-password", true)
	h.user("guest@example.com", "guest-password", false)
	owner := map[string]string{"email": "owner@example.com", "password": "owner-password"}
	guest := map[string]string{"email": "guest@example.com", "password": "guest-password"}

	ownersBrowser, guestsBrowser := h.client(), h.client()
	ownersBrowser.do("POST", "/api/auth/login", owner).want(200)
	guestsBrowser.do("POST", "/api/auth/login", guest).want(200)

	// somebody at the same address (all of this test is 127.0.0.1) guesses the owner's password
	stranger := h.client()
	for i := 0; i < loginMaxFailures; i++ {
		stranger.do("POST", "/api/auth/login", map[string]string{"email": "owner@example.com", "password": fmt.Sprint("guess-", i)}).want(401)
	}
	blocked := stranger.do("POST", "/api/auth/login", owner)
	if blocked.Code != 429 || blocked.Header.Get("Retry-After") == "" {
		t.Fatalf("the address was not blocked after %d failures: %d %s", loginMaxFailures, blocked.Code, blocked.Body)
	}
	// a browser the owner signed in from before is not locked out with them
	ownersBrowser.do("POST", "/api/auth/login", owner).want(200)
	// having signed in to another account earns no guesses at this one
	guestsBrowser.do("POST", "/api/auth/login", owner).want(429)
	// while that browser still reaches its own account
	guestsBrowser.do("POST", "/api/auth/login", guest).want(200)
}

// ---------------- routing ----------------

func TestUnknownPathsAndMethods(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	for _, p := range []string{"/api/nothing-here", "/api/", "/webhooks/nothing", "/webhooks/github"} {
		r := c.do("GET", p, nil)
		if r.Code != 404 || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || r.errorText() == "" {
			t.Errorf("GET %s: %d %q %s — want a JSON 404", p, r.Code, r.Header.Get("Content-Type"), r.Body)
		}
	}
	// the dashboard is a single page: every other path is that page …
	for _, p := range []string{"/", "/some/page", "/index.html"} {
		r := c.do("GET", p, nil).want(200)
		if !strings.Contains(string(r.Body), "<title>GET.host</title>") {
			t.Errorf("GET %s did not return the dashboard: %s", p, r.Body)
		}
	}
	if r := c.do("GET", "/app.js", nil).want(200); string(r.Body) != "// app" {
		t.Errorf("app.js: %s", r.Body)
	}
	// … but only to read
	if r := c.do("POST", "/some/page", "x"); r.Code != 405 || r.Header.Get("Allow") == "" {
		t.Errorf("POST to a page: %d", r.Code)
	}
	r := c.do("GET", "/", nil)
	for _, name := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options"} {
		if r.Header.Get(name) == "" {
			t.Errorf("no %s header", name)
		}
	}
	if r := h.client().do("GET", "/healthz", nil).want(200); string(r.Body) != "ok" {
		t.Errorf("healthz: %s", r.Body)
	}
	c.do("POST", "/api/resources/"+c.imageApp("web").want(201).object()["uuid"].(string)+"/explode", nil).want(404)
	c.do("GET", "/api/resources/nope", nil).want(404)
	c.do("POST", "/api/projects", "{not json").want(400)
	c.do("POST", "/api/projects", nil).want(400)
}

// ---------------- what the API shows ----------------

func TestSecretsStayOutOfLists(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	app := c.gitApp(map[string]any{"domains": []string{"Shop.Example.com"}})
	appSecret, _ := config(app)["webhook_secret"].(string)
	if app["name"] != "shop" || len(appSecret) < 32 {
		t.Fatalf("created: %v", app)
	}
	if got := config(app)["git_url"]; got != "https://deploy:********@git.example.com/acme/shop.git" {
		t.Errorf("the repository URL is shown as %v", got)
	}
	if urls, _ := app["urls"].([]any); len(urls) != 1 || urls[0] != "https://shop.example.com" {
		t.Errorf("urls: %v", app["urls"])
	}
	hooks, _ := app["webhooks"].(map[string]any)
	if hooks["github"] != h.ts.URL+"/webhooks/github/"+app["uuid"].(string) || !strings.HasSuffix(hooks["generic"].(string), "?secret="+appSecret) {
		t.Errorf("webhooks: %v", hooks)
	}
	if !strings.Contains(h.stored(app["uuid"].(string)), "tok3n-VALUE") {
		t.Fatal("the token was not stored")
	}

	db := c.database("postgresql")
	password, _ := config(db)["password"].(string)
	internal, _ := db["internal_url"].(string)
	if len(password) < 20 || !strings.Contains(internal, password) || !strings.Contains(internal, "@gh-"+db["uuid"].(string)+":5432/") {
		t.Fatalf("database: %v", db)
	}
	if _, has := db["public_url"]; has {
		t.Errorf("a database without a public port has a public URL: %v", db["public_url"])
	}

	svc := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{"kind": "service", "template": templates.All[0].ID}).want(201).object()
	if compose, _ := config(svc)["compose"].(string); !strings.Contains(compose, "services:") {
		t.Fatalf("service: %v", svc)
	}

	for _, p := range []string{"/api/resources", "/api/environments/" + h.env, "/api/servers/" + h.local.UUID, "/api/overview", "/api/projects"} {
		body := string(c.do("GET", p, nil).want(200).Body)
		for what, secret := range map[string]string{"repository token": "tok3n-VALUE", "webhook secret": appSecret, "database password": password, "compose file": "services:"} {
			if strings.Contains(body, secret) {
				t.Errorf("GET %s shows the %s", p, what)
			}
		}
	}
	// the detail view never shows the token either
	if body := string(c.do("GET", "/api/resources/"+app["uuid"].(string), nil).want(200).Body); strings.Contains(body, "tok3n-VALUE") {
		t.Error("the detail view shows the repository token")
	}
}

func TestPublicDatabaseURLUsesTheAddressOfTheDashboard(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	db := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "database", "config": map[string]any{"engine": "postgresql", "public_port": 5433},
	}).want(201).object()
	seen := c.do("GET", "/api/resources/"+db["uuid"].(string), nil, "Host", "mini.local:8000").want(200).object()
	if u, _ := seen["public_url"].(string); !strings.Contains(u, "@mini.local:5433/") {
		t.Errorf("public URL: %q", u)
	}
	// a Host header is whatever the client says: nothing odd may end up in a connection string
	seen = c.do("GET", "/api/resources/"+db["uuid"].(string), nil, "Host", "a b<c>:8000").object()
	if u, _ := seen["public_url"].(string); strings.ContainsAny(u, " <>") {
		t.Errorf("public URL built from a bad Host header: %q", u)
	}
}

func TestRepositoryTokenSurvivesEditing(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.gitApp(nil)["uuid"].(string)
	put := func(gitURL string) reply {
		return c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"git_url": gitURL}})
	}
	// the form sends back what it was shown
	put("https://deploy:********@git.example.com/acme/shop.git").want(200)
	if !strings.Contains(h.stored(uuid), `"git_url":"`+repoWithToken+`"`) {
		t.Fatalf("stored: %s", h.stored(uuid))
	}
	// another repository on the same host keeps the token …
	put("https://deploy:********@git.example.com/acme/other.git").want(200)
	if !strings.Contains(h.stored(uuid), "https://deploy:tok3n-VALUE@git.example.com/acme/other.git") {
		t.Fatalf("stored: %s", h.stored(uuid))
	}
	// … another host must not receive it
	if r := put("https://deploy:********@git.example.net/acme/shop.git"); r.Code != 400 {
		t.Fatalf("the token would have gone to another host: %d %s", r.Code, r.Body)
	}
	if r := put("http://deploy:********@git.example.com/acme/shop.git"); r.Code != 400 {
		t.Fatalf("the token would have gone over plain http: %d %s", r.Code, r.Body)
	}
	if strings.Contains(h.stored(uuid), "example.net") || strings.Contains(h.stored(uuid), "********") {
		t.Fatalf("a refused change was stored: %s", h.stored(uuid))
	}
	put("https://deploy:another-token@git.example.com/acme/shop.git").want(200)
	if !strings.Contains(h.stored(uuid), "another-token") || strings.Contains(h.stored(uuid), "tok3n-VALUE") {
		t.Fatalf("stored: %s", h.stored(uuid))
	}
}

// A one-click service notes what it came with: a later version of its template must not make it one
// whose compose file has been changed (see deploy.servesRequests). Only GET.host notes that.
func TestOneClickServiceNotesWhatItCameWith(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	tpl := templates.All[0]
	came := docker.TemplateDigest(tpl.Compose, tpl.MainService)
	svc := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{"kind": "service", "template": tpl.ID,
		"config": map[string]any{"from_template": "something else"}}).want(201).object()
	if got := config(svc)["from_template"]; got != came {
		t.Fatalf("made from %s: noted %v, want %s", tpl.ID, got, came)
	}
	uuid := svc["uuid"].(string)
	changed := c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"compose": tpl.Compose + "# changed\n", "from_template": "something else"}}).want(200).object()
	if got := config(changed)["from_template"]; got != came || config(changed)["compose"] != tpl.Compose+"# changed\n" {
		t.Errorf("after the compose file was changed: noted %v, want %s still", got, came)
	}
	byHand := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{"kind": "service",
		"config": map[string]any{"compose": tpl.Compose, "main_service": tpl.MainService, "from_template": came}}).want(201).object()
	if got, noted := config(byHand)["from_template"]; noted && got != "" {
		t.Errorf("a service written by hand noted that it came from a template: %v", got)
	}
}

func TestUpdateKeepsWhatIsNotMentioned(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	app := c.gitApp(map[string]any{"branch": "develop", "port": 8080, "health_path": "/healthz"})
	uuid, secret := app["uuid"].(string), config(app)["webhook_secret"]

	after := c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"port": 9090}}).want(200).object()
	cfg := config(after)
	if cfg["port"] != float64(9090) || cfg["branch"] != "develop" || cfg["health_path"] != "/healthz" || cfg["webhook_secret"] != secret || cfg["auto_deploy"] != true {
		t.Errorf("after changing the port: %v", cfg)
	}
	after = c.do("PUT", "/api/resources/"+uuid, map[string]any{"name": "  storefront "}).want(200).object()
	if after["name"] != "storefront" || config(after)["port"] != float64(9090) {
		t.Errorf("after renaming: %v", after)
	}
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"name": " "}).want(400)
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"webhook_secret": "short"}}).want(400)
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"branch": "--upload-pack=x"}}).want(400)
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"volumes": []string{"/etc:/host:ro,z"}}}).want(400)
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"git_key_id": 4242}}).want(400)

	db := c.database("mysql")
	dbUUID, password := db["uuid"].(string), config(db)["password"]
	c.do("PUT", "/api/resources/"+dbUUID, map[string]any{"config": map[string]any{"db_name": "other"}}).want(400)
	c.do("PUT", "/api/resources/"+dbUUID, map[string]any{"config": map[string]any{"engine": "postgresql"}}).want(400)
	c.do("PUT", "/api/resources/"+dbUUID, map[string]any{"config": map[string]any{"password": "2short"}}).want(400)
	after = c.do("PUT", "/api/resources/"+dbUUID, map[string]any{"config": map[string]any{"password": "", "backup_schedule": "weekly"}}).want(200).object()
	cfg = config(after)
	if cfg["password"] != password || cfg["backup_schedule"] != "weekly" || cfg["engine"] != "mysql" || cfg["db_name"] != "app" || cfg["root_password"] == "" {
		t.Errorf("database after the update: %v", cfg)
	}
}

func TestCreateResourceValidation(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	post := func(body map[string]any) reply {
		return c.do("POST", "/api/environments/"+h.env+"/resources", body)
	}
	post(map[string]any{"kind": "pet"}).want(400)
	post(map[string]any{"kind": "application", "config": map[string]any{"source": "git"}}).want(400)
	post(map[string]any{"kind": "application", "config": map[string]any{"source": "git", "git_url": "ext::sh -c 'id'"}}).want(400)
	post(map[string]any{"kind": "application", "config": map[string]any{"source": "image", "image": "nginx; rm -rf /"}}).want(400)
	post(map[string]any{"kind": "application", "config": map[string]any{"source": "image", "image": "nginx", "domains": []string{"not a domain"}}}).want(400)
	post(map[string]any{"kind": "database", "config": map[string]any{"engine": "oracle"}}).want(400)
	post(map[string]any{"kind": "service", "template": "no-such-template"}).want(400)
	post(map[string]any{"kind": "application", "server_uuid": "gone", "config": map[string]any{"source": "image", "image": "nginx"}}).want(400)
	post(map[string]any{"kind": "application", "name": strings.Repeat("n", 101), "config": map[string]any{"source": "image", "image": "nginx"}}).want(400)
	c.do("POST", "/api/environments/nope/resources", map[string]any{"kind": "application"}).want(404)
	if left := c.do("GET", "/api/resources", nil).want(200).list(); len(left) != 0 {
		t.Errorf("refused requests left resources behind: %v", left)
	}

	// engines without users get no database name; every engine gets a password
	redis := c.database("redis")
	if cfg := config(redis); cfg["db_name"] != "" || cfg["user"] != "" || len(cfg["password"].(string)) < 20 || cfg["backup_schedule"] != "daily" {
		t.Errorf("redis: %v", cfg)
	}
	if redis["name"] != "redis" {
		t.Errorf("name: %v", redis["name"])
	}
}

// ---------------- domains ----------------

func TestDomainConflicts(t *testing.T) {
	h := newHarness(t)
	h.st.SetSetting("proxy_secret", "route-secret")
	c := h.signedIn(true)
	one := c.imageApp("one", "app.example.com").want(201).object()
	for _, same := range []string{"https://APP.example.com/", "http://app.example.com", "app.example.com:8443"} {
		if r := c.imageApp("two", same); r.Code != 400 || !strings.Contains(r.errorText(), "one") {
			t.Errorf("%s was accepted next to app.example.com: %d %s", same, r.Code, r.Body)
		}
	}
	c.imageApp("api", "app.example.com/api").want(201) // another path is another route
	if r := c.imageApp("twice", "x.example.com", "http://x.example.com"); r.Code != 400 {
		t.Errorf("one resource claimed the same address twice: %d %s", r.Code, r.Body)
	}
	// a resource keeps its own address when it is saved again
	c.do("PUT", "/api/resources/"+one["uuid"].(string), map[string]any{"config": map[string]any{"domains": []string{"app.example.com", "www.example.com"}}}).want(200)

	// the dashboard's own address is taken, too — in both directions
	c.do("PUT", "/api/settings", map[string]string{"instance_domain": "Deploy.Example.com"}).want(200)
	if r := c.imageApp("clash", "deploy.example.com"); r.Code != 400 || !strings.Contains(r.errorText(), "dashboard") {
		t.Errorf("the dashboard's address was given to an app: %d %s", r.Code, r.Body)
	}
	if r := c.do("PUT", "/api/settings", map[string]string{"instance_domain": "www.example.com"}); r.Code != 400 {
		t.Errorf("an app's address was given to the dashboard: %d %s", r.Code, r.Body)
	}
	c.do("PUT", "/api/settings", map[string]string{"instance_domain": "deploy.example.com/path"}).want(400)

	// saving the dashboard domain rewrites the proxy route, readable by the owner only
	route := filepath.Join(h.dir, "proxy", "dynamic", "gethost.yml")
	raw, err := os.ReadFile(route)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Host(`deploy.example.com`)", "route-secret", "host.docker.internal:8000", "letsencrypt"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the dashboard route lacks %q:\n%s", want, raw)
		}
	}
	if info, _ := os.Stat(route); info.Mode().Perm() != 0o600 {
		t.Errorf("the route file holds the proxy secret but has mode %v", info.Mode().Perm())
	}
}

func TestGeneratedDomainFollowsHowTheDashboardWasReached(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	create := func(name string, headers ...string) string {
		t.Helper()
		o := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
			"kind": "application", "name": name, "generate_domain": true,
			"config": map[string]any{"source": "image", "image": "nginx:alpine"},
		}, headers...).want(201).object()
		urls, _ := o["urls"].([]any)
		if len(urls) != 1 {
			t.Fatalf("%s: urls %v", name, o["urls"])
		}
		return urls[0].(string)
	}
	// names under sslip.io resolve here: the address the browser used becomes part of the name
	lookupIP = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "gethost-check.192.168.1.50.sslip.io" {
			return []net.IPAddr{{IP: net.ParseIP("192.168.1.50")}}, nil
		}
		return nil, errors.New("no such host")
	}
	if got := create("Web Shop", "Host", "192.168.1.50:8000"); !strings.HasPrefix(got, "http://web-shop-") || !strings.HasSuffix(got, ".192.168.1.50.sslip.io") {
		t.Errorf("reached by address: %q", got)
	}
	// they do not (no internet, or a router that drops such answers): fall back to what always works here
	resetSslipChecks()
	lookupIP = func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("no such host") }
	if got := create("blog", "Host", "192.168.1.50:8000"); !strings.HasPrefix(got, "http://blog-") || !strings.HasSuffix(got, ".localhost") {
		t.Errorf("without sslip.io: %q", got)
	}
	// a wildcard domain wins over everything; an https name stays without a port wherever the proxy listens
	c.do("PUT", "/api/settings", map[string]string{"wildcard_domain": "*.apps.example.com", "proxy_https_port": "8443"}).want(200)
	if got := create("docs", "Host", "192.168.1.50:8000"); !strings.HasPrefix(got, "https://docs-") || !strings.HasSuffix(got, ".apps.example.com") {
		t.Errorf("with a wildcard domain: %q", got)
	}
	c.do("PUT", "/api/settings", map[string]string{"wildcard_domain": "http://apps.lan", "proxy_http_port": "8080"}).want(200)
	if got := create("wiki", "Host", "192.168.1.50:8000"); !strings.HasPrefix(got, "http://wiki-") || !strings.HasSuffix(got, ".apps.lan:8080") {
		t.Errorf("with a plain-HTTP wildcard domain: %q", got)
	}
	// nothing is generated when a domain was given, or for a compose project without a service to route to
	given := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "application", "generate_domain": true, "config": map[string]any{"source": "image", "image": "nginx", "domains": []string{"given.example.com"}},
	}).want(201).object()
	if urls, _ := given["urls"].([]any); len(urls) != 1 || urls[0] != "https://given.example.com" {
		t.Errorf("urls: %v", given["urls"])
	}
	compose := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "application", "generate_domain": true, "config": map[string]any{"source": "git", "git_url": "https://git.example.com/acme/stack.git", "build_pack": "compose"},
	}).want(201).object()
	if urls, _ := compose["urls"].([]any); len(urls) != 0 {
		t.Errorf("a compose project without a service got %v", compose["urls"])
	}
}

// ---------------- settings ----------------

func TestSettings(t *testing.T) {
	h := newHarness(t)
	admin, member := h.signedIn(true), h.signedIn(false)
	fresh := admin.do("GET", "/api/settings", nil).want(200).object()
	if fresh["proxy_http_port"] != "80" || fresh["proxy_https_port"] != "443" || fresh["notify_deployment_failed"] != "1" || fresh["notify_deployment_success"] != "0" {
		t.Errorf("defaults: %v", fresh)
	}
	if _, has := fresh["proxy_secret"]; has {
		t.Error("the settings show the proxy secret")
	}
	put := func(kv ...string) reply {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return admin.do("PUT", "/api/settings", m)
	}
	for name, r := range map[string]reply{
		"unknown key":             put("proxy_secret", "mine"),
		"session key":             put("device_secret", "mine"),
		"port out of range":       put("proxy_http_port", "70000"),
		"port not a number":       put("proxy_https_port", "https"),
		"both ports the same":     put("proxy_http_port", "8080", "proxy_https_port", "8080"),
		"https port equals http":  put("proxy_https_port", "80"),
		"switch not 0 or 1":       put("notify_backup_failed", "yes"),
		"wildcard with a path":    put("wildcard_domain", "apps.example.com/x"),
		"wildcard not a domain":   put("wildcard_domain", "apps example"),
		"dashboard domain broken": put("instance_domain", "https://"),
		"webhook not a URL":       put("notify_webhook_url", "hooks.example.com"),
		"webhook with a file URL": put("notify_webhook_url", "file:///etc/passwd"),
		"email":                   put("acme_email", "nobody"),
		"long name":               put("instance_name", strings.Repeat("n", 61)),
	} {
		if r.Code != 400 {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
	}
	saved := put("wildcard_domain", " *.Apps.Example.com ", "proxy_http_port", "8080", "proxy_https_port", "", "instance_name", " Mini ",
		"notify_webhook_url", "https://hooks.example.com/T000/B000", "notify_deployment_success", "1", "lan_ip", "6.6.6.6").want(200).object()
	if saved["wildcard_domain"] != "https://apps.example.com" || saved["proxy_http_port"] != "8080" || saved["proxy_https_port"] != "443" ||
		saved["instance_name"] != "Mini" || saved["notify_deployment_success"] != "1" || saved["lan_ip"] == "6.6.6.6" {
		t.Errorf("saved: %v", saved)
	}
	if got := put("wildcard_domain", "apps.lan").want(200).object()["wildcard_domain"]; got != "http://apps.lan" {
		t.Errorf("a name that cannot get a certificate: %v", got)
	}
	if got := put("wildcard_domain", "http://apps.example.com").want(200).object()["wildcard_domain"]; got != "http://apps.example.com" {
		t.Errorf("plain http asked for: %v", got)
	}
	if got := put("wildcard_domain", "").want(200).object()["wildcard_domain"]; got != "" {
		t.Errorf("cleared: %v", got)
	}
	// the webhook address is a credential of its own: members do not get to see it
	seen := member.do("GET", "/api/settings", nil).want(200).object()
	if seen["notify_webhook_url"] != "" || seen["instance_name"] != "Mini" {
		t.Errorf("what a member sees: %v", seen)
	}
	if got := admin.do("GET", "/api/settings", nil).object()["notify_webhook_url"]; got != "https://hooks.example.com/T000/B000" {
		t.Errorf("what an administrator sees: %v", got)
	}
	if got := admin.do("GET", "/api/auth/state", nil).object()["instance_name"]; got != "Mini" {
		t.Errorf("instance name in the state: %v", got)
	}
}

// ---------------- keys & servers ----------------

func testHostKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func TestKeys(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	made := c.do("POST", "/api/keys", map[string]string{"name": "deploy"})
	key := made.want(201).object()
	if !strings.HasPrefix(key["public_key"].(string), "ssh-ed25519 ") || strings.Contains(string(made.Body), "PRIVATE") {
		t.Fatalf("generated key: %s", made.Body)
	}
	if list := c.do("GET", "/api/keys", nil).want(200); strings.Contains(string(list.Body), "PRIVATE") || len(list.list()) != 1 {
		t.Fatalf("key list: %s", list.Body)
	}
	c.do("POST", "/api/keys", map[string]string{"name": ""}).want(400)
	if r := c.do("POST", "/api/keys", map[string]string{"name": "junk", "private_key": "not a key"}); r.Code != 400 {
		t.Errorf("junk was accepted as a key: %d", r.Code)
	}
	// an imported key, pasted from a Windows editor
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	imported := strings.ReplaceAll(string(pem.EncodeToMemory(block)), "\n", "\r\n")
	c.do("POST", "/api/keys", map[string]string{"name": "imported", "private_key": imported}).want(201)
	locked, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("open sesame"))
	if err != nil {
		t.Fatal(err)
	}
	if r := c.do("POST", "/api/keys", map[string]string{"name": "locked", "private_key": string(pem.EncodeToMemory(locked))}); r.Code != 400 || !strings.Contains(r.errorText(), "passphrase") {
		t.Errorf("a key with a passphrase: %d %s", r.Code, r.Body)
	}

	// a key that something still needs cannot be deleted
	sv := c.do("POST", "/api/servers", map[string]any{"name": "vps", "host": "203.0.113.10", "key_uuid": key["uuid"]}).want(201).object()
	app := c.gitApp(map[string]any{"git_url": "git@git.example.com:acme/shop.git", "git_key_id": key["id"]})
	if r := c.do("DELETE", "/api/keys/"+key["uuid"].(string), nil); r.Code != 409 || !strings.Contains(r.errorText(), "vps") || !strings.Contains(r.errorText(), "shop") {
		t.Fatalf("deleting a key in use: %d %s", r.Code, r.Body)
	}
	c.do("DELETE", "/api/servers/"+sv["uuid"].(string), nil).want(200)
	c.do("DELETE", "/api/keys/"+key["uuid"].(string), nil).want(409)
	c.do("PUT", "/api/resources/"+app["uuid"].(string), map[string]any{"config": map[string]any{"git_key_id": nil}}).want(200)
	c.do("DELETE", "/api/keys/"+key["uuid"].(string), nil).want(200)
	c.do("DELETE", "/api/keys/"+key["uuid"].(string), nil).want(404)
}

func TestServers(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	key := c.do("POST", "/api/keys", map[string]string{"name": "deploy"}).want(201).object()["uuid"]
	body := func(host string, port int) map[string]any {
		return map[string]any{"name": "vps", "host": host, "port": port, "user": "deploy", "key_uuid": key}
	}
	for name, b := range map[string]map[string]any{
		"an URL as host":    body("ssh://203.0.113.10", 22),
		"host with a port":  body("203.0.113.10:22", 22),
		"option as host":    body("-oProxyCommand=id", 22),
		"port out of range": body("203.0.113.10", 70000),
		"no key":            {"name": "vps", "host": "203.0.113.10"},
		"unknown key":       {"name": "vps", "host": "203.0.113.10", "key_uuid": "nope"},
		"no name":           {"host": "203.0.113.10", "key_uuid": key},
		"odd user":          {"name": "vps", "host": "203.0.113.10", "key_uuid": key, "user": "root; id"},
	} {
		if r := c.do("POST", "/api/servers", b); r.Code != 400 {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
	}
	sv := c.do("POST", "/api/servers", body(" 203.0.113.10 ", 0)).want(201).object()
	uuid := sv["uuid"].(string)
	if sv["host"] != "203.0.113.10" || sv["port"] != float64(22) || sv["user"] != "deploy" {
		t.Fatalf("created: %v", sv)
	}
	stored, _ := h.st.ServerByUUID(uuid)
	// the server was contacted once and its host key remembered
	if err := h.st.SetServerHostKey(stored.ID, testHostKey(t)); err != nil {
		t.Fatal(err)
	}
	fingerprint := func() string {
		f, _ := c.do("GET", "/api/servers/"+uuid, nil).want(200).object()["host_key_fingerprint"].(string)
		return f
	}
	if f := fingerprint(); !strings.HasPrefix(f, "ssh-ed25519 SHA256:") {
		t.Fatalf("fingerprint: %q", f)
	}
	renamed := body("203.0.113.10", 22)
	renamed["name"] = "vps-1"
	c.do("PUT", "/api/servers/"+uuid, renamed).want(200)
	if fingerprint() == "" {
		t.Error("renaming a server forgot its host key")
	}
	// at another address there is another machine: the old key says nothing about it
	c.do("PUT", "/api/servers/"+uuid, body("203.0.113.11", 22)).want(200)
	if f := fingerprint(); f != "" {
		t.Errorf("the host key of the old address is still pinned: %q", f)
	}
	h.st.SetServerHostKey(stored.ID, testHostKey(t))
	c.do("PUT", "/api/servers/"+uuid, body("203.0.113.11", 2222)).want(200)
	if f := fingerprint(); f != "" {
		t.Errorf("the host key of the old port is still pinned: %q", f)
	}
	h.st.SetServerHostKey(stored.ID, testHostKey(t))
	c.do("POST", "/api/servers/"+uuid+"/forget-host-key", nil).want(200)
	if f := fingerprint(); f != "" {
		t.Errorf("forgotten, but still there: %q", f)
	}

	// the machine GET.host runs on: a name, nothing else
	local := "/api/servers/" + h.local.UUID
	c.do("PUT", local, map[string]any{"name": "Mac mini", "host": "203.0.113.99", "user": "root"}).want(200)
	if got, _ := h.st.ServerByUUID(h.local.UUID); got.Name != "Mac mini" || got.Host != "localhost" || !got.IsLocal {
		t.Errorf("local server after the update: %+v", got)
	}
	c.do("POST", local+"/forget-host-key", nil).want(400)
	c.do("DELETE", local, nil).want(400)

	// a server with resources stays
	c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "application", "server_uuid": uuid, "config": map[string]any{"source": "image", "image": "nginx"},
	}).want(201)
	c.do("DELETE", "/api/servers/"+uuid, nil).want(400)
}

func TestProjectsAndEnvironments(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	p := c.do("POST", "/api/projects", map[string]string{"name": " Shop ", "description": " the web shop "}).want(201).object()
	uuid := p["uuid"].(string)
	envs, _ := p["environments"].([]any)
	if p["name"] != "Shop" || p["description"] != "the web shop" || len(envs) != 1 {
		t.Fatalf("created: %v", p)
	}
	production := envs[0].(map[string]any)["uuid"].(string)
	c.do("POST", "/api/projects", map[string]string{"name": ""}).want(400)
	c.do("PUT", "/api/projects/"+uuid, map[string]string{"name": "Store", "description": ""}).want(200)
	if got := c.do("GET", "/api/projects/"+uuid, nil).want(200).object(); got["name"] != "Store" || got["description"] != "" {
		t.Errorf("after the update: %v", got)
	}
	staging := c.do("POST", "/api/projects/"+uuid+"/environments", map[string]string{"name": " Staging "}).want(201).object()
	if staging["name"] != "staging" {
		t.Errorf("environment: %v", staging)
	}
	c.do("POST", "/api/projects/"+uuid+"/environments", map[string]string{"name": "staging"}).want(400)
	c.do("POST", "/api/projects/"+uuid+"/environments", map[string]string{"name": "with space"}).want(400)

	app := c.do("POST", "/api/environments/"+production+"/resources", map[string]any{
		"kind": "application", "config": map[string]any{"source": "image", "image": "nginx"},
	}).want(201).object()
	var count float64
	for _, x := range c.do("GET", "/api/projects", nil).want(200).list() {
		if x["uuid"] == uuid {
			count, _ = x["resource_count"].(float64)
		}
	}
	if count != 1 {
		t.Errorf("resource_count: %v", count)
	}
	c.do("DELETE", "/api/environments/"+production, nil).want(400) // not empty
	c.do("DELETE", "/api/projects/"+uuid, nil).want(400)
	c.do("DELETE", "/api/resources/"+app["uuid"].(string), nil).want(200)
	c.do("DELETE", "/api/environments/"+production, nil).want(200)
	c.do("DELETE", "/api/environments/"+staging["uuid"].(string), nil).want(400) // the last one
	c.do("DELETE", "/api/projects/"+uuid, nil).want(200)
	c.do("GET", "/api/projects/"+uuid, nil).want(404)
}

// ---------------- variables ----------------

func TestVariables(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	path := "/api/resources/" + c.imageApp("web").want(201).object()["uuid"].(string) + "/env"
	v := func(k, val string) map[string]any { return map[string]any{"key": k, "value": val} }
	for name, vars := range map[string][]map[string]any{
		"a name with a dash":    {v("MY-VAR", "x")},
		"a name with a space":   {v("MY VAR", "x")},
		"a name with a digit":   {v("1ST", "x")},
		"a name with an equals": {v("A=B", "x")},
		"the same name twice":   {v("A", "1"), v("A", "2")},
		"a NUL in the value":    {v("A", "x\x00y")},
		"a huge value":          {v("A", strings.Repeat("x", maxEnvValueLen+1))},
	} {
		if r := c.do("PUT", path, vars); r.Code != 400 {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
	}
	many := []map[string]any{}
	for i := 0; i <= maxEnvVars; i++ {
		many = append(many, v(fmt.Sprintf("V%d", i), "x"))
	}
	c.do("PUT", path, many).want(400)

	saved := c.do("PUT", path, []map[string]any{
		{"key": " PEM ", "value": "line 1\r\nline 2\n", "is_secret": true},
		{"key": "", "value": "a row left empty"},
		{"key": "NODE_ENV", "value": "production", "is_build": true},
	}).want(200).list()
	if len(saved) != 2 {
		t.Fatalf("saved: %v", saved)
	}
	byKey := map[string]map[string]any{}
	for _, e := range c.do("GET", path, nil).want(200).list() {
		byKey[e["key"].(string)] = e
	}
	if byKey["PEM"]["value"] != "line 1\nline 2\n" || byKey["PEM"]["is_secret"] != true || byKey["NODE_ENV"]["is_build"] != true {
		t.Errorf("stored: %v", byKey)
	}
	// saving replaces the whole set
	c.do("PUT", path, []map[string]any{v("ONLY", "one")}).want(200)
	if left := c.do("GET", path, nil).list(); len(left) != 1 || left[0]["key"] != "ONLY" {
		t.Errorf("after replacing: %v", left)
	}
}

// ---------------- webhooks ----------------

// The webhook addresses shown for an application have to be ones a git host can call.
func TestWebhookAddresses(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.gitApp(nil)["uuid"].(string)
	base := func(headers ...string) string {
		t.Helper()
		hooks, _ := c.do("GET", "/api/resources/"+uuid, nil, headers...).want(200).object()["webhooks"].(map[string]any)
		gh, _ := hooks["github"].(string)
		if !strings.HasSuffix(gh, "/webhooks/github/"+uuid) {
			t.Fatalf("github hook: %q", gh)
		}
		return strings.TrimSuffix(gh, "/webhooks/github/"+uuid)
	}
	set := func(kv ...string) {
		t.Helper()
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		c.do("PUT", "/api/settings", m).want(200)
	}
	// without a dashboard domain: the address in use
	if got := base("Host", "192.168.1.50:8000"); got != "http://192.168.1.50:8000" {
		t.Errorf("no dashboard domain: %q", got)
	}
	if got := base("Host", "deploy.example.com", "X-Forwarded-Proto", "https"); got != "https://deploy.example.com" {
		t.Errorf("behind a tunnel: %q", got)
	}
	// with one: that name, whatever address the dashboard is open on
	set("instance_domain", "deploy.example.com")
	if got := base("Host", "localhost:8000"); got != "https://deploy.example.com" {
		t.Errorf("dashboard domain: %q", got)
	}
	// https names never get a port guessed (see publicAddress)
	set("proxy_http_port", "8080", "proxy_https_port", "8443")
	if got := base("Host", "localhost:8000"); got != "https://deploy.example.com" {
		t.Errorf("https dashboard domain with the proxy on other ports: %q", got)
	}
	// plain-HTTP names are opened directly, on the port of the proxy
	set("instance_domain", "http://dash.lan")
	if got := base("Host", "localhost:8000"); got != "http://dash.lan:8080" {
		t.Errorf("http dashboard domain with the proxy on another port: %q", got)
	}
	// reached under its own name, the address in use wins: it is known to work
	if got := base("Host", "dash.lan:9000"); got != "http://dash.lan:9000" {
		t.Errorf("reached under its own name: %q", got)
	}
	if got := base("Host", "DASH.lan", "X-Forwarded-Proto", "https"); got != "https://DASH.lan" {
		t.Errorf("reached under its own name through something that adds TLS: %q", got)
	}
	// a port given with the domain is kept
	set("instance_domain", "http://dash.lan:81")
	if got := base("Host", "localhost:8000"); got != "http://dash.lan:81" {
		t.Errorf("dashboard domain that names its port: %q", got)
	}
}

func signature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestWebhooks(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	app := c.gitApp(map[string]any{"branch": "main"})
	uuid, secret := app["uuid"].(string), config(app)["webhook_secret"].(string)
	res := h.resource(uuid)
	deployments := func() []store.Deployment {
		d, err := h.st.Deployments(res.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	newest := func() store.Deployment { return deployments()[0] }
	world := h.client() // nobody is signed in on the git host
	world.csrf = false
	const sha = "0123456789abcdef0123456789abcdef01234567"
	push := func(ref, after string) []byte {
		b, _ := json.Marshal(map[string]any{"ref": ref, "after": after, "deleted": false})
		return b
	}

	// ---- GitHub and the hosts that speak its format
	gh := "/webhooks/github/" + uuid
	body := push("refs/heads/main", sha)
	world.do("POST", gh, body, "X-GitHub-Event", "push").want(401)
	world.do("POST", gh, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature("another-secret", body)).want(401)
	if n := len(deployments()); n != 0 {
		t.Fatalf("unsigned requests started %d deployments", n)
	}
	if r := world.do("POST", gh, body, "X-GitHub-Event", "ping", "X-Hub-Signature-256", "sha256="+signature(secret, body)).want(200); !strings.Contains(string(r.Body), "pong") {
		t.Errorf("ping: %s", r.Body)
	}
	world.do("POST", gh, body, "X-GitHub-Event", "issues", "X-Hub-Signature-256", "sha256="+signature(secret, body)).want(200)
	other := push("refs/heads/feature", sha)
	world.do("POST", gh, other, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, other)).want(200)
	gone := []byte(`{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000","deleted":true}`)
	world.do("POST", gh, gone, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, gone)).want(200)
	if n := len(deployments()); n != 0 {
		t.Fatalf("events that deploy nothing started %d deployments", n)
	}
	started := world.do("POST", gh, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, body)).want(202).object()
	// what is deployed is what the branch points to then, not the commit of the event: an event
	// that arrives late or is delivered again must not put an older commit back into production
	if d := newest(); d.UUID != started["deployment"] || d.CommitSHA != "" || d.Trigger != "github push" || d.Status != "queued" {
		t.Fatalf("deployment: %+v", d)
	}
	// the same document as a form field, as GitHub sends it when asked to
	form := []byte("payload=" + url.QueryEscape(string(body)))
	world.do("POST", gh, form, "Content-Type", "application/x-www-form-urlencoded", "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, form)).want(202)
	// Gitea signs without the "sha256=" prefix and names its headers after itself
	world.do("POST", gh, body, "X-Gitea-Event", "push", "X-Gitea-Signature", signature(secret, body)).want(202)
	// a tag is deployed by an application that tracks that tag
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"branch": "v1.2"}}).want(200)
	tag := push("refs/tags/v1.2", sha)
	world.do("POST", gh, tag, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, tag)).want(202)
	world.do("POST", gh, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, body)).want(200) // main is not tracked any more
	// … also when the application names the tag in full
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"branch": "refs/tags/v1.2"}}).want(200)
	world.do("POST", gh, tag, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, tag)).want(202)
	sameName := push("refs/heads/v1.2", sha) // a branch of the same name is something else
	world.do("POST", gh, sameName, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, sameName)).want(200)
	world.do("POST", gh, []byte("{"), "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, []byte("{"))).want(400)
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"branch": "main"}}).want(200)

	// ---- GitLab
	gl := "/webhooks/gitlab/" + uuid
	before := len(deployments())
	world.do("POST", gl, body, "X-Gitlab-Event", "Push Hook").want(401)
	world.do("POST", gl, body, "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", "guess").want(401)
	world.do("POST", gl, body, "X-Gitlab-Event", "Merge Request Hook", "X-Gitlab-Token", secret).want(200)
	if n := len(deployments()); n != before {
		t.Fatalf("GitLab requests that deploy nothing started %d deployments", n-before)
	}
	lab := []byte(`{"ref":"refs/heads/main","after":"` + sha + `","checkout_sha":"89abcdef0123456789abcdef0123456789abcdef"}`)
	world.do("POST", gl, lab, "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret).want(202)
	if d := newest(); d.CommitSHA != "" || d.Trigger != "gitlab push" {
		t.Fatalf("deployment: %+v", d)
	}
	gone = []byte(`{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000"}`)
	before = len(deployments())
	world.do("POST", gl, gone, "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret).want(200)
	if n := len(deployments()); n != before {
		t.Fatalf("a deleted branch started a deployment")
	}

	// ---- anything else
	hook := "/webhooks/deploy/" + uuid
	world.do("POST", hook, nil).want(401)
	world.do("POST", hook+"?secret=guess", nil).want(401)
	world.do("POST", hook+"?secret="+secret+"&commit=main%3Bid", nil).want(400)
	world.do("POST", hook+"?secret="+secret+"&commit=0000000", nil).want(400)
	world.do("POST", hook+"?secret="+secret, nil).want(202)
	if d := newest(); d.CommitSHA != "" || d.Trigger != "webhook" {
		t.Fatalf("deployment: %+v", d)
	}
	world.do("POST", hook+"?commit=abcdef1", nil, "X-GetHost-Secret", secret).want(202)
	if d := newest(); d.CommitSHA != "abcdef1" {
		t.Fatalf("deployment: %+v", d)
	}
	world.do("GET", hook+"?secret="+secret, nil).want(404) // only POST deploys

	// with automatic deployment off, pushes are ignored; asking explicitly still works
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"auto_deploy": false}}).want(200)
	before = len(deployments())
	world.do("POST", gh, body, "X-GitHub-Event", "push", "X-Hub-Signature-256", "sha256="+signature(secret, body)).want(200)
	world.do("POST", gl, lab, "X-Gitlab-Event", "Push Hook", "X-Gitlab-Token", secret).want(200)
	if n := len(deployments()); n != before {
		t.Fatalf("pushes deployed although automatic deployment is off")
	}
	world.do("POST", hook, nil, "X-GetHost-Secret", secret).want(202)

	// nothing but applications, nothing unknown, nothing huge
	db := c.database("postgresql")
	world.do("POST", "/webhooks/deploy/"+db["uuid"].(string)+"?secret=", nil).want(404)
	world.do("POST", "/webhooks/github/"+strings.Repeat("0", 16), body).want(404)
	world.do("POST", gh, bytes.Repeat([]byte("x"), maxWebhookBody+1), "X-GitHub-Event", "push").want(413)
}

// ---------------- deployments ----------------

func TestDeploymentLogCursor(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.imageApp("web").want(201).object()["uuid"].(string)
	d, err := h.st.CreateDeployment(h.resource(uuid).ID, "test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		UUID         string `json:"uuid"`
		Status       string `json:"status"`
		Logs         string `json:"logs"`
		LogCursor    int64  `json:"log_cursor"`
		ResourceName string `json:"resource_name"`
		ResourceUUID string `json:"resource_uuid"`
	}
	get := func(query string) answer {
		t.Helper()
		var a answer
		if err := json.Unmarshal(c.do("GET", "/api/deployments/"+d.UUID+query, nil).want(200).Body, &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	h.st.AppendDeploymentLog(d.ID, "first\n")
	a := get("")
	if a.Logs != "first\n" || a.LogCursor == 0 || a.ResourceName != "web" || a.ResourceUUID != uuid || a.Status != "queued" {
		t.Fatalf("first read: %+v", a)
	}
	h.st.AppendDeploymentLog(d.ID, "second\n")
	b := get(fmt.Sprint("?after=", a.LogCursor))
	if b.Logs != "second\n" || b.LogCursor <= a.LogCursor {
		t.Fatalf("second read: %+v", b)
	}
	if again := get(fmt.Sprint("?after=", b.LogCursor)); again.Logs != "" || again.LogCursor != b.LogCursor {
		t.Fatalf("nothing new, but: %+v", again)
	}
	for _, q := range []string{"?after=-5", "?after=nonsense", "?after=0"} {
		if all := get(q); all.Logs != "first\nsecond\n" {
			t.Errorf("%s: %q", q, all.Logs)
		}
	}
	c.do("GET", "/api/deployments/nope", nil).want(404)

	// a deployment outlives its resource in nobody's list, but an open page must not break
	h.st.DeleteResource(h.resource(uuid).ID)
	c.do("GET", "/api/deployments/"+d.UUID, nil).want(404)
}

func TestDeployCancelAndRollbackRules(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.imageApp("web").want(201).object()["uuid"].(string)
	res := h.resource(uuid)

	c.do("POST", "/api/resources/"+uuid+"/deploy", map[string]string{"commit": "not a commit"}).want(400)
	first := c.do("POST", "/api/resources/"+uuid+"/deploy", nil).want(202).object() // no body is fine
	second := c.do("POST", "/api/resources/"+uuid+"/deploy", map[string]any{}).want(202).object()
	// no worker runs in this test: the first was replaced by the second before it started
	if d, _ := h.st.DeploymentByUUID(first["uuid"].(string)); d.Status != "cancelled" {
		t.Errorf("the superseded deployment is %s", d.Status)
	}
	c.do("POST", "/api/deployments/"+first["uuid"].(string)+"/cancel", nil).want(409)
	c.do("POST", "/api/deployments/"+second["uuid"].(string)+"/cancel", nil).want(200)
	c.do("POST", "/api/deployments/"+second["uuid"].(string)+"/cancel", nil).want(409)
	c.do("POST", "/api/deployments/nope/cancel", nil).want(404)

	// rolling back needs a deployment that worked and recorded what it ran
	c.do("POST", "/api/deployments/"+second["uuid"].(string)+"/rollback", nil).want(400)
	good, _ := h.st.CreateDeployment(res.ID, "test", "", "")
	h.st.StartDeployment(good.ID)
	h.st.FinishDeployment(good.ID, "success")
	c.do("POST", "/api/deployments/"+good.UUID+"/rollback", nil).want(400) // no image recorded
	h.st.SetDeploymentImage(good.ID, "nginx@sha256:"+strings.Repeat("ab", 32))
	back := c.do("POST", "/api/deployments/"+good.UUID+"/rollback", nil).want(202).object()
	if back["rollback_of"] != good.UUID || !strings.HasPrefix(back["trigger"].(string), "rollback (") {
		t.Errorf("rollback deployment: %v", back)
	}
	list := c.do("GET", "/api/resources/"+uuid+"/deployments", nil).want(200).list()
	if len(list) != 4 || list[0]["uuid"] != back["uuid"] {
		t.Errorf("deployments, newest first: %v", list)
	}

	// a compose project goes back by commit
	stack := c.gitApp(map[string]any{"git_url": "https://git.example.com/acme/stack.git", "build_pack": "compose"})
	old, _ := h.st.CreateDeployment(h.resource(stack["uuid"].(string)).ID, "test", "", "")
	h.st.StartDeployment(old.ID)
	h.st.FinishDeployment(old.ID, "success")
	c.do("POST", "/api/deployments/"+old.UUID+"/rollback", nil).want(400)
	h.st.SetDeploymentCommit(old.ID, "0123456789abcdef0123456789abcdef01234567", "add the cart")
	c.do("POST", "/api/deployments/"+old.UUID+"/rollback", nil).want(202)

	// a database has backups instead
	db := c.database("postgresql")
	dump, _ := h.st.CreateDeployment(h.resource(db["uuid"].(string)).ID, "test", "", "")
	h.st.StartDeployment(dump.ID)
	h.st.FinishDeployment(dump.ID, "success")
	if r := c.do("POST", "/api/deployments/"+dump.UUID+"/rollback", nil); r.Code != 400 || !strings.Contains(r.errorText(), "backup") {
		t.Errorf("rollback of a database: %d %s", r.Code, r.Body)
	}
}

// The list of deployments says which of them can be put back as they were. What is built on the
// server goes by the builds that are kept: those of the newest successful deployments.
func TestDeploymentListSaysWhatCanBeRolledBackTo(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	add := func(uuid, status, image, commit string) string {
		t.Helper()
		d, err := h.st.CreateDeployment(h.resource(uuid).ID, "test", "", "")
		if err != nil {
			t.Fatal(err)
		}
		h.st.StartDeployment(d.ID)
		if image != "" {
			h.st.SetDeploymentImage(d.ID, image)
		}
		if commit != "" {
			h.st.SetDeploymentCommit(d.ID, commit, "a change")
		}
		h.st.FinishDeployment(d.ID, status)
		return d.UUID
	}
	// check compares what the list says about the named deployments
	check := func(what, uuid string, want map[string]bool) {
		t.Helper()
		got := map[string]bool{}
		for _, d := range c.do("GET", "/api/resources/"+uuid+"/deployments", nil).want(200).list() {
			can, isBool := d["can_roll_back"].(bool)
			if !isBool {
				t.Fatalf("%s: a deployment without can_roll_back: %v", what, d)
			}
			got[d["uuid"].(string)] = can
		}
		if len(got) != len(want) {
			t.Fatalf("%s: %d deployments listed, want %d", what, len(got), len(want))
		}
		for id, can := range want {
			if got[id] != can {
				t.Errorf("%s: can_roll_back of a deployment is %v, want %v", what, got[id], can)
			}
		}
	}
	const commit = "0123456789abcdef0123456789abcdef01234567"

	// built on the server: the builds of the two newest successful versions are kept
	built := c.gitApp(map[string]any{"build_pack": "dockerfile", "keep_images": 2})["uuid"].(string)
	repo := "gh-" + built
	v1 := add(built, "success", repo+":aaa", commit)
	v2 := add(built, "success", repo+":bbb", commit)
	v3 := add(built, "failed", repo+":ccc", commit) // built, but it never answered
	v4 := add(built, "success", repo+":ddd", commit)
	check("three versions", built, map[string]bool{v1: false, v2: true, v3: false, v4: true})
	back := add(built, "success", repo+":bbb", commit) // a rollback to the second version runs its build
	check("after a rollback", built, map[string]bool{v1: false, v2: true, v3: false, v4: true, back: true})
	v5 := add(built, "success", repo+":eee", commit)
	check("a newer version", built, map[string]bool{v1: false, v2: true, v3: false, v4: false, back: true, v5: true})
	running, err := h.st.CreateDeployment(h.resource(built).ID, "test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	h.st.StartDeployment(running.ID)
	h.st.SetDeploymentImage(running.ID, repo+":fff") // built, not yet answering
	check("while the next one runs", built, map[string]bool{v1: false, v2: true, v3: false, v4: false, back: true, v5: true, running.UUID: false})
	h.st.FinishDeployment(running.ID, "cancelled")
	// the setting decides, and the list follows it
	c.do("PUT", "/api/resources/"+built, map[string]any{"config": map[string]any{"keep_images": 3}}).want(200)
	check("three builds kept", built, map[string]bool{v1: false, v2: true, v3: false, v4: true, back: true, v5: true, running.UUID: false})

	// an image from a registry is pulled again if it is gone: every version that recorded one
	pulled := c.imageApp("web").want(201).object()["uuid"].(string)
	var all []string
	for i := 0; i < 5; i++ {
		all = append(all, add(pulled, "success", "nginx@sha256:"+strings.Repeat(strconv.Itoa(i), 64), ""))
	}
	noImage := add(pulled, "success", "", "")
	failed := add(pulled, "failed", "nginx@sha256:"+strings.Repeat("9", 64), "")
	want := map[string]bool{noImage: false, failed: false}
	for _, id := range all {
		want[id] = true
	}
	check("an image from a registry", pulled, want)

	// a compose project goes back by its commit
	stack := c.gitApp(map[string]any{"git_url": "https://git.example.com/acme/stack.git", "build_pack": "compose"})["uuid"].(string)
	withCommit := add(stack, "success", "", commit)
	without := add(stack, "success", "", "")
	broken := add(stack, "failed", "", commit)
	check("a compose project", stack, map[string]bool{withCommit: true, without: false, broken: false})

	// Where an application comes from can be changed, and its older deployments stay what they
	// were. Built here once, an image from a registry today: a build counts while it is kept.
	moved := c.gitApp(map[string]any{"build_pack": "dockerfile", "keep_images": 2})["uuid"].(string)
	own := "gh-" + moved
	b1 := add(moved, "success", own+":aaa", commit)
	b2 := add(moved, "success", own+":bbb", commit)
	b3 := add(moved, "success", own+":ccc", commit)
	c.do("PUT", "/api/resources/"+moved, map[string]any{"config": map[string]any{"source": "image", "image": "nginx:alpine"}}).want(200)
	check("built once, an image today", moved, map[string]bool{b1: false, b2: true, b3: true})
	const digestStart = "111111111111" // what a deployment of an image records in the place of a commit
	p1 := add(moved, "success", "nginx@sha256:"+strings.Repeat("1", 64), digestStart)
	check("built once, an image today, one version later", moved, map[string]bool{b1: false, b2: false, b3: true, p1: true})
	// … and back: the image from the registry can be pulled again however many builds came after it
	c.do("PUT", "/api/resources/"+moved, map[string]any{"config": map[string]any{"source": "git", "build_pack": "dockerfile"}}).want(200)
	b4 := add(moved, "success", own+":ddd", commit)
	b5 := add(moved, "success", own+":eee", commit)
	check("an image once, built today", moved, map[string]bool{b1: false, b2: false, b3: false, p1: true, b4: true, b5: true})
	c.do("POST", "/api/deployments/"+p1+"/rollback", nil).want(202)
	// as a compose project it goes back by commits, and the start of a digest is none
	h.st.FinishDeployment(h.newest(moved).ID, "cancelled")
	c.do("PUT", "/api/resources/"+moved, map[string]any{"config": map[string]any{"build_pack": "compose"}}).want(200)
	check("a compose project today", moved, map[string]bool{b1: true, b2: true, b3: true, p1: false, b4: true, b5: true, h.newest(moved).UUID: false})
	if r := c.do("POST", "/api/deployments/"+p1+"/rollback", nil); r.Code != 400 || !strings.Contains(r.errorText(), "no commit") {
		t.Errorf("a compose project was sent back to the start of a digest: %d %s", r.Code, r.Body)
	}

	// a database has backups instead
	db := c.database("postgresql")["uuid"].(string)
	started := add(db, "success", "postgres:17", "")
	check("a database", db, map[string]bool{started: false})

	// and what the list offers is what a rollback accepts
	c.do("POST", "/api/deployments/"+v2+"/rollback", nil).want(202)
	c.do("POST", "/api/deployments/"+withCommit+"/rollback", nil).want(202)
	c.do("POST", "/api/deployments/"+without+"/rollback", nil).want(400)
	c.do("POST", "/api/deployments/"+v3+"/rollback", nil).want(400)
}

func TestDeployRunsThroughTheEngine(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	created := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "application", "name": "web", "deploy": true,
		"config": map[string]any{"source": "image", "image": "nginx:alpine", "port": 80, "domains": []string{"web.example.com"}},
	}).want(201).object()
	uuid := created["uuid"].(string)
	h.ex.answer(func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "{{.State.Status}}|"):
			return "running|healthy|0|0\n", nil
		case cmd == docker.PSCommand:
			return uuid + "||running|Up 3 seconds\n", nil
		case strings.Contains(cmd, "{{.LoggingDriver}}"):
			return "json-file\n", nil
		case strings.Contains(cmd, "RepoDigests"):
			return "nginx@sha256:" + strings.Repeat("cd", 32) + "\n", nil
		case strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}'"):
			return "null\n", nil // an image without labels
		}
		return "", nil
	})
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop) // runs before the harness waits for the engine
	h.eng.Start(ctx, 1)

	list := c.do("GET", "/api/resources/"+uuid+"/deployments", nil).want(200).list()
	if len(list) != 1 || !strings.HasPrefix(list[0]["trigger"].(string), "manual (user") {
		t.Fatalf("deployments: %v", list)
	}
	dep := "/api/deployments/" + list[0]["uuid"].(string)
	until(t, "the deployment to finish", func() bool {
		s := c.do("GET", dep, nil).want(200).object()["status"]
		return s != "queued" && s != "running"
	})
	done := c.do("GET", dep, nil).want(200).object()
	if done["status"] != "success" || !strings.Contains(done["logs"].(string), "Deployment finished successfully.") {
		t.Fatalf("deployment: %v", done)
	}
	// an image application records exactly which image ran, so that a rollback finds it again
	if done["image"] != "nginx@sha256:"+strings.Repeat("cd", 32) {
		t.Errorf("recorded image: %v", done["image"])
	}
	if got := c.do("GET", "/api/resources/"+uuid, nil).want(200).object()["status"]; got != "running" {
		t.Errorf("resource status: %v", got)
	}
	c.do("POST", dep+"/cancel", nil).want(409)
	c.do("POST", dep+"/rollback", nil).want(202)
}

// ---------------- actions & deletion ----------------

func TestActions(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.imageApp("web").want(201).object()["uuid"].(string)
	res := h.resource(uuid)
	// nothing was deployed yet: Docker knows no container of this resource
	h.ex.answer(func(cmd string) (string, error) {
		if cmd == docker.ActionCommand(uuid, "start") || cmd == docker.ActionCommand(uuid, "restart") {
			return docker.NotDeployed + "\n", errors.New("exit status 3")
		}
		return "", nil
	})
	started := c.do("POST", "/api/resources/"+uuid+"/start", nil).want(202).object()
	if d, err := h.st.DeploymentByUUID(started["uuid"].(string)); err != nil || d.Status != "queued" || !strings.HasPrefix(d.Trigger, "start (") {
		t.Fatalf("starting something never deployed should deploy it: %+v %v", d, err)
	}
	c.do("POST", "/api/resources/"+uuid+"/restart", nil).want(202)
	c.do("POST", "/api/resources/"+uuid+"/stop", nil).want(200) // nothing to stop is no error

	// it runs: the action is passed on
	h.ex.answer(func(cmd string) (string, error) {
		if cmd == docker.ActionCommand(uuid, "restart") {
			return "0123456789ab\n", nil
		}
		if cmd == docker.PSCommand {
			return uuid + "||running|Up 2 hours\n", nil
		}
		return "", nil
	})
	if out := c.do("POST", "/api/resources/"+uuid+"/restart", nil).want(200).object()["output"]; out != "0123456789ab" {
		t.Errorf("output: %v", out)
	}
	if got := h.resource(uuid).Status; got != "running" {
		t.Errorf("status after the action: %q", got)
	}
	h.ex.answer(func(cmd string) (string, error) {
		if cmd == docker.ActionCommand(uuid, "stop") {
			return "Error response from daemon: cannot stop container", errors.New("exit status 1")
		}
		return "", nil
	})
	if r := c.do("POST", "/api/resources/"+uuid+"/stop", nil); r.Code != 502 || !strings.Contains(r.errorText(), "stop failed") {
		t.Errorf("a failing action: %d %s", r.Code, r.Body)
	}

	// while something else works on the resource, actions and deletion wait their turn
	holding, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- h.eng.Exclusive(res.ID, func() error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	c.do("POST", "/api/resources/"+uuid+"/restart", nil).want(409)
	c.do("DELETE", "/api/resources/"+uuid, nil).want(409)
	c.do("POST", "/api/resources/"+uuid+"/deploy", nil).want(202) // a deployment queues up behind it
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestDeleteResource(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	uuid := c.imageApp("web").want(201).object()["uuid"].(string)
	// the server refuses: nothing is forgotten, and the answer says that insisting is possible
	h.ex.answer(func(cmd string) (string, error) {
		if strings.Contains(cmd, "docker rm") {
			return "permission denied while trying to connect to the Docker daemon socket", errors.New("exit status 1")
		}
		return "", nil
	})
	r := c.do("DELETE", "/api/resources/"+uuid+"?volumes=1", nil).want(400)
	if r.object()["can_force"] != true || !strings.Contains(r.errorText(), "permission denied") {
		t.Fatalf("clean-up failure: %s", r.Body)
	}
	c.do("GET", "/api/resources/"+uuid, nil).want(200)
	c.do("DELETE", "/api/resources/"+uuid+"?volumes=1&force=1", nil).want(200)
	c.do("GET", "/api/resources/"+uuid, nil).want(404)

	// data is only removed when asked for
	h.ex.answer(nil)
	keep := c.imageApp("keep").want(201).object()["uuid"].(string)
	c.do("DELETE", "/api/resources/"+keep, nil).want(200)
	h.ex.mu.Lock()
	defer h.ex.mu.Unlock()
	for _, cmd := range h.ex.cmds {
		if strings.Contains(cmd, keep) && strings.Contains(cmd, "docker volume rm") {
			t.Errorf("volumes were removed without being asked: %s", cmd)
		}
	}
}

// ---------------- backups ----------------

func TestBackups(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	db := c.database("postgresql")
	uuid := db["uuid"].(string)
	const dump = "-- PostgreSQL database dump\n"
	release := make(chan struct{})
	var missing, unreachable bool
	var mu sync.Mutex
	h.ex.answer(func(cmd string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(cmd, "pg_dump"):
			mu.Unlock()
			<-release
			mu.Lock()
			return "", nil
		case strings.HasPrefix(cmd, "wc -c"):
			return fmt.Sprintln(len(dump)), nil
		case strings.HasPrefix(cmd, "[ -f "):
			if unreachable {
				return "", errors.New("ssh: connect to host 203.0.113.10 port 22: connection refused")
			}
			if missing {
				return "GETHOST_FILE_MISSING\n", nil
			}
		case strings.HasPrefix(cmd, "cat "):
			return dump, nil
		case strings.HasPrefix(cmd, "rm -f "):
			if unreachable {
				return "", errors.New("ssh: connect to host 203.0.113.10 port 22: connection refused")
			}
		}
		return "", nil
	})
	set := func(fn func()) { mu.Lock(); fn(); mu.Unlock() }

	app := c.imageApp("web").want(201).object()["uuid"].(string)
	c.do("POST", "/api/resources/"+app+"/backups", nil).want(400) // only databases

	// the answer comes at once; the dump runs on
	b := c.do("POST", "/api/resources/"+uuid+"/backups", nil).want(202).object()
	id := b["uuid"].(string)
	if b["status"] != "running" || !strings.HasSuffix(b["filename"].(string), ".dump.gz") {
		t.Fatalf("started backup: %v", b)
	}
	c.do("POST", "/api/resources/"+uuid+"/backups", nil).want(409) // one at a time
	c.do("GET", "/api/backups/"+id+"/download", nil).want(409)
	c.do("POST", "/api/backups/"+id+"/restore", nil).want(400)
	c.do("DELETE", "/api/backups/"+id, nil).want(409)
	close(release)
	until(t, "the backup to finish", func() bool {
		return c.do("GET", "/api/resources/"+uuid+"/backups", nil).want(200).list()[0]["status"] != "running"
	})
	list := c.do("GET", "/api/resources/"+uuid+"/backups", nil).list()
	if len(list) != 1 || list[0]["status"] != "success" || list[0]["size"] != float64(len(dump)) {
		t.Fatalf("backups: %v", list)
	}

	got := c.do("GET", "/api/backups/"+id+"/download", nil).want(200)
	if string(got.Body) != dump || !strings.Contains(got.Header.Get("Content-Disposition"), `filename="postgresql-`) || got.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("download: %q %v", got.Body, got.Header)
	}
	c.do("POST", "/api/backups/"+id+"/restore", nil).want(200)

	// a file that is gone and a server that cannot be reached are different problems
	set(func() { missing = true })
	c.do("GET", "/api/backups/"+id+"/download", nil).want(404)
	c.do("POST", "/api/backups/"+id+"/restore", nil).want(404)
	set(func() { missing, unreachable = false, true })
	c.do("GET", "/api/backups/"+id+"/download", nil).want(502)
	if r := c.do("POST", "/api/backups/"+id+"/restore", nil); r.Code != 502 || !strings.Contains(r.errorText(), "connection refused") {
		t.Errorf("restore from an unreachable server: %d %s", r.Code, r.Body)
	}
	// a backup whose file cannot be removed stays listed: a dump nobody knows of would stay on the server for good
	if r := c.do("DELETE", "/api/backups/"+id, nil); r.Code != 502 || !strings.Contains(r.errorText(), "stays listed") {
		t.Errorf("deleting a backup on an unreachable server: %d %s", r.Code, r.Body)
	}
	if left := c.do("GET", "/api/resources/"+uuid+"/backups", nil).list(); len(left) != 1 {
		t.Errorf("the backup is gone from the list although its file is still on the server: %v", left)
	}
	set(func() { unreachable = false })

	c.do("DELETE", "/api/backups/"+id, nil).want(200)
	c.do("GET", "/api/backups/"+id+"/download", nil).want(404)
	if left := c.do("GET", "/api/resources/"+uuid+"/backups", nil).list(); len(left) != 0 {
		t.Errorf("after deleting: %v", left)
	}
}
