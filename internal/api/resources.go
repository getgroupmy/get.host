package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
)

// ---------------- views ----------------

type resourceView struct {
	store.Resource
	ServerName      string            `json:"server_name"`
	ServerUUID      string            `json:"server_uuid"`
	EnvironmentUUID string            `json:"environment_uuid"`
	EnvironmentName string            `json:"environment_name"`
	ProjectUUID     string            `json:"project_uuid"`
	ProjectName     string            `json:"project_name"`
	URLs            []string          `json:"urls"`
	InternalURL     string            `json:"internal_url,omitempty"`
	PublicURL       string            `json:"public_url,omitempty"`
	Webhooks        map[string]string `json:"webhooks,omitempty"`
	ContainerName   string            `json:"container_name"`
	// a preview: the application it previews and its pull request
	ParentUUID string `json:"parent_uuid,omitempty"`
	ParentName string `json:"parent_name,omitempty"`
	PRURL      string `json:"pr_url,omitempty"`
	// an application with previews (detail only)
	Previews []previewSummary `json:"previews,omitempty"`
}

type deploymentView struct {
	store.Deployment
	ResourceName string `json:"resource_name"`
	ResourceUUID string `json:"resource_uuid"`
}

// baseURL is the address of this instance as others should use it (in webhooks): the dashboard
// domain if one is configured, else whatever address the request came in on.
func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if secureRequest(r) {
		scheme = "https"
	}
	used := scheme + "://" + r.Host
	u, err := url.Parse(docker.NormalizeDomain(s.Store.Setting("instance_domain", "")))
	if err != nil || u.Hostname() == "" {
		return used
	}
	if strings.EqualFold(hostOnly(r.Host), u.Hostname()) {
		return used // reached under its own name: this address is known to work, port included
	}
	return publicAddress(u.Scheme, u.Host, s.proxyHTTPPort())
}

// viewer turns resources into what the API shows of them. It looks every server, environment and
// project up once, however many resources it is asked about.
type viewer struct {
	s        *Server
	r        *http.Request
	servers  map[int64]*store.Server
	envs     map[int64]*store.Environment
	projects map[int64]*store.Project
}

func (s *Server) viewer(r *http.Request) *viewer {
	return &viewer{s: s, r: r, servers: map[int64]*store.Server{}, envs: map[int64]*store.Environment{}, projects: map[int64]*store.Project{}}
}

func (vw *viewer) server(id int64) *store.Server {
	sv, seen := vw.servers[id]
	if !seen {
		sv, _ = vw.s.Store.ServerByID(id)
		vw.servers[id] = sv
	}
	return sv
}

func (vw *viewer) environment(id int64) *store.Environment {
	e, seen := vw.envs[id]
	if !seen {
		e, _ = vw.s.Store.EnvironmentByID(id)
		vw.envs[id] = e
	}
	return e
}

func (vw *viewer) project(id int64) *store.Project {
	p, seen := vw.projects[id]
	if !seen {
		p, _ = vw.s.Store.ProjectByID(id)
		vw.projects[id] = p
	}
	return p
}

// publicHost is the host name for connection strings from outside. For the machine GET.host runs
// on, that is the name the dashboard itself was opened with.
func (vw *viewer) publicHost(sv *store.Server) string {
	if sv.IsLocal {
		if h := hostOnly(vw.r.Host); net.ParseIP(h) != nil || reHostname.MatchString(h) {
			return h
		}
	}
	return deploy.PublicHost(sv)
}

