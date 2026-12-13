package docker

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/getgroupmy/get.host/internal/executor"
)

var q = executor.Quote

func ContainerName(uuid string) string { return "gh-" + uuid }

// EnsureNetwork creates the shared bridge network if missing.
func EnsureNetwork() string {
	return fmt.Sprintf("docker network inspect %s >/dev/null 2>&1 || docker network create %s >/dev/null", Network, Network)
}

// ProxyOptions configures the Traefik reverse proxy.
type ProxyOptions struct {
	ACMEEmail  string
	DynamicDir string // host path holding file-provider config (instance route etc.)
	HTTPPort   int
	HTTPSPort  int
}

// StartProxy returns a command that (re)creates the Traefik proxy container.
func StartProxy(o ProxyOptions) string {
	if o.HTTPPort == 0 {
		o.HTTPPort = 80
	}
	if o.HTTPSPort == 0 {
		o.HTTPSPort = 443
	}
	email := o.ACMEEmail
	if email == "" {
		email = "admin@example.com"
	}
	args := []string{
		"docker run -d --name " + ProxyContainer,
		"--restart unless-stopped",
		"--network " + Network,
		fmt.Sprintf("-p %d:80 -p %d:443", o.HTTPPort, o.HTTPSPort),
		"--add-host host.docker.internal:host-gateway",
		"-v /var/run/docker.sock:/var/run/docker.sock:ro",
		"-v gethost-proxy-acme:/acme",
		"-v " + q(o.DynamicDir+":/dynamic:ro"),
		"--label " + q(LabelManaged+"=proxy"),
		ProxyImage,
		"--providers.docker=true",
		"--providers.docker.exposedbydefault=false",
		"--providers.docker.network=" + Network,
		"--providers.file.directory=/dynamic",
		"--providers.file.watch=true",
		"--entrypoints.http.address=:80",
		"--entrypoints.https.address=:443",
		"--entrypoints.https.http3=false",
		"--certificatesresolvers.letsencrypt.acme.httpchallenge=true",
		"--certificatesresolvers.letsencrypt.acme.httpchallenge.entrypoint=http",
		"--certificatesresolvers.letsencrypt.acme.email=" + q(email),
		"--certificatesresolvers.letsencrypt.acme.storage=/acme/acme.json",
		"--ping=true",
		"--log.level=INFO",
	}
	return strings.Join([]string{
		EnsureNetwork(),
		"mkdir -p " + q(o.DynamicDir),
		"docker rm -f " + ProxyContainer + " >/dev/null 2>&1 || true",
		strings.Join(args, " "),
	}, " && ")
}

func StopProxy() string { return "docker rm -f " + ProxyContainer }

// InstanceRoute is a Traefik file-provider config routing the GET.host dashboard itself.
func InstanceRoute(domain string, port int) string {
	if domain == "" {
		return "# no instance domain configured\n"
	}
	host := domain
	https := true
	if strings.HasPrefix(domain, "http://") {
		https = false
	}
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host = strings.TrimRight(host, "/")
	svc := fmt.Sprintf(`  services:
    gethost:
      loadBalancer:
        servers:
          - url: "http://host.docker.internal:%d"
`, port)
	if !https {
		return fmt.Sprintf(`http:
  routers:
    gethost:
      rule: "Host(`+"`%s`"+`)"
      entryPoints: [http]
      service: gethost
%s`, host, svc)
	}
	return fmt.Sprintf(`http:
  middlewares:
    gethost-redirect:
      redirectScheme:
        scheme: https
  routers:
    gethost-http:
      rule: "Host(`+"`%s`"+`)"
      entryPoints: [http]
      middlewares: [gethost-redirect]
      service: gethost
    gethost:
      rule: "Host(`+"`%s`"+`)"
      entryPoints: [https]
      service: gethost
      tls:
        certResolver: letsencrypt
%s`, host, host, svc)
}

// RunSpec is a single long-running container.
type RunSpec struct {
	Name     string
	Alias    string
	Image    string
	EnvFile  string
	Env      map[string]string
	Labels   []string
	Ports    []string
	Volumes  []string
	Memory   string
	CPUs     string
	Platform string
	Cmd      string // appended raw (already quoted by caller)
}

