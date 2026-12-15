package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

// Webhooks are how a git host or a CI job asks for a deployment. Each application has its own
// secret; a request that does not prove it knows the secret learns nothing and starts nothing.

const maxWebhookBody = 5 << 20

func message(w http.ResponseWriter, code int, text string) {
	writeJSON(w, code, map[string]string{"message": text})
}

// webhookApp finds the application a webhook is for and reads the request body.
func (s *Server) webhookApp(w http.ResponseWriter, r *http.Request) (*store.Resource, *docker.AppConfig, []byte) {
	res, err := s.Store.ResourceByUUID(r.PathValue("uuid"))
	if err != nil || res.Kind != store.KindApp {
		writeErr(w, 404, "not found")
		return nil, nil, nil
	}
	c, err := docker.ParseApp(res.Config)
	if err != nil || c.WebhookSecret == "" {
		writeErr(w, 404, "not found")
		return nil, nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, 413, "request body too large")
		} else {
			writeErr(w, 400, "could not read the request body")
		}
		return nil, nil, nil
	}
	return res, c, body
}

// zeroCommit reports whether a commit id is the all-zero id git hosts send for "no commit".
func zeroCommit(sha string) bool {
	return sha == "" || strings.Trim(sha, "0") == ""
}

// watchedRef reports whether a pushed ref is the branch (or tag) the application deploys. The
// application names it as "main" or "v1.2", or in full as "refs/tags/v1.2".
func watchedRef(ref, branch string) bool {
	if strings.HasPrefix(branch, "refs/") {
		return ref == branch
	}
	return ref == "refs/heads/"+branch || ref == "refs/tags/"+branch
}

// pushed starts a deployment for a push event, if the application wants one. What is deployed is
// what the branch points to when the deployment runs, not the commit the event names: events can
// arrive out of order or be delivered again much later, and neither may put an older commit back
// into production.
func (s *Server) pushed(w http.ResponseWriter, res *store.Resource, c *docker.AppConfig, source, ref string) {
	if !c.AutoDeploy {
		message(w, 200, "automatic deployment is switched off for this application")
		return
	}
	if c.Source != "git" {
		message(w, 200, "this application is not built from a git repository")
		return
	}
	if !watchedRef(ref, c.Branch) {
		message(w, 200, "ignored: push to "+ref+", this application deploys "+c.Branch)
		return
	}
	s.enqueueFromHook(w, res, source, "")
}

func (s *Server) enqueueFromHook(w http.ResponseWriter, res *store.Resource, source, commit string) {
	d, err := s.Engine.Enqueue(res, source, commit, "")
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 202, map[string]string{"deployment": d.UUID})
}

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := r.Header.Get(n); v != "" {
			return v
		}
	}
	return ""
}

// githubWebhook takes push and pull request events from GitHub and from the hosts that speak its
// webhook format (Gitea, Forgejo, Gogs). They sign the body with HMAC-SHA256 under the
// application's secret.
func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, body := s.webhookApp(w, r)
	if res == nil {
		return
	}
	mac := hmac.New(sha256.New, []byte(c.WebhookSecret))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	got := strings.TrimPrefix(firstHeader(r, "X-Hub-Signature-256", "X-Gitea-Signature", "X-Forgejo-Signature", "X-Gogs-Signature"), "sha256=")
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(got))) {
		writeErr(w, 401, "invalid signature: use this application's webhook secret as the secret of the webhook")
		return
	}
	// GitHub can send the JSON document as a form field
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			writeErr(w, 400, "invalid form body")
			return
		}
		body = []byte(form.Get("payload"))
	}
	switch firstHeader(r, "X-GitHub-Event", "X-Gitea-Event", "X-Forgejo-Event", "X-Gogs-Event") {
	case "ping":
		message(w, 200, "pong")
		return
	case "pull_request":
		s.pullRequest(w, res, c, body)
		return
	case "push":
	default:
		message(w, 200, "ignored: only push and pull request events start a deployment")
		return
	}
	var p struct {
		Ref     string `json:"ref"`
		After   string `json:"after"`
		Deleted bool   `json:"deleted"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		writeErr(w, 400, "invalid JSON payload")
		return
	}
	if p.Deleted || zeroCommit(p.After) {
		message(w, 200, "ignored: the branch was deleted")
		return
	}
	s.pushed(w, res, c, "github push", p.Ref)
}

// gitlabWebhook takes push events from GitLab, which sends the secret itself in a header.
func (s *Server) gitlabWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, body := s.webhookApp(w, r)
	if res == nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), []byte(c.WebhookSecret)) != 1 {
		writeErr(w, 401, "invalid token: use this application's webhook secret as the secret token of the webhook")
		return
	}
	switch r.Header.Get("X-Gitlab-Event") {
	case "Push Hook", "Tag Push Hook":
	default:
		message(w, 200, "ignored: only push events start a deployment")
		return
	}
	var p struct {
		Ref   string `json:"ref"`
		After string `json:"after"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		writeErr(w, 400, "invalid JSON payload")
		return
	}
	if zeroCommit(p.After) {
		message(w, 200, "ignored: the branch was deleted")
		return
	}
	s.pushed(w, res, c, "gitlab push", p.Ref)
}

// genericWebhook deploys on request: for CI jobs and git hosts without a format of their own.
// The secret travels in the X-GetHost-Secret header or, where no header can be set, in the URL.
func (s *Server) genericWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, _ := s.webhookApp(w, r)
	if res == nil {
		return
	}
	secret := r.Header.Get("X-GetHost-Secret")
	if secret == "" {
		secret = r.URL.Query().Get("secret")
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(c.WebhookSecret)) != 1 {
		writeErr(w, 401, "invalid secret")
		return
	}
	commit := strings.TrimSpace(r.URL.Query().Get("commit"))
	if commit != "" && (!reCommit.MatchString(commit) || zeroCommit(commit)) {
		writeErr(w, 400, "a commit is given by its hash (7 to 64 hexadecimal characters)")
		return
	}
	if commit != "" && c.Source != "git" {
		commit = ""
	}
	// asked for explicitly: deploys whether or not automatic deployment is on
	s.enqueueFromHook(w, res, "webhook", commit)
}
