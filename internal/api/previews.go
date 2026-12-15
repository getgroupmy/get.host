package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/github"
	"github.com/getgroupmy/get.host/internal/store"
)

// Previews of pull requests. A pull request from a branch of the application's own repository is
// deployed as an application of its own: a copy of the application's configuration and variables,
// built from the pull request's branch, at an address of its own. Every new commit on the branch
// deploys it again, and closing the pull request removes it with everything it wrote.
//
// Pull requests from forks are never built: whoever can open one on a public repository could
// otherwise run any program on this machine (a Dockerfile runs commands while it is built).

// maxPreviews is how many previews an application may have at once.
const maxPreviews = 10

var previewMu sync.Mutex

// previewName is the name of the preview of pull request n of an application.
func previewName(parent string, n int) string {
	return fmt.Sprintf("%s-pr-%d", parent, n)
}

// previewDomain is the address of the preview of pull request n. Under a wildcard domain it is a
// name of its own there, one level deep (pr-7-shop.apps.example.com), so that a wildcard
// certificate of the wildcard domain covers it, as Cloudflare's does. Without one, an application
// whose address is a generated sslip.io, nip.io or .localhost name gets a name next to it.
func (s *Server) previewDomain(parent *store.Resource, c *docker.AppConfig, n int) (string, error) {
	sub := fmt.Sprintf("pr-%d-%s", n, slug(parent.Name))
	if wildcard := s.Store.Setting("wildcard_domain", ""); wildcard != "" {
		if sv, err := s.Store.ServerByID(parent.ServerID); err == nil && sv.IsLocal {
			return generatedDomain(sub, wildcard, nil, s.proxyHTTPPort()), nil
		}
	}
	for _, d := range c.Domains {
		u, err := url.Parse(d)
		if err != nil || u.Hostname() == "" {
			continue
		}
		host := u.Hostname()
		for _, helper := range []string{".sslip.io", ".nip.io", ".localhost"} {
			if label, rest, found := strings.Cut(host, "."); found && strings.HasSuffix(host, helper) {
				u.Host = strings.Replace(u.Host, host, fmt.Sprintf("pr-%d-%s.%s", n, label, rest), 1)
				u.Path = ""
				return u.String(), nil
			}
		}
	}
	return "", errors.New("previews need an address for each pull request: set a wildcard domain in Settings " +
		"(with *.example.com pointing here), or give the application a generated sslip.io address")
}

// checkPreviews refuses previews where they cannot work.
func (s *Server) checkPreviews(res *store.Resource, c *docker.AppConfig) error {
	if !c.Previews {
		return nil
	}
	if res.ParentID != 0 {
		return errors.New("a preview has no previews of its own")
	}
	_, err := s.previewDomain(res, c, 1)
	return err
}

