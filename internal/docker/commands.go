package docker

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/getgroupmy/get.host/internal/executor"
)

var q = executor.Quote

func ContainerName(uuid string) string { return "gh-" + uuid }

// BuiltHere reports whether an image carries the name that GET.host gives the builds of an
// application on its server. Such an image is in no registry: once it is gone, it is gone.
func BuiltHere(uuid, image string) bool { return strings.HasPrefix(image, ContainerName(uuid)+":") }

// AsideName is the name a database's container carries while its replacement proves itself (see
// PutBack). No other container of GET.host can have it: those of applications end in eight
// characters of a deployment id.
func AsideName(uuid string) string { return ContainerName(uuid) + "-old" }

// ContainerExists prints the id of the container with exactly this name, and nothing when there is
// none — unlike "docker inspect", whose failure does not tell a missing container from a Docker
// that could not be asked.
func ContainerExists(name string) string {
	return "docker ps -aq --filter " + q("name=^/"+name+"$")
}

// ContainerRunning prints the id of the container of exactly this name if it is running (which, to
// docker ps, includes one that is restarting or paused).
func ContainerRunning(name string) string {
	return "docker ps -q --filter " + q("name=^/"+name+"$")
}

// PutBack undoes the replacement of a database's container: whatever carries the database's name
// now is stopped and removed, and the container that was set aside takes the name back. With start
// it is started as well. Nothing happens to the data volume.
func PutBack(uuid string, start bool) string {
	name, aside := q(ContainerName(uuid)), q(AsideName(uuid))
	// the container that goes may be a database at work: it gets the time to shut down cleanly
	c := fmt.Sprintf("docker stop -t 60 %[1]s >/dev/null 2>&1; docker rm -f -v %[1]s >/dev/null 2>&1; docker rename %[2]s %[1]s", name, aside)
	if start {
		c += " && docker start " + name + " >/dev/null"
	}
	return c
}

// logRotation keeps container logs from filling the disk. Only valid for the json-file and local
// logging drivers (see SupportsLogRotation).
const logRotation = "--log-opt max-size=10m --log-opt max-file=3"

// SupportsLogRotation reports whether the daemon's default logging driver accepts max-size/max-file.
func SupportsLogRotation(driver string) bool {
	driver = strings.TrimSpace(driver)
	return driver == "json-file" || driver == "local"
}

// HasGit succeeds if git can be used. Looking for the command is not enough on a Mac: /usr/bin/git is
// there on every one of them, and without Apple's command line tools all it does is ask — in a
// window on the Mac's screen — whether to install them. Where that is the git in question, the
// tools are looked for first, so that asking GET.host does not open that window.
var HasGit = hasGit("/usr/bin/git")

// hasGit is HasGit for a Mac whose own git is the file macGit.
func hasGit(macGit string) string {
	return `{ [ "$(uname -s)" != Darwin ] || [ "$(command -v git)" != ` + q(macGit) + ` ] || xcode-select -p >/dev/null 2>&1; } && git --version >/dev/null 2>&1`
}

// UsableDir refuses a directory for GET.host's files whose name some tool that GET.host drives
// cannot be given: Docker separates the parts of a mount with ":", ssh reads % and $ in the name of
// a file as placeholders and gives up on a double quote or a backslash it cannot pair up, and a
// line break ends more than one of the files GET.host writes. Spaces, apostrophes and letters of
// any alphabet are fine.
func UsableDir(dir string) error {
	for _, r := range dir {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`:"\%$`, r) {
			return fmt.Errorf("the directory %q cannot hold the files of GET.host: its name contains %q, which Docker or ssh would misread (not usable: : \" \\ %% $ and control characters)", dir, string(r))
		}
	}
	return nil
}

// PrivateDir creates a directory that only its owner can enter. GET.host keeps checkouts of private
// repositories, deploy keys and database dumps below its directory on every server.
func PrivateDir(dir string) string {
	return "mkdir -p " + q(dir) + " && chmod 700 " + q(dir)
}

// LiveAlias is the name under which the proxy reaches whatever container currently answers for a
// resource. It exists on the ingress network only.
func LiveAlias(uuid string) string { return ContainerName(uuid) + "-live" }

// Networks are where the containers of a resource are: Shared, where they reach each other by name,
// and Ingress, where the proxy reaches them.
type Networks struct{ Shared, Ingress string }

// DefaultNetworks are those of administrators' resources.
var DefaultNetworks = Networks{Network, IngressNetwork}

// MemberNetworks are an account's own: the containers of a member's resources are on these only,
// so they reach neither another account's containers nor those of administrators. The proxy joins
// every member's ingress network.
func MemberNetworks(owner int64) Networks {
	return Networks{fmt.Sprintf("gethost-m%d", owner), fmt.Sprintf("%s%d", MemberIngressPrefix, owner)}
}

// MemberBridgePrefix starts the name of the host's network interface of every member network
// (ghm<id>, ghmi<id>), so a firewall can tell members' traffic apart (scripts/member-firewall.sh).
const MemberBridgePrefix = "ghm"

// bridgeName is the host's interface of a member network, or "" for any other network.
func bridgeName(network string) string {
	if rest, ok := strings.CutPrefix(network, MemberIngressPrefix); ok {
		return MemberBridgePrefix + "i" + rest
	}
	if rest, ok := strings.CutPrefix(network, "gethost-m"); ok {
		return MemberBridgePrefix + rest
	}
	return ""
}

func (n Networks) orDefault() Networks {
	if n.Shared == "" || n.Ingress == "" {
		return DefaultNetworks
	}
	return n
}

// ensureNetwork creates a bridge network if it is missing. Losing the race against another
// deployment that creates it at the same moment is fine as long as the network exists afterwards.
func ensureNetwork(name string) string {
	create := name
	if b := bridgeName(name); b != "" {
		create = "-o com.docker.network.bridge.name=" + b + " " + name
	}
	return fmt.Sprintf(`{ docker network inspect %[1]s >/dev/null 2>&1 || e=$(docker network create %[2]s 2>&1 >/dev/null) || docker network inspect %[1]s >/dev/null 2>&1 || { echo "$e" >&2; false; }; }`, name, create)
}

