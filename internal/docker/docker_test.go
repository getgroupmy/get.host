package docker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// routingName returns the name that the routers, the service and the middlewares of a label set share.
func routingName(t *testing.T, labels []string) string {
	t.Helper()
	for _, l := range labels {
		if k, _, _ := strings.Cut(l, "="); strings.HasPrefix(k, "traefik.http.services.") {
			return strings.TrimSuffix(strings.TrimPrefix(k, "traefik.http.services."), ".loadbalancer.server.url")
		}
	}
	t.Fatalf("no service in %v", labels)
	return ""
}

func TestTraefikLabelsHTTPS(t *testing.T) {
	labels := TraefikLabels("abc", []string{"https://app.example.com/api"}, 3000)
	n := routingName(t, labels)
	if !regexp.MustCompile(`^gh-abc-[0-9a-f]{8}$`).MatchString(n) {
		t.Fatalf("routing name %q", n)
	}
	l := strings.Join(labels, "\n")
	for _, want := range []string{
		"traefik.http.routers." + n + "-0.rule=Host(`app.example.com`) && PathPrefix(`/api`)",
		"traefik.http.routers." + n + "-0.tls.certresolver=letsencrypt",
		"traefik.http.routers." + n + "-0-http.middlewares=" + n + "-redirect",
		"traefik.http.routers." + n + "-0.middlewares=" + n + "-retry," + n + "-gzip," + n + "-strip-0",
		// requests go to the resource's live name, never to the address of one container
		"traefik.http.services." + n + ".loadbalancer.server.url=http://gh-abc-live:3000",
		"traefik.http.middlewares." + n + "-strip-0.stripprefix.prefixes=/api",
		"traefik.http.middlewares." + n + "-gzip.compress.excludedcontenttypes=text/event-stream",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("missing label %q in\n%s", want, l)
		}
	}
	if strings.Contains(l, "server.port") || strings.Contains(l, "traefik.docker.network") {
		t.Errorf("labels must not route by container address:\n%s", l)
	}
	// every name belongs to this resource and this set of definitions
	for _, line := range strings.Split(l, "\n") {
		for _, kind := range []string{"middlewares", "routers", "services"} {
			if strings.HasPrefix(line, "traefik.http."+kind+".") && !strings.HasPrefix(line, "traefik.http."+kind+"."+n) {
				t.Errorf("not scoped to the resource: %s", line)
			}
		}
	}
	if TraefikLabels("x", nil, 80) != nil {
		t.Error("no domains should yield no labels")
	}
	for _, want := range []string{
		"traefik.http.middlewares." + n + "-redirect.redirectscheme.scheme=https",
		"traefik.http.middlewares." + n + "-redirect.redirectscheme.permanent=true",
	} {
		if strings.Count(l, want) != 1 {
			t.Errorf("label %q should appear once in\n%s", want, l)
		}
	}
	if strings.Contains(l, "redirectscheme.port") {
		t.Errorf("a domain without a port redirects to the standard one:\n%s", l)
	}
	plain := strings.Join(TraefikLabels("abc", []string{"http://app.localhost:8080"}, 80), "\n")
	if !strings.Contains(plain, "rule=Host(`app.localhost`)") || strings.Contains(plain, "certresolver") || strings.Contains(plain, "redirect") {
		t.Errorf("plain http domain: %s", plain)
	}
	// Traefik sends redirects to port 443 unless told otherwise
	portedLabels := TraefikLabels("abc", []string{"https://a.example.com:8443", "https://b.example.com:8443", "https://c.example.com", "https://d.example.com:443"}, 80)
	p := routingName(t, portedLabels)
	ported := strings.Join(portedLabels, "\n")
	for want, count := range map[string]int{
		"traefik.http.middlewares." + p + "-redirect-8443.redirectscheme.port=8443":    1,
		"traefik.http.middlewares." + p + "-redirect-8443.redirectscheme.scheme=https": 1,
		"traefik.http.middlewares." + p + "-redirect.redirectscheme.scheme=https":      1,
		"traefik.http.routers." + p + "-0-http.middlewares=" + p + "-redirect-8443":    1,
		"traefik.http.routers." + p + "-1-http.middlewares=" + p + "-redirect-8443":    1,
		"traefik.http.routers." + p + "-2-http.middlewares=" + p + "-redirect\n":       1,
		"traefik.http.routers." + p + "-3-http.middlewares=" + p + "-redirect\n":       1,
		"redirectscheme.port=":         1,
		"rule=Host(`a.example.com`)\n": 2,
	} {
		if got := strings.Count(ported+"\n", want); got != count {
			t.Errorf("%q appears %d times, want %d, in\n%s", want, got, count, ported)
		}
	}
}

// While a deployment replaces a container, the old and the new one run side by side and the proxy
// reads the labels of both: a name that the two define differently is dropped.
func TestTraefikLabelsNeverDefineOneNameTwice(t *testing.T) {
	base := TraefikLabels("abc", []string{"https://a.example.com"}, 3000)
	again := TraefikLabels("abc", []string{"https://a.example.com"}, 3000)
	if strings.Join(base, "\n") != strings.Join(again, "\n") {
		t.Error("unchanged settings must give identical labels")
	}
	names := map[string]bool{routingName(t, base): true}
	for _, other := range [][]string{
		TraefikLabels("abc", []string{"https://a.example.com", "https://b.example.com"}, 3000), // a domain added
		TraefikLabels("abc", []string{"http://a.example.com"}, 3000),                           // scheme changed
		TraefikLabels("abc", []string{"https://a.example.com/x"}, 3000),                        // path added
		TraefikLabels("abc", []string{"https://a.example.com"}, 8080),                          // port changed
	} {
		n := routingName(t, other)
		if names[n] {
			t.Errorf("different settings share the name %s", n)
		}
		names[n] = true
	}
	if other := routingName(t, TraefikLabels("abd", []string{"https://a.example.com"}, 3000)); !strings.HasPrefix(other, "gh-abd-") {
		t.Errorf("names start with the resource they belong to: %s", other)
	}
}

func TestRoutedPort(t *testing.T) {
	labels := map[string]string{}
	for _, l := range TraefikLabels("abc", []string{"https://a.example.com"}, 3000) {
		k, v, _ := strings.Cut(l, "=")
		labels[k] = v
	}
	if got := RoutedPort(labels); got != 3000 {
		t.Errorf("port %d", got)
	}
	// containers started before requests were sent to the live name
	if got := RoutedPort(map[string]string{"traefik.enable": "true", "traefik.http.services.gh-abc.loadbalancer.server.port": "8080"}); got != 8080 {
		t.Errorf("port of an older container: %d", got)
	}
	if got := RoutedPort(map[string]string{"host.get.managed": "true"}); got != 0 {
		t.Errorf("no routes: %d", got)
	}
}

func TestNormalizeDomain(t *testing.T) {
	cases := map[string]string{
		"app.example.com":                 "https://app.example.com",
		" App.Example.com/ ":              "https://app.example.com",
		"https://app.example.com/api/":    "https://app.example.com/api",
		"http://app.example.com":          "http://app.example.com",
		"myapp.local":                     "http://myapp.local",
		"blog.127.0.0.1.sslip.io":         "http://blog.127.0.0.1.sslip.io",
		"192.168.1.20":                    "http://192.168.1.20",
		"localhost:8080/x":                "http://localhost:8080/x",
		"macmini":                         "http://macmini",
		"https://blog.127.0.0.1.sslip.io": "https://blog.127.0.0.1.sslip.io",
	}
	for in, want := range cases {
		if got := NormalizeDomain(in); got != want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", in, got, want)
		}
	}
	if DomainKey("https://A.example.com/x/") != DomainKey("http://a.example.com/x") {
		t.Error("the same host and path must collide regardless of scheme")
	}
}

func TestAppValidate(t *testing.T) {
	good := []AppConfig{
		{Source: "git", GitURL: "https://github.com/a/b.git", Domains: []string{"a.example.com", "https://b.example.com/api"}},
		{Source: "git", GitURL: "git@github.com:a/b.git", Branch: "feature/x-1", DockerfilePath: ".docker/Dockerfile", BaseDir: "/apps/web"},
		{Source: "git", GitURL: "ssh://git@gitlab.example.com:2222/a/b.git"},
		{Source: "git", GitURL: "/srv/git/site.git", Volumes: []string{"data:/data", "/srv/files:/files:ro"}, PortMappings: []string{"127.0.0.1:8080:80", "53:53/udp"}},
		{Source: "image", Image: "ghcr.io/user/app:1.2", HealthPath: "healthz"},
	}
	for i, c := range good {
		c.Normalize()
		if err := c.Validate(); err != nil {
			t.Errorf("good case %d rejected: %v", i, err)
		}
	}
	bad := []AppConfig{
		{Source: "git", GitURL: "--upload-pack=evil"},
		{Source: "git", GitURL: "ext::sh -c evil"},
		{Source: "git", GitURL: "https://x/y", Branch: "main; rm -rf /"},
		{Source: "git", GitURL: "https://x/y", Branch: "-x"},
		{Source: "git", GitURL: "https://x/y", BaseDir: "../../etc"},
		{Source: "git", GitURL: "https://x/y", DockerfilePath: "a/../../b"},
		{Source: "git", GitURL: "https://x/y", Domains: []string{"https://a.com`) || Host(`b.com"}},
		{Source: "git", GitURL: "https://x/y", Domains: []string{"https://a.com/$(id)"}},
		{Source: "git", GitURL: "https://x/y", PortMappings: []string{"80:80 -v /:/host"}},
		{Source: "git", GitURL: "https://x/y", PortMappings: []string{"99999:80"}},
		{Source: "git", GitURL: "https://x/y", Volumes: []string{"~/data:/data"}},
		{Source: "git", GitURL: "https://x/y", Volumes: []string{"data:/data --privileged"}},
		{Source: "git", GitURL: "https://x/y", MemoryLimit: "1g; reboot"},
		{Source: "git", GitURL: "https://x/y", HealthPath: "/health'; id; '"},
		{Source: "git", GitURL: "https://x/y", Rollout: "yolo"},
		{Source: "image"},
		{Source: "image", Image: "nginx --privileged"},
	}
	for i, c := range bad {
		c.Normalize()
		if c.Validate() == nil {
			t.Errorf("bad case %d: expected validation error for %+v", i, c)
		}
	}
}