// view describes a resource. Lists (detail false) leave out everything secret or bulky: webhook
// secrets, database passwords and compose files. Repository URLs never show their credentials.
func (vw *viewer) view(res *store.Resource, detail bool) resourceView {
	v := resourceView{Resource: *res, URLs: []string{}, ContainerName: docker.ContainerName(res.UUID)}
	v.Config = json.RawMessage(`{}`)
	sv := vw.server(res.ServerID)
	if sv != nil {
		v.ServerName, v.ServerUUID = sv.Name, sv.UUID
	}
	if e := vw.environment(res.EnvironmentID); e != nil {
		v.EnvironmentUUID, v.EnvironmentName = e.UUID, e.Name
		if p := vw.project(e.ProjectID); p != nil {
			v.ProjectUUID, v.ProjectName = p.UUID, p.Name
		}
	}
	switch res.Kind {
	case store.KindApp:
		c, err := docker.ParseApp(res.Config)
		if err != nil {
			break
		}
		v.URLs = c.Domains
		if detail {
			base := vw.s.baseURL(vw.r)
			v.Webhooks = map[string]string{
				"github":  base + "/webhooks/github/" + res.UUID,
				"gitlab":  base + "/webhooks/gitlab/" + res.UUID,
				"generic": base + "/webhooks/deploy/" + res.UUID + "?secret=" + c.WebhookSecret,
			}
		} else {
			c.WebhookSecret = ""
		}
		if res.ParentID != 0 {
			if p, err := vw.s.Store.ResourceByID(res.ParentID); err == nil {
				v.ParentUUID, v.ParentName = p.UUID, p.Name
			}
			v.PRURL = pullRequestURL(c.GitURL, res.PRNumber)
		} else if detail {
			v.Previews = vw.s.previewSummaries(res, c)
		}
		c.GitURL = docker.MaskGitURL(c.GitURL)
		v.Config, _ = json.Marshal(c)
	case store.KindService:
		c, err := docker.ParseService(res.Config)
		if err != nil {
			break
		}
		c.Domains = docker.NormalizeDomains(c.Domains)
		v.URLs = c.Domains
		if !detail {
			c.Compose = ""
		}
		v.Config, _ = json.Marshal(c)
	case store.KindDatabase:
		c, err := docker.ParseDB(res.Config)
		if err != nil {
			break
		}
		if detail && sv != nil {
			v.InternalURL, v.PublicURL = docker.DatabaseURLs(res.UUID, c, vw.publicHost(sv))
		}
		if !detail {
			c.Password, c.RootPassword = "", ""
		}
		v.Config, _ = json.Marshal(c)
	}
	if v.URLs == nil {
		v.URLs = []string{}
	}
	return v
}

func (s *Server) listResources(w http.ResponseWriter, r *http.Request, u *store.User) {
	rs, err := s.ownedResources(u)
	if err != nil {
		fail(w, err)
		return
	}
	views := []resourceView{}
	vw := s.viewer(r)
	for i := range rs {
		views = append(views, vw.view(&rs[i], false))
	}
	writeJSON(w, 200, views)
}

func (s *Server) getResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	if res := s.resourceFromPath(w, r, u); res != nil {
		writeJSON(w, 200, s.viewer(r).view(res, true))
	}
}

// ---------------- create & update ----------------

