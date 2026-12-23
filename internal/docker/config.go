// Package docker contains the resource specifications and the docker command builders
// GET.host uses to run applications, databases, services and the Traefik proxy.
package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// Network is the bridge network every application, database and main compose service joins: on it
	// they reach each other by name (gh-<uuid>).
	Network = "gethost"
	// IngressNetwork is where the proxy finds the containers that answer for a resource, under the
	// resource's live name (see LiveAlias). A container joins it when it is ready for requests, which
	// is how a new version stays out of the way until it is healthy.
	IngressNetwork = "gethost-ingress"
	// MemberIngressPrefix starts the name of each member's ingress network (see MemberNetworks).
	MemberIngressPrefix = "gethost-ingress-m"
	ProxyContainer      = "gethost-proxy"
	// ProxyImage names a minor release line: starting the proxy pulls its newest patch release.
	ProxyImage = "traefik:v3.8"
	// ProxyPingPort is where the proxy answers its own health check, inside its container only: /ping on
	// the public ports still reaches the applications.
	ProxyPingPort = 8082
	// HelperImage asks an application for its health check path or its port when the proxy is not running.
	HelperImage = "busybox:1.36"

	LabelManaged  = "host.get.managed"
	LabelResource = "host.get.resource"
	LabelDeploy   = "host.get.deployment"
	// LabelInit on an image asks for an init process as PID 1 (signal forwarding, zombie reaping).
	LabelInit = "host.get.init"
	// LabelPort on an image built by GET.host names the port the build serves on, where the build
	// pack decides that and not the configuration (a static site: nginx on 80). A rollback to such
	// an image has to route to that port whatever the configuration says by then.
	LabelPort = "host.get.port"
	// LabelRoute carries the instance's route key. The proxy reads the labels of a container only if
	// it has this one with the right value (see StartProxy and RouteLabels).
	LabelRoute = "host.get.route"

	ComposeProjectLabel = "com.docker.compose.project"
	ComposeServiceLabel = "com.docker.compose.service"
)

// AppConfig describes an application built from git or run from an image.
type AppConfig struct {
	Source         string   `json:"source"` // git | image
	GitURL         string   `json:"git_url"`
	Branch         string   `json:"branch"`
	BaseDir        string   `json:"base_dir"`
	GitKeyID       *int64   `json:"git_key_id"`
	BuildPack      string   `json:"build_pack"` // auto | dockerfile | nixpacks | static | compose | image
	DockerfilePath string   `json:"dockerfile_path"`
	ComposePath    string   `json:"compose_path"`
	ComposeService string   `json:"compose_service"`
	Image          string   `json:"image"`
	InstallCommand string   `json:"install_command"`
	BuildCommand   string   `json:"build_command"`
	StartCommand   string   `json:"start_command"`
	PublishDir     string   `json:"publish_dir"`
	Port           int      `json:"port"`
	Domains        []string `json:"domains"`
	PortMappings   []string `json:"port_mappings"`
	Volumes        []string `json:"volumes"`
	HealthPath     string   `json:"health_path"`
	WebhookSecret  string   `json:"webhook_secret"`
	AutoDeploy     bool     `json:"auto_deploy"`
	MemoryLimit    string   `json:"memory_limit"`
	CPULimit       string   `json:"cpu_limit"`
	Platform       string   `json:"platform"` // e.g. linux/arm64; empty = native
	KeepImages     int      `json:"keep_images"`
	// Rollout: "" (automatic), "rolling" (start new, then stop old) or "stop-first".
	Rollout string `json:"rollout"`
	// Previews: each pull request from a branch of the repository is deployed as an application of
	// its own, with an address of its own, and removed when the pull request is closed.
	Previews bool `json:"previews"`
}