func TestStopFirst(t *testing.T) {
	cases := []struct {
		c    AppConfig
		want bool
	}{
		{AppConfig{}, false},
		{AppConfig{Volumes: []string{"data:/data"}}, true},
		{AppConfig{Volumes: []string{"data:/data"}, Rollout: "rolling"}, false},
		{AppConfig{Rollout: "stop-first"}, true},
		{AppConfig{PortMappings: []string{"80:80"}, Rollout: "rolling"}, true}, // a host port can only be bound once
	}
	for i, c := range cases {
		if got := c.c.StopFirst(); got != c.want {
			t.Errorf("case %d: StopFirst() = %v, want %v", i, got, c.want)
		}
	}
}

func TestDatabaseValidate(t *testing.T) {
	ok := DatabaseConfig{Engine: "postgresql", DBName: "app", User: "app", Password: "s3cret-pass word!"}
	if err := ok.Validate(); err != nil || ok.Image != "postgres:17-alpine" || ok.BackupSchedule != "off" || ok.BackupRetention != 7 {
		t.Fatalf("valid config: %v %+v", err, ok)
	}
	redis := DatabaseConfig{Engine: "redis", Password: "longenough"}
	if err := redis.Validate(); err != nil {
		t.Fatalf("redis needs no user or database name: %v", err)
	}
	bad := []DatabaseConfig{
		{Engine: "oracle", Password: "longenough"},
		{Engine: "postgresql", DBName: "app; drop", User: "app", Password: "longenough"},
		{Engine: "postgresql", DBName: "app", User: "app", Password: "short"},
		{Engine: "postgresql", DBName: "app", User: "app", Password: "two\nlines-long"},
		{Engine: "mysql", DBName: "app", User: "app", Password: "longenough"},                              // no root password
		{Engine: "mysql", DBName: "app", User: "root", Password: "longenough", RootPassword: "longenough"}, // root is reserved
		{Engine: "postgresql", DBName: "app", User: "app", Password: "longenough", Image: "postgres -v /:/h"},
		{Engine: "postgresql", DBName: "app", User: "app", Password: "longenough", BackupSchedule: "sometimes"},
		// the MySQL image cannot set these (see Validate)
		{Engine: "mysql", DBName: "app", User: "app", Password: "it's-long-enough", RootPassword: "longenough"},
		{Engine: "mysql", DBName: "app", User: "app", Password: "longenough", RootPassword: `back\slash-pass`},
	}
	for i, c := range bad {
		if c.Validate() == nil {
			t.Errorf("case %d: expected an error for %+v", i, c)
		}
	}
	// every other engine takes them: its image escapes the password or never puts it into a statement
	for _, e := range Engines {
		c := DatabaseConfig{Engine: e.ID, DBName: "app", User: "app", Password: `it's a "pass\word"`, RootPassword: "longenough"}
		if err := c.Validate(); (err != nil) != (e.ID == "mysql") {
			t.Errorf("%s with quotes and a backslash in the password: %v", e.ID, err)
		}
	}
}

