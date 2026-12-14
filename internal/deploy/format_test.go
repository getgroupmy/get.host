package deploy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
)

// inspected is what "docker inspect" knows about a container, as far as the engine asks for it. Docker
// has it in two shapes: its own type, which this one follows, and the JSON of its API, which is that
// type written out. They differ in two ways that matter to a format: the type calls the id ID where
// the JSON says Id, and what a container does not have — a health check, for one — is an empty
// pointer in the type and no entry at all in the JSON.
type inspected struct {
	ID              string `json:"Id"`
	Created         string
	Name            string
	Image           string
	RestartCount    int
	State           *inspectedState
	Config          *inspectedConfig
	NetworkSettings *inspectedNetworks
}

type inspectedState struct {
	Status   string
	ExitCode int
	Health   *inspectedHealth `json:",omitempty"`
}

type inspectedHealth struct{ Status string }

type inspectedConfig struct {
	Image       string
	Labels      map[string]string
	Healthcheck *inspectedHealthcheck `json:",omitempty"`
}

type inspectedHealthcheck struct {
	Test        []string      `json:",omitempty"`
	Interval    time.Duration `json:",omitempty"`
	Timeout     time.Duration `json:",omitempty"`
	StartPeriod time.Duration `json:",omitempty"`
	Retries     int           `json:",omitempty"`
}

type inspectedNetworks struct {
	Networks map[string]*inspectedEndpoint
}

type inspectedEndpoint struct{ NetworkID string }

// dockerInspect prints a container the way "docker inspect -f <format>" does: the format runs
// against Docker's own type, and only if that fails against the JSON — where reading an entry that
// is not there is an error.
func dockerInspect(format string, c *inspected) (string, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			err := enc.Encode(v)
			return strings.TrimSpace(b.String()), err
		},
		"split": strings.Split, "join": strings.Join, "lower": strings.ToLower, "upper": strings.ToUpper,
	}).Parse(format)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if tmpl.Execute(&out, c) == nil {
		return out.String(), nil
	}
	written, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var plain any
	dec := json.NewDecoder(bytes.NewReader(written))
	dec.UseNumber()
	if err := dec.Decode(&plain); err != nil {
		return "", err
	}
	out.Reset()
	if err := tmpl.Option("missingkey=error").Execute(&out, plain); err != nil {
		return "", err
	}
	return out.String(), nil
}

// inspectedContainers returns the container of a compose service "web" twice: without a health
// check, and with one that has not decided yet.
func inspectedContainers() (plain, checked *inspected) {
	one := func() *inspected {
		return &inspected{
			ID: "4f6c0a1b2c3d", Created: "2026-03-01T08:00:00.5Z", Name: "/gh-x-web-1", Image: "sha256:0123", RestartCount: 2,
			State:           &inspectedState{Status: "running"},
			Config:          &inspectedConfig{Image: "example/web:1", Labels: map[string]string{docker.ComposeServiceLabel: "web"}},
			NetworkSettings: &inspectedNetworks{Networks: map[string]*inspectedEndpoint{docker.Network: {NetworkID: "n1"}}},
		}
	}
	plain, checked = one(), one()
	checked.State.Health = &inspectedHealth{Status: "starting"}
	checked.Config.Healthcheck = &inspectedHealthcheck{
		Test: []string{"CMD", "true"}, Interval: 5 * time.Second, Timeout: 2 * time.Second, StartPeriod: 3 * time.Minute, Retries: 4,
	}
	return plain, checked
}