func (r RunSpec) Command() string {
	parts := []string{"docker run -d", "--name " + q(r.Name), "--network " + Network, "--restart unless-stopped"}
	if r.Alias != "" {
		parts = append(parts, "--network-alias "+q(r.Alias))
	}
	if r.Platform != "" {
		parts = append(parts, "--platform "+q(r.Platform))
	}
	if r.EnvFile != "" {
		parts = append(parts, "--env-file "+q(r.EnvFile))
	}
	keys := make([]string, 0, len(r.Env))
	for k := range r.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, "-e "+q(k+"="+r.Env[k]))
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
	return strings.Join(parts, " ")
}

// ---------------- databases ----------------

type Engine struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DefaultImage string `json:"default_image"`
	Port         int    `json:"port"`
	DataPath     string `json:"-"`
	Scheme       string `json:"-"`
}

var Engines = []Engine{
	{"postgresql", "PostgreSQL", "postgres:17-alpine", 5432, "/var/lib/postgresql/data", "postgres"},
	{"mysql", "MySQL", "mysql:8.4", 3306, "/var/lib/mysql", "mysql"},
	{"mariadb", "MariaDB", "mariadb:11", 3306, "/var/lib/mysql", "mysql"},
	{"mongodb", "MongoDB", "mongo:8", 27017, "/data/db", "mongodb"},
	{"redis", "Redis", "redis:7-alpine", 6379, "/data", "redis"},
	{"valkey", "Valkey", "valkey/valkey:8-alpine", 6379, "/data", "redis"},
}

func EngineByID(id string) (Engine, bool) {
	for _, e := range Engines {
		if e.ID == id {
			return e, true
		}
	}
	return Engine{}, false
}

// DatabaseRun builds the docker run command for a database resource.
func DatabaseRun(uuid string, c *DatabaseConfig) (string, error) {
	e, ok := EngineByID(c.Engine)
	if !ok {
		return "", fmt.Errorf("unknown engine %q", c.Engine)
	}
	name := ContainerName(uuid)
	spec := RunSpec{
		Name:    name,
		Image:   c.Image,
		Env:     map[string]string{},
		Labels:  []string{LabelManaged + "=true", LabelResource + "=" + uuid},
		Volumes: []string{name + "-data:" + e.DataPath},
		Memory:  c.MemoryLimit,
	}
	if spec.Image == "" {
		spec.Image = e.DefaultImage
	}
	if c.PublicPort > 0 {
		spec.Ports = []string{fmt.Sprintf("%d:%d", c.PublicPort, e.Port)}
	}
	switch e.ID {
	case "postgresql":
		spec.Env["POSTGRES_USER"] = c.User
		spec.Env["POSTGRES_PASSWORD"] = c.Password
		spec.Env["POSTGRES_DB"] = c.DBName
	case "mysql":
		spec.Env["MYSQL_USER"] = c.User
		spec.Env["MYSQL_PASSWORD"] = c.Password
		spec.Env["MYSQL_DATABASE"] = c.DBName
		spec.Env["MYSQL_ROOT_PASSWORD"] = c.RootPassword
	case "mariadb":
		spec.Env["MARIADB_USER"] = c.User
		spec.Env["MARIADB_PASSWORD"] = c.Password
		spec.Env["MARIADB_DATABASE"] = c.DBName
		spec.Env["MARIADB_ROOT_PASSWORD"] = c.RootPassword
	case "mongodb":
		spec.Env["MONGO_INITDB_ROOT_USERNAME"] = c.User
		spec.Env["MONGO_INITDB_ROOT_PASSWORD"] = c.Password
		spec.Env["MONGO_INITDB_DATABASE"] = c.DBName
	case "redis":
		spec.Cmd = "redis-server --appendonly yes --requirepass " + q(c.Password)
	case "valkey":
		spec.Cmd = "valkey-server --appendonly yes --requirepass " + q(c.Password)
	}
	return EnsureNetwork() + " && docker rm -f " + name + " >/dev/null 2>&1; " + spec.Command(), nil
}

// DatabaseURLs returns the internal (container network) and, if published, the public connection URL.
func DatabaseURLs(uuid string, c *DatabaseConfig, publicHost string) (internal, public string) {
	e, _ := EngineByID(c.Engine)
	cred := c.User + ":" + c.Password + "@"
	db := "/" + c.DBName
	switch e.ID {
	case "redis", "valkey":
		cred = "default:" + c.Password + "@"
		db = ""
	case "mongodb":
		db = "/?authSource=admin"
	}
	internal = fmt.Sprintf("%s://%s%s:%d%s", e.Scheme, cred, ContainerName(uuid), e.Port, db)
	if c.PublicPort > 0 {
		public = fmt.Sprintf("%s://%s%s:%d%s", e.Scheme, cred, publicHost, c.PublicPort, db)
	}
	return
}

