package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

var reRouteKey = regexp.MustCompile(`^[0-9a-f]{32}$`)

// routeKey returns the key the fixture's installation gives to containers the proxy may route to.
func (f *fixture) routeKey() string {
	f.t.Helper()
	key := f.st.Setting("route_key", "")
	if !reRouteKey.MatchString(key) {
		f.t.Fatalf("route key %q", key)
	}
	return key
}

// started returns the command that started the application's new container.
func (f *fakeExec) started() string {
	if c := f.command("docker run -d --name 'gh-"); c != "" {
		return c
	}
	return f.command("docker create --name 'gh-")
}

// The proxy reads the labels of a container only if it carries the route key: a container with a
// domain gets it, and the key itself stays out of the log.
func TestRoutedContainerCarriesTheRouteKey(t *testing.T) {
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &appDocker{})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	key := f.routeKey()
	run := f.ex.started()
	if !strings.Contains(run, " --label '"+docker.LabelRoute+"="+key+"' ") || !strings.Contains(run, "--label 'traefik.enable=true'") {
		t.Errorf("no route key on a container with routes: %s", run)
	}
	if strings.Contains(f.logs(d), key) {
		t.Errorf("the route key is in the log:\n%s", f.logs(d))
	}
	if !strings.Contains(f.logs(d), docker.LabelRoute+"=********") {
		t.Errorf("the log does not show the command with the key masked:\n%s", f.logs(d))
	}

	// the same key on every deployment, also after a restart of GET.host
	f.e.key = ""
	d, err = f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	if f.routeKey() != key {
		t.Errorf("the route key changed from %s to %s", key, f.routeKey())
	}
}

// Without a domain a container gets neither routes nor the key — whatever its image says, the proxy
// does not read it.
func TestContainerWithoutDomainGetsNoRouteKey(t *testing.T) {
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80}, &appDocker{image: `{"traefik.enable":"true","traefik.http.routers.x.rule":"Host(` + "`dash.example.com`" + `)"}`})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	run := f.ex.started()
	if run == "" || strings.Contains(run, docker.LabelRoute) || strings.Contains(run, "traefik") {
		t.Errorf("run command: %s", run)
	}
}

// An image that brings labels for the proxy gets no domain: as part of a routed container its rules
// would be obeyed. Nothing that runs is touched.
func TestImageWithProxyLabelsGetsNoDomain(t *testing.T) {
	for _, image := range []string{
		`{"traefik.enable":"true","traefik.http.routers.x.rule":"Host(` + "`dash.example.com`" + `)"}`,
		`{"Traefik.HTTP.Routers.x.Rule":"PathPrefix(` + "`/api`" + `)"}`,
		`{"TRAEFIK.tcp.routers.y.rule":"HostSNI(` + "`*`" + `)","maintainer":"somebody"}`,
		`{"traefik":"x"}`,
	} {
		f := newFixture(t)
		r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &appDocker{old: "aaa111", running: "aaa111", live: "aaa111", image: image})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "failed")
		if !strings.Contains(f.logs(d), "brings its own rules for the proxy") {
			t.Errorf("%s: the log does not say why:\n%s", image, f.logs(d))
		}
		for _, touched := range []string{"docker run", "docker create --name", "docker stop", "docker rm", "docker network connect --alias"} {
			if f.ex.ran(touched) {
				t.Errorf("%s: %q ran although the image was refused", image, touched)
			}
		}
	}

	// labels that only look similar are none of the proxy's business
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}},
		&appDocker{image: `{"traefikish.enable":"true","org.opencontainers.image.title":"traefik.enable","host.get.route":"guess","host.get.init":"1"}`})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	run := f.ex.started()
	if !strings.Contains(run, " --label '"+docker.LabelRoute+"="+f.routeKey()+"' ") || !strings.Contains(run, " --init ") {
		t.Errorf("run command: %s", run)
	}
}

// An image whose labels cannot be read gets no domain either.
func TestUnreadableImageLabelsGetNoDomain(t *testing.T) {
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &appDocker{image: "not json"})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if !strings.Contains(f.logs(d), "could not read the labels of image") || f.ex.started() != "" {
		t.Errorf("log:\n%s", f.logs(d))
	}
}

func TestProxyIsStartedWithTheRouteKey(t *testing.T) {
	f := newFixture(t)
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		if cmd == docker.ProxyState() {
			return "running\n", nil
		}
		return "", nil
	}
	sv, err := f.st.ServerByID(f.db.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.StartProxy(context.Background(), sv, "", 8000); err != nil {
		t.Fatal(err)
	}
	create := f.ex.command("docker create --name " + docker.ProxyContainer)
	want := "--providers.docker.constraints='Label(`" + docker.LabelRoute + "`,`" + f.routeKey() + "`)'"
	if !strings.Contains(create, want) {
		t.Errorf("the proxy is not limited to containers with the route key:\n%s", create)
	}
}