type createResourceBody struct {
	Kind           string          `json:"kind"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	ServerUUID     string          `json:"server_uuid"`
	Config         json.RawMessage `json:"config"`
	Template       string          `json:"template"`
	GenerateDomain bool            `json:"generate_domain"`
	Deploy         bool            `json:"deploy"`
}

// repoName derives a resource name from a repository URL or an image reference.
func repoName(gitURL, image string) string {
	src := gitURL
	if src == "" {
		src = image
	}
	src = strings.TrimSuffix(strings.TrimRight(src, "/"), ".git")
	if gitURL == "" { // image reference: drop tag/digest
		if i := strings.Index(src, "@"); i > 0 {
			src = src[:i]
		}
		if i := strings.LastIndex(src, ":"); i > strings.LastIndex(src, "/") {
			src = src[:i]
		}
	}
	if i := strings.LastIndexAny(src, "/:"); i >= 0 {
		src = src[i+1:]
	}
	if src == "" {
		return "app"
	}
	return src
}

// checkGitKey makes sure the deploy key an application names exists and is one u may use.
func (s *Server) checkGitKey(c *docker.AppConfig, u *store.User) error {
	if c.GitKeyID == nil {
		return nil
	}
	if k, err := s.Store.KeyByID(*c.GitKeyID); err != nil || !owns(u, k.OwnerID) {
		return errors.New("the selected deploy key no longer exists")
	}
	return nil
}

func (s *Server) createResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	env := s.environmentFromPath(w, r, u)
	if env == nil {
		return
	}
	var b createResourceBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	var sv *store.Server
	var err error
	if b.ServerUUID != "" {
		if sv, err = s.Store.ServerByUUID(b.ServerUUID); err != nil || !mayDeployTo(u, sv) {
			writeErr(w, 400, "the selected server no longer exists")
			return
		}
	} else if sv = s.localServer(); sv == nil {
		writeErr(w, 400, "choose a server")
		return
	}
	if len(b.Config) == 0 {
		b.Config = json.RawMessage(`{}`)
	}
	name := strings.TrimSpace(b.Name)
	desc, err := cleanDescription(b.Description)
	if err != nil {
		fail(w, err)
		return
	}
	res := &store.Resource{UUID: store.NewUUID(), EnvironmentID: env.ID, ServerID: sv.ID, Kind: b.Kind, Description: desc}
	var config any
	var domains []string
	var secrets map[string]string

	switch b.Kind {
	case store.KindApp:
		c, err := docker.ParseApp(b.Config)
		if err != nil {
			fail(w, errors.New("invalid configuration: "+err.Error()))
			return
		}
		if name == "" {
			name = repoName(c.GitURL, c.Image)
		}
		c.WebhookSecret = store.RandomHex(20)
		// pushes deploy unless the request says otherwise
		var asked struct {
			AutoDeploy *bool `json:"auto_deploy"`
		}
		if json.Unmarshal(b.Config, &asked); asked.AutoDeploy == nil {
			c.AutoDeploy = true
		}
		if err := s.checkGitKey(c, u); err != nil {
			fail(w, err)
			return
		}
		// a compose project gets a domain only once it is known which of its services to route to
		if len(c.Domains) == 0 && b.GenerateDomain && (c.BuildPack != "compose" || c.ComposeService != "") {
			if d := s.suggestDomain(r, name, res.UUID, sv); d != "" {
				c.Domains = []string{d}
			}
		}
		if err := c.Validate(); err != nil {
			fail(w, err)
			return
		}
		if err := s.checkPreviews(res, c); err != nil {
			fail(w, err)
			return
		}
		config, domains = c, c.Domains
	case store.KindDatabase:
		c, err := docker.ParseDB(b.Config)
		if err != nil {
			fail(w, errors.New("invalid configuration: "+err.Error()))
			return
		}
		e, found := docker.EngineByID(c.Engine)
		if !found {
			writeErr(w, 400, "choose a database engine")
			return
		}
		if name == "" {
			name = e.ID
		}
		if e.HasUsers {
			if c.DBName == "" {
				c.DBName = "app"
			}
			if c.User == "" {
				c.User = "app"
				if e.ID == "mongodb" {
					c.User = "root"
				}
			}
		} else {
			c.DBName, c.User = "", ""
		}
		if c.Password == "" {
			c.Password = templates.RandomString(28)
		}
		if e.HasRoot && c.RootPassword == "" {
			c.RootPassword = templates.RandomString(28)
		}
		if !e.HasRoot {
			c.RootPassword = ""
		}
		if c.BackupSchedule == "" {
			c.BackupSchedule = "daily"
		}
		if err := c.Validate(); err != nil {
			fail(w, err)
			return
		}
		config = c
	case store.KindService:
		c, err := docker.ParseService(b.Config)
		if err != nil {
			fail(w, errors.New("invalid configuration: "+err.Error()))
			return
		}
		if b.Template != "" {
			t, found := templates.Get(b.Template)
			if !found {
				writeErr(w, 400, "unknown template")
				return
			}
			c.Template, c.Compose, c.MainService = t.ID, t.Compose, t.MainService
			c.FromTemplate = docker.TemplateDigest(t.Compose, t.MainService)
			if c.Port == 0 {
				c.Port = t.Port
			}
			if name == "" {
				name = t.Name
			}
		} else {
			c.Template, c.FromTemplate = "", ""
		}
		if name == "" {
			name = "service"
		}
		if len(c.Domains) == 0 && b.GenerateDomain && strings.TrimSpace(c.MainService) != "" {
			if d := s.suggestDomain(r, name, res.UUID, sv); d != "" {
				c.Domains = []string{d}
			}
		}
		if err := c.Validate(); err != nil {
			fail(w, err)
			return
		}
		secrets = templates.GenerateSecrets(c.Compose)
		config, domains = c, c.Domains
	default:
		writeErr(w, 400, "kind must be application, database or service")
		return
	}

	if res.Name, err = cleanName(name, b.Kind); err != nil {
		fail(w, err)
		return
	}
	if err := s.memberRules(u, config); err != nil {
		fail(w, err)
		return
	}
	if err := s.underQuota(u); err != nil {
		fail(w, err)
		return
	}
	if err := s.checkDomains(u, domains, sv.ID, 0); err != nil {
		fail(w, err)
		return
	}
	if res.Config, err = json.Marshal(config); err != nil {
		fail(w, err)
		return
	}
	created, err := s.Store.CreateResource(res)
	if err != nil {
		fail(w, err)
		return
	}
	for k, v := range secrets {
		if err := s.Store.UpsertEnvVar(created.ID, store.EnvVar{Key: k, Value: v, IsSecret: true}); err != nil {
			s.Store.DeleteResource(created.ID) // all or nothing: a service without its secrets cannot start
			fail(w, err)
			return
		}
	}
	s.Store.Audit(u.Email, "create "+created.Kind, created.Name)
	if b.Deploy {
		if _, err := s.Engine.Enqueue(created, "manual ("+u.Email+")", "", ""); err != nil {
			fail(w, err)
			return
		}
	}
	writeJSON(w, 201, s.viewer(r).view(created, true))
}

var reWebhookSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// mergeConfig decodes the stored configuration and then the submitted one over it: what a request
// leaves out keeps its value, what it mentions (even as empty) is replaced.
func mergeConfig(stored, submitted json.RawMessage, into any) error {
	if len(stored) > 0 {
		json.Unmarshal(stored, into) // a stored configuration that no longer parses is simply replaced
	}
	if err := json.Unmarshal(submitted, into); err != nil {
		return errors.New("invalid configuration: " + err.Error())
	}
	return nil
}

func (s *Server) updateResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	var b struct {
		Name        *string         `json:"name"`
		Description *string         `json:"description"`
		Config      json.RawMessage `json:"config"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	var err error
	if b.Name != nil {
		if res.Name, err = cleanName(*b.Name, res.Kind); err != nil {
			fail(w, err)
			return
		}
	}
	if b.Description != nil {
		if res.Description, err = cleanDescription(*b.Description); err != nil {
			fail(w, err)
			return
		}
	}
	sv, err := s.Store.ServerByID(res.ServerID)
	if err != nil {
		fail(w, err)
		return
	}
	newSecrets := map[string]string{}
	if len(b.Config) > 0 && string(b.Config) != "null" {
		var config any
		var domains []string
		switch res.Kind {
		case store.KindApp:
			old, err := docker.ParseApp(res.Config)
			if err != nil {
				old = &docker.AppConfig{}
			}
			c := &docker.AppConfig{}
			if err := mergeConfig(res.Config, b.Config, c); err != nil {
				fail(w, err)
				return
			}
			c.Normalize()
			if c.WebhookSecret == "" {
				c.WebhookSecret = old.WebhookSecret
			} else if c.WebhookSecret != old.WebhookSecret && !reWebhookSecret.MatchString(c.WebhookSecret) {
				writeErr(w, 400, "a webhook secret is 16 to 128 letters, digits, - or _")
				return
			}
			// the form shows the repository URL with its token masked: put the stored token back
			if c.GitURL, err = docker.RestoreGitURL(c.GitURL, old.GitURL); err != nil {
				fail(w, err)
				return
			}
			if err := s.checkGitKey(c, u); err != nil {
				fail(w, err)
				return
			}
			if err := c.Validate(); err != nil {
				fail(w, err)
				return
			}
			if err := s.checkPreviews(res, c); err != nil {
				fail(w, err)
				return
			}
			config, domains = c, c.Domains
		case store.KindDatabase:
			old, err := docker.ParseDB(res.Config)
			if err != nil {
				fail(w, err)
				return
			}
			c := &docker.DatabaseConfig{}
			if err := mergeConfig(res.Config, b.Config, c); err != nil {
				fail(w, err)
				return
			}
			// A database is initialised once, when its volume is created: engine, database name and user
			// name are part of the data from then on.
			if c.Engine != old.Engine || c.DBName != old.DBName || c.User != old.User {
				writeErr(w, 400, "engine, database name and user name are fixed once a database exists — create a new database to change them")
				return
			}
			if c.Password == "" {
				c.Password = old.Password
			}
			if c.RootPassword == "" {
				c.RootPassword = old.RootPassword
			}
			if err := c.Validate(); err != nil {
				fail(w, err)
				return
			}
			config = c
		case store.KindService:
			old, err := docker.ParseService(res.Config)
			if err != nil {
				old = &docker.ServiceConfig{}
			}
			c := &docker.ServiceConfig{}
			if err := mergeConfig(res.Config, b.Config, c); err != nil {
				fail(w, err)
				return
			}
			c.Template, c.FromTemplate = old.Template, old.FromTemplate
			if err := c.Validate(); err != nil {
				fail(w, err)
				return
			}
			// placeholders the compose file did not have before get their secret now
			existing, err := s.Store.EnvVars(res.ID)
			if err != nil {
				fail(w, err)
				return
			}
			have := map[string]bool{}
			for _, e := range existing {
				have[e.Key] = true
			}
			for k, v := range templates.GenerateSecrets(c.Compose) {
				if !have[k] {
					newSecrets[k] = v
				}
			}
			config, domains = c, c.Domains
		}
		if err := s.memberRules(u, config); err != nil {
			fail(w, err)
			return
		}
		if err := s.checkDomains(u, domains, sv.ID, res.ID); err != nil {
			fail(w, err)
			return
		}
		if res.Config, err = json.Marshal(config); err != nil {
			fail(w, err)
			return
		}
	}
	if err := s.Store.UpdateResource(res); err != nil {
		fail(w, err)
		return
	}
	for k, v := range newSecrets {
		if err := s.Store.UpsertEnvVar(res.ID, store.EnvVar{Key: k, Value: v, IsSecret: true}); err != nil {
			fail(w, err)
			return
		}
	}
	s.Store.Audit(u.Email, "update "+res.Kind, res.Name)
	writeJSON(w, 200, s.viewer(r).view(res, true))
}