// EnsureNetworks creates the shared network and the ingress network if missing, and the networks n
// of a resource (zero: those two), and connects a running proxy to their ingress network (one
// started by an earlier version of GET.host is not on it).
func EnsureNetworks(n Networks) string {
	n = n.orDefault()
	cmd := ensureNetwork(Network) + " && " + ensureNetwork(IngressNetwork)
	if n != DefaultNetworks {
		cmd += " && " + ensureNetwork(n.Shared) + " && " + ensureNetwork(n.Ingress)
	}
	return cmd + " && " + proxyOn(n.Ingress)
}

// proxyOn connects a running proxy to an ingress network it is not on.
func proxyOn(ingress string) string {
	return fmt.Sprintf(`{ ! docker inspect %[1]s >/dev/null 2>&1 || [ "$(%[2]s)" = yes ] || docker network connect %[3]s %[1]s; }`,
		ProxyContainer, OnNetwork(ingress, ProxyContainer), ingress)
}

// proxyOnMemberNetworks connects the proxy to every member's ingress network.
func proxyOnMemberNetworks() string {
	return fmt.Sprintf(`for n in $(docker network ls --format '{{.Name}}'); do case "$n" in %s[0-9]*) %s ;; esac; done`,
		MemberIngressPrefix, proxyOn(`"$n"`))
}

// OnNetwork prints "yes" if a container is attached to a network. The container is passed to the
// shell as written: quote it, or pass a shell variable ("$c").
func OnNetwork(network, container string) string {
	return fmt.Sprintf(`docker inspect -f '{{if index .NetworkSettings.Networks "%s"}}yes{{end}}' %s 2>/dev/null`, network, container)
}

// GoLive puts a container behind its resource's live name on the ingress network n, so the proxy
// sends it requests. Running it again for the same container changes nothing.
func GoLive(n Networks, uuid, container string) string {
	n = n.orDefault()
	return fmt.Sprintf(`[ "$(%s)" = yes ] || docker network connect --alias %s %s %s`,
		OnNetwork(n.Ingress, q(container)), q(LiveAlias(uuid)), n.Ingress, q(container))
}

// LocalNames makes a container ask only Docker for names without a dot (docker run flags).
//
// The proxy looks applications up by names that only Docker knows. Asked for such a name when no
// container has it (the application has just stopped), Docker passes the question on to the DNS
// servers of the network it is on — and where a server answers every question, as some providers'
// do, the request would be sent to whatever address it names. With ndots set explicitly Docker keeps
// names without a dot to itself; without search domains nothing is appended to them either.
const LocalNames = "--dns-search . --dns-opt ndots:1"

// ---------------- proxy ----------------

// ProxyOptions configures the Traefik reverse proxy.
type ProxyOptions struct {
	RouteKey    string // only containers labelled with it are routed to (see RouteLabels)
	ACMEEmail   string // optional: Let's Encrypt contact address
	DynamicDir  string // host path holding file-provider config (instance route etc.)
	HTTPPort    int
	HTTPSPort   int
	LogRotation bool
}

// mountProbe is a file GET.host leaves in the proxy's configuration folder to find out whether
// Docker hands that folder to containers at all (see ProxySeesFolder). The proxy does not take it
// for configuration: that is in .yml, .yaml and .toml files only.
const mountProbe = ".seen-by-docker"

// ProxySeesFolder prints "yes" if the running proxy finds the content of its configuration folder
// and "no" if the folder arrived empty or unreadable. Docker reports no error in that case: the
// proxy runs, and never sees a file GET.host writes for it. It happens where Docker runs in a
// virtual machine that does not share the folder with this machine (on a Mac, Colima shares the
// home folder only), and when GET.host runs in a container that has its data under another path
// than the host.
func ProxySeesFolder() string {
	return "docker exec " + ProxyContainer + " sh -c " + q("[ -e /dynamic/"+mountProbe+" ] && echo yes || echo no")
}

