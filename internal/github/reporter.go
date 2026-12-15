package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

// Reporter sets a commit status for each deployment of an application from a GitHub repository,
// with the token in the settings. Without a token it does nothing.
type Reporter struct {
	Store *store.Store
	API   string       // DefaultAPI when empty
	HTTP  *http.Client // see Client.HTTP
}

// Report tells GitHub that a deployment of commit sha is pending, or how it ended (success,
// failure or error). Applications that are not built from a GitHub repository are left out.
func (rp *Reporter) Report(res *store.Resource, d *store.Deployment, sha, state string) error {
	token := rp.Store.Setting(SettingToken, "")
	if token == "" || res.Kind != store.KindApp || sha == "" {
		return nil
	}
	c, err := docker.ParseApp(res.Config)
	if err != nil || c.Source != "git" {
		return nil
	}
	owner, repo, ok := RepoOf(c.GitURL)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := &Client{API: rp.API, Token: token, HTTP: rp.HTTP}
	return client.SetStatus(ctx, owner, repo, sha, rp.status(res, c, d, state))
}

func (rp *Reporter) status(res *store.Resource, c *docker.AppConfig, d *store.Deployment, state string) Status {
	// One context per application: a repository can feed several of them. All previews of an
	// application share one, so that the checks of a pull request show one line for them.
	name := res.Name
	if res.ParentID != 0 {
		if parent, err := rp.Store.ResourceByID(res.ParentID); err == nil {
			name = parent.Name
		}
		name += " preview"
	}
	st := Status{State: state, Context: "GET.host: " + name, TargetURL: rp.deploymentPage(d)}
	switch state {
	case "pending":
		st.Description = "Deploying"
	case "success":
		st.Description = "Deployed"
		if len(c.Domains) > 0 {
			st.Description = "Live at " + c.Domains[0]
			st.TargetURL = c.Domains[0]
		}
	case "failure":
		st.Description = "The deployment failed"
	default:
		st.Description = "The deployment was cancelled"
	}
	return st
}

// deploymentPage is the page of a deployment in the dashboard, where the dashboard has a domain.
func (rp *Reporter) deploymentPage(d *store.Deployment) string {
	inst := rp.Store.Setting("instance_domain", "")
	if inst == "" {
		return ""
	}
	u, err := url.Parse(docker.NormalizeDomain(inst))
	if err != nil || u.Host == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s/#/d/%s", u.Scheme, u.Host, strings.TrimSpace(d.UUID))
}