func (c *AppConfig) Normalize() {
	c.GitURL = strings.TrimSpace(c.GitURL)
	c.Branch = strings.TrimPrefix(strings.TrimSpace(c.Branch), "refs/heads/")
	c.Image = strings.TrimSpace(c.Image)
	c.InstallCommand = strings.TrimSpace(c.InstallCommand)
	c.BuildCommand = strings.TrimSpace(c.BuildCommand)
	c.StartCommand = strings.TrimSpace(c.StartCommand)
	if c.Source == "" {
		c.Source = "git"
	}
	if c.Source == "image" {
		c.BuildPack = "image"
	}
	if c.BuildPack == "" {
		c.BuildPack = "auto"
	}
	if c.Branch == "" {
		c.Branch = "main"
	}
	c.BaseDir = "/" + strings.Trim(strings.TrimSpace(c.BaseDir), "/")
	c.DockerfilePath = strings.TrimLeft(strings.TrimSpace(c.DockerfilePath), "/")
	if c.DockerfilePath == "" {
		c.DockerfilePath = "Dockerfile"
	}
	c.ComposePath = strings.TrimLeft(strings.TrimSpace(c.ComposePath), "/")
	if c.ComposePath == "" {
		c.ComposePath = "docker-compose.yml"
	}
	c.PublishDir = strings.Trim(strings.TrimSpace(c.PublishDir), "/")
	if c.PublishDir == "" {
		c.PublishDir = "dist"
	}
	c.ComposeService = strings.TrimSpace(c.ComposeService)
	if c.Port == 0 {
		if c.BuildPack == "static" {
			c.Port = 80
		} else {
			c.Port = 3000
		}
	}
	if c.KeepImages <= 0 {
		c.KeepImages = 3
	}
	if c.KeepImages > 20 {
		c.KeepImages = 20
	}
	c.HealthPath = strings.TrimSpace(c.HealthPath)
	if c.HealthPath != "" && !strings.HasPrefix(c.HealthPath, "/") {
		c.HealthPath = "/" + c.HealthPath
	}
	c.Domains = NormalizeDomains(c.Domains)
	c.PortMappings = cleanList(c.PortMappings)
	c.Volumes = cleanList(c.Volumes)
}

// StopFirst reports whether the previous container must be stopped before the new one starts.
// Host ports can only be bound once; volumes are shared, and two instances writing the same
// files (SQLite, uploads being processed) is not something to do behind the user's back.
func (c *AppConfig) StopFirst() bool {
	if len(c.PortMappings) > 0 || c.Rollout == "stop-first" {
		return true
	}
	return c.Rollout != "rolling" && len(c.Volumes) > 0
}

var (
	reMem      = regexp.MustCompile(`^\d+[bkmgBKMG]?$`)
	reCPU      = regexp.MustCompile(`^\d+(\.\d+)?$`)
	rePort     = regexp.MustCompile(`^(\d{1,3}(\.\d{1,3}){3}:)?(\d{1,5}):(\d{1,5})(/(tcp|udp))?$`)
	reVolume   = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]*|/[^:,\s]*):/[^:,\s]*(:(ro|rw))?$`)
	reBranch   = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)
	reSvcName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	reEnvKey   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	rePlatform = regexp.MustCompile(`^linux/(amd64|arm64)$`)
	reImage    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
	reRelPath  = regexp.MustCompile(`^[A-Za-z0-9_@+.][A-Za-z0-9_./@+ -]*$`)
	reHealth   = regexp.MustCompile(`^/[A-Za-z0-9/_.~?&=%+-]*$`)
	reGitURL   = regexp.MustCompile(`^(https?://|ssh://|git://|file://|/|[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:)[^\s'"\\]+$`)
	reIdent    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
)

func ValidEnvKey(k string) bool { return reEnvKey.MatchString(k) }

func validPath(p string) bool {
	if p == "" {
		return true
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return false
		}
	}
	return reRelPath.MatchString(p)
}