// ---------------- compose ----------------

// composeWorld answers for a server that runs a compose project: model is what compose resolves the
// file to, image the labels of the image behind the main service's container (JSON).
type composeWorld struct {
	model string
	image string
	named map[string]string // labels of the images that are on the server, by name (nil: any image is, without labels)

	before   string // restart counts of the project's containers before the deployment: "container|count" lines
	unlisted bool   // … which Docker cannot tell
	states   string // the containers after it: "container|service|/name|status|health|restarts|exit code" lines
	health   string // their health check configurations (JSON), one per line
	noCreate bool   // compose fails to create the containers
}

// web1 is what composeContainer prints for the container of the service "web" in these tests, web2
// for the one compose puts in its place when it creates the container again.
const (
	web1 = "2026-03-01T08:00:00.5Z/gh-x-web-1"
	web2 = "2026-03-02T09:30:00.25Z/gh-x-web-1"
)

func (f *fixture) composeService(cfg docker.ServiceConfig, w *composeWorld) *store.Resource {
	f.t.Helper()
	raw, _ := json.Marshal(cfg)
	p, err := f.st.Projects()
	if err != nil || len(p) == 0 {
		f.t.Fatal("no project", err)
	}
	r, err := f.st.CreateResource(&store.Resource{EnvironmentID: p[0].Environments[0].ID, ServerID: f.db.ServerID, Kind: store.KindService, Name: "stack", Config: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	every := pollEvery
	pollEvery = time.Millisecond
	f.t.Cleanup(func() { pollEvery = every })
	inner := healthyDocker(r.UUID)
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if w.named == nil {
			w.named = map[string]string{} // a service is deployed from images that have to be there
		}
		if out, known, err := w.answer(cmd); known {
			return out, err
		}
		return inner(ctx, cmd)
	}
	return r
}

// answer covers what a deployment asks about a compose project: what the file resolves to, the
// labels of images, and about the project's containers the three questions the engine has — and no other.
func (w *composeWorld) answer(cmd string) (out string, known bool, err error) {
	switch {
	case strings.HasPrefix(cmd, "cat ") && strings.Contains(cmd, "compose.resolved.json"):
		return w.model, true, nil
	case strings.HasPrefix(cmd, "for c in $(docker ps -aq") && strings.Contains(cmd, "docker image inspect"):
		if w.image == "" {
			return "null\n", true, nil
		}
		return w.image + "\n", true, nil
	case strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}' ") && w.named != nil:
		for name, labels := range w.named {
			if strings.HasSuffix(cmd, " '"+name+"'") {
				return labels + "\n", true, nil
			}
		}
		return "", true, errors.New("exit status 1: No such image")
	case strings.HasPrefix(cmd, "docker compose ") && strings.HasSuffix(cmd, " create --remove-orphans") && w.noCreate:
		return "", true, errors.New("exit status 1: pull access denied")
	}
	rest, ok := strings.CutPrefix(cmd, "ids=$(docker ps -aq --filter label="+docker.ComposeProjectLabel+"=")
	if !ok {
		return "", false, nil
	}
	_, format, asks := strings.Cut(rest, `); [ -z "$ids" ] || docker inspect -f `)
	if !asks {
		return "", false, nil // not a question: something is done to the containers
	}
	if w.unlisted && format == composeRestartCounts+" $ids" {
		return "", true, errors.New("exit status 1: Cannot connect to the Docker daemon")
	}
	switch format {
	case composeRestartCounts + " $ids":
		return w.before, true, nil
	case "'{{json .Config.Healthcheck}}' $ids":
		return w.health, true, nil
	case composeStates + " $ids":
		if w.states != "" {
			return w.states, true, nil
		}
		return web1 + "|web|/gh-x-web-1|running|healthy|0|0\n", true, nil
	}
	return "", true, errors.New("the Docker of this test has no answer to: " + cmd)
}

const twoServices = `{"services":{"web":{"image":"example/web:1"},"db":{"image":"postgres:17"}}}`

