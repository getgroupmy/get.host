package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/getgroupmy/get.host/internal/store"
)

func TestRepoOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme/shop":                    "acme/shop",
		"https://github.com/acme/shop.git":                "acme/shop",
		"https://github.com/acme/shop/":                   "acme/shop",
		"https://x-access-token:abc@github.com/acme/shop": "acme/shop",
		"https://GitHub.com/Acme/Shop.git":                "Acme/Shop",
		"ssh://git@github.com/acme/shop.git":              "acme/shop",
		"git@github.com:acme/shop.git":                    "acme/shop",
		"git@github.com:acme/my.site":                     "acme/my.site",
		"https://gitlab.com/acme/shop.git":                "",
		"https://github.com/acme":                         "",
		"https://github.com/acme/shop/tree/main":          "",
		"https://github.com.evil.example/acme/shop":       "",
		"git@gitlab.com:acme/shop.git":                    "",
		"file:///srv/git/shop":                            "",
		"https://github.com/acme/..":                      "",
		"":                                                "",
	} {
		owner, repo, ok := RepoOf(in)
		got := ""
		if ok {
			got = owner + "/" + repo
		}
		if got != want {
			t.Errorf("RepoOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeGitHub records the requests it gets and answers like GitHub.
type fakeGitHub struct {
	mu       sync.Mutex
	requests []recorded
	token    string
	status   int // answer to status requests; 201 when 0
}

type recorded struct {
	Method, Path, Auth string
	Body               Status
}

func (f *fakeGitHub) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := recorded{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization")}
		json.Unmarshal(body, &rec.Body)
		f.mu.Lock()
		f.requests = append(f.requests, rec)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+f.token {
			w.WriteHeader(401)
			w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		switch {
		case r.URL.Path == "/user":
			w.Write([]byte(`{"login":"octo"}`))
		case strings.HasPrefix(r.URL.Path, "/repos/"):
			if f.status != 0 {
				w.WriteHeader(f.status)
				w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
				return
			}
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeGitHub) seen() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestClient(t *testing.T) {
	f := &fakeGitHub{token: "good"}
	srv := f.server(t)
	c := &Client{API: srv.URL, Token: "good"}
	if login, err := c.User(t.Context()); err != nil || login != "octo" {
		t.Fatalf("User = %q, %v", login, err)
	}
	if _, err := (&Client{API: srv.URL, Token: "bad"}).User(t.Context()); err == nil || !strings.Contains(err.Error(), "does not accept the token") {
		t.Fatalf("a wrong token: %v", err)
	}
	err := c.SetStatus(t.Context(), "acme", "shop", sha, Status{State: "success", Context: "GET.host: shop",
		Description: strings.Repeat("x", 200), TargetURL: "javascript:alert(1)"})
	if err != nil {
		t.Fatal(err)
	}
	got := f.seen()[2]
	if got.Method != "POST" || got.Path != "/repos/acme/shop/statuses/"+sha {
		t.Fatalf("request %s %s", got.Method, got.Path)
	}
	if n := len([]rune(got.Body.Description)); n != 140 || got.Body.TargetURL != "" {
		t.Fatalf("description of %d characters, target %q: long text is cut, and only web addresses are links", n, got.Body.TargetURL)
	}
	for _, bad := range [][3]string{{"acme", "shop", "abc"}, {"acme/x", "shop", sha}, {"acme", "../shop", sha}} {
		if err := c.SetStatus(t.Context(), bad[0], bad[1], bad[2], Status{State: "pending"}); err == nil {
			t.Errorf("%v was sent", bad)
		}
	}
	f.status = 403
	if err := c.SetStatus(t.Context(), "acme", "shop", sha, Status{State: "pending"}); err == nil || !strings.Contains(err.Error(), "permission to write commit statuses") {
		t.Fatalf("a token without access: %v", err)
	}
}

func testStore(t *testing.T) *store.Store {
	st, err := store.Open(filepath.Join(t.TempDir(), "gethost.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	return st
}

func TestReporter(t *testing.T) {
	f := &fakeGitHub{token: "tok"}
	srv := f.server(t)
	st := testStore(t)
	rp := &Reporter{Store: st, API: srv.URL}
	app := &store.Resource{ID: 1, Kind: store.KindApp, Name: "shop",
		Config: []byte(`{"source":"git","git_url":"https://github.com/acme/shop.git","domains":["https://shop.example.com"]}`)}
	d := &store.Deployment{UUID: "dep1"}

	// without a token nothing is sent
	if err := rp.Report(app, d, sha, "pending"); err != nil || len(f.seen()) != 0 {
		t.Fatalf("without a token: %v, %d requests", err, len(f.seen()))
	}
	st.SetSetting(SettingToken, "tok")
	st.SetSetting("instance_domain", "http://host.example.net")
	if err := rp.Report(app, d, sha, "pending"); err != nil {
		t.Fatal(err)
	}
	if err := rp.Report(app, d, sha, "success"); err != nil {
		t.Fatal(err)
	}
	if err := rp.Report(app, d, sha, "failure"); err != nil {
		t.Fatal(err)
	}
	seen := f.seen()
	if len(seen) != 3 {
		t.Fatalf("%d requests", len(seen))
	}
	want := []Status{
		{State: "pending", Context: "GET.host: shop", Description: "Deploying", TargetURL: "http://host.example.net/#/d/dep1"},
		{State: "success", Context: "GET.host: shop", Description: "Live at https://shop.example.com", TargetURL: "https://shop.example.com"},
		{State: "failure", Context: "GET.host: shop", Description: "The deployment failed", TargetURL: "http://host.example.net/#/d/dep1"},
	}
	for i, w := range want {
		if seen[i].Body != w || seen[i].Path != "/repos/acme/shop/statuses/"+sha || seen[i].Auth != "Bearer tok" {
			t.Errorf("status %d: %s %+v, want %+v", i, seen[i].Path, seen[i].Body, w)
		}
	}

	// the previews of an application share one context, named after the application
	proj, err := st.CreateProject(0, "p", "")
	if err != nil {
		t.Fatal(err)
	}
	envs, err := st.Environments(proj.ID) // a project comes with its first environment
	if err != nil || len(envs) == 0 {
		t.Fatal(envs, err)
	}
	env := envs[0]
	sv, err := st.CreateServer(&store.Server{Name: "here", Host: "localhost", IsLocal: true})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateResource(&store.Resource{EnvironmentID: env.ID, ServerID: sv.ID, Kind: store.KindApp, Name: "shop", Config: app.Config})
	if err != nil {
		t.Fatal(err)
	}
	preview := &store.Resource{ID: 9, Kind: store.KindApp, Name: "shop-pr-7", ParentID: parent.ID, PRNumber: 7,
		Config: []byte(`{"source":"git","git_url":"git@github.com:acme/shop.git","domains":["https://pr-7-shop.example.com"]}`)}
	if err := rp.Report(preview, d, sha, "success"); err != nil {
		t.Fatal(err)
	}
	if got := f.seen()[3].Body; got.Context != "GET.host: shop preview" || got.TargetURL != "https://pr-7-shop.example.com" {
		t.Fatalf("preview status %+v", got)
	}

	// applications from elsewhere, and images, are not reported
	for _, cfg := range []string{
		`{"source":"git","git_url":"https://gitlab.com/acme/shop.git"}`,
		`{"source":"image","image":"nginx:alpine"}`,
	} {
		other := &store.Resource{Kind: store.KindApp, Name: "x", Config: []byte(cfg)}
		before := len(f.seen())
		if err := rp.Report(other, d, sha, "success"); err != nil || len(f.seen()) != before {
			t.Errorf("%s was reported", cfg)
		}
	}
}
