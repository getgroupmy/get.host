package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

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

// ---------------- generated domains ----------------

// lookupIP resolves a host name; tests replace it.
var lookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// usableIP reports whether other machines can reach this one at ip.
func usableIP(ip net.IP) bool {
	return ip != nil && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsMulticast()
}

// lanIP returns the address this machine has on its network (the one its default route leaves
// from), or nil without a network. Nothing is sent: a UDP socket is only given a destination.
func lanIP() net.IP {
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return nil
	}
	defer c.Close()
	if a, isUDP := c.LocalAddr().(*net.UDPAddr); isUDP && usableIP(a.IP) {
		return a.IP
	}
	return nil
}

// interfaceIPs lists the addresses of this machine.
func interfaceIPs() map[string]bool {
	out := map[string]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		if n, isNet := a.(*net.IPNet); isNet {
			out[n.IP.String()] = true
		}
	}
	return out
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		hostport = h
	}
	return strings.Trim(hostport, "[]")
}

// localAddress picks the address under which whoever sent the request reaches this machine: the
// address the dashboard was opened at if that is one, the address its name leads to if that is one
// of this machine's, and otherwise the machine's address on its network.
func localAddress(r *http.Request) net.IP {
	host := hostOnly(r.Host)
	if ip := net.ParseIP(host); ip != nil {
		if usableIP(ip) {
			return ip
		}
	} else if host != "" && host != "localhost" && !strings.HasSuffix(host, ".localhost") {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if addrs, err := lookupIP(ctx, host); err == nil {
			mine := interfaceIPs()
			for _, a := range addrs {
				if a.IP.To4() != nil && usableIP(a.IP) && mine[a.IP.String()] {
					return a.IP
				}
			}
		}
	}
	return lanIP()
}

