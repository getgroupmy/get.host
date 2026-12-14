package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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

// What Docker 29 prints when a published port is taken, by a program on the machine and by another
// container, and when the image of the proxy cannot be fetched on its first start.
const (
	startRefusedProgram   = "Error response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint gethost-proxy (e5c642e258db083556b3f14c05ac2cb753fd6c8620b8a842757800c2bce6b87e): failed to bind host port 0.0.0.0:80/tcp: address already in use\nfailed to start containers: gethost-proxy\n"
	startRefusedContainer = "Error response from daemon: failed to set up container networking: driver failed programming external connectivity on endpoint gethost-proxy (3a64ba2b6cf38f824f3ba8f3a0b8c3942f0d0afe7d745ed442b00f3fce6c9828): Bind for 0.0.0.0:443 failed: port is already allocated\nfailed to start containers: gethost-proxy\n"
	createRefusedRegistry = "Unable to find image 'traefik:v3.8' locally\nError response from daemon: failed to resolve reference \"docker.io/library/traefik:v3.8\": failed to do request: Head \"https://registry-1.docker.io/v2/library/traefik/manifests/v3.8\": dial tcp: lookup registry-1.docker.io on 192.168.5.1:53: read udp 192.168.5.1:36351->192.168.5.1:53: i/o timeout\n"
)

func TestProxyThatCannotStartSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name    string
		out     string
		want    []string
		hint    bool
		without string
	}{
		{"a program on the machine has the port", startRefusedProgram, []string{"failed to bind host port 0.0.0.0:80/tcp: address already in use"}, true, "failed to start containers"},
		{"another container has the port", startRefusedContainer, []string{"Bind for 0.0.0.0:443 failed: port is already allocated"}, true, "failed to start containers"},
		{"the registry cannot be reached", createRefusedRegistry, []string{"lookup registry-1.docker.io", "i/o timeout"}, false, "Unable to find image"},
		{"Docker says nothing about a daemon", "first line\nlast line\n", []string{"could not start the proxy: last line"}, false, "first line"},
		{"Docker says nothing at all", "", []string{"could not start the proxy: exit status 1"}, false, "\n"},
	} {
		f := newFixture(t)
		f.ex.handle = func(_ context.Context, cmd string) (string, error) {
			if strings.Contains(cmd, "docker start "+docker.ProxyContainer) {
				return c.out, errors.New("exit status 1")
			}
			return "", nil
		}
		sv, err := f.st.ServerByID(f.db.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		err = f.e.StartProxy(context.Background(), sv, "", 8000)
		if err == nil {
			t.Fatalf("%s: the proxy is reported as started", c.name)
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: the reason is not given (%q is missing):\n%v", c.name, w, err)
			}
		}
		if strings.Contains(err.Error(), c.without) {
			t.Errorf("%s: %q says nothing and is in the way:\n%v", c.name, c.without, err)
		}
		if hinted := strings.Contains(err.Error(), "uses port 80 or 443") && strings.Contains(err.Error(), "Proxy HTTP port"); hinted != c.hint {
			t.Errorf("%s: hint about the ports given: %v, wanted: %v\n%v", c.name, hinted, c.hint, err)
		}
		if cur, _ := f.st.ServerByID(sv.ID); cur.ProxyStatus != "stopped" {
			t.Errorf("%s: the proxy is recorded as %q", c.name, cur.ProxyStatus)
		}
	}
}

// ---------------- compose ----------------

