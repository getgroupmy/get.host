package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
	"github.com/getgroupmy/get.host/internal/update"
)

var ok = map[string]bool{"ok": true}

const (
	maxNameLen        = 100
	maxDescriptionLen = 500
)

// cleanName trims a display name and checks its length.
func cleanName(name, what string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New(what + " name is required")
	}
	if utf8.RuneCountInString(name) > maxNameLen || strings.ContainsAny(name, "\r\n\x00") {
		return "", fmt.Errorf("%s name must be a single line of up to %d characters", what, maxNameLen)
	}
	return name, nil
}

func cleanDescription(d string) (string, error) {
	d = strings.TrimSpace(d)
	if utf8.RuneCountInString(d) > maxDescriptionLen {
		return "", fmt.Errorf("the description can be up to %d characters long", maxDescriptionLen)
	}
	return d, nil
}

// ---------------- settings ----------------

// settingDefaults lists the settings the dashboard may read and change, with the value each has
// until somebody sets it.
var settingDefaults = map[string]string{
	"instance_name": "", "instance_domain": "", "wildcard_domain": "", "acme_email": "",
	"proxy_http_port": "80", "proxy_https_port": "443",
	"notify_webhook_url":        "",
	"notify_deployment_success": "0", "notify_deployment_failed": "1",
	"notify_backup_success": "0", "notify_backup_failed": "1",
	"notify_resource_down": "1", "notify_server_unreachable": "1", "notify_update": "1",
	update.SettingMode: update.DefaultMode, update.SettingHour: strconv.Itoa(update.DefaultHour),
	SettingMemberMemory: defaultMemberMemory, SettingMemberCPU: defaultMemberCPU,
	SettingSignup: "off", SettingMaxResources: defaultMaxResources,
	"smtp_host": "", "smtp_port": "587", "smtp_user": "", "smtp_password": "", "smtp_from": "",
	"turnstile_site_key": "", "turnstile_secret": "",
}

func (s *Server) settingsView(u *store.User) map[string]string {
	all := s.Store.Settings()
	out := map[string]string{}
	for k, def := range settingDefaults {
		if v, set := all[k]; set && v != "" {
			out[k] = v
		} else {
			out[k] = def
		}
	}
	for k := range secretSettings {
		if out[k] != "" {
			out[k] = secretMask // written, never read back
		}
	}
	if !u.IsAdmin {
		// the webhook address is a credential: whoever knows it can post to that channel; the mail
		// server and Turnstile are nobody else's business either
		for k := range memberHidden {
			out[k] = ""
		}
	}
	// read-only: the address of this machine on its network, for the wildcard domain hint
	out["lan_ip"] = ""
	if ip := lanIP(); ip != nil {
		out["lan_ip"] = ip.String()
	}
	return out
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, s.settingsView(u))
}