func TestComposeEnvFile(t *testing.T) {
	got := ComposeEnvFile(map[string]string{"A": "plain $x", "B": "it's $5", "C": "two\nlines", "D": `back\slash "q"`})
	want := "A='plain $x'\nB=\"it's \\$5\"\nC=\"two\\nlines\"\nD='back\\slash \"q\"'\n"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// Compose takes a backslash before the closing quote for an escaped quote, and the value for
	// unfinished. A value that ends in one is written without quotes where that changes nothing,
	// and double-quoted with escapes otherwise.
	for value, line := range map[string]string{
		`C:\data\`:         `K=C:\data\`,
		`\`:                `K=\`,
		`trailing\\`:       `K=trailing\\`,
		`a b\`:             `K="a b\\"`,
		`cost $5\`:         `K="cost \$5\\"`,
		`it's\`:            `K="it's\\"`,
		`#x\`:              `K="#x\\"`,
		`in\side`:          `K='in\side'`,
		`C:\data\ `:        `K='C:\data\ '`,
		"":                 `K=''`,
		" lead and trail ": `K=' lead and trail '`,
	} {
		if got := ComposeEnvFile(map[string]string{"K": value}); got != line+"\n" {
			t.Errorf("value %q: got %q, want %q", value, got, line+"\n")
		}
	}
}

func TestEnvFileMultiline(t *testing.T) {
	content, multi := EnvFile(map[string]string{"A": "1", "B": `"quoted" #x $y`, "KEY": "-----BEGIN\nx\n-----END"})
	if content != "A=1\nB=\"quoted\" #x $y\n" || multi["KEY"] == "" || len(multi) != 1 {
		t.Errorf("unexpected split: %q %v", content, multi)
	}
}

// Multi-line values travel through files and the docker CLI's environment: run the generated command
// with a stand-in for docker and check that the values arrive byte for byte.
func TestRunSpecMultilineEnv(t *testing.T) {
	dir := t.TempDir()
	values := map[string]string{
		"PEM":   "-----BEGIN KEY-----\nabc'def\"ghi $HOME `id`\n-----END KEY-----\n",
		"NOTES": "first\n\nthird\n\n\n",
	}
	files := map[string]string{}
	for k, v := range values {
		f := filepath.Join(dir, k+" value.txt") // a path with a space
		if err := os.WriteFile(f, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		files[k] = f
	}
	cmd := RunSpec{Name: "gh-x", Image: "img", EnvFiles: files}.Command()
	if strings.Contains(cmd, "BEGIN KEY") {
		t.Fatalf("the value must not be part of the command line: %s", cmd)
	}
	out := filepath.Join(dir, "out")
	script := `docker() { printf '%s|%s' "$PEM" "$NOTES" > ` + q(out) + `; printf '%s\n' "$*" > ` + q(out+".args") + `; }; ` + cmd
	if b, err := exec.Command("/bin/bash", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	got, _ := os.ReadFile(out)
	if string(got) != values["PEM"]+"|"+values["NOTES"] {
		t.Errorf("values changed on the way: %q", got)
	}
	args, _ := os.ReadFile(out + ".args")
	if !strings.Contains(string(args), "-e NOTES -e PEM") {
		t.Errorf("variables are not passed on: %s", args)
	}
}

func TestDatabaseCommandsKeepSecretsOffTheCommandLine(t *testing.T) {
	for _, e := range Engines {
		c := &DatabaseConfig{Engine: e.ID, DBName: "appdb", User: "appuser", Password: "PASSWORD-ONE", RootPassword: "PASSWORD-TWO"}
		if err := c.Validate(); err != nil {
			t.Fatalf("%s: %v", e.ID, err)
		}
		run, err := DatabaseRun("u1", c, "/base/databases/u1/x.env", true, Networks{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		all := run + BackupCommand("u1", c, "/b/x.gz") + RestoreCommand("u1", c, "/b/x.gz") + RedisRestoreCommand("u1", c.Image, "/b/x.gz")
		if strings.Contains(all, "PASSWORD-") {
			t.Errorf("%s: a password leaked into a command: %s", e.ID, all)
		}
		for _, want := range []string{"--env-file '/base/databases/u1/x.env'", "--health-cmd", "--stop-timeout 60", "'gh-u1-data:" + e.DataPath + "'"} {
			if !strings.Contains(run, want) {
				t.Errorf("%s: %q missing in %s", e.ID, want, run)
			}
		}
		env := DatabaseEnv(c, false)
		joined := ""
		for k, v := range env {
			joined += k + "=" + v + " "
		}
		if !strings.Contains(joined, "PASSWORD-ONE") {
			t.Errorf("%s: the password must reach the container through the env-file: %v", e.ID, env)
		}
	}
	pg := &DatabaseConfig{Engine: "postgresql"}
	if DatabaseEnv(pg, false)["PGDATA"] != PostgresDataDir || DatabaseEnv(pg, true)["PGDATA"] != "" {
		t.Error("PGDATA must point into the volume, except for volumes initialised by the first release")
	}
}

func TestDatabaseURLsEscape(t *testing.T) {
	c := &DatabaseConfig{Engine: "postgresql", DBName: "app", User: "app", Password: "p@ss:w/rd#1", PublicPort: 5433}
	in, pub := DatabaseURLs("u1", c, "db.example.com")
	if in != "postgres://app:p%40ss%3Aw%2Frd%231@gh-u1:5432/app" || pub != "postgres://app:p%40ss%3Aw%2Frd%231@db.example.com:5433/app" {
		t.Errorf("urls: %s | %s", in, pub)
	}
	r, _ := DatabaseURLs("u1", &DatabaseConfig{Engine: "redis", Password: "longenough"}, "")
	if r != "redis://default:longenough@gh-u1:6379" {
		t.Errorf("redis url: %s", r)
	}
	m, _ := DatabaseURLs("u1", &DatabaseConfig{Engine: "mongodb", DBName: "app", User: "root", Password: "longenough"}, "")
	if m != "mongodb://root:longenough@gh-u1:27017/app?authSource=admin" {
		t.Errorf("mongo url: %s", m)
	}
}

const resolvedCompose = `{"name":"gh-u1","services":{
 "web":{"image":"nginx","networks":{"default":null}},
 "worker":{"image":"busybox","networks":{"backend":null,"default":null},"logging":{"driver":"syslog"}},
 "job":{"image":"busybox","network_mode":"none"}}}`

func TestComposeOverride(t *testing.T) {
	m, err := ParseComposeModel(resolvedCompose)
	if err != nil {
		t.Fatal(err)
	}
	labels := TraefikLabels("u1", []string{"https://a.example.com"}, 8080)
	got, err := ComposeOverride(m, OverrideSpec{
		UUID: "u1", Main: "web", LogRotation: true, Labels: labels,
		Env: map[string]string{"SECRET": "pa$$word \"q\"\nline2", "A": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  \"web\":\n    labels:\n      \"host.get.managed\": \"true\"\n      \"host.get.resource\": \"u1\"\n      \"traefik.enable\": \"true\"",
		"\"traefik.http.routers." + routingName(t, labels) + "-0.rule\": \"Host(`a.example.com`)\"",
		"\"traefik.http.services." + routingName(t, labels) + ".loadbalancer.server.url\": \"http://gh-u1-live:8080\"",
		"    environment:\n      \"A\": \"1\"\n      \"SECRET\": \"pa$$$$word \\\"q\\\"\\nline2\"\n",
		"  \"job\":\n    labels:\n      \"host.get.managed\": \"true\"\n      \"host.get.resource\": \"u1\"\n    logging:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	// On a network that a compose file lists, a service answers to its own name ("web", "db"). The
	// networks all projects share are therefore joined by AttachMain, never through the file.
	if strings.Contains(got, "networks") || strings.Contains(got, "external") {
		t.Errorf("the override must not touch networks:\n%s", got)
	}
	worker := got[strings.Index(got, `"worker"`):]
	worker = worker[:strings.Index(worker, `  "`)]
	if strings.Contains(worker, "logging") || strings.Contains(worker, "traefik") || strings.Contains(worker, "networks") {
		t.Errorf("worker must keep its own logging and get no routing:\n%s", worker)
	}
	if _, err := ComposeOverride(m, OverrideSpec{UUID: "u1", Main: "nope"}); err == nil || !strings.Contains(err.Error(), "job, web, worker") {
		t.Errorf("an unknown main service must be reported with the available ones: %v", err)
	}
	// a service on the host network cannot join the networks of GET.host
	hostNet, _ := ComposeOverride(m, OverrideSpec{UUID: "u1", Main: "job", Labels: []string{"traefik.enable=true"}})
	if strings.Contains(hostNet, "traefik") || m.RoutableMain("job") || !m.RoutableMain("web") || m.RoutableMain("nope") {
		t.Errorf("network_mode services get no routes:\n%s", hostNet)
	}
	if _, err := ParseComposeModel(`{"services":{}}`); err == nil {
		t.Error("a compose file without services must be rejected")
	}
}

// What compose resolves a file to, as far as restarts go (taken from docker compose 5.7): a service
// says nothing ("web", "worker", "migrate", "seed"), names a policy, "no" included, or has one in
// its deploy section. "migrate" is waited for to complete, "db" only to have started.
const resolvedRestarts = `{"services":{
	"web":{"image":"example/web:1","depends_on":{"db":{"condition":"service_started","required":true},"migrate":{"condition":"service_completed_successfully","required":true}}},
	"worker":{"image":"example/web:1","deploy":{"resources":{},"placement":{}}},
	"seed":{"image":"example/web:1","depends_on":["db"]},
	"migrate":{"image":"example/web:1"},
	"db":{"image":"postgres:17","restart":"on-failure:3"},
	"cron":{"image":"example/web:1","restart":"no"},
	"cache":{"image":"redis:8","deploy":{"resources":{},"restart_policy":{"condition":"on-failure"},"placement":{}}}}}`

// A service for which the compose file names no restart policy stays down when Docker restarts, as
// it does with the machine. Those are found — but not the ones that are meant to end, and none for
// which the file says anything.
func TestComposeServicesWithoutRestartPolicy(t *testing.T) {
	m, err := ParseComposeModel(resolvedRestarts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.WithoutRestartPolicy(), " "); got != "seed web worker" {
		t.Errorf("without a restart policy: %q, want seed, web and worker", got)
	}
	if deps := m.Services["seed"].DependsOn; deps["db"] != "service_started" || len(deps) != 1 {
		t.Errorf("the short form of depends_on: %v", deps)
	}
	all, _ := ParseComposeModel(`{"services":{"a":{"restart":"always"},"b":{"restart":"unless-stopped","depends_on":null}}}`)
	if got := all.WithoutRestartPolicy(); len(got) != 0 {
		t.Errorf("every service names a policy: %v", got)
	}

	cmd := StartWithDocker("u1", []string{"web", "worker"})
	for _, want := range []string{
		"for s in 'web' 'worker'; do ",
		`ids=$(docker ps -q --filter 'label=com.docker.compose.project=gh-u1' --filter "label=com.docker.compose.service=$s" --filter label=com.docker.compose.oneoff=False); `,
		`[ -n "$ids" ] || continue; docker update --restart unless-stopped $ids >/dev/null || exit 1; echo "$s"; done`,
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("missing %q in\n%s", want, cmd)
		}
	}
	// only what runs is given the policy: a job that has ended must not be started again
	if strings.Contains(cmd, "ps -aq") || strings.Contains(cmd, "ps -a ") {
		t.Errorf("containers that have ended are asked for as well: %s", cmd)
	}
}

func TestComposeFilesCommand(t *testing.T) {
	c := ComposeFiles{Project: "gh-u1", Dir: "/base/apps/u1/repo/sub dir", File: "compose.yml",
		EnvFiles: []string{"/base/apps/u1/repo/sub dir/.env", "/base/apps/u1/compose.env"}, Override: "/base/apps/u1/compose.override.yml"}
	want := `docker compose --project-name 'gh-u1' --project-directory '/base/apps/u1/repo/sub dir' --env-file '/base/apps/u1/repo/sub dir/.env' --env-file '/base/apps/u1/compose.env' -f '/base/apps/u1/repo/sub dir/compose.yml' -f '/base/apps/u1/compose.override.yml' up -d`
	if got := c.Command("up -d"); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// The image of a service has a name before the service has containers: the one the file gives it,
// or the one compose makes up for an image it builds.
func TestComposeImageNames(t *testing.T) {
	m, err := ParseComposeModel(`{"services":{"named":{"image":"example/web:1","build":{"context":"."}},"built":{"build":{"context":"."}},` +
		`"plain":{"image":"redis:8","build":null},"neither":{}}}`)
	if err != nil {
		t.Fatal(err)
	}
	for service, want := range map[string]string{
		"named": "example/web:1", "built": "gh-u1-built gh-u1_built", "plain": "redis:8", "neither": "", "not in the file": "",
	} {
		if got := strings.Join(m.ImageNames(service, "gh-u1"), " "); got != want {
			t.Errorf("%s: %q, want %q", service, got, want)
		}
	}
	if !m.Builds() {
		t.Error("the project builds two images")
	}
	if m, _ := ParseComposeModel(`{"services":{"plain":{"image":"redis:8","build":null},"neither":{}}}`); m == nil || m.Builds() {
		t.Error("a project without a build section builds nothing")
	}
}

func TestLifecycleCommandsUseLabels(t *testing.T) {
	for _, cmd := range append(RemoveCommands("u1", true), ActionCommand("u1", "start"), ActionCommand("u1", "stop"), ActionCommand("u1", "restart"), LogsCommand("u1", 50, true), LogsCommand("u1", 50, false)) {
		if strings.Contains(cmd, "docker compose") {
			t.Errorf("lifecycle commands must not depend on compose files or the working directory: %s", cmd)
		}
	}
	if ActionCommand("u1", "explode") != "" {
		t.Error("unknown actions yield no command")
	}
	if !strings.Contains(ActionCommand("u1", "start"), NotDeployed) {
		t.Error("starting something that was never deployed must be detectable")
	}
	withVolumes := strings.Join(RemoveCommands("u1", true), "\n")
	without := strings.Join(RemoveCommands("u1", false), "\n")
	if !strings.Contains(withVolumes, "docker volume rm") || strings.Contains(without, "docker volume rm") {
		t.Error("volumes are only removed on request")
	}
}

func TestRouteLabels(t *testing.T) {
	if got := RouteLabels("k3y", "u1", nil, 80); got != nil {
		t.Errorf("a resource without domains needs no labels for the proxy: %v", got)
	}
	got := RouteLabels("k3y", "u1", []string{"https://app.example.com"}, 3000)
	routes := TraefikLabels("u1", []string{"https://app.example.com"}, 3000)
	if len(got) != len(routes)+1 || got[0] != "host.get.route=k3y" || strings.Join(got[1:], "\n") != strings.Join(routes, "\n") {
		t.Errorf("labels: %v", got)
	}
	// the routes themselves do not depend on the key: a container started before and one started
	// after a new key define the same names in the same way
	if strings.Join(RouteLabels("other", "u1", []string{"https://app.example.com"}, 3000)[1:], "\n") != strings.Join(routes, "\n") {
		t.Error("routes changed with the key")
	}
}

func TestProxyLabels(t *testing.T) {
	got := ProxyLabels(map[string]string{
		"traefik.enable":                 "true",
		"Traefik.HTTP.Routers.x.Rule":    "Host(`a`)",
		"TRAEFIK.tcp.routers.y.rule":     "HostSNI(`*`)",
		"traefik":                        "x",
		"traefikish.enable":              "true",
		"org.opencontainers.image.title": "traefik",
		"com.example.traefik.enable":     "true",
		"host.get.route":                 "guess",
		"host.get.init":                  "1",
		"maintainer":                     "traefik.enable=true",
		"traefik.http.services.s.loadbalancer.server.url": "http://elsewhere",
	})
	want := "TRAEFIK.tcp.routers.y.rule|Traefik.HTTP.Routers.x.Rule|traefik|traefik.enable|traefik.http.services.s.loadbalancer.server.url"
	if strings.Join(got, "|") != want {
		t.Errorf("got %v", got)
	}
	if ProxyLabels(nil) != nil || ProxyLabels(map[string]string{"a": "b"}) != nil {
		t.Error("labels found where there are none")
	}
}

func TestMainContainerLabels(t *testing.T) {
	cmd := MainContainerLabels("u1", "web")
	calls, out, err := fakeDocker(t, `case "$*" in
		"ps -aq"*) echo c1; echo c2;;
		"inspect -f {{json .Config.Labels}} c1") echo '{"a":"b"}';;
		"inspect -f {{json .Config.Labels}} c2") echo null;;
		*) return 1;;
	esac`, cmd)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.TrimSpace(out) != "{\"a\":\"b\"}\nnull" {
		t.Errorf("output %q", out)
	}
	if len(calls) != 3 || !strings.Contains(calls[0], "label=com.docker.compose.project=gh-u1") || !strings.Contains(calls[0], "label=com.docker.compose.service=web") {
		t.Errorf("calls: %v", calls)
	}
	// The containers are asked, not their images: an image can be gone while its container runs on.
	for _, c := range calls {
		if strings.HasPrefix(c, "image ") || strings.Contains(c, "{{.Image}}") {
			t.Errorf("an image was asked for: %s", c)
		}
	}
	// a container that cannot be looked at is an error, not a container without labels
	if _, out, err := fakeDocker(t, `case "$*" in "ps -aq"*) echo c1; echo c2;; "inspect -f {{json .Config.Labels}} c2") echo null;; *) return 1;; esac`, cmd); err == nil {
		t.Errorf("no error: %s", out)
	}
	// no containers: nothing to say
	if _, out, err := fakeDocker(t, `case "$*" in "ps -aq"*) ;; *) return 1;; esac`, cmd); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("without containers: %v %q", err, out)
	}
}

func TestComposeLabelNames(t *testing.T) {
	m, err := ParseComposeModel(`{"services":{
		"mapping":{"image":"a","labels":{"traefik.enable":"true","Plain":"1","empty":"","nothing":null}},
		"list":{"image":"a","labels":["traefik.enable=true","with=equals=inside","bare"]},
		"null":{"image":"a","labels":null},
		"none":{"image":"a"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	names := func(service string) string {
		var out []string
		for n := range m.Services[service].Labels {
			out = append(out, n)
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	for service, want := range map[string]string{
		"mapping": "Plain empty nothing traefik.enable", "list": "bare traefik.enable with", "null": "", "none": "", "not in the file": "",
	} {
		if got := names(service); got != want {
			t.Errorf("%s: labels %q, want %q", service, got, want)
		}
	}
	if _, err := ParseComposeModel(`{"services":{"web":{"image":"a","labels":"traefik.enable=true"}}}`); err == nil || !strings.Contains(err.Error(), "labels") {
		t.Errorf("labels of a kind nobody writes were read as none: %v", err)
	}
}

func TestComposeBuildLabels(t *testing.T) {
	m, err := ParseComposeModel(`{"services":{
		"mapping":{"build":{"context":".","labels":{"traefik.enable":"true","org.example.team":"web"}},"labels":{"other":"1"}},
		"list":{"build":{"context":".","labels":["traefik.enable=true","bare"]}},
		"plain":{"build":{"context":"."}},
		"odd":{"build":{"context":".","labels":"traefik.enable=true"}},
		"null":{"image":"a","build":null},
		"pulled":{"image":"a","labels":{"traefik.enable":"true"}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	for service, want := range map[string]string{
		"mapping": "org.example.team traefik.enable", "list": "bare traefik.enable", "plain": "", "odd": "", "null": "", "pulled": "", "not in the file": "",
	} {
		var got []string
		for n := range m.Services[service].BuildLabels() {
			got = append(got, n)
		}
		sort.Strings(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: build labels %q, want %q", service, strings.Join(got, " "), want)
		}
	}
}

// git is there on every Mac, and without Apple's command line tools it only opens a window that
// offers to install them: there, the tools are looked for before git is run.
func TestHasGit(t *testing.T) {
	type world struct {
		os       string // what uname says
		tools    bool   // xcode-select finds the command line tools
		macGit   string // what the Mac's own git does: "works", "broken" or "" (none)
		otherGit bool   // another git comes first on the PATH
	}
	for name, c := range map[string]struct {
		world
		has, macGitRun bool
	}{
		"a Mac without the tools: git is not run":          {world{os: "Darwin", macGit: "works"}, false, false},
		"a Mac with the tools":                             {world{os: "Darwin", tools: true, macGit: "works"}, true, true},
		"a Mac whose tools broke with an update of macOS":  {world{os: "Darwin", tools: true, macGit: "broken"}, false, true},
		"a Mac with a git of its own (Homebrew), no tools": {world{os: "Darwin", macGit: "works", otherGit: true}, true, false},
		"Linux":             {world{os: "Linux", macGit: "works"}, true, true},
		"Linux without git": {world{os: "Linux"}, false, false},
	} {
		dir := t.TempDir()
		first, mac := filepath.Join(dir, "first"), filepath.Join(dir, "usr bin") // a space: the name is quoted
		for _, d := range []string{first, mac} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		script := func(file, body string) {
			if err := os.WriteFile(file, []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		ran := filepath.Join(dir, "mac-git-ran")
		script(filepath.Join(first, "uname"), "echo "+c.os)
		if c.os == "Darwin" {
			script(filepath.Join(first, "xcode-select"), map[bool]string{true: "echo /Library/Developer/CommandLineTools", false: "echo 'xcode-select: error: unable to get active developer directory' >&2; exit 2"}[c.tools])
		}
		switch c.macGit {
		case "works":
			script(filepath.Join(mac, "git"), ": > "+q(ran)+"; echo git version 2.50.1")
		case "broken":
			script(filepath.Join(mac, "git"), ": > "+q(ran)+"; echo 'xcrun: error: invalid active developer path' >&2; exit 1")
		}
		if c.otherGit {
			script(filepath.Join(first, "git"), "echo git version 2.51.0")
		}
		cmd := exec.Command("/bin/bash", "-c", hasGit(filepath.Join(mac, "git")))
		cmd.Env = []string{"PATH=" + first + ":" + mac}
		out, err := cmd.CombinedOutput()
		if (err == nil) != c.has {
			t.Errorf("%s: git usable = %v, want %v (%v: %s)", name, err == nil, c.has, err, out)
		}
		if len(out) != 0 {
			t.Errorf("%s: the check prints %q", name, out)
		}
		if _, err := os.Stat(ran); (err == nil) != c.macGitRun {
			t.Errorf("%s: the Mac's own git was run = %v, want %v", name, err == nil, c.macGitRun)
		}
	}
	if HasGit != hasGit("/usr/bin/git") {
		t.Error("the Mac's own git is /usr/bin/git")
	}
}

func TestUsableDir(t *testing.T) {
	for _, dir := range []string{"/var/lib/gethost", "/Users/me/.gethost", "/Volumes/My Disk/gethost", "/Volumes/Tom's SSD/get host", "/Users/José/データ/gethost (2)", "/srv/a&b/<c>/#1/~x/[y]/{z}/;*?!@+=,"} {
		if err := UsableDir(dir); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
	for _, dir := range []string{"/srv/a:b", `/srv/a"b`, `/srv/a\b`, "/srv/100%", "/srv/$HOME", "/srv/a\nb", "/srv/a\tb", "/srv/a\x00b", "/srv/a\x7fb"} {
		if err := UsableDir(dir); err == nil {
			t.Errorf("%q was taken", dir)
		}
	}
	if err := UsableDir("/srv/50%/x"); err == nil || !strings.Contains(err.Error(), `"/srv/50%/x"`) || !strings.Contains(err.Error(), `contains "%"`) {
		t.Errorf("the message does not name the directory and the character: %v", err)
	}
}

// Logs may hold bytes that are no text in the language of the server: the sed of macOS stops at the
// first of them unless it is told to read bytes.
func TestComposeLogsAreReadAsBytes(t *testing.T) {
	cmd := LogsCommand("u1", 50, true)
	if !strings.Contains(cmd, "| LC_ALL=C sed ") || !strings.Contains(cmd, "| LC_ALL=C sort -s -k1,1 ") {
		t.Errorf("sed and sort are not told to read bytes: %s", cmd)
	}
	_, out, err := fakeDocker(t, `case "$1" in
		ps) echo c1; echo c2;;
		inspect) [ "$4" = c1 ] && echo web || echo db;;
		logs) if [ "$5" = c1 ]; then printf '2026-03-01T10:00:02Z caf\351 au lait\n2026-03-01T10:00:00Z first\n'; else printf '2026-03-01T10:00:01Z \377\376 second\n'; fi;;
	esac`, cmd)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := "2026-03-01T10:00:00Z web | first\n2026-03-01T10:00:01Z db | \xff\xfe second\n2026-03-01T10:00:02Z web | caf\xe9 au lait\n"
	if out != want {
		t.Errorf("merged log:\n got %q\nwant %q", out, want)
	}
}

func TestStartProxy(t *testing.T) {
	cmd := StartProxy(ProxyOptions{DynamicDir: "/base/proxy/dynamic"})
	if strings.Contains(cmd, "acme.email") {
		t.Error("no ACME email flag without an address")
	}
	for _, want := range []string{
		"-p 80:80 -p 443:443", "--ping.entrypoint=ping", "--health-cmd", "--global.sendanonymoususage=false",
		// names without a dot are asked of Docker only, never of the network's DNS servers
		"--network gethost --dns-search . --dns-opt ndots:1 ",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("%q missing in %s", want, cmd)
		}
	}
	if strings.Contains(cmd, "http3") {
		t.Error("no HTTP/3 flags")
	}
	// Labels count only on containers that carry the installation's route key. Without a key no
	// container may match — an empty value would match every container that has no such label.
	if !strings.Contains(cmd, " --providers.docker.constraints='Label(`host.get.route`,`unset`)' ") {
		t.Errorf("no constraint without a route key: %s", cmd)
	}
	keyed := StartProxy(ProxyOptions{DynamicDir: "/d", RouteKey: "0123abcd"})
	if !strings.Contains(keyed, " --providers.docker.constraints='Label(`host.get.route`,`0123abcd`)' ") || !strings.Contains(keyed, "--providers.docker.exposedbydefault=false") {
		t.Errorf("route key not applied: %s", keyed)
	}
	withMail := StartProxy(ProxyOptions{DynamicDir: "/d", ACMEEmail: "me@example.org", HTTPPort: 8080, HTTPSPort: 8443})
	if !strings.Contains(withMail, "acme.email='me@example.org'") || !strings.Contains(withMail, "-p 8080:80 -p 8443:443") {
		t.Errorf("options not applied: %s", withMail)
	}
	// the proxy is on both networks before it handles its first request
	dyn := filepath.Join(t.TempDir(), "data dir", "proxy", "dynamic")
	calls, out, err := fakeDocker(t, `case "$*" in "network inspect"*|"inspect gethost-proxy") return 1;; esac`, StartProxy(ProxyOptions{DynamicDir: dyn}))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// a file is left in its folder, by which GET.host sees whether Docker hands the folder over
	if _, err := os.Stat(filepath.Join(dyn, ".seen-by-docker")); err != nil {
		t.Errorf("no file to look for in the proxy's folder: %v", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "-v "+dyn+":/dynamic:ro ") {
		t.Errorf("the folder is not mounted: %v", calls)
	}
	seen, out, err := fakeDocker(t, `echo yes`, ProxySeesFolder())
	if err != nil || out != "yes\n" || len(seen) != 1 || seen[0] != "exec gethost-proxy sh -c [ -e /dynamic/.seen-by-docker ] && echo yes || echo no" {
		t.Errorf("looking for the file in the proxy: %v %q %v", err, out, seen)
	}
	var verbs []string
	for _, c := range calls {
		f := strings.Fields(c)
		verbs = append(verbs, strings.Join(f[:min(2, len(f))], " "))
	}
	want := "rm -f|network inspect|network create|network inspect|network create|inspect gethost-proxy|create --name|network connect|network ls|start gethost-proxy"
	if got := strings.Join(verbs, "|"); got != want {
		t.Errorf("steps:\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "network connect gethost-ingress gethost-proxy") {
		t.Errorf("calls: %v", calls)
	}
}

// fakeDocker runs a generated command in bash with docker replaced by a shell function. The function
// records its arguments and then runs answer, which sees them as "$*".
func fakeDocker(t *testing.T, answer, cmd string) (calls []string, output string, err error) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "calls")
	script := `docker() { printf '%s\n' "$*" >> ` + q(log) + `; ` + answer + `; }; ` + cmd
	out, err := exec.Command("/bin/bash", "-c", script).CombinedOutput()
	b, _ := os.ReadFile(log)
	if s := strings.TrimSpace(string(b)); s != "" {
		calls = strings.Split(s, "\n")
	}
	return calls, string(out), err
}

func called(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

func TestEnsureNetworks(t *testing.T) {
	cmd := EnsureNetworks(Networks{})
	// everything in place, no proxy on this server
	calls, out, err := fakeDocker(t, `case "$*" in "inspect gethost-proxy") return 1;; esac`, cmd)
	if err != nil || len(calls) != 3 || !called(calls, "network inspect gethost") || !called(calls, "network inspect gethost-ingress") {
		t.Errorf("nothing to do: %v %q %v", calls, out, err)
	}
	// a fresh server
	calls, out, err = fakeDocker(t, `case "$*" in "network inspect"*|"inspect gethost-proxy") return 1;; esac`, cmd)
	if err != nil || !called(calls, "network create gethost") || !called(calls, "network create gethost-ingress") {
		t.Errorf("fresh server: %v %q %v", calls, out, err)
	}
	// a proxy started by an earlier version is not on the ingress network yet
	calls, out, err = fakeDocker(t, `case "$*" in "inspect -f"*) echo;; esac`, cmd)
	if err != nil || !called(calls, "network connect gethost-ingress gethost-proxy") {
		t.Errorf("proxy to connect: %v %q %v", calls, out, err)
	}
	calls, out, err = fakeDocker(t, `case "$*" in "inspect -f"*) echo yes;; esac`, cmd)
	if err != nil || strings.Contains(strings.Join(calls, "\n"), "network connect") {
		t.Errorf("proxy already connected: %v %q %v", calls, out, err)
	}
	// another deployment created the network a moment earlier
	flag := filepath.Join(t.TempDir(), "exists")
	race := `case "$*" in "network inspect gethost") [ -e ` + q(flag) + ` ];; "network create gethost") touch ` + q(flag) + `; echo "network with name gethost already exists" >&2; return 1;; "inspect gethost-proxy") return 1;; esac`
	if calls, out, err = fakeDocker(t, race, cmd); err != nil || strings.Contains(out, "already exists") {
		t.Errorf("lost race: %v %q %v", calls, out, err)
	}
	// Docker cannot create the network: its own explanation reaches the caller
	broken := `case "$*" in "network inspect"*) return 1;; "network create"*) echo "Error response from daemon: all predefined address pools have been fully subnetted" >&2; return 1;; esac`
	if _, out, err = fakeDocker(t, broken, cmd); err == nil || !strings.Contains(out, "address pools") {
		t.Errorf("create failure must be reported: %q %v", out, err)
	}
}

func TestGoLive(t *testing.T) {
	cmd := GoLive(Networks{}, "u1", "gh-u1-abc")
	calls, out, err := fakeDocker(t, `:`, cmd)
	if err != nil || !called(calls, "network connect --alias gh-u1-live gethost-ingress gh-u1-abc") {
		t.Errorf("%v %q %v", calls, out, err)
	}
	calls, _, err = fakeDocker(t, `case "$*" in "inspect -f"*) echo yes;; esac`, cmd)
	if err != nil || len(calls) != 1 {
		t.Errorf("a container that is live already is left alone: %v %v", calls, err)
	}
	if _, _, err = fakeDocker(t, `case "$*" in "network connect"*) return 1;; esac`, cmd); err == nil {
		t.Error("a failed connect must fail the command")
	}
}

func TestAttachMain(t *testing.T) {
	cmd := AttachMain(Networks{}, "u1", "web")
	// two containers of the main service; the first is on the shared network already
	answer := `case "$*" in "ps -aq"*) echo c1; echo c2;; "inspect -f"*'"gethost"'*' c1') echo yes;; esac`
	calls, out, err := fakeDocker(t, answer, cmd)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !called(calls, "ps -aq --filter label=com.docker.compose.project=gh-u1 --filter label=com.docker.compose.service=web --filter label=com.docker.compose.oneoff=False") {
		t.Errorf("containers are found by their compose labels: %v", calls)
	}
	for _, want := range []string{
		"network connect --alias gh-u1-live gethost-ingress c1",
		"network connect --alias gh-u1 gethost c2",
		"network connect --alias gh-u1-live gethost-ingress c2",
	} {
		if !called(calls, want) {
			t.Errorf("missing %q in %v", want, calls)
		}
	}
	if called(calls, "network connect --alias gh-u1 gethost c1") {
		t.Errorf("a network the container is on must not be joined again: %v", calls)
	}
	if _, _, err := fakeDocker(t, `case "$*" in "ps -aq"*) echo c1;; "network connect"*) return 1;; esac`, cmd); err == nil {
		t.Error("a failed connect must fail the command")
	}
	if calls, _, err := fakeDocker(t, `:`, cmd); err != nil || len(calls) != 1 {
		t.Errorf("no containers, nothing to do: %v %v", calls, err)
	}
}

func TestRunSpecLive(t *testing.T) {
	plain := RunSpec{Name: "gh-x-1", Alias: "gh-x", Image: "img"}.Command()
	if !strings.HasPrefix(plain, "docker run -d --name 'gh-x-1' --network gethost ") || strings.Contains(plain, IngressNetwork) {
		t.Errorf("a container that has to prove itself first starts off the ingress network: %s", plain)
	}
	dir := t.TempDir()
	value := filepath.Join(dir, "value")
	if err := os.WriteFile(value, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := RunSpec{Name: "gh-x-1", Alias: "gh-x", Image: "img", Live: "gh-x-live", EnvFiles: map[string]string{"PEM": value}}.Command()
	seen := filepath.Join(dir, "seen")
	calls, out, err := fakeDocker(t, `printf '%s=%s|' "$1" "$PEM" >> `+q(seen)+`; [ "$1" != create ] || echo 0123456789abcdef`, live)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(calls) != 3 || !strings.HasPrefix(calls[0], "create --name gh-x-1 --network gethost ") ||
		calls[1] != "network connect --alias gh-x-live gethost-ingress gh-x-1" || calls[2] != "start gh-x-1" {
		t.Errorf("created, connected, then started: %v", calls)
	}
	// the multi-line value reaches the docker call that creates the container, and only that one
	if got, _ := os.ReadFile(seen); string(got) != "create=line1\nline2\n|network=|start=|" {
		t.Errorf("environment of the calls: %q", got)
	}
	if strings.Contains(out, "0123456789abcdef") {
		t.Errorf("the id printed by docker create is noise in the log: %q", out)
	}
	// a container that cannot be connected must not be started
	calls, _, err = fakeDocker(t, `case "$*" in "network connect"*) return 1;; esac`, live)
	if err == nil || len(calls) != 2 {
		t.Errorf("stops at the failed step: %v %v", calls, err)
	}
}

func TestInstanceRoute(t *testing.T) {
	if r := InstanceRoute("", 8000, "s3cret"); !strings.HasPrefix(r, "#") {
		t.Errorf("no domain, no route: %s", r)
	}
	r := InstanceRoute("paas.example.com", 8000, "s3cret")
	for _, want := range []string{"Host(`paas.example.com`)", "certResolver: letsencrypt", "host.docker.internal:8000",
		"X-Gethost-Proxy: \"s3cret\"", "middlewares: [gethost-proxy]", "middlewares: [gethost-redirect]"} {
		if !strings.Contains(r, want) {
			t.Errorf("https route misses %q:\n%s", want, r)
		}
	}
	// the redirect router must not announce itself as the proxy: only the router that serves requests does
	if strings.Count(r, "middlewares: [gethost-proxy]") != 1 {
		t.Errorf("https route: %s", r)
	}
	if strings.Contains(r, "port:") {
		t.Errorf("a domain without a port redirects to the standard one:\n%s", r)
	}
	if r := InstanceRoute("https://paas.example.com:8443", 8000, "s3cret"); !strings.Contains(r, "        scheme: https\n        permanent: true\n        port: \"8443\"\n") || !strings.Contains(r, "Host(`paas.example.com`)") {
		t.Errorf("a domain that names its port keeps it in the redirect:\n%s", r)
	}
	r = InstanceRoute("http://gethost.local", 8000, "s3cret")
	if strings.Contains(r, "tls") || !strings.Contains(r, "Host(`gethost.local`)") || !strings.Contains(r, "middlewares: [gethost-proxy]") {
		t.Errorf("http route: %s", r)
	}
	r = InstanceRoute("http://gethost.local", 8000, "")
	if strings.Contains(r, "gethost-proxy") || !strings.Contains(r, "service: gethost") {
		t.Errorf("route without secret: %s", r)
	}
}

// Traefik prefers the longer rule: left alone, an application at paas.example.com/blog would take
// that path from the dashboard at paas.example.com. Every router of the dashboard comes first for
// its host name, whatever the rules of the applications are.
func TestDashboardRoutesComeFirst(t *testing.T) {
	const first = "      rule: \"Host(`paas.example.com`)\"\n      priority: 2000000000\n"
	for domain, routers := range map[string]int{"https://paas.example.com": 2, "http://paas.example.com": 1, "https://paas.example.com:8443": 2} {
		r := InstanceRoute(domain, 8000, "s3cret")
		if strings.Count(r, first) != routers || strings.Count(r, "priority:") != routers || strings.Count(r, "      rule: ") != routers {
			t.Errorf("%s: %d routers are expected, each first for its host name:\n%s", domain, routers, r)
		}
	}
	// the longest rule an application can get stays far behind: Traefik goes by the length of the rule
	domains := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		domains = append(domains, fmt.Sprintf("https://%s.example.com/%s", strings.Repeat("a", 60)+strconv.Itoa(i), strings.Repeat("p", 200)))
	}
	for _, l := range RouteLabels("key", "x", domains, 80) {
		if name, rule, _ := strings.Cut(l, "="); strings.HasSuffix(name, ".rule") && len(rule) >= dashboardPriority/1000 {
			t.Fatalf("a rule of %d characters comes close to the dashboard's priority", len(rule))
		}
		if strings.Contains(l, ".priority=") {
			t.Fatalf("an application's route sets a priority: %s", l)
		}
	}
}

func TestDomainHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://PaaS.Example.com": "paas.example.com", "paas.example.com": "paas.example.com", "http://paas.example.com:8080/blog": "paas.example.com",
		"paas.example.com/a/b": "paas.example.com", "https://xn--bcher-kva.example/": "xn--bcher-kva.example", "": "", "http://": "",
	} {
		if got := DomainHost(in); got != want {
			t.Errorf("DomainHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// A build made on the server is in no registry; any other image name can be pulled.
func TestBuiltHere(t *testing.T) {
	for image, want := range map[string]bool{
		"gh-abc123:0a1b2c3d": true, "gh-abc123:latest": true,
		"gh-abc123": false, "gh-abc1234:0a1b2c3d": false, "gh-abc12:0a1b2c3d": false, "registry.example.com/gh-abc123:1": false,
		"nginx@sha256:" + strings.Repeat("a", 64): false, "nginx:alpine": false, "": false,
	} {
		if got := BuiltHere("abc123", image); got != want {
			t.Errorf("BuiltHere(abc123, %q) = %v, want %v", image, got, want)
		}
	}
}

// Compose fetches the image of a service that it has just built when the service names an image and
// asks for a pull whatever is on the server.
func TestPullsOverBuild(t *testing.T) {
	parse := func(svc string) ComposeService {
		t.Helper()
		m, err := ParseComposeModel(`{"services":{"web":` + svc + `}}`)
		if err != nil {
			t.Fatal(err)
		}
		return m.Services["web"]
	}
	for svc, want := range map[string]bool{
		`{"image":"x/y","build":{"context":"."},"pull_policy":"always"}`:         true,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"refresh"}`:        true,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"daily"}`:          true,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"every_2h"}`:       true,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"something-new"}`:  true, // what is not known to leave the build alone
		`{"image":"x/y","build":{"context":"."}}`:                                false,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"missing"}`:        false,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"if_not_present"}`: false,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"never"}`:          false,
		`{"image":"x/y","build":{"context":"."},"pull_policy":"build"}`:          false,
		`{"build":{"context":"."},"pull_policy":"always"}`:                       false, // no name to pull
		`{"image":"x/y","pull_policy":"always"}`:                                 false, // nothing is built
		`{"image":"x/y","build":null,"pull_policy":"always"}`:                    false,
	} {
		if got := parse(svc).PullsOverBuild(); got != want {
			t.Errorf("%s: PullsOverBuild = %v, want %v", svc, got, want)
		}
	}
}

func TestMaskAndRestoreGitURL(t *testing.T) {
	cases := map[string]string{
		"https://github.com/a/b.git":                 "https://github.com/a/b.git",
		"git@github.com:a/b.git":                     "git@github.com:a/b.git",
		"ssh://git@host:2222/a/b.git":                "ssh://git@host:2222/a/b.git",
		"https://user:tok3n@github.com/a/b.git":      "https://user:********@github.com/a/b.git",
		"https://ghp_abcdef@github.com/a/b.git":      "https://********@github.com/a/b.git",
		"http://oauth2:p%40ss@gitlab.local/a/b.git":  "http://oauth2:********@gitlab.local/a/b.git",
		"https://github.com/a/b.git?x=user:pw@host":  "https://github.com/a/b.git?x=user:pw@host",
		"https://user:pw@github.com/a/b@v2/repo.git": "https://user:********@github.com/a/b@v2/repo.git",
	}
	for in, want := range cases {
		if got := MaskGitURL(in); got != want {
			t.Errorf("MaskGitURL(%q) = %q, want %q", in, got, want)
		}
	}

	stored := "https://user:tok3n@github.com/a/b.git"
	restore := map[string]string{
		"https://user:********@github.com/a/b.git":     stored,                                      // untouched
		"https://user:********@GitHub.com/a/other.git": "https://user:tok3n@GitHub.com/a/other.git", // another repository on the same host
		"https://other:********@github.com/a/b.git":    "https://other:tok3n@github.com/a/b.git",
		"https://user:newtoken@github.com/a/b.git":     "https://user:newtoken@github.com/a/b.git", // replaced
		"https://github.com/a/b.git":                   "https://github.com/a/b.git",               // removed
		"git@github.com:a/b.git":                       "git@github.com:a/b.git",
	}
	for in, want := range restore {
		got, err := RestoreGitURL(in, stored)
		if err != nil || got != want {
			t.Errorf("RestoreGitURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"https://user:********@evil.example.com/a/b.git", // the token must not go to another host
		"http://user:********@github.com/a/b.git",        // nor over plain http
		"https://********@github.com/a/b.git",            // shape changed
	} {
		if got, err := RestoreGitURL(in, stored); err == nil {
			t.Errorf("RestoreGitURL(%q) = %q, want an error", in, got)
		}
	}
	if got, err := RestoreGitURL("https://********@github.com/a/b.git", "https://ghp_abc@github.com/x/y.git"); err != nil || got != "https://ghp_abc@github.com/a/b.git" {
		t.Errorf("token-only form: %q %v", got, err)
	}
	if _, err := RestoreGitURL("https://********@github.com/a/b.git", "https://github.com/a/b.git"); err == nil {
		t.Error("nothing stored to restore from")
	}
}

func TestImageRepositoryAndPinnedImage(t *testing.T) {
	for ref, want := range map[string]string{
		"nginx":                              "nginx",
		"nginx:1.27":                         "nginx",
		"docker.io/library/nginx:1.27":       "nginx",
		"index.docker.io/library/nginx":      "nginx",
		"library/nginx":                      "nginx",
		"docker.io/grafana/grafana:11":       "grafana/grafana",
		"ghcr.io/acme/app:1.2":               "ghcr.io/acme/app",
		"ghcr.io/acme/app@sha256:0123":       "ghcr.io/acme/app",
		"ghcr.io/acme/app:1.2@sha256:0123":   "ghcr.io/acme/app",
		"localhost:5000/tool":                "localhost:5000/tool",
		"localhost:5000/tool:dev":            "localhost:5000/tool",
		"registry.example.com/library/nginx": "registry.example.com/library/nginx",
	} {
		if got := ImageRepository(ref); got != want {
			t.Errorf("ImageRepository(%q) = %q, want %q", ref, got, want)
		}
	}
	digests := []string{
		"mirror.gcr.io/library/nginx@sha256:aaaa",
		"nginx@sha256:bbbb",
		"ghcr.io/acme/app@sha256:cccc",
	}
	for ref, want := range map[string]string{
		"nginx:alpine":                 "nginx@sha256:bbbb",
		"docker.io/library/nginx:1.27": "nginx@sha256:bbbb",
		"ghcr.io/acme/app:latest":      "ghcr.io/acme/app@sha256:cccc",
		"ghcr.io/acme/other:latest":    "", // an image that was only built or loaded here has no digest of its own
		"redis:7":                      "",
	} {
		if got := PinnedImage(ref, digests); got != want {
			t.Errorf("PinnedImage(%q) = %q, want %q", ref, got, want)
		}
	}
	if got := PinnedImage("nginx", []string{"nginx:latest", "<none>@<none>"}); got != "" {
		t.Errorf("something that is not a digest reference was returned: %q", got)
	}
}

func TestDatabaseURLsWithIPv6Host(t *testing.T) {
	c := &DatabaseConfig{Engine: "postgresql", DBName: "app", User: "app", Password: "longenough", PublicPort: 5433}
	for host, want := range map[string]string{
		"2001:db8::7":   "@[2001:db8::7]:5433/",
		"[2001:db8::7]": "@[2001:db8::7]:5433/",
		"192.168.1.20":  "@192.168.1.20:5433/",
		"mini.local":    "@mini.local:5433/",
	} {
		if _, pub := DatabaseURLs("u1", c, host); !strings.Contains(pub, want) {
			t.Errorf("host %s: %q lacks %q", host, pub, want)
		}
	}
}

// Dumps hold everything a database does: they and the directory around them are for the owner only.
func TestBackupFilesArePrivate(t *testing.T) {
	if got := PrivateDir("/srv/get host"); got != "mkdir -p '/srv/get host' && chmod 700 '/srv/get host'" {
		t.Errorf("PrivateDir: %s", got)
	}
	for _, e := range Engines {
		cmd := BackupCommand("u1", &DatabaseConfig{Engine: e.ID}, "/base/backups/u1/x.gz")
		umask, dir, dump := strings.Index(cmd, "umask 077"), strings.Index(cmd, "chmod 700 '/base/backups/u1'"), strings.Index(cmd, "docker exec")
		if umask < 0 || dir < 0 || dump < 0 || umask > dump || dir > dump {
			t.Errorf("%s: the dump is written before its file and directory are private: %s", e.ID, cmd)
		}
	}
}

// A source and a build pack that do not fit together are refused when they are saved, not when
// the first deployment fails on them.
func TestAppSourceAndBuildPackFit(t *testing.T) {
	base := func(source, pack string) *AppConfig {
		c := &AppConfig{Source: source, BuildPack: pack, GitURL: "https://git.example.com/a/b.git", Image: "nginx:alpine", Port: 80}
		c.Normalize()
		return c
	}
	for _, c := range []struct {
		source, pack string
		ok           bool
	}{
		{"git", "auto", true},
		{"git", "dockerfile", true},
		{"git", "compose", true},
		{"", "", true}, // nothing said: a git repository, built automatically
		{"image", "", true},
		{"image", "dockerfile", true}, // the pack of an image application is always "image"
		{"git", "image", false},
		{"docker", "", false},
		{"Image", "", false},
		{"registry", "image", false},
	} {
		err := base(c.source, c.pack).Validate()
		if (err == nil) != c.ok {
			t.Errorf("source %q with build pack %q: %v, want ok=%v", c.source, c.pack, err, c.ok)
		}
	}
	if c := base("image", "dockerfile"); c.BuildPack != "image" {
		t.Errorf("build pack of an image application: %q", c.BuildPack)
	}
}

// A PostgreSQL restore is one transaction: it empties the database, loads the archive, and counts
// as done only when pg_restore read the archive to its end and psql ran all of what it wrote.
func TestPostgresRestore(t *testing.T) {
	cmd := RestoreCommand("abc", &DatabaseConfig{Engine: "postgresql"}, "/b/it's.dump.gz")
	if want := `set -o pipefail; gunzip -c '/b/it'\''s.dump.gz' | docker exec -i gh-abc sh -c `; !strings.HasPrefix(cmd, want) {
		t.Fatalf("got %s", cmd)
	}
	// psql -1 commits at the end of its input, wherever that is: a stream that stops early would
	// leave half a backup in an emptied database
	if regexp.MustCompile(`psql [^|;]* -1( |$)`).MatchString(cmd) {
		t.Errorf("psql wraps its input in a transaction of its own: %s", cmd)
	}
	for _, want := range []string{
		"BEGIN;\nSET LOCAL gethost.restoring = 'yes';",
		"DROP EXTENSION IF EXISTS %I CASCADE", // before the schemas: an extension keeps its schema from being dropped
		"DROP SCHEMA IF EXISTS %I CASCADE",
		"DROP SCHEMA public CASCADE;",
		"CREATE SCHEMA public AUTHORIZATION pg_database_owner;", // pg_dump never creates it
		"lo_unlink(oid) FROM pg_catalog.pg_largeobject_metadata",
		"SET LOCAL session_replication_role = replica;",
	} {
		if !strings.Contains(postgresEmpty, want) {
			t.Errorf("%q missing in:\n%s", want, postgresEmpty)
		}
	}
	if ext, schemas := strings.Index(postgresEmpty, "DROP EXTENSION"), strings.Index(postgresEmpty, "DROP SCHEMA"); ext > schemas {
		t.Error("extensions must go before the schemas they own")
	}

	// Run it with stand-ins for the programs: what does the database receive, and when does the
	// restore pass for done?
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	received := filepath.Join(dir, "received.sql")
	flag := func(name string) string { return q(filepath.Join(dir, name)) }
	standIn := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	standIn("docker", `[ "$1 $2 $3 $4 $5" = "exec -i gh-abc sh -c" ] || exit 64; shift 3; exec "$@"`)
	standIn("gunzip", `printf 'the archive'; [ ! -e `+flag("damaged")+` ] || exit 1`)
	standIn("pg_restore", `[ "$*" = "--clean --if-exists -1 -f -" ] || exit 64
[ "$(cat)" = "the archive" ] || exit 65
printf 'BEGIN;\nCREATE TABLE restored();\n'
[ ! -e `+flag("cut")+` ] || exit 1
printf 'COMMIT;\n'`)
	standIn("psql", `[ "$*" = "-q -v ON_ERROR_STOP=1 -U app -d shop" ] || exit 64
cat > `+q(received)+`
[ ! -e `+flag("refused")+` ] || exit 3`)
	run := func(flags ...string) (string, error) {
		t.Helper()
		for _, name := range []string{"damaged", "cut", "refused"} {
			os.Remove(filepath.Join(dir, name))
		}
		for _, name := range flags {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		os.Remove(received)
		c := exec.Command("/bin/bash", "-c", cmd)
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "POSTGRES_USER=app", "POSTGRES_DB=shop")
		out, err := c.CombinedOutput()
		got, _ := os.ReadFile(received)
		if err != nil {
			err = fmt.Errorf("%v: %s", err, out)
		}
		return string(got), err
	}

	got, err := run()
	if err != nil {
		t.Fatal(err)
	}
	if want := postgresEmpty + "\nBEGIN;\nCREATE TABLE restored();\nCOMMIT;\n" + postgresDone + "\n"; got != want {
		t.Errorf("the database received:\n%s\nwant:\n%s", got, want)
	}
	// pg_restore gives up half-way (the archive ends early): no COMMIT reaches the database, the
	// final check is not sent, and the restore fails although psql saw nothing wrong
	got, err = run("cut")
	if err == nil {
		t.Error("a restore that pg_restore gave up on passed for done")
	}
	if strings.Contains(got, "COMMIT") || strings.Contains(got, postgresDone) {
		t.Errorf("the database received:\n%s", got)
	}
	if _, err = run("refused"); err == nil {
		t.Error("a restore that psql stopped passed for done")
	}
	// the file cannot be read to its end, whatever was made of what came out of it
	if _, err = run("damaged"); err == nil {
		t.Error("a restore from a file that gunzip could not read passed for done")
	}

	// the other engines replace what they load themselves
	for _, engine := range []string{"mysql", "mariadb", "mongodb"} {
		if cmd := RestoreCommand("abc", &DatabaseConfig{Engine: engine}, "/b/x.gz"); !strings.HasPrefix(cmd, "set -o pipefail; gunzip -c '/b/x.gz' | docker exec -i gh-abc sh -c ") {
			t.Errorf("%s: %s", engine, cmd)
		}
	}
	for _, engine := range []string{"redis", "valkey"} {
		if cmd := RestoreCommand("abc", &DatabaseConfig{Engine: engine}, "/b/x.gz"); cmd != "" {
			t.Errorf("%s is restored offline: %s", engine, cmd)
		}
	}
	if got := BackupIntact("/b/it's.gz"); got != `gunzip -t '/b/it'\''s.gz'` {
		t.Errorf("got %s", got)
	}
}

// PostgreSQL is backed up as a pg_dump archive: the only form pg_restore can load as one
// transaction and check for completeness.
func TestPostgresBackupIsAnArchive(t *testing.T) {
	cmd := BackupCommand("u1", &DatabaseConfig{Engine: "postgresql"}, "/b/x.dump.gz")
	if !strings.Contains(cmd, `pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc -Z0'`) {
		t.Errorf("got %s", cmd)
	}
	for engine, want := range map[string]string{"postgresql": ".dump.gz", "mysql": ".sql.gz", "mariadb": ".sql.gz", "mongodb": ".archive.gz", "redis": ".rdb.gz", "valkey": ".rdb.gz"} {
		if got := BackupExtension(engine); got != want {
			t.Errorf("%s: %s, want %s", engine, got, want)
		}
	}
}

// PutBack undoes the replacement of a database's container, whatever state it stopped in.
func TestPutBack(t *testing.T) {
	// a new container has the name: it goes, the previous one takes the name back and is started
	calls, out, err := fakeDocker(t, `:`, PutBack("u1", true))
	want := []string{"stop -t 60 gh-u1", "rm -f -v gh-u1", "rename gh-u1-old gh-u1", "start gh-u1"}
	if err != nil || strings.Join(calls, "; ") != strings.Join(want, "; ") {
		t.Errorf("calls %v, output %q, error %v", calls, out, err)
	}
	// nothing has the name (the new container was never created): that is no obstacle
	calls, _, err = fakeDocker(t, `case "$*" in "stop "*|"rm "*) echo "No such container" >&2; return 1;; esac`, PutBack("u1", true))
	if err != nil || !called(calls, "rename gh-u1-old gh-u1") || !called(calls, "start gh-u1") {
		t.Errorf("without a new container: %v %v", calls, err)
	}
	// a container that had been stopped is not started
	calls, _, err = fakeDocker(t, `:`, PutBack("u1", false))
	if err != nil || called(calls, "start gh-u1") || !called(calls, "rename gh-u1-old gh-u1") {
		t.Errorf("without a start: %v %v", calls, err)
	}
	// the name cannot be given back: the command fails, and nothing is started under it
	calls, _, err = fakeDocker(t, `case "$*" in "rename "*) return 1;; esac`, PutBack("u1", true))
	if err == nil || called(calls, "start gh-u1") {
		t.Errorf("a failed rename: %v %v", calls, err)
	}
	if got := ContainerExists("gh-u1"); got != "docker ps -aq --filter 'name=^/gh-u1$'" {
		t.Errorf("ContainerExists: %s", got)
	}
	if got := ContainerRunning("gh-u1"); got != "docker ps -q --filter 'name=^/gh-u1$'" {
		t.Errorf("ContainerRunning: %s", got)
	}
	if AsideName("u1") != "gh-u1-old" {
		t.Errorf("AsideName: %s", AsideName("u1"))
	}
}

// A member's containers are on networks of their own; the proxy joins each member's ingress network,
// when the member deploys and whenever the proxy is started anew.
func TestMemberNetworks(t *testing.T) {
	n := MemberNetworks(7)
	if n.Shared != "gethost-m7" || n.Ingress != "gethost-ingress-m7" {
		t.Fatalf("member networks: %+v", n)
	}
	calls, out, err := fakeDocker(t, `case "$*" in "network inspect"*) return 1;; "inspect -f"*) echo;; esac`, EnsureNetworks(n))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, want := range []string{"network create gethost", "network create gethost-ingress",
		"network create -o com.docker.network.bridge.name=ghm7 gethost-m7", "network create -o com.docker.network.bridge.name=ghmi7 gethost-ingress-m7",
		"network connect gethost-ingress-m7 gethost-proxy"} {
		if !called(calls, want) {
			t.Errorf("ensuring a member's networks does not %q: %v", want, calls)
		}
	}
	if calls, _, _ := fakeDocker(t, `:`, GoLive(n, "u1", "gh-u1-abc")); !called(calls, "network connect --alias gh-u1-live gethost-ingress-m7 gh-u1-abc") {
		t.Errorf("a member's container goes live on the member's ingress network: %v", calls)
	}
	attach, _, _ := fakeDocker(t, `case "$*" in "ps -aq"*) echo c1;; esac`, AttachMain(n, "u1", "web"))
	if !called(attach, "network connect --alias gh-u1 gethost-m7 c1") || !called(attach, "network connect --alias gh-u1-live gethost-ingress-m7 c1") {
		t.Errorf("a member's compose service joins the member's networks: %v", attach)
	}
	run := RunSpec{Name: "gh-u1-abc", Image: "nginx", Nets: n, PidsLimit: 512, Live: "gh-u1-live"}.Command()
	for _, want := range []string{"--network gethost-m7 ", "--pids-limit 512", "network connect --alias 'gh-u1-live' gethost-ingress-m7 'gh-u1-abc'"} {
		if !strings.Contains(run, want) {
			t.Errorf("run command lacks %q: %s", want, run)
		}
	}
	if strings.Contains(run, "host-gateway") || strings.Contains(run, "--network gethost ") {
		t.Errorf("a member's container reaches the host or the shared network: %s", run)
	}
	db, err := DatabaseRun("u2", &DatabaseConfig{Engine: "postgresql", Password: "p"}, "/x.env", false, n, 512)
	if err != nil || !strings.Contains(db, "--network gethost-m7 ") || !strings.Contains(db, "--pids-limit 512") {
		t.Errorf("a member's database: %v %s", err, db)
	}

	// a proxy started anew joins every member's ingress network there is
	dyn := t.TempDir()
	created := filepath.Join(t.TempDir(), "created")
	proxy, out, err := fakeDocker(t, `case "$*" in "inspect gethost-proxy") [ -e `+q(created)+` ];; "create --name"*) touch `+q(created)+`;; "network ls"*) echo bridge; echo gethost; echo gethost-ingress; echo gethost-ingress-m7; echo gethost-ingress-m12; echo gethost-m7;; "inspect -f"*) echo;; esac`,
		StartProxy(ProxyOptions{DynamicDir: dyn}))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, want := range []string{"network connect gethost-ingress-m7 gethost-proxy", "network connect gethost-ingress-m12 gethost-proxy"} {
		if !called(proxy, want) {
			t.Errorf("the proxy does not %q: %v", want, proxy)
		}
	}
	if called(proxy, "network connect gethost-m7 gethost-proxy") {
		t.Errorf("the proxy joined a member's shared network: %v", proxy)
	}
}
