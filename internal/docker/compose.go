package docker

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
)

// ComposeFiles identifies a compose project on a server. Every path is absolute, so commands do not
// depend on the directory they run in.
type ComposeFiles struct {
	Project  string   // compose project name (gh-<uuid>)
	Dir      string   // project directory: relative paths in the compose file resolve against it
	File     string   // the user's compose file
	EnvFiles []string // files for ${VAR} interpolation; later files win
	Override string   // generated override file, "" before it exists
}

// Command builds a docker compose invocation, e.g. Command("up -d").
func (c ComposeFiles) Command(args string) string {
	parts := []string{"docker compose", "--project-name " + q(c.Project), "--project-directory " + q(c.Dir)}
	for _, e := range c.EnvFiles {
		parts = append(parts, "--env-file "+q(e))
	}
	file := c.File
	if !path.IsAbs(file) {
		file = path.Join(c.Dir, file)
	}
	parts = append(parts, "-f "+q(file))
	if c.Override != "" {
		parts = append(parts, "-f "+q(c.Override))
	}
	return strings.Join(parts, " ") + " " + args
}

// ComposeService is the part of a resolved compose service GET.host looks at.
type ComposeService struct {
	Image       string                     `json:"image"`
	NetworkMode string                     `json:"network_mode"`
	Networks    map[string]json.RawMessage `json:"networks"`
	Logging     json.RawMessage            `json:"logging"`
	Build       json.RawMessage            `json:"build"`
	Labels      LabelNames                 `json:"labels"`
	PullPolicy  string                     `json:"pull_policy"`
	Restart     string                     `json:"restart"`
	Deploy      json.RawMessage            `json:"deploy"`
	DependsOn   Dependencies               `json:"depends_on"`
}

// Dependencies are the services that a compose service waits for, each with what it waits for:
// service_started, service_healthy or service_completed_successfully.
type Dependencies map[string]string

func (d *Dependencies) UnmarshalJSON(raw []byte) error {
	deps := Dependencies{}
	var mapping map[string]struct {
		Condition string `json:"condition"`
	}
	var list []string // the short form; resolved, compose writes the long one
	if err := json.Unmarshal(raw, &mapping); err == nil {
		for name, dep := range mapping {
			deps[name] = dep.Condition
		}
	} else if json.Unmarshal(raw, &list) == nil {
		for _, name := range list {
			deps[name] = "service_started"
		}
	}
	*d = deps
	return nil
}

// LabelNames are the names of the labels that a compose file gives the containers of a service.
// Resolved, they are a mapping from name to value; a list of "name=value" is read as well.
type LabelNames map[string]bool

func (l *LabelNames) UnmarshalJSON(raw []byte) error {
	names := LabelNames{}
	var mapping map[string]json.RawMessage
	if err := json.Unmarshal(raw, &mapping); err == nil {
		for name := range mapping {
			names[name] = true
		}
		*l = names
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("the labels of a service are neither a mapping nor a list")
	}
	for _, item := range list {
		name, _, _ := strings.Cut(item, "=")
		names[name] = true
	}
	*l = names
	return nil
}

// ComposeModel is the output of `docker compose config --format json`.
type ComposeModel struct {
	Services map[string]ComposeService `json:"services"`
}

func ParseComposeModel(raw string) (*ComposeModel, error) {
	m := &ComposeModel{}
	if err := json.Unmarshal([]byte(raw), m); err != nil {
		return nil, fmt.Errorf("could not read the resolved compose file: %w", err)
	}
	if len(m.Services) == 0 {
		return nil, fmt.Errorf("the compose file defines no services")
	}
	return m, nil
}