func (s *Server) deleteResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	q := r.URL.Query()
	volumes, force := q.Get("volumes") == "1", q.Get("force") == "1"
	// once begun, a deletion runs to its end, whatever happens to the browser tab
	ctx := context.WithoutCancel(r.Context())
	// the previews of an application go first, with their data: they are copies of it
	previews, err := s.Store.Previews(res.ID)
	if err != nil {
		fail(w, err)
		return
	}
	for i := range previews {
		if err := s.Engine.Delete(ctx, &previews[i], true, force); err != nil {
			fail(w, fmt.Errorf("the preview %s could not be removed: %w", previews[i].Name, err))
			return
		}
		s.Store.Audit(u.Email, "delete preview", previews[i].Name)
	}
	err = s.Engine.Delete(ctx, res, volumes, force)
	var cleanup *deploy.CleanupError
	switch {
	case errors.As(err, &cleanup):
		// the record is still there; the caller may insist
		writeJSON(w, 400, map[string]any{
			"error":     cleanup.Error() + ". Nothing was removed from GET.host; delete again with “force” to remove it here anyway.",
			"can_force": true,
		})
	case err != nil:
		fail(w, err)
	default:
		s.Store.Audit(u.Email, "delete "+res.Kind, res.Name)
		writeJSON(w, 200, ok)
	}
}

