package api

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
)

var ok = map[string]bool{"ok": true}

// ---------------- settings ----------------

var settingKeys = map[string]bool{
	"instance_name": true, "instance_domain": true, "wildcard_domain": true, "acme_email": true,
	"proxy_http_port": true, "proxy_https_port": true,
	"notify_webhook_url": true, "notify_deployment_success": true, "notify_deployment_failed": true,
	"notify_backup_failed": true, "notify_backup_success": true, "notify_resource_down": true,
	"notify_server_unreachable": true, "notify_server_ready": true,
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request, u *store.User) {
	all := s.Store.Settings()
	out := map[string]string{}
	for k := range settingKeys {
		out[k] = all[k]
	}
	writeJSON(w, 200, out)
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body map[string]string
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	for k, v := range body {
		if !settingKeys[k] {
			writeErr(w, 400, "unknown setting "+k)
			return
		}
		v = strings.TrimSpace(v)
		switch k {
		case "instance_domain":
			if v != "" {
				if !strings.HasPrefix(v, "http") {
					v = "https://" + v
				}
				if err := docker.ValidateDomains([]string{v}); err != nil {
					fail(w, err)
					return
				}
			}
		case "wildcard_domain":
			v = strings.TrimPrefix(strings.TrimPrefix(v, "*."), ".")
			if v != "" && !regexp.MustCompile(`^[a-z0-9.-]+$`).MatchString(v) {
				writeErr(w, 400, "wildcard domain must be a hostname like apps.example.com")
				return
			}
		case "proxy_http_port", "proxy_https_port":
			if n, err := strconv.Atoi(v); v != "" && (err != nil || n < 1 || n > 65535) {
				writeErr(w, 400, "invalid port")
				return
			}
		}
		body[k] = v
	}
	for k, v := range body {
		s.Store.SetSetting(k, v)
	}
	if _, changed := body["instance_domain"]; changed {
		s.Engine.WriteInstanceRoute(body["instance_domain"], s.Port)
	}
	s.Store.Audit(u.Email, "update settings", "")
	s.getSettings(w, r, u)
}

func (s *Server) testNotification(w http.ResponseWriter, r *http.Request, u *store.User) {
	url := s.Store.Setting("notify_webhook_url", "")
	if url == "" {
		writeErr(w, 400, "set a webhook URL first")
		return
	}
	if err := notify.Send(url, "test", "GET.host test notification", "Notifications are working."); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, ok)
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request, u *store.User) {
	l, err := s.Store.AuditLog(200)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, l)
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, templates.List())
}

func (s *Server) listEngines(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, docker.Engines)
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request, u *store.User) {
	projects, _ := s.Store.Projects()
	servers, _ := s.Store.Servers()
	resources, _ := s.Store.AllResources()
	deps, _ := s.Store.RecentDeployments(15)
	names := map[int64]*store.Resource{}
	counts := map[string]int{}
	for i := range resources {
		names[resources[i].ID] = &resources[i]
		counts[resources[i].Status]++
	}
	type depView struct {
		store.Deployment
		ResourceName string `json:"resource_name"`
		ResourceUUID string `json:"resource_uuid"`
	}
	dv := []depView{}
	for _, d := range deps {
		v := depView{Deployment: d}
		if r := names[d.ResourceID]; r != nil {
			v.ResourceName, v.ResourceUUID = r.Name, r.UUID
		}
		dv = append(dv, v)
	}
	writeJSON(w, 200, map[string]any{
		"projects": len(projects), "servers": servers, "resources": len(resources),
		"status_counts": counts, "recent_deployments": dv,
	})
}

// ---------------- keys ----------------

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, u *store.User) {
	k, err := s.Store.Keys()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, k)
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body struct {
		Name       string `json:"name"`
		PrivateKey string `json:"private_key"` // empty = generate a new ed25519 key
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}
	var priv string
	var signer ssh.Signer
	if strings.TrimSpace(body.PrivateKey) == "" {
		_, pk, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			fail(w, err)
			return
		}
		block, err := ssh.MarshalPrivateKey(pk, "gethost")
		if err != nil {
			fail(w, err)
			return
		}
		priv = string(pem.EncodeToMemory(block))
		signer, _ = ssh.NewSignerFromKey(pk)
	} else {
		priv = strings.TrimSpace(body.PrivateKey) + "\n"
		var err error
		signer, err = ssh.ParsePrivateKey([]byte(priv))
		if err != nil {
			writeErr(w, 400, "could not parse private key (passphrase-protected keys are not supported): "+err.Error())
			return
		}
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " gethost"
	k, err := s.Store.CreateKey(strings.TrimSpace(body.Name), priv, pub)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create key", k.Name)
	writeJSON(w, 201, k)
}