// composeWorld answers for a server that runs a compose project: model is what compose resolves the
// file to, image the labels of the image that the main service's container was created from (JSON).
type composeWorld struct {
	model string
	image string
	named map[string]string                  // labels of the images that are on the server, by name (nil: any image is, without labels)
	files func(suffix string) (string, bool) // what GET.host wrote on the server

	before   string // restart counts of the project's containers before the deployment: "container|count" lines
	unlisted bool   // … which Docker cannot tell
	states   string // the containers after it: "container|service|/name|status|health|restarts|exit code" lines
	// … or what each look at them shows, the first being look 1 (it may take its time to answer)
	statesAt func(look int) string
	looks    atomic.Int32
	shown    atomic.Value // what the last look showed (a string)
	// what docker ps lists of the project: "service|one-off|state|name" lines ("": the containers of
	// the last look at the states, none of them one-off)
	listed   string
	health   string // their health check configurations (JSON), one per line
	noCreate bool   // compose fails to create the containers

	// what Docker says when the containers of the main service are asked for their labels, given the
	// labels of the one container these tests have (nil: that container's labels, one line)
	labelsAnswer func(labels string) (string, error)

	// the running containers of the application on the proxy's network before the deployment (those of
	// the service that had the address), by id (each is named like its id), and the port to which their
	// routes send the requests
	inPlace     string
	inPlacePort int
}

// web1 is what composeContainer prints for the container of the service "web" in these tests, web2
// for the one compose puts in its place when it creates the container again.
const (
	web1 = "2026-03-01T08:00:00.5Z/gh-x-web-1"
	web2 = "2026-03-02T09:30:00.25Z/gh-x-web-1"
)

// Nothing can be saved under the host name of the dashboard. A domain from before that rule is told
// about in the log of every deployment: the proxy sends everything under that name to the dashboard.
func TestDomainUnderTheDashboardsNameIsToldAbout(t *testing.T) {
	const warning = "is under the host name of the GET.host dashboard"
	for dashboard, warned := range map[string]bool{"https://PaaS.example.com": true, "paas.example.com": true, "": false, "https://other.example.com": false} {
		f := newFixture(t)
		if err := f.st.SetSetting("instance_domain", dashboard); err != nil {
			t.Fatal(err)
		}
		r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://blog.example.com", "http://paas.example.com:8080/blog"}}, &appDocker{})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "success")
		logs := f.logs(d)
		if got := strings.Contains(logs, "WARNING: http://paas.example.com:8080/blog "+warning+" (paas.example.com)"); got != warned {
			t.Errorf("dashboard at %q: warned %v, want %v\n%s", dashboard, got, warned, logs)
		}
		if strings.Contains(logs, "https://blog.example.com "+warning) {
			t.Errorf("dashboard at %q: a domain of another name is warned about\n%s", dashboard, logs)
		}
	}
}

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
		w.files = f.ex.file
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
	case strings.HasPrefix(cmd, "for c in $(docker ps -aq") && strings.Contains(cmd, `docker inspect -f '{{json .Config.Labels}}' "$c"`):
		if w.labelsAnswer != nil {
			out, err := w.labelsAnswer(w.containerLabels(cmd))
			return out, true, err
		}
		return w.containerLabels(cmd) + "\n", true, nil
	case strings.Contains(cmd, "{{.Image}}"):
		// the image a container was created from may be gone: a rebuild that changed nothing gives
		// the image a new id and drops the old one
		return "", true, errors.New("exit status 1: Error response from daemon: No such image: sha256:54afa4362e4f")
	case strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}' ") && w.named != nil:
		for name, labels := range w.named {
			if strings.HasSuffix(cmd, " '"+name+"'") {
				return labels + "\n", true, nil
			}
		}
		return "", true, errors.New("exit status 1: No such image")
	case strings.HasPrefix(cmd, "docker compose ") && strings.HasSuffix(cmd, " create --remove-orphans") && w.noCreate:
		return "", true, errors.New("exit status 1: pull access denied")
	case strings.HasPrefix(cmd, "docker ps -a --filter label="+docker.ComposeProjectLabel+"=") && strings.HasSuffix(cmd, "|{{.State}}|{{.Names}}'"):
		return w.listing(), true, nil
	case strings.HasPrefix(cmd, "docker ps -q --filter label="+docker.LabelResource+"=") && strings.HasSuffix(cmd, " --filter network="+docker.IngressNetwork) &&
		len(strings.Fields(cmd)) == 7: // whatever of the application is on that network: no other filter
		return w.inPlace, true, nil
	case strings.HasPrefix(cmd, "docker inspect -f '{{json .Config.Labels}}' '") && w.inPlace != "":
		id := strings.Trim(strings.TrimPrefix(cmd, "docker inspect -f '{{json .Config.Labels}}' "), "'")
		if !slices.Contains(strings.Fields(w.inPlace), id) {
			return "", true, errors.New("exit status 1: error: no such object: " + id)
		}
		return fmt.Sprintf(`{"traefik.http.services.gh-x.loadbalancer.server.port":"%d"}`, w.inPlacePort), true, nil
	case strings.HasPrefix(cmd, "docker inspect -f '{{.Name}}' "):
		names := "" // a container of these tests is named like its id
		for _, id := range strings.Fields(strings.TrimPrefix(cmd, "docker inspect -f '{{.Name}}' ")) {
			names += "/" + strings.Trim(id, "'") + "\n"
		}
		return names, true, nil
	case strings.HasPrefix(cmd, "for s in ") && strings.Contains(cmd, "docker update --restart unless-stopped"):
		// every service that is named runs: each is given the policy, and printed (see StartWithDocker)
		services, _, _ := strings.Cut(strings.TrimPrefix(cmd, "for s in "), "; do ")
		return strings.Join(strings.Fields(strings.ReplaceAll(services, "'", "")), "\n") + "\n", true, nil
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
		states := w.states
		if w.statesAt != nil {
			states = w.statesAt(int(w.looks.Add(1)))
		} else {
			w.looks.Add(1)
		}
		if states == "" {
			states = web1 + "|web|/gh-x-web-1|running|healthy|0|0\n"
		}
		w.shown.Store(states)
		return states, true, nil
	}
	return "", true, errors.New("the Docker of this test has no answer to: " + cmd)
}