// pullRequestEvent is what GitHub (and Gitea, Forgejo) sends about a pull request.
type pullRequestEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Head struct {
			Ref  string `json:"ref"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// pullRequest deploys, deploys again or removes the preview a pull request event is about.
func (s *Server) pullRequest(w http.ResponseWriter, parent *store.Resource, c *docker.AppConfig, body []byte) {
	var p pullRequestEvent
	if err := json.Unmarshal(body, &p); err != nil {
		writeErr(w, 400, "invalid JSON payload")
		return
	}
	switch {
	case parent.ParentID != 0:
		message(w, 200, "ignored: this is the webhook of a preview")
		return
	case !c.Previews:
		message(w, 200, "ignored: previews of pull requests are switched off for this application")
		return
	case c.Source != "git" || c.BuildPack == "compose":
		message(w, 200, "ignored: previews are made of applications built from a git repository, and not of compose projects")
		return
	case p.Number <= 0 || p.Repository.FullName == "":
		writeErr(w, 400, "the event names no pull request")
		return
	}
	if owner, repo, ok := github.RepoOf(c.GitURL); ok && !strings.EqualFold(owner+"/"+repo, p.Repository.FullName) {
		message(w, 200, "ignored: the pull request is in "+p.Repository.FullName+", this application deploys "+owner+"/"+repo)
		return
	}
	switch p.Action {
	case "closed":
		s.removePreview(w, parent, p.Number)
		return
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		message(w, 200, "ignored: nothing to do when a pull request is "+strings.ReplaceAll(p.Action, "_", " "))
		return
	}
	head := p.PullRequest.Head
	if head.Repo == nil || !strings.EqualFold(head.Repo.FullName, p.Repository.FullName) {
		message(w, 200, "ignored: the pull request comes from a fork — previews are only built from branches of the repository itself")
		return
	}
	preview, err := s.upsertPreview(parent, c, p.Number, head.Ref)
	if err != nil {
		fail(w, err)
		return
	}
	d, err := s.Engine.Enqueue(preview, "github pull request #"+strconv.Itoa(p.Number), "", "")
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 202, map[string]string{"deployment": d.UUID, "preview": preview.UUID})
}

// upsertPreview creates the preview of a pull request, or brings an existing one up to date with
// the application: its configuration and variables are the application's, with the pull request's
// branch and the preview's own address. Volumes and host ports are left out: the application uses
// them, and a preview must neither write its files nor take its ports.
func (s *Server) upsertPreview(parent *store.Resource, c *docker.AppConfig, n int, branch string) (*store.Resource, error) {
	// two events about one pull request, delivered at once, make one preview
	previewMu.Lock()
	defer previewMu.Unlock()
	preview, err := s.Store.PreviewOf(parent.ID, n)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	pc := *c
	pc.Branch = branch
	pc.Volumes, pc.PortMappings = nil, nil
	pc.Previews, pc.AutoDeploy = false, false
	pc.KeepImages = 1
	if preview != nil {
		old, err := docker.ParseApp(preview.Config)
		if err != nil {
			return nil, err
		}
		pc.Domains, pc.WebhookSecret = old.Domains, old.WebhookSecret
	} else {
		previews, err := s.Store.Previews(parent.ID)
		if err != nil {
			return nil, err
		}
		if len(previews) >= maxPreviews {
			return nil, fmt.Errorf("%s already has %d previews: close pull requests to make room", parent.Name, maxPreviews)
		}
		d, err := s.previewDomain(parent, c, n)
		if err != nil {
			return nil, err
		}
		pc.Domains = []string{d}
		pc.WebhookSecret = store.RandomHex(20)
	}
	pc.Normalize()
	if err := pc.Validate(); err != nil {
		return nil, fmt.Errorf("the pull request's branch cannot be deployed: %w", err)
	}
	raw, err := json.Marshal(pc)
	if err != nil {
		return nil, err
	}
	if preview == nil {
		res := &store.Resource{UUID: store.NewUUID(), EnvironmentID: parent.EnvironmentID, ServerID: parent.ServerID, Kind: store.KindApp,
			Name: previewName(parent.Name, n), Description: fmt.Sprintf("Preview of pull request #%d", n), Config: raw, ParentID: parent.ID, PRNumber: n}
		if err := s.domainConflict(pc.Domains, parent.ServerID, 0); err != nil {
			return nil, err
		}
		if preview, err = s.Store.CreateResource(res); err != nil {
			return nil, err
		}
		s.Store.Audit("GitHub", "create preview", preview.Name)
	} else {
		preview.Config = raw
		if err := s.Store.UpdateResource(preview); err != nil {
			return nil, err
		}
	}
	vars, err := s.Store.EnvVars(parent.ID)
	if err != nil {
		return nil, err
	}
	if err := s.Store.ReplaceEnvVars(preview.ID, vars); err != nil {
		return nil, err
	}
	return preview, nil
}

// removePreview removes the preview of a closed pull request, with its data. It goes on after the
// answer: GitHub waits ten seconds at most.
func (s *Server) removePreview(w http.ResponseWriter, parent *store.Resource, n int) {
	preview, err := s.Store.PreviewOf(parent.ID, n)
	if errors.Is(err, store.ErrNotFound) {
		message(w, 200, "no preview of pull request #"+strconv.Itoa(n))
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	go func() {
		if err := s.Engine.Delete(context.Background(), preview, true, false); err != nil {
			log.Printf("the preview %s of the closed pull request #%d could not be removed: %v", preview.Name, n, err)
			return
		}
		s.Store.Audit("GitHub", "delete preview", preview.Name)
	}()
	writeJSON(w, 202, map[string]string{"message": "removing the preview of pull request #" + strconv.Itoa(n)})
}

// previewSummary is what the page of an application shows of one of its previews.
type previewSummary struct {
	UUID     string   `json:"uuid"`
	Name     string   `json:"name"`
	PRNumber int      `json:"pr_number"`
	PRURL    string   `json:"pr_url,omitempty"`
	Branch   string   `json:"branch"`
	Status   string   `json:"status"`
	URLs     []string `json:"urls"`
}

// pullRequestURL is the page of pull request n on GitHub, for applications from GitHub.
func pullRequestURL(gitURL string, n int) string {
	if owner, repo, ok := github.RepoOf(gitURL); ok {
		return fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, n)
	}
	return ""
}

// previewSummaries lists the previews of an application.
func (s *Server) previewSummaries(parent *store.Resource, c *docker.AppConfig) []previewSummary {
	previews, err := s.Store.Previews(parent.ID)
	if err != nil {
		return nil
	}
	out := []previewSummary{}
	for _, p := range previews {
		sum := previewSummary{UUID: p.UUID, Name: p.Name, PRNumber: p.PRNumber, PRURL: pullRequestURL(c.GitURL, p.PRNumber), Status: p.Status, URLs: []string{}}
		if pc, err := docker.ParseApp(p.Config); err == nil {
			sum.Branch = pc.Branch
			if pc.Domains != nil {
				sum.URLs = pc.Domains
			}
		}
		out = append(out, sum)
	}
	return out
}

// ---------------- the GitHub token ----------------

// settingGitHubLogin is the account the token belongs to, as GitHub named it when it was stored.
const settingGitHubLogin = "github_login"

// getGitHub says whether a token is stored, and whose. The token itself never leaves GET.host.
func (s *Server) getGitHub(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, map[string]any{
		"configured": s.Store.Setting(github.SettingToken, "") != "",
		"login":      s.Store.Setting(settingGitHubLogin, ""),
	})
}

// putGitHub stores the token commit statuses are set with, once GitHub accepted it; an empty token
// removes it.
func (s *Server) putGitHub(w http.ResponseWriter, r *http.Request, u *store.User) {
	var b struct {
		Token string `json:"token"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	token := strings.TrimSpace(b.Token)
	if token == "" {
		for _, k := range []string{github.SettingToken, settingGitHubLogin} {
			if err := s.Store.SetSetting(k, ""); err != nil {
				fail(w, err)
				return
			}
		}
		s.Store.Audit(u.Email, "remove GitHub token", "")
		s.getGitHub(w, r, u)
		return
	}
	if len(token) > 255 || strings.ContainsAny(token, " \t\r\n") {
		writeErr(w, 400, "that is not a GitHub token")
		return
	}
	login, err := (&github.Client{API: s.GitHubAPI, Token: token}).User(r.Context())
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.Store.SetSetting(github.SettingToken, token); err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.SetSetting(settingGitHubLogin, login); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "set GitHub token", login)
	s.getGitHub(w, r, u)
}