func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	k, err := s.Store.KeyByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.DeleteKey(k.ID)
	s.Store.Audit(u.Email, "delete key", k.Name)
	writeJSON(w, 200, ok)
}

// ---------------- servers ----------------

func (s *Server) listServers(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.Store.Servers()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, sv)
}

type serverBody struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	KeyUUID     string `json:"key_uuid"`
}

var reSSHUser = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

func (s *Server) applyServerBody(sv *store.Server, b serverBody) error {
	if strings.TrimSpace(b.Name) == "" || strings.TrimSpace(b.Host) == "" {
		return errors.New("name and host are required")
	}
	sv.Name, sv.Description, sv.Host = strings.TrimSpace(b.Name), b.Description, strings.TrimSpace(b.Host)
	if sv.IsLocal {
		return nil
	}
	if b.User == "" {
		b.User = "root"
	}
	if !reSSHUser.MatchString(b.User) {
		return errors.New("invalid SSH user")
	}
	if b.Port == 0 {
		b.Port = 22
	}
	sv.Port, sv.User = b.Port, b.User
	if b.KeyUUID == "" {
		return errors.New("choose an SSH key")
	}
	k, err := s.Store.KeyByUUID(b.KeyUUID)
	if err != nil {
		return errors.New("SSH key not found")
	}
	sv.KeyID = &k.ID
	return nil
}

func (s *Server) createServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	var b serverBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	sv := &store.Server{}
	if err := s.applyServerBody(sv, b); err != nil {
		fail(w, err)
		return
	}
	sv, err := s.Store.CreateServer(sv)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create server", sv.Name)
	go s.Engine.CheckServer(context.Background(), sv)
	writeJSON(w, 201, sv)
}

func (s *Server) getServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.Store.ServerByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	res, _ := s.Store.ResourcesByServer(sv.ID)
	var keyUUID string
	if sv.KeyID != nil {
		if k, err := s.Store.KeyByID(*sv.KeyID); err == nil {
			keyUUID = k.UUID
		}
	}
	writeJSON(w, 200, map[string]any{"server": sv, "resources": res, "key_uuid": keyUUID})
}

func (s *Server) updateServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.Store.ServerByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	var b serverBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := s.applyServerBody(sv, b); err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.UpdateServer(sv); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "update server", sv.Name)
	writeJSON(w, 200, sv)
}

func (s *Server) deleteServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.Store.ServerByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	if sv.IsLocal {
		writeErr(w, 400, "the local server cannot be removed")
		return
	}
	if err := s.Store.DeleteServer(sv.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete server", sv.Name)
	writeJSON(w, 200, ok)
}

func (s *Server) serverFromPath(w http.ResponseWriter, r *http.Request) *store.Server {
	sv, err := s.Store.ServerByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return nil
	}
	return sv
}

func (s *Server) validateServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	if sv := s.serverFromPath(w, r); sv != nil {
		writeJSON(w, 200, s.Engine.CheckServer(r.Context(), sv))
	}
}

func (s *Server) installDocker(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	s.Store.Audit(u.Email, "install docker", sv.Name)
	out := newStream(w)
	if err := s.Engine.InstallDocker(r.Context(), sv, out); err != nil {
		fmt.Fprintf(out, "\nERROR: %v\n", err)
	}
}

func (s *Server) startProxy(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	if err := s.Engine.StartProxy(r.Context(), sv, s.Store.Setting("instance_domain", ""), s.Port); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "start proxy", sv.Name)
	writeJSON(w, 200, ok)
}

func (s *Server) stopProxy(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	if err := s.Engine.StopProxy(r.Context(), sv); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "stop proxy", sv.Name)
	writeJSON(w, 200, ok)
}