func (c *AppConfig) Validate() error {
	switch c.BuildPack {
	case "auto", "dockerfile", "nixpacks", "static", "compose", "image":
	default:
		return fmt.Errorf("unknown build pack %q", c.BuildPack)
	}
	switch c.Rollout {
	case "", "rolling", "stop-first":
	default:
		return fmt.Errorf("unknown rollout mode %q", c.Rollout)
	}
	switch c.Source {
	case "git":
		if c.BuildPack == "image" {
			return fmt.Errorf("an application from a git repository is built: choose the build pack auto, dockerfile, nixpacks, static or compose")
		}
		if c.GitURL == "" {
			return fmt.Errorf("git repository URL is required")
		}
		if !reGitURL.MatchString(c.GitURL) {
			return fmt.Errorf("git URL must look like https://github.com/user/repo.git or git@github.com:user/repo.git")
		}
		if !reBranch.MatchString(c.Branch) || strings.HasPrefix(c.Branch, "-") || strings.Contains(c.Branch, "..") {
			return fmt.Errorf("invalid branch name")
		}
	case "image":
		if !reImage.MatchString(c.Image) {
			return fmt.Errorf("docker image is required and must look like nginx:alpine or ghcr.io/user/app:1.2")
		}
	default:
		return fmt.Errorf("unknown source %q: an application comes from \"git\" or from an \"image\"", c.Source)
	}
	if !validPath(strings.Trim(c.BaseDir, "/")) || !validPath(c.DockerfilePath) || !validPath(c.ComposePath) || !validPath(c.PublishDir) {
		return fmt.Errorf("paths must be relative, stay inside the repository and use only letters, digits, spaces and . _ - / @ +")
	}
	for _, cmd := range []string{c.InstallCommand, c.BuildCommand, c.StartCommand} {
		// they end up on one line of a generated Dockerfile or of a nixpacks call
		if strings.ContainsAny(cmd, "\r\n\x00") || len(cmd) > 2000 {
			return fmt.Errorf("install, build and start commands must be a single line (join steps with &&)")
		}
	}
	if c.Previews && (c.Source != "git" || c.BuildPack == "compose") {
		return fmt.Errorf("previews of pull requests are made of applications built from a git repository, and not of compose projects")
	}
	if c.BuildPack == "compose" && c.ComposeService != "" && !reSvcName.MatchString(c.ComposeService) {
		return fmt.Errorf("invalid compose service name")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port")
	}
	if c.HealthPath != "" && !reHealth.MatchString(c.HealthPath) {
		return fmt.Errorf("health check path must look like /healthz")
	}
	if c.MemoryLimit != "" && !reMem.MatchString(c.MemoryLimit) {
		return fmt.Errorf("memory limit must look like 512m or 2g")
	}
	if c.CPULimit != "" && !reCPU.MatchString(c.CPULimit) {
		return fmt.Errorf("CPU limit must be a number like 1.5")
	}
	if c.Platform != "" && !rePlatform.MatchString(c.Platform) {
		return fmt.Errorf("platform must be linux/amd64 or linux/arm64")
	}
	for _, p := range c.PortMappings {
		m := rePort.FindStringSubmatch(p)
		if m == nil || !validPort(m[3]) || !validPort(m[4]) {
			return fmt.Errorf("invalid port mapping %q (use host:container, e.g. 8080:80)", p)
		}
	}
	for _, v := range c.Volumes {
		if !reVolume.MatchString(v) {
			return fmt.Errorf("invalid volume %q (use name:/path or /absolute/host/path:/path, without spaces)", v)
		}
	}
	return ValidateDomains(c.Domains)
}

func validPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 1 && n <= 65535
}

// DatabaseConfig describes a standalone database container.
type DatabaseConfig struct {
	Engine          string `json:"engine"`
	Image           string `json:"image"`
	DBName          string `json:"db_name"`
	User            string `json:"user"`
	Password        string `json:"password"`
	RootPassword    string `json:"root_password"`
	PublicPort      int    `json:"public_port"`
	MemoryLimit     string `json:"memory_limit"`
	BackupSchedule  string `json:"backup_schedule"` // off | hourly | daily | weekly
	BackupRetention int    `json:"backup_retention"`
}

