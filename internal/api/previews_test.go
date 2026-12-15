package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

// pullRequestBody is an event about pull request n of repo, from a branch of head (nil: the fork is gone).
func pullRequestBody(action string, n int, repo, branch string, head *string) []byte {
	pr := map[string]any{"head": map[string]any{"ref": branch, "repo": nil}}
	if head != nil {
		pr["head"] = map[string]any{"ref": branch, "repo": map[string]any{"full_name": *head}}
	}
	b, _ := json.Marshal(map[string]any{
		"action": action, "number": n, "pull_request": pr,
		"repository": map[string]any{"full_name": repo},
	})
	return b
}

func TestPullRequestPreviews(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	const repo = "acme/shop"
	same := repo
	app := c.gitApp(map[string]any{
		"git_url": "https://github.com/acme/shop.git", "branch": "main", "previews": true,
		"domains": []string{"http://shop.192.168.1.50.sslip.io"},
		"volumes": []string{"shop-data:/data"}, "port_mappings": []string{"8080:3000"},
	})
	uuid, secret := app["uuid"].(string), config(app)["webhook_secret"].(string)
	parent := h.resource(uuid)
	c.do("PUT", "/api/resources/"+uuid+"/env", []map[string]any{
		{"key": "API_KEY", "value": "s3cret", "is_secret": true},
	}).want(200)

	world := h.client()
	world.csrf = false
	send := func(body []byte) reply {
		t.Helper()
		return world.do("POST", "/webhooks/github/"+uuid, body, "X-GitHub-Event", "pull_request",
			"X-Hub-Signature-256", "sha256="+signature(secret, body))
	}
	previews := func() []store.Resource {
		t.Helper()
		p, err := h.st.Previews(parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// unsigned events do nothing
	opened := pullRequestBody("opened", 7, repo, "feature/cart", &same)
	world.do("POST", "/webhooks/github/"+uuid, opened, "X-GitHub-Event", "pull_request").want(401)

	// a pull request from a fork is never built
	fork := "mallory/shop"
	if r := send(pullRequestBody("opened", 8, repo, "main", &fork)).want(200); !strings.Contains(string(r.Body), "fork") {
		t.Errorf("fork: %s", r.Body)
	}
	send(pullRequestBody("opened", 9, repo, "main", nil)).want(200)
	// … nor one of another repository
	if r := send(pullRequestBody("opened", 10, "acme/other", "x", &same)).want(200); !strings.Contains(string(r.Body), "acme/other") {
		t.Errorf("another repository: %s", r.Body)
	}
	// labels, assignments and the like do nothing
	send(pullRequestBody("labeled", 7, repo, "feature/cart", &same)).want(200)
	if n := len(previews()); n != 0 {
		t.Fatalf("%d previews after events that make none", n)
	}

	// a pull request from a branch of the repository makes a preview and deploys it
	started := send(opened).want(202).object()
	ps := previews()
	if len(ps) != 1 {
		t.Fatalf("previews: %+v", ps)
	}
	p := ps[0]
	if p.UUID != started["preview"] || p.Name != parent.Name+"-pr-7" || p.PRNumber != 7 || p.ParentID != parent.ID || p.EnvironmentID != parent.EnvironmentID {
		t.Fatalf("preview: %+v", p)
	}
	pc, err := docker.ParseApp(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Branch != "feature/cart" || len(pc.Volumes) != 0 || len(pc.PortMappings) != 0 || pc.Previews || pc.AutoDeploy || pc.WebhookSecret == "" || pc.WebhookSecret == secret {
		t.Errorf("preview config: %s", p.Config)
	}
	if len(pc.Domains) != 1 || pc.Domains[0] != "http://pr-7-shop.192.168.1.50.sslip.io" {
		t.Errorf("preview domains: %v", pc.Domains)
	}
	vars, _ := h.st.EnvVars(p.ID)
	if len(vars) != 1 || vars[0].Key != "API_KEY" || vars[0].Value != "s3cret" || !vars[0].IsSecret {
		t.Errorf("preview variables: %+v", vars)
	}
	if d := h.newest(p.UUID); d.UUID != started["deployment"] || d.Trigger != "github pull request #7" {
		t.Errorf("deployment: %+v", d)
	}

	// a new commit deploys the same preview again, with the application's variables as they are now
	c.do("PUT", "/api/resources/"+uuid+"/env", []map[string]any{{"key": "API_KEY", "value": "rotated"}}).want(200)
	again := send(pullRequestBody("synchronize", 7, repo, "feature/cart", &same)).want(202).object()
	if again["preview"] != p.UUID || len(previews()) != 1 {
		t.Fatalf("synchronize made another preview: %v", again)
	}
	if vars, _ := h.st.EnvVars(p.ID); len(vars) != 1 || vars[0].Value != "rotated" {
		t.Errorf("variables after synchronize: %+v", vars)
	}
	if pc2, _ := docker.ParseApp(h.resource(p.UUID).Config); pc2.WebhookSecret != pc.WebhookSecret || pc2.Domains[0] != pc.Domains[0] {
		t.Errorf("synchronize changed the preview's own settings: %+v", pc2)
	}

	// the application's page lists it, and the preview's page names its application
	view := c.do("GET", "/api/resources/"+uuid, nil).want(200).object()
	list, _ := view["previews"].([]any)
	if len(list) != 1 {
		t.Fatalf("previews in the view: %v", view["previews"])
	}
	if s := list[0].(map[string]any); s["pr_number"] != float64(7) || s["branch"] != "feature/cart" || s["pr_url"] != "https://github.com/acme/shop/pull/7" {
		t.Errorf("summary: %v", s)
	}
	pv := c.do("GET", "/api/resources/"+p.UUID, nil).want(200).object()
	if pv["parent_uuid"] != uuid || pv["pr_number"] != float64(7) || pv["pr_url"] != "https://github.com/acme/shop/pull/7" || pv["previews"] != nil {
		t.Errorf("preview view: %v", pv)
	}
	// the preview's own webhook does not make previews
	pvSecret := pc.WebhookSecret
	b := pullRequestBody("opened", 11, repo, "x", &same)
	world.do("POST", "/webhooks/github/"+p.UUID, b, "X-GitHub-Event", "pull_request", "X-Hub-Signature-256", "sha256="+signature(pvSecret, b)).want(200)
	// and a preview cannot be given previews
	c.do("PUT", "/api/resources/"+p.UUID, map[string]any{"config": map[string]any{"previews": true}}).want(400)

	// closing the pull request removes the preview
	send(pullRequestBody("closed", 7, repo, "feature/cart", &same)).want(202)
	until(t, "the preview to be removed", func() bool { return len(previews()) == 0 })
	send(pullRequestBody("closed", 7, repo, "feature/cart", &same)).want(200) // nothing left to remove

	// switched off: nothing happens
	c.do("PUT", "/api/resources/"+uuid, map[string]any{"config": map[string]any{"previews": false}}).want(200)
	if r := send(opened).want(200); !strings.Contains(string(r.Body), "switched off") {
		t.Errorf("previews off: %s", r.Body)
	}
	if len(previews()) != 0 {
		t.Fatal("a preview was made with previews switched off")
	}
}

func TestPreviewLimitAndCascade(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	c.do("PUT", "/api/settings", map[string]string{"wildcard_domain": "*.apps.example.com"}).want(200)
	app := c.gitApp(map[string]any{"git_url": "https://github.com/acme/shop.git", "previews": true})
	uuid, secret := app["uuid"].(string), config(app)["webhook_secret"].(string)
	parent := h.resource(uuid)
	world := h.client()
	world.csrf = false
	same := "acme/shop"
	for n := 1; n <= maxPreviews+1; n++ {
		b := pullRequestBody("opened", n, same, fmt.Sprintf("b%d", n), &same)
		r := world.do("POST", "/webhooks/github/"+uuid, b, "X-GitHub-Event", "pull_request", "X-Hub-Signature-256", "sha256="+signature(secret, b))
		if n <= maxPreviews {
			r.want(202)
		} else if r.Code != 400 || !strings.Contains(r.errorText(), "previews") {
			t.Fatalf("preview %d over the limit: %d %s", n, r.Code, r.Body)
		}
	}
	ps, _ := h.st.Previews(parent.ID)
	if len(ps) != maxPreviews {
		t.Fatalf("%d previews", len(ps))
	}
	// under a wildcard domain, one level deep so that a wildcard certificate covers it
	pc, _ := docker.ParseApp(ps[0].Config)
	if len(pc.Domains) != 1 || pc.Domains[0] != "https://pr-1-"+slug(parent.Name)+".apps.example.com" {
		t.Errorf("domain under the wildcard: %v", pc.Domains)
	}
	// removing the application removes its previews
	h.eng.Wait(10e9)
	c.do("DELETE", "/api/resources/"+uuid, nil).want(200)
	if ps, _ := h.st.Previews(parent.ID); len(ps) != 0 {
		t.Fatalf("%d previews outlived their application", len(ps))
	}
	for _, p := range ps {
		c.do("GET", "/api/resources/"+p.UUID, nil).want(404)
	}
}

func TestPreviewsAreRefusedWhereTheyCannotWork(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	post := func(cfg map[string]any) reply {
		return c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{"kind": "application", "config": cfg})
	}
	post(map[string]any{"source": "image", "image": "nginx:alpine", "previews": true}).want(400)
	post(map[string]any{"source": "git", "git_url": repoWithToken, "build_pack": "compose", "previews": true}).want(400)
	// no wildcard domain and an address that is not generated: nowhere to put a preview
	r := post(map[string]any{"source": "git", "git_url": repoWithToken, "previews": true, "domains": []string{"https://shop.example.com"}}).want(400)
	if !strings.Contains(r.errorText(), "wildcard") {
		t.Errorf("no address for previews: %s", r.Body)
	}
	post(map[string]any{"source": "git", "git_url": repoWithToken, "previews": true, "domains": []string{"http://shop.localhost"}}).want(201)
}

func TestGitHubToken(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer github_pat_good" {
			w.WriteHeader(401)
			w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		w.Write([]byte(`{"login":"octocat"}`))
	}))
	defer gh.Close()
	h := newHarness(t)
	h.api.GitHubAPI = gh.URL
	admin, member := h.signedIn(true), h.signedIn(false)

	member.do("GET", "/api/github", nil).want(403)
	member.do("PUT", "/api/github", map[string]string{"token": "github_pat_good"}).want(403)
	if o := admin.do("GET", "/api/github", nil).want(200).object(); o["configured"] != false {
		t.Fatalf("before: %v", o)
	}
	admin.do("PUT", "/api/github", map[string]string{"token": "two words"}).want(400)
	if r := admin.do("PUT", "/api/github", map[string]string{"token": "github_pat_bad"}).want(400); !strings.Contains(r.errorText(), "token") {
		t.Errorf("bad token: %s", r.Body)
	}
	if h.st.Setting("github_token", "") != "" {
		t.Fatal("a token GitHub refused was stored")
	}
	r := admin.do("PUT", "/api/github", map[string]string{"token": " github_pat_good "}).want(200)
	if o := r.object(); o["configured"] != true || o["login"] != "octocat" || strings.Contains(string(r.Body), "github_pat_good") {
		t.Fatalf("after: %s", r.Body)
	}
	if h.st.Setting("github_token", "") != "github_pat_good" {
		t.Fatal("the token was not stored")
	}
	for _, path := range []string{"/api/github", "/api/settings"} {
		if b := admin.do("GET", path, nil).want(200).Body; strings.Contains(string(b), "github_pat_good") {
			t.Errorf("%s shows the token: %s", path, b)
		}
	}
	if o := admin.do("PUT", "/api/github", map[string]string{"token": ""}).want(200).object(); o["configured"] != false || o["login"] != "" {
		t.Fatalf("removed: %v", o)
	}
	if h.st.Setting("github_token", "") != "" {
		t.Fatal("the token is still stored")
	}
}