func (s *Server) serverMetrics(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	m, err := s.Engine.Metrics(r.Context(), sv)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, m)
}

func (s *Server) serverCleanup(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	s.Store.Audit(u.Email, "cleanup", sv.Name)
	out := newStream(w)
	if err := s.Engine.Cleanup(r.Context(), sv, out); err != nil {
		fmt.Fprintf(out, "\nERROR: %v\n", err)
	}
}

// ---------------- projects & environments ----------------

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, err := s.Store.Projects()
	if err != nil {
		fail(w, err)
		return
	}
	type pv struct {
		store.Project
		ResourceCount int `json:"resource_count"`
	}
	out := []pv{}
	for _, x := range p {
		n := 0
		for _, e := range x.Environments {
			rs, _ := s.Store.ResourcesByEnvironment(e.ID)
			n += len(rs)
		}
		out = append(out, pv{x, n})
	}
	writeJSON(w, 200, out)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	var b struct{ Name, Description string }
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(b.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}
	p, err := s.Store.CreateProject(strings.TrimSpace(b.Name), b.Description)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create project", p.Name)
	writeJSON(w, 201, p)
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, err := s.Store.ProjectByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, err := s.Store.ProjectByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	var b struct{ Name, Description string }
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(b.Name) != "" {
		p.Name = strings.TrimSpace(b.Name)
	}
	p.Description = b.Description
	s.Store.UpdateProject(p)
	writeJSON(w, 200, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, err := s.Store.ProjectByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.DeleteProject(p.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete project", p.Name)
	writeJSON(w, 200, ok)
}

var reEnvName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func (s *Server) createEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) {
	p, err := s.Store.ProjectByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	var b struct{ Name string }
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	b.Name = strings.ToLower(strings.TrimSpace(b.Name))
	if !reEnvName.MatchString(b.Name) {
		writeErr(w, 400, "environment names use lowercase letters, digits and dashes")
		return
	}
	e, err := s.Store.CreateEnvironment(p.ID, b.Name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 201, e)
}

func (s *Server) getEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, err := s.Store.EnvironmentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	p, _ := s.Store.ProjectByID(e.ProjectID)
	rs, err := s.Store.ResourcesByEnvironment(e.ID)
	if err != nil {
		fail(w, err)
		return
	}
	views := []resourceView{}
	for i := range rs {
		views = append(views, s.view(r, &rs[i], false))
	}
	writeJSON(w, 200, map[string]any{"environment": e, "project": p, "resources": views})
}

func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) {
	e, err := s.Store.EnvironmentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.DeleteEnvironment(e.ID); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, ok)
}

// ---------------- resources ----------------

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
}

func (s *Server) baseURL(r *http.Request) string {
	if d := s.Store.Setting("instance_domain", ""); d != "" {
		return strings.TrimRight(d, "/")
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) view(r *http.Request, res *store.Resource, detail bool) resourceView {
	v := resourceView{Resource: *res, URLs: []string{}, ContainerName: docker.ContainerName(res.UUID)}
	sv, err := s.Store.ServerByID(res.ServerID)
	if err == nil {
		v.ServerName, v.ServerUUID = sv.Name, sv.UUID
	}
	if e, err := s.Store.EnvironmentByID(res.EnvironmentID); err == nil {
		v.EnvironmentUUID, v.EnvironmentName = e.UUID, e.Name
		if p, err := s.Store.ProjectByID(e.ProjectID); err == nil {
			v.ProjectUUID, v.ProjectName = p.UUID, p.Name
		}
	}
	switch res.Kind {
	case store.KindApp:
		if c, err := docker.ParseApp(res.Config); err == nil {
			v.URLs = c.Domains
			if detail {
				base := s.baseURL(r)
				v.Webhooks = map[string]string{
					"github":  base + "/webhooks/github/" + res.UUID,
					"gitlab":  base + "/webhooks/gitlab/" + res.UUID,
					"generic": base + "/webhooks/deploy/" + res.UUID + "?secret=" + c.WebhookSecret,
				}
			} else {
				c.WebhookSecret = ""
			}
		}
	case store.KindService:
		if c, err := docker.ParseService(res.Config); err == nil {
			v.URLs = c.Domains
		}
	case store.KindDatabase:
		if c, err := docker.ParseDB(res.Config); err == nil && sv != nil {
			v.InternalURL, v.PublicURL = docker.DatabaseURLs(res.UUID, c, deploy.PublicHost(sv))
		}
	}
	if v.URLs == nil {
		v.URLs = []string{}
	}
	return v
}

func (s *Server) resourceFromPath(w http.ResponseWriter, r *http.Request) *store.Resource {
	res, err := s.Store.ResourceByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return nil
	}
	return res
}