// The formats a start is judged by print for Docker what the engine reads — also for a container
// without a health check, which is where a format that Docker has to run against the JSON fails.
func TestStateFormatsRunOnDockersOwnType(t *testing.T) {
	plain, checked := inspectedContainers()
	shell := func(format string) string { // the formats carry the quotes they are handed to the shell in
		if len(format) < 2 || format[0] != '\'' || format[len(format)-1] != '\'' || strings.Count(format, "'") != 2 {
			t.Fatalf("not one quoted word: %s", format)
		}
		return format[1 : len(format)-1]
	}
	for _, tc := range []struct {
		c      *inspected
		health string
		budget time.Duration
	}{
		{plain, "none", 0},
		{checked, "starting", 3*time.Minute + 5*(5+2)*time.Second + time.Minute},
	} {
		out, err := dockerInspect(shell(inspectState), tc.c)
		if err != nil {
			t.Fatalf("health %s: the state: %v", tc.health, err)
		}
		if st, ok := parseState(out); !ok || st != (containerState{Status: "running", Health: tc.health, Restarts: 2}) {
			t.Errorf("health %s: the state reads %+v (%q)", tc.health, st, out)
		}

		counts, err := dockerInspect(shell(composeRestartCounts), tc.c)
		if err != nil {
			t.Fatalf("health %s: the restart counts: %v", tc.health, err)
		}
		if counts != web1+"|2" {
			t.Errorf("health %s: the restart counts read %q", tc.health, counts)
		}
		states, err := dockerInspect(shell(composeStates), tc.c)
		if err != nil {
			t.Fatalf("health %s: the states: %v", tc.health, err)
		}
		if states != web1+"|web|/gh-x-web-1|running|"+tc.health+"|2|0" {
			t.Errorf("health %s: the states read %q", tc.health, states)
		}
		// both name a container alike, or the restarts from before a deployment are counted again
		if a, _, _ := strings.Cut(counts, "|"); !strings.HasPrefix(states, a+"|") {
			t.Errorf("health %s: %q and %q do not name the container alike", tc.health, counts, states)
		}

		check, err := dockerInspect("{{json .Config.Healthcheck}}", tc.c)
		if err != nil {
			t.Fatalf("health %s: the health check: %v", tc.health, err)
		}
		if got := healthBudget(check); got != tc.budget {
			t.Errorf("health %s: %s allows a start %v, want %v", tc.health, check, got, tc.budget)
		}
	}

	// The format that once stopped every compose deployment named the id the way the JSON does: Docker
	// then runs all of it against the JSON, and a container without a health check has no Health there.
	byID := "{{.Id}}|" + shell(inspectState)
	if _, err := dockerInspect(byID, plain); err == nil || !strings.Contains(err.Error(), `map has no entry for key "Health"`) {
		t.Errorf("a format with .Id and .State.Health on a container without a health check: %v", err)
	}
	if out, err := dockerInspect(byID, checked); err != nil || out != "4f6c0a1b2c3d|running|starting|2|0" {
		t.Errorf("the same format on a container with a health check: %q, %v", out, err)
	}
}

// Every other format the engine hands to "docker inspect" runs for both containers as well. A
// format that reads something new needs it added to the type above, under the name Docker has for it.
func TestEveryInspectFormatRuns(t *testing.T) {
	written := regexp.MustCompile(`docker inspect -f '([^']+)'`)
	verb := regexp.MustCompile(`%(\[\d+\])?s`)
	plain, checked := inspectedContainers()
	found := map[string]bool{}
	for _, dir := range []string{".", "../docker"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources in %s: %v", dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range written.FindAllStringSubmatch(string(src), -1) {
				format := verb.ReplaceAllString(strings.ReplaceAll(m[1], `\"`, `"`), "some-name")
				found[format] = true
				for _, c := range []*inspected{plain, checked} {
					if _, err := dockerInspect(format, c); err != nil {
						t.Errorf("%s: docker inspect -f '%s': %v", file, m[1], err)
					}
				}
			}
		}
	}
	for _, format := range []string{"{{.Id}}", "{{.State.Status}}", "{{json .Config.Labels}}", "{{json .Config.Healthcheck}}"} {
		if !found[format] {
			t.Errorf("%s was not found in the sources: are the formats written another way now?", format)
		}
	}
}