// BackupCommand dumps a database to dest (a gzip file on the server).
func BackupCommand(uuid string, c *DatabaseConfig, dest string) string {
	n := ContainerName(uuid)
	mk := "mkdir -p " + q(path.Dir(dest)) + " && "
	switch c.Engine {
	case "postgresql":
		return mk + fmt.Sprintf("set -o pipefail; docker exec %s pg_dump -U %s -d %s --clean --if-exists | gzip > %s", n, q(c.User), q(c.DBName), q(dest))
	case "mysql":
		return mk + fmt.Sprintf("set -o pipefail; docker exec -e MYSQL_PWD=%s %s mysqldump -uroot --single-transaction --routines --databases %s | gzip > %s", q(c.RootPassword), n, q(c.DBName), q(dest))
	case "mariadb":
		return mk + fmt.Sprintf("set -o pipefail; docker exec -e MYSQL_PWD=%s %s mariadb-dump -uroot --single-transaction --routines --databases %s | gzip > %s", q(c.RootPassword), n, q(c.DBName), q(dest))
	case "mongodb":
		return mk + fmt.Sprintf("docker exec %s mongodump --archive --gzip -u %s -p %s --authenticationDatabase admin > %s", n, q(c.User), q(c.Password), q(dest))
	case "redis", "valkey":
		cli := "redis-cli"
		if c.Engine == "valkey" {
			cli = "valkey-cli"
		}
		return mk + fmt.Sprintf("set -o pipefail; docker exec %s %s -a %s --no-auth-warning SAVE >/dev/null && docker exec %s cat /data/dump.rdb | gzip > %s", n, cli, q(c.Password), n, q(dest))
	}
	return "false"
}

// RestoreCommand loads a backup produced by BackupCommand. Returns "" when the engine
// does not support in-place restore (Redis/Valkey: copy dump.rdb into the volume manually).
func RestoreCommand(uuid string, c *DatabaseConfig, src string) string {
	n := ContainerName(uuid)
	switch c.Engine {
	case "postgresql":
		return fmt.Sprintf("set -o pipefail; gunzip -c %s | docker exec -i %s psql -v ON_ERROR_STOP=1 -U %s -d %s", q(src), n, q(c.User), q(c.DBName))
	case "mysql":
		return fmt.Sprintf("set -o pipefail; gunzip -c %s | docker exec -i -e MYSQL_PWD=%s %s mysql -uroot", q(src), q(c.RootPassword), n)
	case "mariadb":
		return fmt.Sprintf("set -o pipefail; gunzip -c %s | docker exec -i -e MYSQL_PWD=%s %s mariadb -uroot", q(src), q(c.RootPassword), n)
	case "mongodb":
		return fmt.Sprintf("docker exec -i %s mongorestore --archive --gzip --drop -u %s -p %s --authenticationDatabase admin < %s", n, q(c.User), q(c.Password), q(src))
	}
	return ""
}

// ---------------- status ----------------

// PSCommand lists every container with the labels needed to map it back to a resource.
const PSCommand = `docker ps -a --format '{{.Label "host.get.resource"}}|{{.Label "com.docker.compose.project"}}|{{.State}}|{{.Names}}'`

// ComposeOverride attaches a compose service to the proxy network and adds routing labels.
func ComposeOverride(service string, labels []string, uuid string) string {
	var b strings.Builder
	b.WriteString("# generated by GET.host — do not edit\n")
	if service != "" {
		b.WriteString("services:\n  " + service + ":\n    networks:\n      - default\n      - " + Network + "\n")
		b.WriteString("    labels:\n")
		all := append([]string{LabelManaged + "=true", LabelResource + "=" + uuid}, labels...)
		for _, l := range all {
			b.WriteString("      - " + yamlQuote(l) + "\n")
		}
	}
	b.WriteString("networks:\n  " + Network + ":\n    external: true\n")
	return b.String()
}

func yamlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// EnvFile renders KEY=value lines. Multi-line values are skipped (returned separately).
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

// ComposeEnvFile renders a .env file safe for docker compose interpolation (values double-quoted).
func ComposeEnvFile(vars map[string]string) string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := vars[k]
		if !strings.ContainsAny(v, "'\r\n") {
			b.WriteString(k + "='" + v + "'\n")
			continue
		}
		v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", "").Replace(v)
		b.WriteString(k + `="` + v + "\"\n")
	}
	return b.String()
}