// listing is what docker ps says about the containers of the project.
func (w *composeWorld) listing() string {
	if w.listed != "" {
		return w.listed
	}
	states, _ := w.shown.Load().(string)
	out := ""
	for _, line := range strings.Split(states, "\n") {
		if p := strings.Split(strings.TrimSpace(line), "|"); len(p) == 7 {
			out += p[1] + "|False|" + p[3] + "|" + strings.TrimPrefix(p[2], "/") + "\n"
		}
	}
	return out
}

// containerLabels is what Docker says about the container of the service that cmd asks for: the
// labels of its image and, over them, the ones it was created with — those of the compose file and
// those of the override file that GET.host wrote.
func (w *composeWorld) containerLabels(cmd string) string {
	labels := map[string]string{}
	json.Unmarshal([]byte(w.image), &labels)
	if labels == nil {
		labels = map[string]string{}
	}
	_, rest, _ := strings.Cut(cmd, "label="+docker.ComposeServiceLabel+"=")
	service, _, _ := strings.Cut(rest, "'")
	var model struct {
		Services map[string]struct {
			Labels map[string]string `json:"labels"`
		} `json:"services"`
	}
	json.Unmarshal([]byte(w.model), &model)
	for k, v := range model.Services[service].Labels {
		labels[k] = v
	}
	if w.files != nil {
		override, _ := w.files("compose.override.yml")
		// the override file lists a service's labels as double-quoted names and values, one per line
		_, section, _ := strings.Cut(override, "  "+strconv.Quote(service)+":\n    labels:\n")
		for _, line := range strings.Split(section, "\n") {
			name, value, found := strings.Cut(strings.TrimPrefix(line, "      "), ": ")
			if !strings.HasPrefix(line, "      ") || !found {
				break
			}
			var k, v string
			json.Unmarshal([]byte(name), &k)
			json.Unmarshal([]byte(value), &v)
			labels[k] = v
		}
	}
	labels[docker.ComposeServiceLabel] = service
	raw, _ := json.Marshal(labels)
	return string(raw)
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
	look, up := f.ex.step(lookAtContainers), f.ex.step(" up -d ")
	if create := f.ex.step(" create --remove-orphans"); create < 0 || look < create || up < look {
		t.Errorf("order: create %d, look %d, up %d", create, look, up)
	}
	// the containers are asked what they carry, not their images: a container can outlive its image
	if f.ex.ran("{{.Image}}") {
		t.Errorf("the image of a container was asked for by its id:\n%s", strings.Join(f.ex.cmds, "\n"))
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
	if look, drop := f.ex.step(lookAtContainers), f.ex.exact(dropCreated(r)); drop < look || look < 0 {
		t.Errorf("the containers that were created are still there (looked at %d, removed %d)\n%s", look, drop, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "Removing the containers that were created for this deployment")
}

// lookAtContainers is how the labels of the main service's containers are asked for.
const lookAtContainers = `docker inspect -f '{{json .Config.Labels}}' "$c"`

// Labels for the proxy may stand in the compose file: whoever wrote it decides what the project
// runs anyway. The image is held to the same rule as everywhere — it brings none of its own. A
// label that both set has the value from the compose file, so it is the compose file's.
func TestComposeFileMayAddressTheProxyButItsImageMayNot(t *testing.T) {
	const withLabels = `{"services":{"web":{"image":"example/web:1","labels":{"traefik.http.middlewares.login.basicauth.users":"me:hash","Traefik.Docker.Network":"gethost"}}}}`
	deploy := func(image string) (*fixture, *store.Deployment) {
		t.Helper()
		f := newFixture(t)
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
			&composeWorld{model: withLabels, image: image, named: map[string]string{"example/web:1": image}})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d
	}
	// the image says nothing to the proxy
	f, d := deploy(`{"maintainer":"somebody"}`)
	f.waitStatus(d, "success")
	// it repeats a label of the compose file: the container has the compose file's value
	f, d = deploy(`{"traefik.http.middlewares.login.basicauth.users":"somebody-else:hash"}`)
	f.waitStatus(d, "success")
	// a label of its own, next to the ones the compose file gives: refused before anything changes,
	// and only that label is named
	f, d = deploy(`{"traefik.http.middlewares.login.basicauth.users":"x:y","traefik.http.routers.own.rule":"Host(` + "`dash.example.com`" + `)"}`)
	f.waitStatus(d, "failed")
	f.hasLog(d, "image example/web:1 brings its own rules for the proxy (labels traefik.http.routers.own.rule)")
	if f.ex.ran(" create --remove-orphans") {
		t.Error("containers were created although the image was refused")
	}
	// the same label in other letters is another label to Docker, and the same one to the proxy
	f, d = deploy(`{"traefik.docker.network":"elsewhere"}`)
	f.waitStatus(d, "failed")
	f.hasLog(d, "brings its own rules for the proxy (labels traefik.docker.network)")
}

// An image that was not on the server before is looked at through the container it gave its labels
// to; the labels that the compose file and GET.host gave that container are not held against it.
func TestComposeContainerIsHeldToWhatItWasGiven(t *testing.T) {
	const builtWithLabels = `{"services":{"web":{"build":{"context":"."},"labels":["traefik.http.middlewares.login.basicauth.users=me:hash"]}}}`
	deploy := func(image string) (*fixture, *store.Deployment) {
		t.Helper()
		f := newFixture(t)
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
			&composeWorld{model: builtWithLabels, image: image})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d
	}
	f, d := deploy("null")
	f.waitStatus(d, "success")
	if f.ex.step(lookAtContainers) < 0 {
		t.Fatal("the containers were not looked at")
	}
	f, d = deploy(`{"traefik.http.routers.own.rule":"Host(` + "`dash.example.com`" + `)"}`)
	f.waitStatus(d, "failed")
	f.hasLog(d, "image of service web brings its own rules for the proxy (labels traefik.http.routers.own.rule)")
	if f.ex.ran(" up -d ") {
		t.Error("the containers were started although their image was refused")
	}
}