// remoteAddress resolves the address of a server reached over SSH.
func remoteAddress(ctx context.Context, host string) net.IP {
	if ip := net.ParseIP(host); ip != nil {
		return ip
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := lookupIP(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil
	}
	for _, a := range addrs {
		if a.IP.To4() != nil {
			return a.IP
		}
	}
	return addrs[0].IP
}

// wildcardLeadsTo reports whether names under the wildcard domain resolve to the server at host.
func wildcardLeadsTo(ctx context.Context, wildcard, host string) bool {
	u, err := url.Parse(docker.NormalizeDomain(wildcard))
	if err != nil || u.Hostname() == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var server []net.IP
	if ip := net.ParseIP(host); ip != nil {
		server = []net.IP{ip}
	} else if addrs, err := lookupIP(ctx, host); err == nil {
		for _, a := range addrs {
			server = append(server, a.IP)
		}
	}
	if len(server) == 0 {
		return false
	}
	names, err := lookupIP(ctx, "gethost-check."+u.Hostname())
	if err != nil {
		return false
	}
	for _, n := range names {
		for _, ip := range server {
			if n.IP.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// sslipHost is the sslip.io name that resolves to ip (a free wildcard DNS service).
func sslipHost(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String() + ".sslip.io"
	}
	return strings.ReplaceAll(ip.String(), ":", "-") + ".sslip.io"
}

var sslipChecks = struct {
	sync.Mutex
	at     map[string]time.Time
	result map[string]bool
}{at: map[string]time.Time{}, result: map[string]bool{}}

// sslipWorks reports whether names under <ip>.sslip.io resolve to ip from this machine. They do not
// without internet access, and not behind a router that drops DNS answers pointing into the local
// network (DNS rebinding protection). The answer is remembered for a few minutes.
func sslipWorks(ctx context.Context, ip net.IP) bool {
	key := ip.String()
	sslipChecks.Lock()
	if at, known := sslipChecks.at[key]; known && time.Since(at) < 5*time.Minute {
		res := sslipChecks.result[key]
		sslipChecks.Unlock()
		return res
	}
	sslipChecks.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	works := false
	if addrs, err := lookupIP(ctx, "gethost-check."+sslipHost(ip)); err == nil {
		for _, a := range addrs {
			if a.IP.Equal(ip) {
				works = true
			}
		}
	}
	sslipChecks.Lock()
	if len(sslipChecks.at) > 100 {
		sslipChecks.at, sslipChecks.result = map[string]time.Time{}, map[string]bool{}
	}
	sslipChecks.at[key], sslipChecks.result[key] = time.Now(), works
	sslipChecks.Unlock()
	return works
}

// publicAddress builds the address under which the proxy serves host. A port given with the host
// is kept. Otherwise plain-HTTP addresses get the port the proxy listens on when that is not 80:
// they are opened directly on this network. HTTPS addresses never get one: certificates can only be
// issued when the standard ports reach the proxy, so a proxy on other ports means something in
// front of it (a router, a tunnel) forwards them.
func publicAddress(scheme, host string, httpPort int) string {
	if _, _, err := net.SplitHostPort(host); err != nil && scheme == "http" && httpPort > 0 && httpPort != 80 {
		host += ":" + strconv.Itoa(httpPort)
	}
	return scheme + "://" + host
}

// proxyHTTPPort is the host port on which the proxy accepts plain HTTP.
func (s *Server) proxyHTTPPort() int {
	if n, err := strconv.Atoi(s.Store.Setting("proxy_http_port", "")); err == nil && n > 0 {
		return n
	}
	return 80
}

// generatedDomain builds the address of a new resource: a name under the wildcard domain if one is
// configured, else an sslip.io name that resolves to ip, else a .localhost name (which browsers
// only open on the machine itself).
func generatedDomain(sub, wildcard string, ip net.IP, httpPort int) string {
	if wildcard != "" {
		if u, err := url.Parse(docker.NormalizeDomain(wildcard)); err == nil && u.Hostname() != "" {
			return publicAddress(u.Scheme, sub+"."+u.Host, httpPort)
		}
	}
	if ip != nil {
		if d := publicAddress("http", sub+"."+sslipHost(ip), httpPort); docker.ValidateDomains([]string{d}) == nil {
			return d
		}
	}
	return publicAddress("http", sub+".localhost", httpPort)
}

// suggestDomain proposes an address for a new resource that works without any DNS setup, or ""
// when there is none (a remote server whose name cannot be resolved).
func (s *Server) suggestDomain(r *http.Request, name, uuid string, sv *store.Server) string {
	sub := slug(name) + "-" + uuid[:4]
	wildcard := s.Store.Setting("wildcard_domain", "")
	if wildcard != "" && !sv.IsLocal && !wildcardLeadsTo(r.Context(), wildcard, sv.Host) {
		// the wildcard names this machine (or whatever it was pointed at): an application on
		// another server would get an address that never reaches it
		wildcard = ""
	}
	var ip net.IP
	if wildcard == "" {
		if sv.IsLocal {
			if ip = localAddress(r); ip != nil && !sslipWorks(r.Context(), ip) {
				ip = nil
			}
		} else if ip = remoteAddress(r.Context(), sv.Host); ip == nil {
			return ""
		}
	}
	return generatedDomain(sub, wildcard, ip, s.proxyHTTPPort())
}

// ---------------- domain conflicts ----------------

// resourceDomains returns what a resource claims at the proxy.
func resourceDomains(res *store.Resource) []string {
	switch res.Kind {
	case store.KindApp:
		if c, err := docker.ParseApp(res.Config); err == nil {
			return c.Domains
		}
	case store.KindService:
		if c, err := docker.ParseService(res.Config); err == nil {
			return docker.NormalizeDomains(c.Domains)
		}
	}
	return nil
}

// domainConflict reports whether one of the domains is already taken on a server: by another
// resource (selfID is the one being saved) or, with dashboard set, by GET.host's own dashboard.
// Two routes for the same host and path would take requests from each other at random.
func (s *Server) domainConflict(domains []string, serverID, selfID int64, dashboard bool) error {
	if len(domains) == 0 {
		return nil
	}
	want := map[string]string{}
	for _, d := range domains {
		k := docker.DomainKey(d)
		if other, twice := want[k]; twice {
			return fmt.Errorf("%s and %s are the same address for the proxy — list it once", other, d)
		}
		want[k] = d
	}
	if dashboard {
		if inst := s.Store.Setting("instance_domain", ""); inst != "" {
			if d, taken := want[docker.DomainKey(docker.NormalizeDomain(inst))]; taken {
				return fmt.Errorf("%s is the address of the GET.host dashboard", d)
			}
		}
	}
	resources, err := s.Store.ResourcesByServer(serverID)
	if err != nil {
		return err
	}
	for i := range resources {
		if resources[i].ID == selfID {
			continue
		}
		for _, d := range resourceDomains(&resources[i]) {
			if mine, taken := want[docker.DomainKey(d)]; taken {
				return fmt.Errorf("%s is already used by the %s “%s”", mine, resources[i].Kind, resources[i].Name)
			}
		}
	}
	return nil
}
