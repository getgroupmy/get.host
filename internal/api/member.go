package api

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
)

// What a member may deploy.
//
// An administrator's resources may do anything Docker allows. A member's may not reach outside
// their containers through what they are configured with: no ports on the host, no folders of the
// host, no compose files of their own (a compose file can ask for the host's network, devices or
// Docker itself), code only from the public Git hosts, images only from registries on the
// internet, addresses only under the wildcard domain, and memory and CPU within the limits an
// administrator sets. memberRules checks a configuration against that and fills in the limits it
// leaves out. It changes nothing for administrators.

// Settings for members' limits, with their defaults.
const (
	SettingMemberMemory = "member_memory_limit"
	SettingMemberCPU    = "member_cpu_limit"
	defaultMemberMemory = "512m"
	defaultMemberCPU    = "1"
)

// MemberGitHosts are where a member's repositories may come from.
var MemberGitHosts = []string{"github.com", "gitlab.com", "bitbucket.org", "codeberg.org"}

func (s *Server) memberRules(u *store.User, config any) error {
	if u.IsAdmin {
		return nil
	}
	switch c := config.(type) {
	case *docker.AppConfig:
		if c.BuildPack == "compose" {
			return errors.New("compose projects are for administrators: use a Dockerfile, or a one-click service")
		}
		if len(c.PortMappings) > 0 {
			return errors.New("ports on the server are for administrators: your app is reached through its domain")
		}
		for _, v := range c.Volumes {
			if strings.HasPrefix(v, "/") {
				return errors.New("folders of the server are for administrators: use a named volume such as data:/app/data")
			}
		}
		switch c.Source {
		case "git":
			if err := memberGitURL(c.GitURL); err != nil {
				return err
			}
		case "image":
			if err := memberImage(c.Image); err != nil {
				return err
			}
		}
		var err error
		if c.MemoryLimit, err = s.memberMemory(c.MemoryLimit); err != nil {
			return err
		}
		if c.CPULimit, err = s.memberCPU(c.CPULimit); err != nil {
			return err
		}
		return s.memberDomains(c.Domains)
	case *docker.DatabaseConfig:
		if c.PublicPort != 0 {
			return errors.New("a port on the server is for administrators: your apps reach the database by its internal address")
		}
		if c.Image != "" {
			if err := memberImage(c.Image); err != nil {
				return err
			}
		}
		var err error
		c.MemoryLimit, err = s.memberMemory(c.MemoryLimit)
		return err
	case *docker.ServiceConfig:
		t, found := templates.Get(c.Template)
		if !found || docker.TemplateDigest(c.Compose, c.MainService) != docker.TemplateDigest(t.Compose, t.MainService) {
			return errors.New("a service of your own compose file is for administrators: choose a one-click service as it comes")
		}
		return s.memberDomains(c.Domains)
	}
	return nil
}

// memberGitURL accepts repositories on the public Git hosts, over HTTPS or SSH.
func memberGitURL(raw string) error {
	host := ""
	switch {
	case strings.HasPrefix(raw, "https://"), strings.HasPrefix(raw, "ssh://"):
		if u, err := url.Parse(raw); err == nil && (u.Scheme == "ssh" || u.Port() == "") {
			host = u.Hostname()
		}
	case strings.HasPrefix(raw, "git@"): // git@github.com:owner/repo.git
		if i := strings.Index(raw, ":"); i > 4 {
			host = raw[4:i]
		}
	}
	host = strings.ToLower(host)
	for _, h := range MemberGitHosts {
		if host == h {
			return nil
		}
	}
	return fmt.Errorf("repositories come from %s (HTTPS or SSH)", strings.Join(MemberGitHosts, ", "))
}

var privateSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home", ".home.arpa", ".corp", ".intranet"}

// memberImage accepts images from registries on the internet: Docker Hub (no registry named), or a
// registry with a public domain name — not an address, not localhost, not a name of a local network.
func memberImage(ref string) error {
	first, _, hasSlash := strings.Cut(ref, "/")
	if !hasSlash || !strings.ContainsAny(first, ".:") && first != "localhost" {
		return nil // Docker Hub
	}
	host := strings.ToLower(first)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	bad := host == "localhost" || net.ParseIP(host) != nil || !strings.Contains(host, ".")
	for _, s := range privateSuffixes {
		bad = bad || strings.HasSuffix(host, s)
	}
	if bad {
		return fmt.Errorf("images come from registries on the internet, not from %s", first)
	}
	return nil
}

var reMemorySize = regexp.MustCompile(`^(\d+(?:\.\d+)?)([kmgKMG]?)[bB]?$`)

// bytesOf reads a Docker memory size such as 512m or 2g.
func bytesOf(v string) (float64, bool) {
	m := reMemorySize.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	switch strings.ToLower(m[2]) {
	case "k":
		n *= 1 << 10
	case "m":
		n *= 1 << 20
	case "g":
		n *= 1 << 30
	}
	return n, true
}

// memberMemory is the memory limit of a member's container: what was asked, up to the limit an
// administrator sets for members; that limit when nothing was asked.
func (s *Server) memberMemory(asked string) (string, error) {
	limit := s.Store.Setting(SettingMemberMemory, defaultMemberMemory)
	max, _ := bytesOf(limit)
	if strings.TrimSpace(asked) == "" {
		return limit, nil
	}
	n, ok := bytesOf(asked)
	if !ok || n <= 0 {
		return "", errors.New("memory limit must look like 512m or 2g")
	}
	if n > max {
		return "", fmt.Errorf("the memory limit for your containers is %s", limit)
	}
	return asked, nil
}

// memberCPU is the CPU limit of a member's container, like memberMemory.
func (s *Server) memberCPU(asked string) (string, error) {
	limit := s.Store.Setting(SettingMemberCPU, defaultMemberCPU)
	max, _ := strconv.ParseFloat(limit, 64)
	if strings.TrimSpace(asked) == "" {
		return limit, nil
	}
	n, err := strconv.ParseFloat(asked, 64)
	if err != nil || n <= 0 {
		return "", errors.New("CPU limit must be a number like 0.5")
	}
	if n > max {
		return "", fmt.Errorf("the CPU limit for your containers is %s", limit)
	}
	return asked, nil
}

var reMemberLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// memberDomains accepts addresses one level under the wildcard domain (name.apps.example.com),
// except the names that previews of pull requests take (pr-12-app).
func (s *Server) memberDomains(domains []string) error {
	if len(domains) == 0 {
		return nil
	}
	wildcard := strings.ToLower(domainHost(s.Store.Setting("wildcard_domain", "")))
	wildcard = strings.TrimPrefix(wildcard, "*.")
	if wildcard == "" {
		return errors.New("addresses for your apps need a wildcard domain, which an administrator sets in Settings")
	}
	for _, d := range domains {
		host := strings.ToLower(domainHost(d))
		label, ok := strings.CutSuffix(host, "."+wildcard)
		if !ok || !reMemberLabel.MatchString(label) || strings.HasPrefix(label, "pr-") {
			return fmt.Errorf("%s: addresses for your apps are a name under %s, such as my-app.%s (not starting with pr-)", host, wildcard, wildcard)
		}
	}
	return nil
}