func (m *ComposeModel) ServiceNames() []string {
	names := make([]string, 0, len(m.Services))
	for n := range m.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// OverrideSpec describes what GET.host adds to a compose project.
type OverrideSpec struct {
	UUID        string
	Main        string            // service that receives the domains and the environment ("" = none)
	Labels      []string          // routing labels for Main (key=value)
	Env         map[string]string // environment for Main; wins over the compose file's own values
	LogRotation bool              // cap the logs of services that do not configure logging themselves
}

// ComposeOverride renders the override file passed to docker compose after the user's file. It labels
// every service (so status, logs and removal work by label) and gives the main service its routing
// labels and environment. Networks are not touched here: see AttachMain.
func ComposeOverride(m *ComposeModel, o OverrideSpec) (string, error) {
	if o.Main != "" {
		if _, ok := m.Services[o.Main]; !ok {
			return "", fmt.Errorf("service %q does not exist in the compose file (services: %s)", o.Main, strings.Join(m.ServiceNames(), ", "))
		}
	}
	var b strings.Builder
	b.WriteString("# generated by GET.host on every deployment — changes are overwritten\nservices:\n")
	for _, name := range m.ServiceNames() {
		svc := m.Services[name]
		main := name == o.Main
		b.WriteString("  " + yamlQuote(name) + ":\n    labels:\n")
		labels := []string{LabelManaged + "=true", LabelResource + "=" + o.UUID}
		if main && svc.NetworkMode == "" {
			labels = append(labels, o.Labels...)
		}
		for _, l := range labels {
			k, v, _ := strings.Cut(l, "=")
			b.WriteString("      " + yamlQuote(k) + ": " + yamlQuote(v) + "\n")
		}
		if o.LogRotation && (len(svc.Logging) == 0 || string(svc.Logging) == "null") {
			b.WriteString("    logging:\n      options:\n        \"max-size\": \"10m\"\n        \"max-file\": \"3\"\n")
		}
		if !main {
			continue
		}
		if len(o.Env) > 0 {
			keys := make([]string, 0, len(o.Env))
			for k := range o.Env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("    environment:\n")
			for _, k := range keys {
				b.WriteString("      " + yamlQuote(k) + ": " + yamlQuote(o.Env[k]) + "\n")
			}
		}
	}
	return b.String(), nil
}

// restartPolicyGiven reports whether the compose file says anything about restarting the service:
// "restart", with "no" as good as any other value, or a restart policy in its "deploy" section.
func (s ComposeService) restartPolicyGiven() bool {
	if s.Restart != "" {
		return true
	}
	var deploy struct {
		RestartPolicy json.RawMessage `json:"restart_policy"`
	}
	if json.Unmarshal(s.Deploy, &deploy) != nil {
		return false // no deploy section
	}
	return len(deploy.RestartPolicy) > 0 && string(deploy.RestartPolicy) != "null"
}

// WithoutRestartPolicy returns the services for which the compose file names no restart policy and
// which are not jobs by its own words: a service that another one waits for to complete is meant to
// end. Compose leaves a service without a policy down when it ends — and when Docker is restarted,
// as it is with the machine.
func (m *ComposeModel) WithoutRestartPolicy() []string {
	jobs := map[string]bool{}
	for _, svc := range m.Services {
		for name, condition := range svc.DependsOn {
			if condition == "service_completed_successfully" {
				jobs[name] = true
			}
		}
	}
	var names []string
	for _, name := range m.ServiceNames() {
		if !jobs[name] && !m.Services[name].restartPolicyGiven() {
			names = append(names, name)
		}
	}
	return names
}

// StartWithDocker gives the running containers of the named services of a compose project the
// restart policy that every other container GET.host starts has, and prints the services that had
// such containers. A container that has ended is left as it is.
func StartWithDocker(uuid string, services []string) string {
	names := make([]string, len(services))
	for i, s := range services {
		names[i] = q(s)
	}
	return fmt.Sprintf(`for s in %s; do ids=$(docker ps -q --filter %s --filter "label=%s=$s" --filter label=com.docker.compose.oneoff=False); `+
		`[ -n "$ids" ] || continue; docker update --restart unless-stopped $ids >/dev/null || exit 1; echo "$s"; done`,
		strings.Join(names, " "), q("label="+ComposeProjectLabel+"="+ContainerName(uuid)), ComposeServiceLabel)
}

// Builds reports whether compose builds an image for one of the services.
func (m *ComposeModel) Builds() bool {
	for _, svc := range m.Services {
		if svc.builds() {
			return true
		}
	}
	return false
}

func (s ComposeService) builds() bool {
	return len(s.Build) > 0 && string(s.Build) != "null"
}

// BuildLabels are the names of the labels that the build section of a service gives the image that
// compose builds for it. An image built from that section has them with the values of the compose
// file, whatever its Dockerfile says.
func (s ComposeService) BuildLabels() LabelNames {
	var build struct {
		Labels LabelNames `json:"labels"`
	}
	if json.Unmarshal(s.Build, &build) != nil {
		return nil // no build section, or labels of a kind nobody writes
	}
	return build.Labels
}

// PullsOverBuild reports whether compose may fetch the image of a service from a registry although
// it has just built it: a service with a build section and an image name does, when its pull policy
// asks for a pull whatever is on the server (always, refresh, daily and the like). Its containers
// then run what the registry holds under the name, not the build.
func (s ComposeService) PullsOverBuild() bool {
	if s.Image == "" || !s.builds() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s.PullPolicy)) {
	case "", "missing", "if_not_present", "never", "build":
		return false
	}
	return true
}