func (s *Server) cleanSetting(k, v string) (string, error) {
	switch k {
	case "instance_name":
		if utf8.RuneCountInString(v) > 60 || strings.ContainsAny(v, "\r\n\x00") {
			return "", errors.New("the instance name can be up to 60 characters long")
		}
	case "instance_domain":
		if v == "" {
			return "", nil
		}
		v = docker.NormalizeDomain(v)
		if err := docker.ValidateDomains([]string{v}); err != nil {
			return "", err
		}
		if u, err := url.Parse(v); err != nil || u.Path != "" {
			return "", errors.New("the dashboard needs a domain of its own, without a path")
		}
		// The dashboard shares its host name with nothing (see onDashboardHost). The name it already
		// has is not looked at again: the page sends every setting with every save, and an
		// installation from before this rule could save nothing at all until its domains are sorted.
		if host := domainHost(v); host != s.dashboardHost() {
			res, d, err := s.hostInUse(host)
			if err != nil {
				return "", err
			}
			if res != nil {
				return "", fmt.Errorf("the %s “%s” already answers at %s — the dashboard needs a host name that nothing else uses", res.Kind, res.Name, d)
			}
		}
	case "wildcard_domain":
		if v == "" {
			return "", nil
		}
		v = docker.NormalizeDomain(strings.Replace(v, "*.", "", 1))
		u, err := url.Parse(v)
		if err != nil || docker.ValidateDomains([]string{v}) != nil || u.Path != "" {
			return "", errors.New("the wildcard domain must look like apps.example.com (or http://apps.example.com to generate plain-HTTP addresses)")
		}
	case "acme_email":
		if v != "" && !validEmail(v) {
			return "", errors.New("enter a valid email address for Let's Encrypt, or leave it empty")
		}
	case "proxy_http_port", "proxy_https_port":
		if v == "" {
			return settingDefaults[k], nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("proxy ports must be numbers between 1 and 65535")
		}
		v = strconv.Itoa(n)
	case update.SettingMode:
		if v != "off" && v != "notify" && v != "auto" {
			return "", errors.New("updates are off, notify or auto")
		}
	case update.SettingHour:
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 23 {
			return "", errors.New("the hour for updates is a number from 0 to 23")
		}
		v = strconv.Itoa(n)
	case SettingMemberMemory:
		if v == "" {
			return defaultMemberMemory, nil
		}
		if n, ok := bytesOf(v); !ok || n < 6<<20 {
			return "", errors.New("the memory limit for members looks like 512m or 2g (at least 6m)")
		}
	case SettingMemberCPU:
		if v == "" {
			return defaultMemberCPU, nil
		}
		if n, err := strconv.ParseFloat(v, 64); err != nil || n <= 0 || n > 1024 {
			return "", errors.New("the CPU limit for members is a number of CPUs such as 0.5 or 2")
		}
	case SettingSignup:
		if v != "off" && v != "open" {
			return "", errors.New("sign-up is off or open")
		}
	case SettingMaxResources:
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 1000 {
			return "", errors.New("the number of resources per member is a number from 0 to 1000")
		}
		v = strconv.Itoa(n)
	case "smtp_host":
		if v != "" && !reHostname.MatchString(v) {
			return "", errors.New("the mail server is a host name such as smtp.resend.com")
		}
	case "smtp_port":
		if v == "" {
			return "587", nil
		}
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
			return "", errors.New("the mail server's port is a number such as 465 or 587")
		}
	case "smtp_user", "smtp_password", "turnstile_site_key", "turnstile_secret":
		if len(v) > 500 || strings.ContainsAny(v, "\r\n\x00") {
			return "", errors.New(k + " is too long or has line breaks")
		}
	case "smtp_from":
		if v != "" {
			if a, err := mail.ParseAddress(v); err != nil || strings.ContainsAny(v, "\r\n") || !validEmail(a.Address) {
				return "", errors.New("the sender of emails is an address, such as GET.host <noreply@example.com>")
			}
		}
	case "notify_webhook_url":
		if v != "" {
			if err := notify.ValidURL(v); err != nil {
				return "", err
			}
		}
	default: // the notification switches
		if v != "0" && v != "1" {
			return "", errors.New(k + " must be 0 or 1")
		}
	}
	return v, nil
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body map[string]string
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	clean := map[string]string{}
	for k, v := range body {
		if k == "lan_ip" {
			continue // read-only
		}
		if _, known := settingDefaults[k]; !known {
			writeErr(w, 400, "unknown setting "+k)
			return
		}
		if secretSettings[k] && v == secretMask {
			continue // shown masked, sent back unchanged
		}
		v, err := s.cleanSetting(k, strings.TrimSpace(v))
		if err != nil {
			fail(w, err)
			return
		}
		clean[k] = v
	}
	after := func(k string) string {
		if v, changed := clean[k]; changed {
			return v
		}
		return s.Store.Setting(k, settingDefaults[k])
	}
	if after(SettingSignup) == "open" {
		if problem := s.signupProblem(after); problem != "" {
			writeErr(w, 400, problem)
			return
		}
	}
	port := func(k string) string {
		if v, changed := clean[k]; changed {
			return v
		}
		return s.Store.Setting(k, settingDefaults[k])
	}
	if port("proxy_http_port") == port("proxy_https_port") {
		writeErr(w, 400, "the HTTP and HTTPS ports of the proxy must differ")
		return
	}
	for k, v := range clean {
		if err := s.Store.SetSetting(k, v); err != nil {
			fail(w, err)
			return
		}
	}
	if d, changed := clean["instance_domain"]; changed {
		if err := s.Engine.WriteInstanceRoute(d, s.Port); err != nil {
			log.Printf("could not update the dashboard route: %v", err)
		}
	}
	s.Store.Audit(u.Email, "update settings", "")
	writeJSON(w, 200, s.settingsView(u))
}