// StartProxy returns a command that (re)creates the Traefik proxy container.
func StartProxy(o ProxyOptions) string {
	if o.HTTPPort == 0 {
		o.HTTPPort = 80
	}
	if o.HTTPSPort == 0 {
		o.HTTPSPort = 443
	}
	if o.RouteKey == "" {
		// an empty value would match every container that has no such label at all
		o.RouteKey = "unset"
	}
	args := []string{
		"docker create --name " + ProxyContainer,
		"--restart unless-stopped",
		"--network " + Network,
		LocalNames,
		fmt.Sprintf("-p %d:80 -p %d:443", o.HTTPPort, o.HTTPSPort),
		"--add-host host.docker.internal:host-gateway",
		"-v /var/run/docker.sock:/var/run/docker.sock:ro",
		"-v gethost-proxy-acme:/acme",
		"-v " + q(o.DynamicDir+":/dynamic:ro"),
		"--label " + q(LabelManaged+"=proxy"),
		"--health-cmd " + q(fmt.Sprintf("wget -q -O /dev/null http://127.0.0.1:%d/ping || exit 1", ProxyPingPort)),
		"--health-interval 10s --health-timeout 3s --health-retries 3",
	}
	if o.LogRotation {
		args = append(args, logRotation)
	}
	args = append(args,
		ProxyImage,
		"--global.checknewversion=false",
		"--global.sendanonymoususage=false",
		"--providers.docker=true",
		"--providers.docker.exposedbydefault=false",
		"--providers.docker.network="+Network,
		// labels count only on containers GET.host marked for routing, not on whatever an image brings
		"--providers.docker.constraints="+q("Label(`"+LabelRoute+"`,`"+o.RouteKey+"`)"),
		"--providers.file.directory=/dynamic",
		"--providers.file.watch=true",
		"--entrypoints.http.address=:80",
		"--entrypoints.https.address=:443",
		// Traefik's default gives a request 60 seconds to arrive completely, which cuts large uploads
		"--entrypoints.http.transport.respondingtimeouts.readtimeout=30m",
		"--entrypoints.https.transport.respondingtimeouts.readtimeout=30m",
		// Backends are containers on this machine: one that does not accept a connection within
		// seconds is gone (replaced by a deployment), and the retry middleware moves on to the next.
		// The default of 30 seconds would leave such a request hanging.
		"--serverstransport.forwardingtimeouts.dialtimeout=3s",
		fmt.Sprintf("--entrypoints.ping.address=:%d", ProxyPingPort),
		"--ping=true",
		"--ping.entrypoint=ping",
		"--certificatesresolvers.letsencrypt.acme.httpchallenge=true",
		"--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=http",
		"--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json",
		"--log.level=INFO",
	)
	if o.ACMEEmail != "" {
		// optional: Let's Encrypt rejects placeholder addresses, and works without one
		args = append(args, "--certificatesresolvers.letsencrypt.acme.email="+q(o.ACMEEmail))
	}
	// Created, connected to the ingress network, then started: the proxy never runs without the
	// network on which it finds the applications.
	return strings.Join([]string{
		"{ docker rm -f " + ProxyContainer + " >/dev/null 2>&1 || true; }",
		EnsureNetworks(Networks{}),
		"mkdir -p " + q(o.DynamicDir),
		": > " + q(path.Join(o.DynamicDir, mountProbe)),
		strings.Join(args, " ") + " >/dev/null",
		"docker network connect " + IngressNetwork + " " + ProxyContainer,
		proxyOnMemberNetworks(),
		"docker start " + ProxyContainer,
	}, " && ")
}

func StopProxy() string { return "docker rm -f " + ProxyContainer }

// ProxyState prints "running", "exited" … or nothing when the proxy container does not exist.
func ProxyState() string {
	return "docker inspect -f '{{.State.Status}}' " + ProxyContainer + " 2>/dev/null || true"
}

// ProxyHeader is the request header by which the proxy identifies itself to GET.host. Only requests
// that carry the instance's secret in it are believed about the client address they forward.
const ProxyHeader = "X-Gethost-Proxy"

// InstanceRoute is the Traefik file-provider configuration that serves the dashboard on its domain.
//
// Its routers take everything under the host name, before any other route: see dashboardPriority.
func InstanceRoute(domain string, port int, proxySecret string) string {
	u, err := url.Parse(NormalizeDomain(domain))
	if domain == "" || err != nil || u.Hostname() == "" {
		return "# no instance domain configured\n"
	}
	rule := "      rule: \"Host(`" + u.Hostname() + "`)\"\n" + fmt.Sprintf("      priority: %d\n", dashboardPriority)
	middlewares, tagRequests := "", ""
	if proxySecret != "" {
		middlewares += "    gethost-proxy:\n      headers:\n        customRequestHeaders:\n          " + ProxyHeader + ": " + yamlQuoteLiteral(proxySecret) + "\n"
		tagRequests = "      middlewares: [gethost-proxy]\n"
	}
	var routers string
	if u.Scheme == "https" {
		middlewares += "    gethost-redirect:\n      redirectScheme:\n        scheme: https\n        permanent: true\n"
		if p := u.Port(); p != "" && p != "443" {
			middlewares += "        port: \"" + p + "\"\n" // Traefik redirects to 443 unless told otherwise
		}
		routers = "    gethost-http:\n" + rule + "      entryPoints: [http]\n      middlewares: [gethost-redirect]\n      service: gethost\n" +
			"    gethost:\n" + rule + "      entryPoints: [https]\n" + tagRequests + "      service: gethost\n      tls:\n        certResolver: letsencrypt\n"
	} else {
		routers = "    gethost:\n" + rule + "      entryPoints: [http]\n" + tagRequests + "      service: gethost\n"
	}
	out := "# generated by GET.host — changes are overwritten\nhttp:\n"
	if middlewares != "" {
		out += "  middlewares:\n" + middlewares
	}
	return out + "  routers:\n" + routers +
		fmt.Sprintf("  services:\n    gethost:\n      loadBalancer:\n        servers:\n          - url: \"http://host.docker.internal:%d\"\n", port)
}

// dashboardPriority puts the routes of the dashboard before every other route for its host name.
// Left alone, Traefik prefers the longer rule: an application at paas.example.com/blog would take
// that path away from the dashboard at paas.example.com, and its pages would then belong to the
// dashboard's own address — where a browser lets them act as whoever is signed in. The API gives
// no application that host name (onDashboardHost there); with this the proxy does not either,
// whatever is stored. The number is beyond the length of any rule that fits into a request to the
// API, and within what Traefik takes on every platform; its own routes (the Let's Encrypt
// challenge) still come first.
const dashboardPriority = 2000000000