func validPassword(p string) bool {
	if len(p) < 8 || len(p) > 128 || strings.TrimSpace(p) != p {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (c *DatabaseConfig) Validate() error {
	e, ok := EngineByID(c.Engine)
	if !ok {
		return fmt.Errorf("unknown database engine %q", c.Engine)
	}
	c.Image = strings.TrimSpace(c.Image)
	if c.Image == "" {
		c.Image = e.DefaultImage
	}
	if !reImage.MatchString(c.Image) {
		return fmt.Errorf("invalid docker image")
	}
	if e.HasUsers {
		if !reIdent.MatchString(c.DBName) {
			return fmt.Errorf("database name must start with a letter and contain only letters, digits and _")
		}
		if !reIdent.MatchString(c.User) {
			return fmt.Errorf("user name must start with a letter and contain only letters, digits and _")
		}
		if (e.ID == "mysql" || e.ID == "mariadb") && c.User == "root" {
			return fmt.Errorf("choose a user name other than root (the root account always exists)")
		}
	}
	if !validPassword(c.Password) {
		return fmt.Errorf("password must be 8–128 characters without line breaks or leading/trailing spaces")
	}
	if e.HasRoot && !validPassword(c.RootPassword) {
		return fmt.Errorf("root password must be 8–128 characters without line breaks or leading/trailing spaces")
	}
	// The official MySQL image pastes both passwords into SQL as they are: with a quote or a backslash
	// its first start fails half-way and leaves accounts nobody can sign in to.
	if e.ID == "mysql" && strings.ContainsAny(c.Password+c.RootPassword, `'\`) {
		return fmt.Errorf(`MySQL passwords cannot contain ' or \ (the MySQL image cannot set such a password)`)
	}
	if c.PublicPort < 0 || c.PublicPort > 65535 {
		return fmt.Errorf("invalid public port")
	}
	if c.MemoryLimit != "" && !reMem.MatchString(c.MemoryLimit) {
		return fmt.Errorf("memory limit must look like 512m or 2g")
	}
	switch c.BackupSchedule {
	case "":
		c.BackupSchedule = "off"
	case "off", "hourly", "daily", "weekly":
	default:
		return fmt.Errorf("backup schedule must be off, hourly, daily or weekly")
	}
	if c.BackupRetention <= 0 {
		c.BackupRetention = 7
	}
	if c.BackupRetention > 365 {
		c.BackupRetention = 365
	}
	return nil
}

// ServiceConfig describes a one-click service rendered from a template (a compose project).
type ServiceConfig struct {
	Template string `json:"template"`
	// what the service came with when it was made from its template (see TemplateDigest): a later
	// version of GET.host may bring another version of the template
	FromTemplate string   `json:"from_template,omitempty"`
	Compose      string   `json:"compose"`
	MainService  string   `json:"main_service"`
	Port         int      `json:"port"`
	Domains      []string `json:"domains"`
}

// TemplateDigest stands for a compose file and the name of its main service (see FromTemplate).
func TemplateDigest(compose, mainService string) string {
	sum := sha256.Sum256([]byte(mainService + "\x00" + compose))
	return hex.EncodeToString(sum[:])
}

func (c *ServiceConfig) Validate() error {
	if strings.TrimSpace(c.Compose) == "" {
		return fmt.Errorf("compose file is empty")
	}
	c.MainService = strings.TrimSpace(c.MainService)
	if c.MainService != "" && !reSvcName.MatchString(c.MainService) {
		return fmt.Errorf("invalid service name")
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("invalid port")
	}
	c.Domains = NormalizeDomains(c.Domains)
	if len(c.Domains) > 0 && c.MainService == "" {
		return fmt.Errorf("choose the service that should receive the domain")
	}
	return ValidateDomains(c.Domains)
}

func ParseApp(raw json.RawMessage) (*AppConfig, error) {
	c := &AppConfig{}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, err
	}
	c.Normalize()
	return c, nil
}

func ParseDB(raw json.RawMessage) (*DatabaseConfig, error) {
	c := &DatabaseConfig{}
	return c, json.Unmarshal(raw, c)
}

func ParseService(raw json.RawMessage) (*ServiceConfig, error) {
	c := &ServiceConfig{}
	return c, json.Unmarshal(raw, c)
}

// ---------------- domains ----------------

var (
	reHost       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	reDomainPath = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)
)