// ---------------- deploy & actions ----------------

var reCommit = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

func (s *Server) deployResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	var b struct {
		Commit string `json:"commit"`
	}
	if err := readOptionalJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	commit := strings.TrimSpace(b.Commit)
	if commit != "" && !reCommit.MatchString(commit) {
		writeErr(w, 400, "a commit is given by its hash (7 to 64 hexadecimal characters)")
		return
	}
	d, err := s.Engine.Enqueue(res, "manual ("+u.Email+")", commit, "")
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "deploy", res.Name)
	writeJSON(w, 202, d)
}

func (s *Server) resourceAction(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		writeErr(w, 404, "not found")
		return
	}
	out, err := s.Engine.Action(context.WithoutCancel(r.Context()), res, action)
	switch {
	case err == nil:
		s.Store.Audit(u.Email, action, res.Name)
		writeJSON(w, 200, map[string]string{"output": out})
	case errors.Is(err, deploy.ErrBusy):
		fail(w, err)
	case errors.Is(err, deploy.ErrNotDeployed) && action != "stop":
		// nothing to start yet: starting means deploying
		d, err := s.Engine.Enqueue(res, action+" ("+u.Email+")", "", "")
		if err != nil {
			fail(w, err)
			return
		}
		s.Store.Audit(u.Email, "deploy", res.Name)
		writeJSON(w, 202, d)
	case errors.Is(err, deploy.ErrNotDeployed):
		writeErr(w, 400, "nothing is deployed yet")
	default:
		writeErr(w, 502, action+" failed: "+err.Error())
	}
}

