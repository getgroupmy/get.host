// Package docker contains the resource specifications and the docker command builders
// GET.host uses to run applications, databases, services and the Traefik proxy.
package docker

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const (
	Network        = "gethost"
	ProxyContainer = "gethost-proxy"
	ProxyImage     = "traefik:v3.6"
	LabelManaged   = "host.get.managed"
	LabelResource  = "host.get.resource"
	LabelDeploy    = "host.get.deployment"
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
}

func (c *AppConfig) Normalize() {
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
	if c.BaseDir == "" {
		c.BaseDir = "/"
	}
	if c.DockerfilePath == "" {
		c.DockerfilePath = "Dockerfile"
	}
	if c.ComposePath == "" {
		c.ComposePath = "docker-compose.yml"
	}
	if c.PublishDir == "" {
		c.PublishDir = "dist"
	}
	if c.Port == 0 {
		if c.BuildPack == "static" {
			c.Port = 80
		} else {
			c.Port = 3000
		}
	}
	if c.KeepImages == 0 {
		c.KeepImages = 3
	}
	c.Domains = cleanList(c.Domains)
	c.PortMappings = cleanList(c.PortMappings)
	c.Volumes = cleanList(c.Volumes)
}

var (
	reMem      = regexp.MustCompile(`^\d+[bkmgBKMG]?$`)
	reCPU      = regexp.MustCompile(`^\d+(\.\d+)?$`)
	rePort     = regexp.MustCompile(`^(\d{1,3}(\.\d{1,3}){3}:)?\d{1,5}:\d{1,5}(/(tcp|udp))?$`)
	reVolume   = regexp.MustCompile(`^[A-Za-z0-9_./~-]+:/[^:]*(:(ro|rw))?$`)
	reBranch   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	reSvcName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	reEnvKey   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	rePlatform = regexp.MustCompile(`^linux/(amd64|arm64)$`)
)

func ValidEnvKey(k string) bool { return reEnvKey.MatchString(k) }

func (c *AppConfig) Validate() error {
	switch c.BuildPack {
	case "auto", "dockerfile", "nixpacks", "static", "compose", "image":
	default:
		return fmt.Errorf("unknown build pack %q", c.BuildPack)
	}
	if c.Source == "git" {
		if c.GitURL == "" {
			return fmt.Errorf("git repository URL is required")
		}
		if strings.HasPrefix(c.GitURL, "-") {
			return fmt.Errorf("invalid git URL")
		}
		if !reBranch.MatchString(c.Branch) || strings.HasPrefix(c.Branch, "-") {
			return fmt.Errorf("invalid branch name")
		}
	} else if c.Image == "" {
		return fmt.Errorf("docker image is required")
	}
	if strings.Contains(c.BaseDir, "..") || strings.Contains(c.DockerfilePath, "..") || strings.Contains(c.ComposePath, "..") || strings.Contains(c.PublishDir, "..") {
		return fmt.Errorf("paths must stay inside the repository")
	}
	if c.BuildPack == "compose" && c.ComposeService != "" && !reSvcName.MatchString(c.ComposeService) {
		return fmt.Errorf("invalid compose service name")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port")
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
		if !rePort.MatchString(p) {
			return fmt.Errorf("invalid port mapping %q (use host:container)", p)
		}
	}
	for _, v := range c.Volumes {
		if !reVolume.MatchString(v) {
			return fmt.Errorf("invalid volume %q (use name:/path or /host/path:/path)", v)
		}
	}
	return ValidateDomains(c.Domains)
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

// ServiceConfig describes a one-click service rendered from a template (a compose project).
type ServiceConfig struct {
	Template    string   `json:"template"`
	Compose     string   `json:"compose"`
	MainService string   `json:"main_service"`
	Port        int      `json:"port"`
	Domains     []string `json:"domains"`
}

func (c *ServiceConfig) Validate() error {
	if c.Compose == "" {
		return fmt.Errorf("compose file is empty")
	}
	if c.MainService != "" && !reSvcName.MatchString(c.MainService) {
		return fmt.Errorf("invalid service name")
	}
	c.Domains = cleanList(c.Domains)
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

var reHost = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)

func ValidateDomains(ds []string) error {
	for _, d := range ds {
		u, err := url.Parse(d)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("domain %q must be a full URL like https://app.example.com", d)
		}
		if !reHost.MatchString(u.Hostname()) {
			return fmt.Errorf("invalid hostname in %q", d)
		}
		if strings.ContainsAny(u.Path, "`'\" ") {
			return fmt.Errorf("invalid path in %q", d)
		}
	}
	return nil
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