// DomainHost is the host name of a domain, in lower case and without scheme, port or path ("" if
// it has none).
func DomainHost(d string) string {
	u, err := url.Parse(NormalizeDomain(d))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// yamlQuoteLiteral double-quotes a string for YAML without the $ escaping compose files need.
func yamlQuoteLiteral(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// ---------------- containers ----------------

// Health is a Docker HEALTHCHECK defined at run time.
type Health struct {
	Cmd         string // runs with sh -c inside the container
	Interval    string
	Timeout     string
	Retries     int
	StartPeriod string
}

// RunSpec is a single long-running container.
type RunSpec struct {
	Name     string
	Alias    string
	Image    string
	EnvFile  string            // KEY=value lines (see EnvFile)
	EnvFiles map[string]string // KEY -> file holding a value that does not fit on one line
	Labels   []string
	Ports    []string
	Volumes  []string
	Memory   string
	CPUs     string
	Platform string
	// Init runs an init process as PID 1, for images whose own PID 1 would ignore SIGTERM.
	Init        bool
	HostGateway bool // make host.docker.internal resolve (it does not by default on Linux)
	StopTimeout int  // seconds docker stop waits before killing (0 = Docker's default)
	LogRotation bool
	Health      *Health
	Cmd         string // appended raw (already quoted by caller)
	// Live is the name the container answers to on the ingress network from its first moment. Leave
	// it empty for a container that must prove itself first (see GoLive) or that the proxy never
	// reaches.
	Live string
	// Nets are the networks of the container (zero: DefaultNetworks).
	Nets Networks
	// PidsLimit caps the processes of the container (0: no cap).
	PidsLimit int
}

func (r RunSpec) Command() string {
	verb := "docker run -d"
	if r.Live != "" {
		verb = "docker create"
	}
	nets := r.Nets.orDefault()
	parts := []string{verb, "--name " + q(r.Name), "--network " + nets.Shared, "--restart unless-stopped"}
	if r.PidsLimit > 0 {
		parts = append(parts, fmt.Sprintf("--pids-limit %d", r.PidsLimit))
	}
	if r.Alias != "" {
		parts = append(parts, "--network-alias "+q(r.Alias))
	}
	if r.Platform != "" {
		parts = append(parts, "--platform "+q(r.Platform))
	}
	if r.Init {
		parts = append(parts, "--init")
	}
	if r.HostGateway {
		parts = append(parts, "--add-host host.docker.internal:host-gateway")
	}
	if r.StopTimeout > 0 {
		parts = append(parts, fmt.Sprintf("--stop-timeout %d", r.StopTimeout))
	}
	if r.LogRotation {
		parts = append(parts, logRotation)
	}
	if h := r.Health; h != nil {
		parts = append(parts, "--health-cmd "+q(h.Cmd))
		if h.Interval != "" {
			parts = append(parts, "--health-interval "+h.Interval)
		}
		if h.Timeout != "" {
			parts = append(parts, "--health-timeout "+h.Timeout)
		}
		if h.Retries > 0 {
			parts = append(parts, fmt.Sprintf("--health-retries %d", h.Retries))
		}
		if h.StartPeriod != "" {
			parts = append(parts, "--health-start-period "+h.StartPeriod)
		}
	}
	if r.EnvFile != "" {
		parts = append(parts, "--env-file "+q(r.EnvFile))
	}
	// Values with line breaks cannot go into an env-file. They are read from their own files into the
	// environment of the docker CLI only ("-e KEY" passes the variable on), so they appear neither on a
	// command line nor in the deployment log.
	keys := make([]string, 0, len(r.EnvFiles))
	for k := range r.EnvFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var read, assign []string
	for i, k := range keys {
		v := fmt.Sprintf("GHV%d", i)
		// $(cat) drops trailing newlines; the sentinel character keeps them
		read = append(read, fmt.Sprintf(`%s="$(cat %s; printf x)"`, v, q(r.EnvFiles[k])))
		assign = append(assign, fmt.Sprintf(`%s="${%s%%x}"`, k, v))
		parts = append(parts, "-e "+k)
	}
	for _, l := range r.Labels {
		parts = append(parts, "--label "+q(l))
	}
	for _, p := range r.Ports {
		parts = append(parts, "-p "+q(p))
	}
	for _, v := range r.Volumes {
		parts = append(parts, "-v "+q(v))
	}
	if r.Memory != "" {
		parts = append(parts, "--memory "+q(r.Memory))
	}
	if r.CPUs != "" {
		parts = append(parts, "--cpus "+q(r.CPUs))
	}
	parts = append(parts, q(r.Image))
	if r.Cmd != "" {
		parts = append(parts, r.Cmd)
	}
	cmd := strings.Join(parts, " ")
	if len(read) > 0 {
		cmd = strings.Join(read, "; ") + "; " + strings.Join(assign, " ") + " " + cmd
	}
	if r.Live != "" {
		// Created, connected, then started: the proxy routes by the labels of running containers, and
		// the name those labels point at must resolve from the moment the container runs.
		cmd += " >/dev/null && docker network connect --alias " + q(r.Live) + " " + nets.Ingress + " " + q(r.Name) +
			" && docker start " + q(r.Name)
	}
	return cmd
}

// containerIDs lists every container of a resource: the ones GET.host labelled itself and, for
// compose projects, everything compose created under the project name.
func containerIDs(uuid string, all bool) string {
	flag := "-q"
	if all {
		flag = "-aq"
	}
	return fmt.Sprintf("{ docker ps %[1]s --filter label=%[2]s=%[3]s; docker ps %[1]s --filter label=%[4]s=%[5]s; } | sort -u",
		flag, LabelResource, uuid, ComposeProjectLabel, ContainerName(uuid))
}

// NotDeployed is printed by ActionCommand when a resource has no containers.
const NotDeployed = "GETHOST_NOT_DEPLOYED"

// ActionCommand starts, stops or restarts all containers of a resource. It works on labels only, so it
// does not depend on compose files or on the directory it runs in.
func ActionCommand(uuid, action string) string {
	ids := "ids=$(" + containerIDs(uuid, true) + ")"
	none := `; if [ -z "$ids" ]; then echo ` + NotDeployed + `; exit 3; fi; `
	switch action {
	case "start":
		return ids + none + "docker start $ids"
	case "restart":
		return ids + none + "docker restart $ids"
	case "stop":
		return ids + `; [ -z "$ids" ] || docker stop $ids`
	}
	return ""
}

// LogsCommand prints the last lines of a resource's container logs. With several containers
// (compose projects) the lines are merged by time and prefixed with the service name.
func LogsCommand(uuid string, tail int, compose bool) string {
	if !compose {
		// docker ps lists the newest container first
		return fmt.Sprintf(`c=$(docker ps -aq --filter label=%s=%s | head -n1); if [ -z "$c" ]; then echo 'No container found — deploy first.'; else docker logs --timestamps --tail %d "$c" 2>&1; fi`,
			LabelResource, uuid, tail)
	}
	return fmt.Sprintf(`ids=$(%s); if [ -z "$ids" ]; then echo 'No containers found — deploy first.'; exit 0; fi; `+
		`for c in $ids; do n=$(docker inspect -f '{{index .Config.Labels "%s"}}' "$c" 2>/dev/null); `+
		// LC_ALL=C: a log may hold bytes that are no text in the server's language, and the sed of
		// macOS stops at the first of them ("illegal byte sequence"); the time stamps sort as bytes
		`docker logs --timestamps --tail %d "$c" 2>&1 | LC_ALL=C sed "s/^\([^ ]*\) /\1 ${n:-$c} | /"; done | LC_ALL=C sort -s -k1,1 | tail -n %d`,
		containerIDs(uuid, true), ComposeServiceLabel, tail, tail)
}

// RemoveCommands deletes the containers, networks and images of a resource and, if asked, its volumes.
// Each command is independent, so one failing step does not stop the others.
func RemoveCommands(uuid string, volumes bool) []string {
	name := ContainerName(uuid)
	cmds := []string{
		// -v also removes the anonymous volumes of the containers (never named ones)
		"ids=$(" + containerIDs(uuid, true) + `); [ -z "$ids" ] || docker rm -f -v $ids`,
		fmt.Sprintf(`nets=$(docker network ls -q --filter label=%s=%s); [ -z "$nets" ] || docker network rm $nets`, ComposeProjectLabel, name),
	}
	if volumes {
		// name- … volumes of apps and databases, name_ … volumes of compose projects
		cmds = append(cmds, fmt.Sprintf(`vols=$(docker volume ls -q --filter name=%s | grep -E '^%s[-_]' || true); [ -z "$vols" ] || docker volume rm $vols`, name, name))
	}
	// by name, not by id: an id may be shared with an image of another resource
	cmds = append(cmds, fmt.Sprintf(`imgs=$({ docker images --format '{{.Repository}}:{{.Tag}}' --filter reference=%s; docker images --format '{{.Repository}}:{{.Tag}}' --filter reference=%s; } | grep -v '<none>' | sort -u); [ -z "$imgs" ] || docker rmi $imgs`,
		q(name), q(name+"-*")))
	return cmds
}

// PSCommand lists every container with what is needed to map it back to a resource and judge its state.
const PSCommand = `docker ps -a --format '{{.Label "host.get.resource"}}|{{.Label "com.docker.compose.project"}}|{{.State}}|{{.Status}}'`

// ---------------- databases ----------------

type Engine struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DefaultImage string `json:"default_image"`
	Port         int    `json:"port"`
	DataPath     string `json:"-"`
	Scheme       string `json:"-"`
	HasUsers     bool   `json:"has_users"` // has a database name and an application user
	HasRoot      bool   `json:"has_root"`  // has a separate root password
}

var Engines = []Engine{
	{ID: "postgresql", Name: "PostgreSQL", DefaultImage: "postgres:17-alpine", Port: 5432, DataPath: "/var/lib/postgresql/data", Scheme: "postgres", HasUsers: true},
	{ID: "mysql", Name: "MySQL", DefaultImage: "mysql:8.4", Port: 3306, DataPath: "/var/lib/mysql", Scheme: "mysql", HasUsers: true, HasRoot: true},
	{ID: "mariadb", Name: "MariaDB", DefaultImage: "mariadb:11", Port: 3306, DataPath: "/var/lib/mysql", Scheme: "mysql", HasUsers: true, HasRoot: true},
	{ID: "mongodb", Name: "MongoDB", DefaultImage: "mongo:8", Port: 27017, DataPath: "/data/db", Scheme: "mongodb", HasUsers: true},
	{ID: "redis", Name: "Redis", DefaultImage: "redis:7-alpine", Port: 6379, DataPath: "/data", Scheme: "redis"},
	{ID: "valkey", Name: "Valkey", DefaultImage: "valkey/valkey:8-alpine", Port: 6379, DataPath: "/data", Scheme: "redis"},
}

func EngineByID(id string) (Engine, bool) {
	for _, e := range Engines {
		if e.ID == id {
			return e, true
		}
	}
	return Engine{}, false
}

// PostgresDataDir is where PostgreSQL keeps its files inside the data volume. A sub-directory works
// for every PostgreSQL version: the 18+ images refuse a data directory that is a mount point itself.
const PostgresDataDir = "/var/lib/postgresql/data/pgdata"

// DataVolume is the named volume of a database.
func DataVolume(uuid string) string { return ContainerName(uuid) + "-data" }

// PostgresLegacyLayout prints "legacy" when the data volume was initialised by a GET.host version that
// kept the cluster in the volume root. image must be the database image (it has a shell).
func PostgresLegacyLayout(uuid, image string) string {
	return fmt.Sprintf(`if docker volume inspect %[1]s >/dev/null 2>&1; then docker run --rm --network none --entrypoint sh -v %[1]s:/v %[2]s -c 'test -f /v/PG_VERSION && echo legacy || true'; fi`,
		q(DataVolume(uuid)), q(image))
}

// DatabaseEnv is the container environment of a database. It is written to an env-file so that
// passwords appear neither on a command line nor in logs.
func DatabaseEnv(c *DatabaseConfig, postgresLegacy bool) map[string]string {
	switch c.Engine {
	case "postgresql":
		env := map[string]string{"POSTGRES_USER": c.User, "POSTGRES_PASSWORD": c.Password, "POSTGRES_DB": c.DBName}
		if !postgresLegacy {
			env["PGDATA"] = PostgresDataDir
		}
		return env
	case "mysql":
		return map[string]string{"MYSQL_USER": c.User, "MYSQL_PASSWORD": c.Password, "MYSQL_DATABASE": c.DBName, "MYSQL_ROOT_PASSWORD": c.RootPassword}
	case "mariadb":
		return map[string]string{"MARIADB_USER": c.User, "MARIADB_PASSWORD": c.Password, "MARIADB_DATABASE": c.DBName, "MARIADB_ROOT_PASSWORD": c.RootPassword}
	case "mongodb":
		return map[string]string{"MONGO_INITDB_ROOT_USERNAME": c.User, "MONGO_INITDB_ROOT_PASSWORD": c.Password, "MONGO_INITDB_DATABASE": c.DBName}
	case "redis", "valkey":
		return map[string]string{"REDIS_PASSWORD": c.Password}
	}
	return map[string]string{}
}

const redisCLI = `cli=redis-cli; command -v valkey-cli >/dev/null 2>&1 && cli=valkey-cli; export REDISCLI_AUTH="$REDIS_PASSWORD"; `

// databaseHealth returns the readiness check of an engine. The checks talk TCP to 127.0.0.1 where
// possible: the official images run a temporary socket-only server while they initialise.
func databaseHealth(engine string) *Health {
	h := &Health{Interval: "5s", Timeout: "5s", Retries: 6, StartPeriod: "120s"}
	switch engine {
	case "postgresql":
		h.Cmd = `pg_isready -q -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"`
	case "mysql":
		// ping succeeds as soon as the server answers, even without credentials
		h.Cmd = `mysqladmin ping -h 127.0.0.1 --silent`
	case "mariadb":
		h.Cmd = `a=mariadb-admin; command -v $a >/dev/null 2>&1 || a=mysqladmin; $a ping -h 127.0.0.1 --silent`
	case "mongodb":
		h.Interval = "10s"
		h.Cmd = `sh=mongosh; command -v $sh >/dev/null 2>&1 || sh=mongo; $sh --quiet --eval "db.adminCommand('ping').ok" | grep -q 1`
	case "redis", "valkey":
		h.Cmd = redisCLI + `$cli ping | grep -q PONG`
	default:
		return nil
	}
	return h
}

// DatabaseRun builds the docker run command for a database resource. envFile holds DatabaseEnv.
func DatabaseRun(uuid string, c *DatabaseConfig, envFile string, logRotation bool, nets Networks, pidsLimit int) (string, error) {
	e, ok := EngineByID(c.Engine)
	if !ok {
		return "", fmt.Errorf("unknown engine %q", c.Engine)
	}
	spec := RunSpec{
		Name:        ContainerName(uuid),
		Image:       c.Image,
		EnvFile:     envFile,
		Labels:      []string{LabelManaged + "=true", LabelResource + "=" + uuid},
		Volumes:     []string{DataVolume(uuid) + ":" + e.DataPath},
		Memory:      c.MemoryLimit,
		StopTimeout: 60, // give the database time to flush and shut down cleanly
		LogRotation: logRotation,
		Health:      databaseHealth(e.ID),
		Nets:        nets,
		PidsLimit:   pidsLimit,
	}
	if spec.Image == "" {
		spec.Image = e.DefaultImage
	}
	if c.PublicPort > 0 {
		spec.Ports = []string{fmt.Sprintf("%d:%d", c.PublicPort, e.Port)}
	}
	if e.ID == "redis" || e.ID == "valkey" {
		// The password comes from the environment, not from the command line. Going through the image's
		// entrypoint again makes the server run as the unprivileged redis/valkey user.
		srv := e.ID + "-server"
		spec.Cmd = "sh -c " + q(fmt.Sprintf(`if command -v docker-entrypoint.sh >/dev/null 2>&1; then exec docker-entrypoint.sh %[1]s --appendonly yes --requirepass "$REDIS_PASSWORD"; else exec %[1]s --appendonly yes --requirepass "$REDIS_PASSWORD"; fi`, srv))
	}
	return spec.Command(), nil
}

// DatabaseURLs returns the internal (container network) and, if published, the public connection URL.
func DatabaseURLs(uuid string, c *DatabaseConfig, publicHost string) (internal, public string) {
	e, _ := EngineByID(c.Engine)
	user := url.UserPassword(c.User, c.Password)
	db := "/" + c.DBName
	switch e.ID {
	case "redis", "valkey":
		user = url.UserPassword("default", c.Password)
		db = ""
	case "mongodb":
		db += "?authSource=admin"
	}
	internal = fmt.Sprintf("%s://%s@%s:%d%s", e.Scheme, user, ContainerName(uuid), e.Port, db)
	if c.PublicPort > 0 {
		// JoinHostPort puts an IPv6 address in brackets
		public = fmt.Sprintf("%s://%s@%s%s", e.Scheme, user, net.JoinHostPort(strings.Trim(publicHost, "[]"), strconv.Itoa(c.PublicPort)), db)
	}
	return
}

// BackupExtension is the file extension of a backup of the given engine.
func BackupExtension(engine string) string {
	switch engine {
	case "mongodb":
		return ".archive.gz"
	case "redis", "valkey":
		return ".rdb.gz"
	case "postgresql":
		return ".dump.gz"
	}
	return ".sql.gz"
}

// BackupCommand dumps a database to dest (a gzip file on the server). The dump runs inside the
// container with the container's own credentials, so it keeps working when the stored configuration
// was edited, and no password appears on a command line of the host.
func BackupCommand(uuid string, c *DatabaseConfig, dest string) string {
	var dump string
	switch c.Engine {
	case "postgresql":
		// pg_dump's archive format, not SQL text: pg_restore loads it as one transaction, large
		// objects included, and notices an archive that was cut short. Left uncompressed, since
		// gzip follows.
		dump = `exec pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc -Z0`
	case "mysql":
		dump = `exec mysqldump -uroot -p"$MYSQL_ROOT_PASSWORD" --single-transaction --routines --triggers --add-drop-database --databases "$MYSQL_DATABASE"`
	case "mariadb":
		dump = `d=mariadb-dump; command -v $d >/dev/null 2>&1 || d=mysqldump; exec $d -uroot -p"$MARIADB_ROOT_PASSWORD" --single-transaction --routines --triggers --add-drop-database --databases "$MARIADB_DATABASE"`
	case "mongodb":
		dump = `exec mongodump --quiet --archive -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD" --authenticationDatabase admin`
	case "redis", "valkey":
		// SAVE answers OK only when the snapshot was written; an error reply still exits 0
		dump = redisCLI + `r=$($cli SAVE) || exit 1; [ "$r" = OK ] || { echo "$r" >&2; exit 1; }; exec cat /data/dump.rdb`
	default:
		return "false"
	}
	// written to a .part file first: an interrupted dump never looks like a finished backup;
	// umask: a dump holds everything the database does, so only the owner may read it
	part := dest + ".part"
	return fmt.Sprintf("set -o pipefail; umask 077; %s && docker exec %s sh -c %s | gzip > %s && mv -f %s %s",
		PrivateDir(path.Dir(dest)), ContainerName(uuid), q(dump), q(part), q(part), q(dest))
}

// A PostgreSQL restore is all or nothing, and afterwards the database holds what the backup holds
// and nothing else. Inside the container pg_restore writes the archive out as a script and psql
// runs it:
//
//   - pg_restore -1 makes one transaction of it, large objects included (a plain SQL dump carries
//     a COMMIT of its own for those), and writes the COMMIT only once it has read the archive to
//     its end. A stream that stops early — GET.host or the connection to the server going away
//     during a restore, a damaged file — never gets that far, and PostgreSQL undoes everything
//     when psql leaves. (psql -1 does the opposite: it commits at the end of its input, wherever
//     that is, and half a dump with it.)
//   - postgresEmpty goes first, in the same transaction, and postgresDone last.
//
// postgresEmpty empties the database. The archive alone cannot do that: it drops only what it is
// about to create, and without CASCADE, so a table or view that was added after the backup and
// refers to a table of the backup makes the first of those statements fail, and with it the whole
// restore — just when one is needed, after a migration that went wrong.
//
//   - Extensions go first: one that owns a schema (postgis_topology, pg_cron) does not let the
//     schema be dropped. The archive creates them again.
//   - Every schema goes with what it contains. "public" comes back with the owner and the
//     privileges it had, which differ between PostgreSQL versions and are not part of a backup
//     unless they were changed — and it is created when it is missing: pg_dump never creates it,
//     so a restore after "DROP SCHEMA public CASCADE" would fail on the first table.
//   - Large objects are in no schema and go as well.
//   - Event triggers of the database do not run meanwhile (session_replication_role): one that
//     writes down what is dropped would fail on its own table, and the restore with it.
//
// pg_restore writes its script to standard output only from PostgreSQL 12 on.
const postgresEmpty = `BEGIN;
SET LOCAL gethost.restoring = 'yes';
SET client_min_messages = error;
DO $gethost$
DECLARE
  s text; own text; acl aclitem[]; a record; role text;
BEGIN
  IF pg_catalog.current_setting('server_version_num')::int < 120000 THEN
    RAISE EXCEPTION 'restoring a backup needs PostgreSQL 12 or newer';
  END IF;
  role := pg_catalog.current_setting('session_replication_role');
  BEGIN
    SET LOCAL session_replication_role = replica;
  EXCEPTION WHEN insufficient_privilege THEN NULL;
  END;
  FOR s IN SELECT extname FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql' LOOP
    EXECUTE pg_catalog.format('DROP EXTENSION IF EXISTS %I CASCADE', s);
  END LOOP;
  FOR s IN SELECT nspname FROM pg_catalog.pg_namespace
           WHERE nspname !~ '^pg_' AND nspname NOT IN ('information_schema', 'public')
  LOOP
    EXECUTE pg_catalog.format('DROP SCHEMA IF EXISTS %I CASCADE', s);
  END LOOP;
  SELECT pg_catalog.pg_get_userbyid(nspowner), nspacl INTO own, acl
    FROM pg_catalog.pg_namespace WHERE nspname = 'public';
  IF FOUND THEN
    DROP SCHEMA public CASCADE;
    EXECUTE pg_catalog.format('CREATE SCHEMA public AUTHORIZATION %I', own);
    IF acl IS NOT NULL THEN
      FOR a IN SELECT * FROM pg_catalog.aclexplode(acl) LOOP
        EXECUTE pg_catalog.format('GRANT %s ON SCHEMA public TO %s%s', a.privilege_type,
          CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE pg_catalog.quote_ident(pg_catalog.pg_get_userbyid(a.grantee)) END,
          CASE WHEN a.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END);
      END LOOP;
    END IF;
  ELSIF pg_catalog.current_setting('server_version_num')::int >= 150000 THEN
    CREATE SCHEMA public AUTHORIZATION pg_database_owner;
    GRANT USAGE ON SCHEMA public TO PUBLIC;
  ELSE
    EXECUTE pg_catalog.format('CREATE SCHEMA public AUTHORIZATION %I',
      (SELECT rolname FROM pg_catalog.pg_roles WHERE oid = 10));
    GRANT ALL ON SCHEMA public TO PUBLIC;
  END IF;
  COMMENT ON SCHEMA public IS 'standard public schema';
  PERFORM pg_catalog.lo_unlink(oid) FROM pg_catalog.pg_largeobject_metadata;
  PERFORM pg_catalog.set_config('session_replication_role', role, true);
END
$gethost$;`

// postgresDone follows the script of pg_restore. The mark postgresEmpty set lasts as long as its
// transaction: where it still stands, nothing was committed, and the restore must not pass for done.
const postgresDone = `DO $gethost$
BEGIN
  IF pg_catalog.current_setting('gethost.restoring', true) = 'yes' THEN
    RAISE EXCEPTION 'the restore did not reach its end: nothing was changed';
  END IF;
END
$gethost$;`

// postgresRestore runs inside the database container with the archive on standard input. Both
// programs must succeed: psql leaves with 0 when its input simply ends, which is what happens
// when pg_restore gives up half-way.
var postgresRestore = `st=$( { { printf '%s\n' ` + q(postgresEmpty) + `; pg_restore --clean --if-exists -1 -f - && printf '%s\n' ` + q(postgresDone) + `; echo $? >&3; } | ` +
	`psql -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" >/dev/null; } 3>&1 ); rc=$?; [ "$st" = 0 ] || exit 1; exit $rc`

// RestoreCommand loads a backup produced by BackupCommand into the running database.
// It returns "" for Redis and Valkey, which are restored offline (see RedisRestoreCommand).
func RestoreCommand(uuid string, c *DatabaseConfig, src string) string {
	var load string
	switch c.Engine {
	case "postgresql":
		load = postgresRestore
	case "mysql":
		load = `exec mysql -uroot -p"$MYSQL_ROOT_PASSWORD"`
	case "mariadb":
		load = `c=mariadb; command -v $c >/dev/null 2>&1 || c=mysql; exec $c -uroot -p"$MARIADB_ROOT_PASSWORD"`
	case "mongodb":
		load = `exec mongorestore --quiet --archive --drop -u "$MONGO_INITDB_ROOT_USERNAME" -p "$MONGO_INITDB_ROOT_PASSWORD" --authenticationDatabase admin`
	default:
		return ""
	}
	return fmt.Sprintf("set -o pipefail; gunzip -c %s | docker exec -i %s sh -c %s", q(src), ContainerName(uuid), q(load))
}

// BackupIntact reads a backup file to its end without loading it anywhere. A restore starts only
// after that: except for PostgreSQL the engines cannot take back what they have loaded so far.
func BackupIntact(src string) string {
	return "gunzip -t " + q(src)
}

// redisRestoreScript runs in a helper container while the database container is stopped: the image
// provides the server binary, the data volume is mounted at /data and the RDB dump arrives on stdin.
//
// Redis ignores dump.rdb when append-only files are enabled, so the dump is loaded by a temporary
// server without AOF, which then rewrites the append-only files from the loaded data.
const redisRestoreScript = `set -e
srv=redis-server; cli=redis-cli
command -v valkey-server >/dev/null 2>&1 && { srv=valkey-server; cli=valkey-cli; }
cat > /data/dump.rdb
$srv --dir /data --appendonly no --port 6399 --bind 127.0.0.1 --protected-mode no > /tmp/restore.log 2>&1 &
pid=$!
i=0
until $cli -p 6399 ping 2>/dev/null | grep -q PONG; do
  kill -0 $pid 2>/dev/null || { cat /tmp/restore.log; echo "the backup could not be loaded" >&2; exit 1; }
  i=$((i+1)); [ $i -gt 7200 ] && { cat /tmp/restore.log; exit 1; }
  sleep 0.5
done
$cli -p 6399 config set appendonly yes >/dev/null
i=0
until p=$($cli -p 6399 info persistence | tr -d '\r') && echo "$p" | grep -q '^aof_enabled:1' && echo "$p" | grep -q '^aof_rewrite_in_progress:0' && echo "$p" | grep -q '^aof_last_bgrewrite_status:ok'; do
  i=$((i+1)); [ $i -gt 7200 ] && { cat /tmp/restore.log; exit 1; }
  sleep 0.5
done
echo "keys restored: $($cli -p 6399 dbsize)"
$cli -p 6399 shutdown >/dev/null 2>&1 || true
wait $pid 2>/dev/null || true
`

// RedisRestoreCommand restores an RDB backup into the data volume. The database container must be
// stopped while it runs and started afterwards.
func RedisRestoreCommand(uuid, image, src string) string {
	return fmt.Sprintf("set -o pipefail; gunzip -c %s | docker run --rm -i --network none --entrypoint sh -v %s %s -c %s",
		q(src), q(DataVolume(uuid)+":/data"), q(image), q(redisRestoreScript))
}

// ---------------- env files ----------------

// EnvFile renders KEY=value lines for docker run --env-file, which takes values literally.
// Values with line breaks cannot be expressed in that format and are returned separately.
func EnvFile(vars map[string]string) (content string, multiline map[string]string) {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	multiline = map[string]string{}
	var b strings.Builder
	for _, k := range keys {
		v := vars[k]
		if strings.ContainsAny(v, "\r\n") {
			multiline[k] = v
			continue
		}
		b.WriteString(k + "=" + v + "\n")
	}
	return b.String(), multiline
}

// ComposeEnvFile renders a dotenv file for docker compose --env-file.
//
// Compose reads a single-quoted value as it stands, which is what is wanted — except that it takes a
// backslash before the closing quote for an escaped quote, and the value for unfinished. A value that
// ends in a backslash is therefore written bare where nothing in it means anything to compose (a
// Windows path, say), and otherwise double-quoted with escapes, like a value with a single quote or a
// line break. (Compose releases from before the middle of 2023 cannot read a quoted value that ends
// in a backslash at all; the bare form is the one they do read.)
func ComposeEnvFile(vars map[string]string) string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := strings.ReplaceAll(vars[k], "\r\n", "\n")
		switch {
		case !strings.ContainsAny(v, "'\r\n") && !strings.HasSuffix(v, `\`):
			b.WriteString(k + "='" + v + "'\n")
		case reBareEnvValue.MatchString(v):
			b.WriteString(k + "=" + v + "\n")
		default:
			v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\n", `\n`, "\r", `\r`).Replace(v)
			b.WriteString(k + `="` + v + "\"\n")
		}
	}
	return b.String()
}

// reBareEnvValue matches values that compose reads unchanged without quotes: no blanks, quotes,
// dollar signs or comment signs.
var reBareEnvValue = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./\\-]+$`)