func (s *Server) resourceLogs(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	out := newStream(w)
	if err := s.Engine.Logs(r.Context(), res, tail, out); err != nil && r.Context().Err() == nil {
		fmt.Fprintf(out, "\n[could not read the logs: %v]\n", err)
	}
}

// ---------------- environment variables ----------------

const (
	maxEnvVars     = 500
	maxEnvValueLen = 64 << 10
)

func (s *Server) getEnv(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	vars, err := s.Store.EnvVars(res.ID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, vars)
}

func (s *Server) putEnv(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	var vars []store.EnvVar
	if err := readJSON(r, &vars); err != nil {
		fail(w, err)
		return
	}
	clean := []store.EnvVar{}
	seen := map[string]bool{}
	for _, v := range vars {
		v.Key = strings.TrimSpace(v.Key)
		if v.Key == "" {
			continue
		}
		switch {
		case !docker.ValidEnvKey(v.Key):
			writeErr(w, 400, "invalid variable name “"+v.Key+"” (use letters, digits and _, not starting with a digit)")
			return
		case seen[v.Key]:
			writeErr(w, 400, "the variable "+v.Key+" is listed twice")
			return
		case strings.ContainsRune(v.Value, 0):
			writeErr(w, 400, "the value of "+v.Key+" contains a NUL character, which an environment cannot hold")
			return
		case len(v.Value) > maxEnvValueLen:
			writeErr(w, 400, fmt.Sprintf("the value of %s is longer than %d KB", v.Key, maxEnvValueLen>>10))
			return
		}
		seen[v.Key] = true
		v.Value = strings.ReplaceAll(v.Value, "\r\n", "\n")
		clean = append(clean, v)
	}
	if len(clean) > maxEnvVars {
		writeErr(w, 400, fmt.Sprintf("a resource can have up to %d variables", maxEnvVars))
		return
	}
	if err := s.Store.ReplaceEnvVars(res.ID, clean); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "update variables", res.Name)
	s.getEnv(w, r, u)
}

// ---------------- deployments ----------------