func (s *Server) listResources(w http.ResponseWriter, r *http.Request, u *store.User) {
	rs, err := s.Store.AllResources()
	if err != nil {
		fail(w, err)
		return
	}
	views := []resourceView{}
	for i := range rs {
		views = append(views, s.view(r, &rs[i], false))
	}
	writeJSON(w, 200, views)
}

func (s *Server) getResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	if res := s.resourceFromPath(w, r); res != nil {
		writeJSON(w, 200, s.view(r, res, true))
	}
}

var reSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(name string) string {
	s := strings.Trim(reSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(s) > 30 {
		s = strings.Trim(s[:30], "-")
	}
	if s == "" {
		s = "app"
	}
	return s
}

// suggestDomain proposes a reachable URL: wildcard domain > sslip.io for public IPs > *.localhost on a Mac.
func (s *Server) suggestDomain(name, uuid string, sv *store.Server) string {
	sub := slug(name) + "-" + uuid[:4]
	if wd := s.Store.Setting("wildcard_domain", ""); wd != "" {
		return "http://" + sub + "." + wd
	}
	if ip := net.ParseIP(sv.Host); ip != nil && !ip.IsLoopback() {
		return "http://" + sub + "." + ip.String() + ".sslip.io"
	}
	return "http://" + sub + ".localhost"
}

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

func (s *Server) createResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	env, err := s.Store.EnvironmentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	var b createResourceBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	var sv *store.Server
	if b.ServerUUID != "" {
		sv, err = s.Store.ServerByUUID(b.ServerUUID)
	} else {
		var all []store.Server
		all, err = s.Store.Servers()
		if err == nil && len(all) > 0 {
			sv = &all[0]
		} else if err == nil {
			err = errors.New("add a server first")
		}
	}
	if err != nil {
		fail(w, err)
		return
	}
	if len(b.Config) == 0 {
		b.Config = json.RawMessage(`{}`)
	}
	res := &store.Resource{UUID: store.NewUUID(), EnvironmentID: env.ID, ServerID: sv.ID, Kind: b.Kind, Name: b.Name, Description: b.Description}
	var secrets map[string]string

	switch b.Kind {
	case store.KindApp:
		c, err := docker.ParseApp(b.Config)
		if err != nil {
			fail(w, err)
			return
		}
		if res.Name == "" {
			res.Name = repoName(c.GitURL, c.Image)
		}
		if len(c.Domains) == 0 && b.GenerateDomain && c.BuildPack != "compose" {
			c.Domains = []string{s.suggestDomain(res.Name, res.UUID, sv)}
		}
		c.WebhookSecret = store.RandomHex(20)
		c.AutoDeploy = true
		if err := c.Validate(); err != nil {
			fail(w, err)
			return
		}
		res.Config, _ = json.Marshal(c)
	case store.KindDatabase:
		c, err := docker.ParseDB(b.Config)
		if err != nil {
			fail(w, err)
			return
		}
		e, found := docker.EngineByID(c.Engine)
		if !found {
			writeErr(w, 400, "choose a database engine")
			return
		}
		if res.Name == "" {
			res.Name = e.ID
		}
		if c.Image == "" {
			c.Image = e.DefaultImage
		}
		if c.DBName == "" {
			c.DBName = "app"
		}
		if c.User == "" {
			c.User = "app"
			if e.ID == "mongodb" {
				c.User = "root"
			}
		}
		if c.Password == "" {
			c.Password = templates.RandomString(28)
		}
		if c.RootPassword == "" {
			c.RootPassword = templates.RandomString(28)
		}
		if c.BackupSchedule == "" {
			c.BackupSchedule = "daily"
		}
		if c.BackupRetention == 0 {
			c.BackupRetention = 7
		}
		if err := validateDB(c); err != nil {
			fail(w, err)
			return
		}
		res.Config, _ = json.Marshal(c)
	case store.KindService:
		c, err := docker.ParseService(b.Config)
		if err != nil {
			fail(w, err)
			return
		}
		if b.Template != "" {
			t, found := templates.Get(b.Template)
			if !found {
				writeErr(w, 400, "unknown template")
				return
			}
			c.Template, c.Compose, c.MainService = t.ID, t.Compose, t.MainService
			if c.Port == 0 {
				c.Port = t.Port
			}
			if res.Name == "" {
				res.Name = t.Name
			}
		}
		if res.Name == "" {
			res.Name = "service"
		}
		if len(c.Domains) == 0 && b.GenerateDomain && c.MainService != "" {
			c.Domains = []string{s.suggestDomain(res.Name, res.UUID, sv)}
		}
		if err := c.Validate(); err != nil {
			fail(w, err)
			return
		}
		secrets = templates.GenerateSecrets(c.Compose)
		res.Config, _ = json.Marshal(c)
	default:
		writeErr(w, 400, "kind must be application, database or service")
		return
	}

	created, err := s.Store.CreateResource(res)
	if err != nil {
		fail(w, err)
		return
	}
	for k, v := range secrets {
		s.Store.UpsertEnvVar(created.ID, store.EnvVar{Key: k, Value: v, IsSecret: true})
	}
	s.Store.Audit(u.Email, "create "+created.Kind, created.Name)
	if b.Deploy {
		s.Engine.Enqueue(created, "manual", "", "")
	}
	writeJSON(w, 201, s.view(r, created, true))
}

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

var reDBIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)

func validateDB(c *docker.DatabaseConfig) error {
	if !reDBIdent.MatchString(c.DBName) || !reDBIdent.MatchString(c.User) {
		return errors.New("database and user names may contain letters, digits, _ and -")
	}
	if len(c.Password) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	if strings.ContainsAny(c.Password+c.RootPassword, "@:/?#'\"\\ ") {
		return errors.New("passwords may not contain @ : / ? # quotes, backslashes or spaces (they break connection URLs)")
	}
	if c.PublicPort < 0 || c.PublicPort > 65535 {
		return errors.New("invalid public port")
	}
	switch c.BackupSchedule {
	case "off", "hourly", "daily", "weekly":
	default:
		return errors.New("backup schedule must be off, hourly, daily or weekly")
	}
	if c.MemoryLimit != "" && !regexp.MustCompile(`^\d+[bkmgBKMG]?$`).MatchString(c.MemoryLimit) {
		return errors.New("memory limit must look like 512m or 2g")
	}
	return nil
}

func (s *Server) updateResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	var b struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Config      json.RawMessage `json:"config"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(b.Name) != "" {
		res.Name = strings.TrimSpace(b.Name)
	}
	res.Description = b.Description
	if len(b.Config) > 0 {
		switch res.Kind {
		case store.KindApp:
			old, _ := docker.ParseApp(res.Config)
			c, err := docker.ParseApp(b.Config)
			if err != nil {
				fail(w, err)
				return
			}
			if c.WebhookSecret == "" {
				c.WebhookSecret = old.WebhookSecret
			}
			if err := c.Validate(); err != nil {
				fail(w, err)
				return
			}
			res.Config, _ = json.Marshal(c)
		case store.KindDatabase:
			old, _ := docker.ParseDB(res.Config)
			c, err := docker.ParseDB(b.Config)
			if err != nil {
				fail(w, err)
				return
			}
			c.Engine = old.Engine // engine is immutable
			if c.Password == "" {
				c.Password = old.Password
			}
			if c.RootPassword == "" {
				c.RootPassword = old.RootPassword
			}
			if err := validateDB(c); err != nil {
				fail(w, err)
				return
			}
			res.Config, _ = json.Marshal(c)
		case store.KindService:
			c, err := docker.ParseService(b.Config)
			if err != nil {
				fail(w, err)
				return
			}
			if err := c.Validate(); err != nil {
				fail(w, err)
				return
			}
			existing, _ := s.Store.EnvVars(res.ID)
			have := map[string]bool{}
			for _, e := range existing {
				have[e.Key] = true
			}
			for k, v := range templates.GenerateSecrets(c.Compose) {
				if !have[k] {
					s.Store.UpsertEnvVar(res.ID, store.EnvVar{Key: k, Value: v, IsSecret: true})
				}
			}
			res.Config, _ = json.Marshal(c)
		}
	}
	if err := s.Store.UpdateResource(res); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "update "+res.Kind, res.Name)
	writeJSON(w, 200, s.view(r, res, true))
}

func (s *Server) deleteResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	volumes := r.URL.Query().Get("volumes") == "1"
	cleanupErr := s.Engine.Remove(r.Context(), res, volumes)
	if cleanupErr != nil && r.URL.Query().Get("force") != "1" {
		writeErr(w, 400, cleanupErr.Error()+" — retry with force to delete anyway")
		return
	}
	if err := s.Store.DeleteResource(res.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete "+res.Kind, res.Name)
	writeJSON(w, 200, ok)
}

func (s *Server) deployResource(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	var b struct {
		Commit string `json:"commit"`
	}
	if r.ContentLength > 0 {
		readJSON(r, &b)
	}
	d, err := s.Engine.Enqueue(res, "manual ("+u.Email+")", strings.TrimSpace(b.Commit), "")
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "deploy", res.Name)
	writeJSON(w, 202, d)
}

func (s *Server) resourceAction(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	action := r.PathValue("action")
	switch action {
	case "start", "stop", "restart":
	default:
		writeErr(w, 404, "unknown action")
		return
	}
	out, err := s.Engine.Action(r.Context(), res, action)
	if err != nil {
		if strings.Contains(out, "nothing deployed yet") && action == "start" {
			d, err := s.Engine.Enqueue(res, "start", "", "")
			if err != nil {
				fail(w, err)
				return
			}
			writeJSON(w, 202, d)
			return
		}
		writeErr(w, 400, fmt.Sprintf("%s failed: %s", action, out))
		return
	}
	s.Store.Audit(u.Email, action, res.Name)
	writeJSON(w, 200, map[string]string{"output": out})
}

func (s *Server) resourceLogs(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	out := newStream(w)
	if err := s.Engine.Logs(r.Context(), res, tail, out); err != nil {
		fmt.Fprintf(out, "\n[error reading logs: %v]\n", err)
	}
}

func (s *Server) getEnv(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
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
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	var vars []store.EnvVar
	if err := readJSON(r, &vars); err != nil {
		fail(w, err)
		return
	}
	clean := []store.EnvVar{}
	for _, v := range vars {
		v.Key = strings.TrimSpace(v.Key)
		if v.Key == "" {
			continue
		}
		if !docker.ValidEnvKey(v.Key) {
			writeErr(w, 400, "invalid variable name: "+v.Key)
			return
		}
		clean = append(clean, v)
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
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	d, err := s.Store.Deployments(res.ID, 50)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) getDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	d, err := s.Store.DeploymentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	if off, _ := strconv.Atoi(r.URL.Query().Get("offset")); off > 0 && off <= len(d.Logs) {
		d.Logs = d.Logs[off:]
	}
	writeJSON(w, 200, d)
}

func (s *Server) cancelDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	d, err := s.Store.DeploymentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	s.Engine.Cancel(d)
	writeJSON(w, 200, ok)
}

func (s *Server) rollbackDeployment(w http.ResponseWriter, r *http.Request, u *store.User) {
	d, err := s.Store.DeploymentByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	if d.Image == "" || d.Status != "success" {
		writeErr(w, 400, "only successful deployments with an image can be rolled back to")
		return
	}
	res, err := s.Store.ResourceByID(d.ResourceID)
	if err != nil {
		fail(w, err)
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
	res := s.resourceFromPath(w, r)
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

func (s *Server) createBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	res := s.resourceFromPath(w, r)
	if res == nil {
		return
	}
	if res.Kind != store.KindDatabase {
		writeErr(w, 400, "backups are available for databases")
		return
	}
	b, err := s.Engine.Backup(r.Context(), res)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "backup", res.Name)
	writeJSON(w, 201, b)
}

func (s *Server) backupFromPath(w http.ResponseWriter, r *http.Request) (*store.Backup, *store.Resource) {
	b, err := s.Store.BackupByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return nil, nil
	}
	res, err := s.Store.ResourceByID(b.ResourceID)
	if err != nil {
		fail(w, err)
		return nil, nil
	}
	return b, res
}

func (s *Server) restoreBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res := s.backupFromPath(w, r)
	if b == nil {
		return
	}
	out, err := s.Engine.Restore(r.Context(), res, b)
	if err != nil {
		writeErr(w, 400, fmt.Sprintf("restore failed: %v %s", err, out))
		return
	}
	s.Store.Audit(u.Email, "restore backup", res.Name+" "+b.Filename)
	writeJSON(w, 200, map[string]string{"output": out})
}

func (s *Server) downloadBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res := s.backupFromPath(w, r)
	if b == nil {
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s"`, slug(res.Name), b.Filename))
	if b.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(b.Size, 10))
	}
	s.Engine.StreamBackup(r.Context(), res, b, w)
}