// ImageNames returns the names under which the image of a service can be on the server before the
// service has containers: the name the compose file gives it or, for an image compose builds without
// one, the names compose makes up — project-service, and project_service before 2022. The first
// that exists is the one.
func (m *ComposeModel) ImageNames(service, project string) []string {
	svc := m.Services[service]
	switch {
	case svc.Image != "":
		return []string{svc.Image}
	case svc.builds():
		return []string{project + "-" + service, project + "_" + service}
	}
	return nil
}

// RoutableMain reports whether the main service can join the networks of GET.host.
func (m *ComposeModel) RoutableMain(main string) bool {
	svc, ok := m.Services[main]
	return ok && svc.NetworkMode == ""
}

// AttachMain joins the containers of a compose project's main service to the shared network, where
// they answer to the resource's name like a plain application, and to the ingress network.
//
// This is not left to the compose file on purpose: compose gives a service its own name ("web",
// "db") as an alias on every network it lists, and on a network shared by all projects those names
// would be answered by whichever project came first. Connected this way, a container is known on the
// shared networks by the names of GET.host only. Run it between `compose create` and `compose up`,
// so the containers start with all their networks; running it again changes nothing.
func AttachMain(n Networks, uuid, service string) string {
	n = n.orDefault()
	join := func(network, alias string) string {
		return fmt.Sprintf(`[ "$(%s)" = yes ] || docker network connect --alias %s %s "$c" || exit 1; `,
			OnNetwork(network, `"$c"`), q(alias), network)
	}
	return fmt.Sprintf(`for c in $(docker ps -aq --filter %s --filter %s --filter label=com.docker.compose.oneoff=False); do `,
		q("label="+ComposeProjectLabel+"="+ContainerName(uuid)), q("label="+ComposeServiceLabel+"="+service)) +
		join(n.Shared, ContainerName(uuid)) + join(n.Ingress, LiveAlias(uuid)) + "done"
}

// MainContainerLabels prints the labels of each container of a compose project's main service, as
// JSON, one line per container: the labels of its image together with the ones it was created with,
// which is what the proxy reads. It works on containers that were created but not started.
//
// The containers are asked, not their images: a container can outlive its image. Where Docker keeps
// images in containerd's store, building an image again that has not changed gives it a new id and
// drops the old one, while compose rightly keeps the container.
func MainContainerLabels(uuid, service string) string {
	return fmt.Sprintf(`for c in $(docker ps -aq --filter %s --filter %s --filter label=com.docker.compose.oneoff=False); do `+
		`docker inspect -f '{{json .Config.Labels}}' "$c" || exit 1; done`,
		q("label="+ComposeProjectLabel+"="+ContainerName(uuid)), q("label="+ComposeServiceLabel+"="+service))
}

// yamlQuote renders a double-quoted YAML scalar. "$" is doubled because compose interpolates
// variables in every file it reads, including this one.
func yamlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '$':
			b.WriteString("$$")
		case 0x85:
			b.WriteString(`\N`)
		case 0x2028:
			b.WriteString(`\L`)
		case 0x2029:
			b.WriteString(`\P`)
		case 0xFEFF:
			b.WriteString("\\uFEFF")
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