func (s *Server) listDeployments(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	// The newest fifty also say which builds are kept: a kept build belongs to one of the newest
	// successful deployments, and whether a listed one is among them shows before the list ends.
	all, err := s.Store.Deployments(res.ID, 50)
	if err != nil {
		fail(w, err)
		return
	}
	// It goes by what a deployment left behind, not by where the application comes from today: that
	// can be changed, and the older deployments stay what they were.
	canRollBack := func(d *store.Deployment) bool { return false }
	if res.Kind == store.KindApp {
		if c, err := docker.ParseApp(res.Config); err == nil {
			if c.BuildPack == "compose" { // goes back by deploying the commit again
				canRollBack = func(d *store.Deployment) bool { return reFullCommit.MatchString(d.CommitSHA) }
			} else {
				kept := deploy.KeptImages(all, c.KeepImages, "")
				canRollBack = func(d *store.Deployment) bool {
					switch {
					case d.Image == "":
						return false
					case docker.BuiltHere(res.UUID, d.Image): // only the newest builds are kept on the server
						return kept[d.Image]
					}
					return true // an image from a registry is pulled again if it is gone
				}
			}
		}
	}
	out := make([]listedDeployment, len(all))
	for i := range all {
		d := &all[i]
		out[i] = listedDeployment{Deployment: d, CanRollBack: d.Status == "success" && canRollBack(d)}
	}
	writeJSON(w, 200, out)
}

// reFullCommit is a commit as a deployment records it: the whole hash, SHA-1 or SHA-256.
var reFullCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// listedDeployment is a deployment in the list of its resource.
type listedDeployment struct {
	*store.Deployment
	// CanRollBack says whether the version of this deployment can be put back as it was. For an
	// application that is built on the server that takes the build, and only the newest are kept:
	// it goes by the setting as it is now (a rollback to a build that is gone after all fails with
	// a message that says so).
	CanRollBack bool `json:"can_roll_back"`
}

// getDeployment returns a deployment and its log. With ?after=<log_cursor of the previous answer>
// only the log text added since then is sent, which is how the dashboard follows a running one.
func (s *Server) getDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	// the status is read before the log: an answer that says "finished" then also has the last lines
	d, res := s.deploymentFromPath(w, r, u)
	if d == nil {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if after < 0 {
		after = 0
	}
	logs, cursor, err := s.Store.DeploymentLogs(d.ID, after)
	if err != nil {
		fail(w, err)
		return
	}
	out := struct {
		deploymentView
		Logs      string `json:"logs"`
		LogCursor int64  `json:"log_cursor"`
	}{deploymentView{Deployment: *d}, logs, cursor}
	out.ResourceName, out.ResourceUUID = res.Name, res.UUID
	writeJSON(w, 200, out)
}

func (s *Server) cancelDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	d, _ := s.deploymentFromPath(w, r, u)
	if d == nil {
		return
	}
	if !s.Engine.Cancel(d) {
		writeErr(w, 409, "this deployment has already ended")
		return
	}
	s.Store.Audit(u.Email, "cancel deployment", d.UUID)
	writeJSON(w, 200, ok)
}

func (s *Server) rollbackDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	d, res := s.deploymentFromPath(w, r, u)
	if d == nil {
		return
	}
	if res.Kind != store.KindApp {
		writeErr(w, 400, "only applications can be rolled back (for a database, restore a backup)")
		return
	}
	if d.Status != "success" {
		writeErr(w, 400, "only a successful deployment can be rolled back to")
		return
	}
	c, err := docker.ParseApp(res.Config)
	if err != nil {
		fail(w, err)
		return
	}
	// A compose project has no single image: it goes back by deploying the commit again. (A
	// deployment from the time when the application was a single image has the start of that
	// image's digest in the place of a commit.)
	if c.BuildPack == "compose" && !reFullCommit.MatchString(d.CommitSHA) {
		writeErr(w, 400, "this deployment recorded no commit to go back to")
		return
	}
	if c.BuildPack != "compose" && d.Image == "" {
		writeErr(w, 400, "this deployment recorded no image to go back to")
		return
	}
	nd, err := s.Engine.Enqueue(res, "rollback ("+u.Email+")", "", d.UUID)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "rollback", res.Name)
	writeJSON(w, 202, nd)
}