func (s *Server) deleteBackup(w http.ResponseWriter, r *http.Request, u *store.User) {
	b, res := s.backupFromPath(w, r)
	if b == nil {
		return
	}
	s.Engine.DeleteBackupFile(r.Context(), res, b)
	s.Store.DeleteBackup(b.ID)
	writeJSON(w, 200, ok)
}

// ---------------- webhooks ----------------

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
	body, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		writeErr(w, 400, "bad body")
		return nil, nil, nil
	}
	return res, c, body
}

func (s *Server) triggerFromHook(w http.ResponseWriter, res *store.Resource, c *docker.AppConfig, source, ref, commit string) {
	if !c.AutoDeploy {
		writeJSON(w, 200, map[string]string{"message": "auto deploy is disabled"})
		return
	}
	if ref != "" && ref != "refs/heads/"+c.Branch {
		writeJSON(w, 200, map[string]string{"message": "ignored: push to " + ref + ", watching " + c.Branch})
		return
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(commit) {
		commit = ""
	}
	d, err := s.Engine.Enqueue(res, source, commit, "")
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 202, map[string]string{"deployment": d.UUID})
}

func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, body := s.webhookApp(w, r)
	if res == nil {
		return
	}
	mac := hmac.New(sha256.New, []byte(c.WebhookSecret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(r.Header.Get("X-Hub-Signature-256"))) {
		writeErr(w, 401, "invalid signature")
		return
	}
	switch r.Header.Get("X-GitHub-Event") {
	case "ping":
		writeJSON(w, 200, map[string]string{"message": "pong"})
		return
	case "push":
	default:
		writeJSON(w, 200, map[string]string{"message": "event ignored"})
		return
	}
	var p struct {
		Ref     string `json:"ref"`
		After   string `json:"after"`
		Deleted bool   `json:"deleted"`
	}
	json.Unmarshal(body, &p)
	if p.Deleted {
		writeJSON(w, 200, map[string]string{"message": "branch deleted, ignored"})
		return
	}
	s.triggerFromHook(w, res, c, "github push", p.Ref, p.After)
}

func (s *Server) gitlabWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, body := s.webhookApp(w, r)
	if res == nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Gitlab-Token")), []byte(c.WebhookSecret)) != 1 {
		writeErr(w, 401, "invalid token")
		return
	}
	var p struct {
		Ref         string `json:"ref"`
		CheckoutSHA string `json:"checkout_sha"`
	}
	json.Unmarshal(body, &p)
	s.triggerFromHook(w, res, c, "gitlab push", p.Ref, p.CheckoutSHA)
}

func (s *Server) genericWebhook(w http.ResponseWriter, r *http.Request) {
	res, c, _ := s.webhookApp(w, r)
	if res == nil {
		return
	}
	secret := r.URL.Query().Get("secret")
	if h := r.Header.Get("X-GetHost-Secret"); h != "" {
		secret = h
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(c.WebhookSecret)) != 1 {
		writeErr(w, 401, "invalid secret")
		return
	}
	c.AutoDeploy = true // explicit call always deploys
	s.triggerFromHook(w, res, c, "webhook", "", r.URL.Query().Get("commit"))
}