func TestComposeMainServiceCarriesTheRouteKey(t *testing.T) {
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: twoServices, image: "null"})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	override, ok := f.ex.file("compose.override.yml")
	if !ok {
		t.Fatal("no override file")
	}
	web, db, _ := strings.Cut(override, `  "web":`)
	if strings.Contains(web, "db") { // services are written in alphabetical order: db first
		db, web, _ = strings.Cut(override, `  "web":`)
	}
	key := f.routeKey()
	if !strings.Contains(web, `"`+docker.LabelRoute+`": "`+key+`"`) || !strings.Contains(web, `"traefik.enable": "true"`) {
		t.Errorf("the main service has no route key:\n%s", override)
	}
	if strings.Contains(db, docker.LabelRoute) || strings.Contains(db, "traefik") {
		t.Errorf("another service was marked for the proxy:\n%s", override)
	}
	// looked at between creating and starting; started without pulling anything else
	look, up := f.ex.step("docker image inspect -f '{{json .Config.Labels}}' \"$i\""), f.ex.step(" up -d ")
	if create := f.ex.step(" create --remove-orphans"); create < 0 || look < create || up < look {
		t.Errorf("order: create %d, look %d, up %d", create, look, up)
	}
	if !strings.HasSuffix(f.ex.command(" up -d "), " up -d --remove-orphans --pull never") {
		t.Errorf("up: %s", f.ex.command(" up -d "))
	}
	if strings.Contains(f.logs(d), key) {
		t.Errorf("the route key is in the log:\n%s", f.logs(d))
	}
}

func TestComposeServiceWithoutDomainGetsNoRouteKey(t *testing.T) {
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080},
		&composeWorld{model: twoServices, image: `{"traefik.enable":"true"}`, named: map[string]string{"example/web:1": `{"traefik.enable":"true"}`}})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	if override, _ := f.ex.file("compose.override.yml"); override == "" || strings.Contains(override, docker.LabelRoute) || strings.Contains(override, "traefik") {
		t.Errorf("override:\n%s", override)
	}
}

// An image that is already on the server is refused before compose replaces anything.
func TestComposeImageWithProxyLabelsIsRefusedBeforeAnythingChanges(t *testing.T) {
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: twoServices, image: "null", named: map[string]string{"example/web:1": `{"traefik.http.routers.x.rule":"Host(` + "`dash.example.com`" + `)"}`}})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if !strings.Contains(f.logs(d), "image example/web:1 brings its own rules for the proxy (labels traefik.http.routers.x.rule)") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if f.ex.ran(" create --remove-orphans") || f.ex.ran(" up -d ") {
		t.Error("compose changed containers although the image was refused")
	}
}

// One that compose built or pulled while creating the containers is refused before they start.
func TestComposeImageWithProxyLabelsNeverStarts(t *testing.T) {
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: `{"services":{"web":{"build":{"context":"."}}}}`, image: `{"Traefik.Enable":"true"}`})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if !strings.Contains(f.logs(d), "image of service web brings its own rules for the proxy (labels Traefik.Enable)") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if !f.ex.ran(" create --remove-orphans") || f.ex.ran(" up -d ") || f.ex.ran("docker network connect --alias") {
		t.Error("the containers were started or connected although the image was refused")
	}
	// … and do not stay: the next "Start" would start them, and so would Docker when it starts
	if look, drop := f.ex.step("docker image inspect -f '{{json .Config.Labels}}' \"$i\""), f.ex.exact(dropCreated(r)); drop < look || look < 0 {
		t.Errorf("the containers that were created are still there (looked at %d, removed %d)\n%s", look, drop, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "Removing the containers that were created for this deployment")
}

// dropCreated is the command that removes the containers of a compose project that never ran.
func dropCreated(r *store.Resource) string {
	return `ids=$(docker ps -aq --filter label=` + docker.ComposeProjectLabel + `=gh-` + r.UUID + ` --filter status=created); [ -z "$ids" ] || docker rm -f $ids >/dev/null`
}

// Nobody has looked at the image of a container that compose created before it gave up, either.
func TestComposeThatCannotCreateItsContainersLeavesNoneBehind(t *testing.T) {
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: `{"services":{"web":{"build":{"context":"."}},"db":{"image":"example/missing:1"}}}`, noCreate: true})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if f.ex.exact(dropCreated(r)) < 0 || f.ex.ran(" up -d ") {
		t.Errorf("containers that were created stay, or were started\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// without a domain the proxy reads nothing of the project: it is left as any failed deployment
	f = newFixture(t)
	r = f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080},
		&composeWorld{model: `{"services":{"web":{"build":{"context":"."}}}}`, noCreate: true})
	f.start()
	if d, err = f.e.Enqueue(r, "manual", "", ""); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if f.ex.ran("--filter status=created") {
		t.Errorf("containers of a project without a domain were removed\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}