// ---------------- backups ----------------

func (s *Server) listBackups(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	b, err := s.Store.Backups(res.ID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, b)
}

// createBackup starts a backup and answers at once; the dashboard watches its status change.
func (s *Server) createBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r, u)
	if res == nil {
		return
	}
	b, err := s.Engine.StartBackup(res)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "backup", res.Name)
	writeJSON(w, 202, b)
}

// backupFromPath finds the backup the path names and its resource, if u may reach them; otherwise
// it answers.
func (s *Server) backupFromPath(w http.ResponseWriter, r *http.Request, u *store.User) (*store.Backup, *store.Resource) {
	b, err := s.Store.BackupByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return nil, nil
	}
	res, err := s.Store.ResourceByID(b.ResourceID)
	if err == nil && !s.ownsResource(u, res) {
		err = store.ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return nil, nil
	}
	return b, res
}

func (s *Server) restoreBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res := s.backupFromPath(w, r, u)
	if b == nil {
		return
	}
	if b.Status != "success" {
		writeErr(w, 400, "only a finished backup can be restored")
		return
	}
	s.Store.Audit(u.Email, "restore backup", res.Name+" "+b.Filename)
	// a restore that stops half-way leaves a broken database: it does not end with the request
	out, err := s.Engine.Restore(context.WithoutCancel(r.Context()), res, b)
	switch {
	case err == nil:
		writeJSON(w, 200, map[string]string{"output": out})
	case errors.Is(err, deploy.ErrBusy), errors.Is(err, deploy.ErrBackupRunning):
		fail(w, err)
	case errors.Is(err, deploy.ErrBackupMissing):
		writeErr(w, 404, err.Error())
	default:
		writeErr(w, 502, "restore failed: "+err.Error())
	}
}

// openBackup finds the backup that the path names and its file on the server. Without a stream it
// has answered the request.
func (s *Server) openBackup(w http.ResponseWriter, r *http.Request, u *store.User) (b *store.Backup, res *store.Resource, stream func(io.Writer) error) {
	b, res = s.backupFromPath(w, r, u)
	if b == nil {
		return nil, nil, nil
	}
	if b.Status != "success" {
		writeErr(w, 409, "this backup did not finish, there is nothing to download")
		return nil, nil, nil
	}
	stream, err := s.Engine.OpenBackup(r.Context(), res, b)
	if err != nil {
		if errors.Is(err, deploy.ErrBackupMissing) {
			writeErr(w, 404, err.Error())
			return nil, nil, nil
		}
		writeErr(w, 502, "could not read the backup from the server: "+err.Error())
		return nil, nil, nil
	}
	return b, res, stream
}

func (s *Server) downloadBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res, stream := s.openBackup(w, r, u)
	if stream == nil {
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s"`, slug(res.Name), b.Filename))
	w.Header().Set("Cache-Control", "no-store")
	if b.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(b.Size, 10))
	}
	if r.Method == http.MethodHead {
		return // what a download manager asks first: the file is not read for it
	}
	s.Store.Audit(u.Email, "download backup", res.Name+" "+b.Filename)
	if err := stream(w); err != nil && r.Context().Err() == nil {
		// the headers are out: all that is left is to cut the connection, so the download fails visibly
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) deleteBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res := s.backupFromPath(w, r, u)
	if b == nil {
		return
	}
	if b.Status == "running" {
		writeErr(w, 409, "this backup is still running")
		return
	}
	// the record goes only with the file: a dump nobody lists any more would stay on the server for good
	if err := s.Engine.DeleteBackupFile(res, b); err != nil {
		writeErr(w, 502, "the backup file could not be removed from the server, so the backup stays listed: "+err.Error())
		return
	}
	if err := s.Store.DeleteBackup(b.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete backup", res.Name+" "+b.Filename)
	writeJSON(w, 200, ok)
}