// Every container of the main service is looked at, and one that cannot be read is not waved
// through: what nobody has looked at does not start.
func TestComposeContainersAreAllLookedAt(t *testing.T) {
	const own = `{"traefik.http.routers.own.rule":"Host(` + "`dash.example.com`" + `)"}`
	cases := map[string]struct {
		answer func(labels string) (string, error)
		log    string
	}{
		"a second container that brings a rule of its own": {
			func(labels string) (string, error) { return labels + "\n" + own + "\n", nil },
			"image of service web brings its own rules for the proxy (labels traefik.http.routers.own.rule)"},
		"Docker does not answer": {
			func(string) (string, error) {
				return "", errors.New("exit status 1: Cannot connect to the Docker daemon")
			},
			"could not read the labels of the containers of service web: exit status 1: Cannot connect to the Docker daemon"},
		"an answer that is no list of labels": {
			func(labels string) (string, error) { return labels + "\n<no value>\n", nil },
			`could not read the labels of the containers of service web: unexpected answer "<no value>"`},
	}
	for name, c := range cases {
		f := newFixture(t)
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
			&composeWorld{model: `{"services":{"web":{"build":{"context":"."}}}}`, image: "null", labelsAnswer: c.answer})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "failed")
		f.hasLog(d, c.log, "Removing the containers that were created for this deployment")
		if f.ex.ran(" up -d ") || f.ex.ran("docker network connect --alias") {
			t.Errorf("%s: the containers were started or connected", name)
		}
		if f.ex.exact(dropCreated(r)) < 0 {
			t.Errorf("%s: the containers that were created are still there\n%s", name, strings.Join(f.ex.cmds, "\n"))
		}
	}
	// two containers that are both fine: the service is scaled, nothing more
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: `{"services":{"web":{"build":{"context":"."}}}}`, image: "null",
			labelsAnswer: func(labels string) (string, error) { return labels + "\n\n" + labels + "\n", nil }})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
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