// plainHTTPHost reports whether a host cannot get a public certificate (LAN names, IPs, wildcard
// DNS helpers), so that http:// is the sensible default for it.
func plainHTTPHost(h string) bool {
	h = strings.ToLower(h)
	if net.ParseIP(h) != nil || !strings.Contains(h, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".internal", ".test", ".home.arpa", ".sslip.io", ".nip.io"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	return false
}

// NormalizeDomain turns what people type into a full URL: "app.example.com" becomes
// "https://app.example.com", "myapp.local" becomes "http://myapp.local".
func NormalizeDomain(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return ""
	}
	if !strings.Contains(d, "://") {
		host := d
		if i := strings.IndexByte(host, '/'); i >= 0 {
			host = host[:i]
		}
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if plainHTTPHost(host) {
			d = "http://" + d
		} else {
			d = "https://" + d
		}
	}
	u, err := url.Parse(d)
	if err != nil || u.Host == "" {
		return d // ValidateDomains explains what is wrong
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath, u.RawQuery, u.Fragment, u.User = "", "", "", nil
	return u.String()
}

func NormalizeDomains(in []string) []string {
	out := make([]string, 0, len(in))
	for _, d := range in {
		out = append(out, NormalizeDomain(d))
	}
	return cleanList(out)
}

func ValidateDomains(ds []string) error {
	for _, d := range ds {
		u, err := url.Parse(d)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("domain %q must look like app.example.com or https://app.example.com/path", d)
		}
		if len(u.Hostname()) > 253 || !reHost.MatchString(u.Hostname()) {
			return fmt.Errorf("invalid hostname in %q", d)
		}
		if p := u.Port(); p != "" && !validPort(p) {
			return fmt.Errorf("invalid port in %q", d)
		}
		if !reDomainPath.MatchString(u.Path) || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("invalid path in %q (use letters, digits and . _ ~ -)", d)
		}
	}
	return nil
}

// DomainKey identifies what a domain claims at the proxy: host plus path. Two resources with the
// same key would fight over the same requests.
func DomainKey(d string) string {
	u, err := url.Parse(d)
	if err != nil {
		return d
	}
	return strings.ToLower(u.Hostname()) + strings.TrimRight(u.Path, "/")
}

func cleanList(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ImageRepository returns the repository of an image reference the way Docker prints it: "nginx"
// for docker.io/library/nginx:1.27, "ghcr.io/user/app" for ghcr.io/user/app@sha256:….
func ImageRepository(ref string) string {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	for _, hub := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		ref = strings.TrimPrefix(ref, hub)
	}
	if rest, found := strings.CutPrefix(ref, "library/"); found && !strings.Contains(rest, "/") {
		ref = rest
	}
	return ref
}

// PinnedImage picks, from the repo digests of an image, the one for the repository ref names. That
// reference (repository@sha256:…) keeps meaning the same image when the tag moves on.
func PinnedImage(ref string, repoDigests []string) string {
	repo := ImageRepository(ref)
	for _, d := range repoDigests {
		if strings.Contains(d, "@sha256:") && ImageRepository(d) == repo {
			return d
		}
	}
	return ""
}

// MaskedSecret stands in for a credential wherever a configuration is shown.
const MaskedSecret = "********"

var reURLUserinfo = regexp.MustCompile(`^(https?://)([^/@\s]+)@(.*)$`)

// MaskGitURL hides the credentials of an https repository URL.
func MaskGitURL(raw string) string {
	m := reURLUserinfo.FindStringSubmatch(raw)
	if m == nil {
		return raw
	}
	if user, _, hasPassword := strings.Cut(m[2], ":"); hasPassword {
		return m[1] + user + ":" + MaskedSecret + "@" + m[3]
	}
	return m[1] + MaskedSecret + "@" + m[3] // https://<token>@host/…
}

// RestoreGitURL puts the stored credentials back into a URL that came back from a form still
// masked. It refuses when the URL now points to another host or is no longer https: a token must
// never travel to a server it was not entered for.
func RestoreGitURL(edited, stored string) (string, error) {
	m := reURLUserinfo.FindStringSubmatch(edited)
	if m == nil || !strings.Contains(m[2], MaskedSecret) {
		return edited, nil
	}
	again := fmt.Errorf("enter the access token of the repository URL again")
	old := reURLUserinfo.FindStringSubmatch(stored)
	if old == nil || m[1] != old[1] || urlHost(m[3]) != urlHost(old[3]) {
		return "", again
	}
	user, _, hasPassword := strings.Cut(m[2], ":")
	oldUser, oldPassword, oldHasPassword := strings.Cut(old[2], ":")
	switch {
	case hasPassword && oldHasPassword:
		return m[1] + user + ":" + oldPassword + "@" + m[3], nil
	case !hasPassword && !oldHasPassword:
		return m[1] + oldUser + "@" + m[3], nil
	}
	return "", again
}

func urlHost(rest string) string {
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return strings.ToLower(rest)
}