func (s *Server) testNotification(w http.ResponseWriter, r *http.Request, u *store.User) {
	// the address being typed can be tried before it is saved
	var body struct {
		URL string `json:"url"`
	}
	if err := readOptionalJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	target := strings.TrimSpace(body.URL)
	if target == "" {
		target = s.Store.Setting("notify_webhook_url", "")
	}
	if target == "" {
		writeErr(w, 400, "enter a webhook URL first")
		return
	}
	if err := notify.Send(target, "test", "GET.host test notification", "Notifications are working."); err != nil {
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
	if !u.IsAdmin { // a member sees what they did themselves
		mine := []store.AuditEntry{}
		for _, a := range l {
			if a.UserEmail == u.Email {
				mine = append(mine, a)
			}
		}
		l = mine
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
	projects, err := s.ownedProjects(u)
	if err != nil {
		fail(w, err)
		return
	}
	servers, err := s.serversFor(u)
	if err != nil {
		fail(w, err)
		return
	}
	resources, err := s.ownedResources(u)
	if err != nil {
		fail(w, err)
		return
	}
	// a member's deployments are found among the most recent ones of everybody's
	limit := 15
	if !u.IsAdmin {
		limit = 300
	}
	deps, err := s.Store.RecentDeployments(limit)
	if err != nil {
		fail(w, err)
		return
	}
	byID := map[int64]*store.Resource{}
	counts := map[string]int{}
	for i := range resources {
		byID[resources[i].ID] = &resources[i]
		counts[resources[i].Status]++
	}
	recent := []deploymentView{}
	for _, d := range deps {
		res := byID[d.ResourceID]
		if res == nil && !u.IsAdmin {
			continue
		}
		v := deploymentView{Deployment: d}
		if res != nil {
			v.ResourceName, v.ResourceUUID = res.Name, res.UUID
		}
		if recent = append(recent, v); len(recent) == 15 {
			break
		}
	}
	writeJSON(w, 200, map[string]any{
		"projects": len(projects), "servers": servers, "resources": len(resources),
		"status_counts": counts, "recent_deployments": recent,
	})
}

// ownedProjects are the projects u may see.
func (s *Server) ownedProjects(u *store.User) ([]store.Project, error) {
	all, err := s.Store.Projects()
	if err != nil || u.IsAdmin {
		return all, err
	}
	out := []store.Project{}
	for _, p := range all {
		if owns(u, p.OwnerID) {
			out = append(out, p)
		}
	}
	return out, nil
}

// ownedResources are the resources u may see.
func (s *Server) ownedResources(u *store.User) ([]store.Resource, error) {
	all, err := s.Store.AllResources()
	if err != nil || u.IsAdmin {
		return all, err
	}
	owners := map[int64]int64{} // environment → owner
	out := []store.Resource{}
	for _, res := range all {
		owner, seen := owners[res.EnvironmentID]
		if !seen {
			if owner, err = s.Store.EnvironmentOwner(res.EnvironmentID); err != nil && err != store.ErrNotFound {
				return nil, err
			}
			owners[res.EnvironmentID] = owner
		}
		if owns(u, owner) {
			out = append(out, res)
		}
	}
	return out, nil
}

// serversFor is what u is shown of the servers: everything for an administrator, the machine
// GET.host runs on, by name, for a member.
func (s *Server) serversFor(u *store.User) (any, error) {
	all, err := s.Store.Servers()
	if err != nil || u.IsAdmin {
		return all, err
	}
	out := []memberServer{}
	for _, sv := range all {
		if mayDeployTo(u, &sv) {
			out = append(out, memberServer{UUID: sv.UUID, Name: sv.Name, IsLocal: sv.IsLocal, Status: sv.Status})
		}
	}
	return out, nil
}

// ---------------- keys ----------------

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request, u *store.User) {
	all, err := s.Store.Keys()
	if err != nil {
		fail(w, err)
		return
	}
	k := []store.Key{}
	for _, key := range all {
		if owns(u, key.OwnerID) {
			k = append(k, key)
		}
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
	name, err := cleanName(body.Name, "key")
	if err != nil {
		fail(w, err)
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
		if signer, err = ssh.NewSignerFromKey(pk); err != nil {
			fail(w, err)
			return
		}
	} else {
		priv = strings.ReplaceAll(strings.TrimSpace(body.PrivateKey), "\r\n", "\n") + "\n"
		signer, err = ssh.ParsePrivateKey([]byte(priv))
		if err != nil {
			var locked *ssh.PassphraseMissingError
			if errors.As(err, &locked) {
				writeErr(w, 400, "this key is protected by a passphrase, which GET.host cannot enter: use a key without one")
				return
			}
			writeErr(w, 400, "this is not a private key GET.host can read (paste the whole file, including the BEGIN and END lines)")
			return
		}
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " gethost"
	k, err := s.Store.CreateKey(u.ID, name, priv, pub)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create key", k.Name)
	writeJSON(w, 201, k)
}

// keyUsers names what still needs a key.
func (s *Server) keyUsers(id int64) ([]string, error) {
	var users []string
	servers, err := s.Store.Servers()
	if err != nil {
		return nil, err
	}
	for _, sv := range servers {
		if sv.KeyID != nil && *sv.KeyID == id {
			users = append(users, "server "+sv.Name)
		}
	}
	resources, err := s.Store.AllResources()
	if err != nil {
		return nil, err
	}
	for i := range resources {
		if resources[i].Kind != store.KindApp {
			continue
		}
		if c, err := docker.ParseApp(resources[i].Config); err == nil && c.GitKeyID != nil && *c.GitKeyID == id {
			users = append(users, "application "+resources[i].Name)
		}
	}
	return users, nil
}

func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	k := s.keyFromPath(w, r, u)
	if k == nil {
		return
	}
	users, err := s.keyUsers(k.ID)
	if err != nil {
		fail(w, err)
		return
	}
	if len(users) > 0 {
		writeErr(w, 409, "this key is still used by "+strings.Join(users, ", ")+" — give them another key first")
		return
	}
	if err := s.Store.DeleteKey(k.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete key", k.Name)
	writeJSON(w, 200, ok)
}

// ---------------- servers ----------------

func (s *Server) listServers(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.serversFor(u)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, sv)
}

// localServer returns the machine GET.host itself runs on.
func (s *Server) localServer() *store.Server {
	servers, err := s.Store.Servers()
	if err != nil {
		return nil
	}
	for i := range servers {
		if servers[i].IsLocal {
			return &servers[i]
		}
	}
	return nil
}

type serverBody struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	KeyUUID     string `json:"key_uuid"`
}

var (
	reSSHUser  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
	reHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9_-]*[A-Za-z0-9])?)*\.?$`)
)

func (s *Server) applyServerBody(sv *store.Server, b serverBody) error {
	name, err := cleanName(b.Name, "server")
	if err != nil {
		return err
	}
	desc, err := cleanDescription(b.Description)
	if err != nil {
		return err
	}
	sv.Name, sv.Description = name, desc
	if sv.IsLocal {
		return nil // the machine GET.host runs on needs no address and no key
	}
	// an update that does not mention the address, the user, the port or the key keeps them
	host := strings.TrimSpace(b.Host)
	if host == "" {
		host = sv.Host
	}
	if b.User == "" {
		b.User = sv.User
	}
	if b.Port == 0 {
		b.Port = sv.Port
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		host = ip.String()
	} else if len(host) > 253 || !reHostname.MatchString(host) {
		return errors.New("enter the server's IP address or hostname (without ssh:// or a port)")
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
	if b.Port < 1 || b.Port > 65535 {
		return errors.New("the SSH port must be between 1 and 65535")
	}
	keyID := sv.KeyID
	if b.KeyUUID != "" {
		k, err := s.Store.KeyByUUID(b.KeyUUID)
		if err != nil {
			return errors.New("SSH key not found")
		}
		keyID = &k.ID
	}
	if keyID == nil {
		return errors.New("choose an SSH key")
	}
	sv.Host, sv.Port, sv.User, sv.KeyID = host, b.Port, b.User, keyID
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
	go s.Engine.CheckServer(context.Background(), sv) // so that the list shows right away whether it can be reached
	writeJSON(w, 201, sv)
}

func (s *Server) getServer(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv, err := s.Store.ServerByUUID(r.PathValue("uuid"))
	if err != nil {
		fail(w, err)
		return
	}
	res, err := s.Store.ResourcesByServer(sv.ID)
	if err != nil {
		fail(w, err)
		return
	}
	views := []resourceView{}
	vw := s.viewer(r)
	for i := range res {
		views = append(views, vw.view(&res[i], false))
	}
	var keyUUID string
	if sv.KeyID != nil {
		if k, err := s.Store.KeyByID(*sv.KeyID); err == nil {
			keyUUID = k.UUID
		}
	}
	fingerprint := ""
	if sv.HostKey != "" {
		if k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(sv.HostKey)); err == nil {
			fingerprint = k.Type() + " " + ssh.FingerprintSHA256(k)
		}
	}
	writeJSON(w, 200, map[string]any{"server": sv, "resources": views, "key_uuid": keyUUID, "host_key_fingerprint": fingerprint})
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
	oldHost, oldPort := sv.Host, sv.Port
	if err := s.applyServerBody(sv, b); err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.UpdateServer(sv); err != nil {
		fail(w, err)
		return
	}
	if !sv.IsLocal && (sv.Host != oldHost || sv.Port != oldPort) {
		// another machine: the key pinned for the old address says nothing about this one
		if err := s.Store.SetServerHostKey(sv.ID, ""); err != nil {
			fail(w, err)
			return
		}
		sv.HostKey = ""
		executor.Forget(sv.ID)
	}
	// Any other change leaves the connection alone — a deployment may be running over it. One with
	// another user or key is opened when the server is used next (executor.SSHFor).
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
	executor.Forget(sv.ID)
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
		// the check writes down what it finds: one that is cut short by a closed tab would
		// write down a server that does not answer
		writeJSON(w, 200, s.Engine.CheckServer(context.WithoutCancel(r.Context()), sv))
	}
}

// forgetHostKey makes GET.host accept whatever SSH host key the server presents next (after the
// server was reinstalled, for example) and pin that one.
func (s *Server) forgetHostKey(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	if sv.IsLocal {
		writeErr(w, 400, "the local server is not reached over SSH")
		return
	}
	if err := s.Store.SetServerHostKey(sv.ID, ""); err != nil {
		fail(w, err)
		return
	}
	executor.Forget(sv.ID)
	s.Store.Audit(u.Email, "forget host key", sv.Name)
	writeJSON(w, 200, ok)
}

func (s *Server) installDocker(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	s.Store.Audit(u.Email, "install docker", sv.Name)
	// Once begun, the installation runs to its end: a package manager that is cut off half-way
	// (a closed tab, a laptop that goes to sleep) leaves a server that needs repair by hand. Its
	// output is still read when nobody listens any more.
	out := patient{newStream(w)}
	if err := s.Engine.InstallDocker(context.WithoutCancel(r.Context()), sv, out); err != nil {
		fmt.Fprintf(out, "\nERROR: %v\n", err)
	}
}

func (s *Server) startProxy(w http.ResponseWriter, r *http.Request, u *store.User) {
	sv := s.serverFromPath(w, r)
	if sv == nil {
		return
	}
	// started for good: a closed browser tab must not leave the proxy half replaced
	ctx := context.WithoutCancel(r.Context())
	if err := s.Engine.StartProxy(ctx, sv, s.Store.Setting("instance_domain", ""), s.Port); err != nil {
		writeErr(w, 502, err.Error())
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
	if err := s.Engine.StopProxy(context.WithoutCancel(r.Context()), sv); err != nil {
		writeErr(w, 502, err.Error())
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
		writeErr(w, 502, err.Error())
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
	projects, err := s.ownedProjects(u)
	if err != nil {
		fail(w, err)
		return
	}
	resources, err := s.ownedResources(u)
	if err != nil {
		fail(w, err)
		return
	}
	perEnv := map[int64]int{}
	for i := range resources {
		perEnv[resources[i].EnvironmentID]++
	}
	type projectView struct {
		store.Project
		ResourceCount int    `json:"resource_count"`
		OwnerEmail    string `json:"owner_email,omitempty"` // for administrators: whose it is
	}
	emails := map[int64]string{}
	if u.IsAdmin {
		users, err := s.Store.Users()
		if err != nil {
			fail(w, err)
			return
		}
		for _, x := range users {
			emails[x.ID] = x.Email
		}
	}
	out := []projectView{}
	for _, p := range projects {
		n := 0
		for _, e := range p.Environments {
			n += perEnv[e.ID]
		}
		out = append(out, projectView{p, n, emails[p.OwnerID]})
	}
	writeJSON(w, 200, out)
}

type projectBody struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (b *projectBody) clean() error {
	var err error
	if b.Name, err = cleanName(b.Name, "project"); err != nil {
		return err
	}
	b.Description, err = cleanDescription(b.Description)
	return err
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	var b projectBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := b.clean(); err != nil {
		fail(w, err)
		return
	}
	p, err := s.Store.CreateProject(u.ID, b.Name, b.Description)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create project", p.Name)
	writeJSON(w, 201, p)
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.projectFromPath(w, r, u)
	if p == nil {
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.projectFromPath(w, r, u)
	if p == nil {
		return
	}
	var b projectBody
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	if err := b.clean(); err != nil {
		fail(w, err)
		return
	}
	p.Name, p.Description = b.Name, b.Description
	if err := s.Store.UpdateProject(p); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "update project", p.Name)
	writeJSON(w, 200, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, u *store.User) {
	p := s.projectFromPath(w, r, u)
	if p == nil {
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
	p := s.projectFromPath(w, r, u)
	if p == nil {
		return
	}
	var b struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	b.Name = strings.ToLower(strings.TrimSpace(b.Name))
	if !reEnvName.MatchString(b.Name) {
		writeErr(w, 400, "environment names use lowercase letters, digits and dashes (up to 40 characters)")
		return
	}
	e, err := s.Store.CreateEnvironment(p.ID, b.Name)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create environment", p.Name+" / "+e.Name)
	writeJSON(w, 201, e)
}

func (s *Server) getEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) {
	e := s.environmentFromPath(w, r, u)
	if e == nil {
		return
	}
	p, err := s.Store.ProjectByID(e.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	rs, err := s.Store.ResourcesByEnvironment(e.ID)
	if err != nil {
		fail(w, err)
		return
	}
	views := []resourceView{}
	vw := s.viewer(r)
	for i := range rs {
		views = append(views, vw.view(&rs[i], false))
	}
	writeJSON(w, 200, map[string]any{"environment": e, "project": p, "resources": views})
}

func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request, u *store.User) {
	e := s.environmentFromPath(w, r, u)
	if e == nil {
		return
	}
	if err := s.Store.DeleteEnvironment(e.ID); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete environment", e.Name)
	writeJSON(w, 200, ok)
}