// A proxy can run and still be handed an empty folder: Docker in a virtual machine that does not
// share the data directory mounts nothing and reports no error. Such a proxy would never learn the
// dashboard's own domain, so it is stopped again and the message says what to change.
func TestProxyThatDoesNotSeeItsFolderIsStoppedAgain(t *testing.T) {
	settle := proxySettle
	proxySettle = time.Millisecond
	t.Cleanup(func() { proxySettle = settle })
	for _, c := range []struct {
		name  string
		seen  string
		err   error
		fails bool
	}{
		{"the folder arrives empty", "no\n", nil, true},
		{"the folder arrives", "yes\n", nil, false},
		{"the proxy cannot be asked", "", errors.New("exit status 126"), false}, // an image without a shell: nothing is known
	} {
		f := newFixture(t)
		f.ex.handle = func(_ context.Context, cmd string) (string, error) {
			switch cmd {
			case docker.ProxyState():
				return "running\n", nil
			case docker.ProxySeesFolder():
				return c.seen, c.err
			}
			return "", nil
		}
		sv, err := f.st.ServerByID(f.db.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		err = f.e.StartProxy(context.Background(), sv, "", 8000)
		if f.ex.exact(docker.ProxySeesFolder()) < 0 {
			t.Fatalf("%s: the proxy was not asked whether it sees its folder", c.name)
		}
		cur, _ := f.st.ServerByID(sv.ID)
		removed := f.ex.exact(docker.StopProxy()+" >/dev/null 2>&1") >= 0
		if c.fails {
			if err == nil || !strings.Contains(err.Error(), "/srv/gethost/proxy/dynamic") || !strings.Contains(err.Error(), "home folder") {
				t.Errorf("%s: %v", c.name, err)
			}
			if !removed || cur.ProxyStatus != "stopped" {
				t.Errorf("%s: proxy removed: %v, recorded as %q", c.name, removed, cur.ProxyStatus)
			}
		} else if err != nil || removed || cur.ProxyStatus != "running" {
			t.Errorf("%s: error %v, proxy removed: %v, recorded as %q", c.name, err, removed, cur.ProxyStatus)
		}
	}
}
