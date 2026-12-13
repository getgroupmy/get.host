package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

// gitApp adds an application built from a repository, and a server that answers for it. leads says
// where paths of the checkout really lead, by the end of the path; every other path is an ordinary
// file or directory of the repository.
func (f *fixture) gitApp(cfg docker.AppConfig, leads map[string]string) *store.Resource {
	f.t.Helper()
	cfg.Source = "git"
	if cfg.GitURL == "" {
		cfg.GitURL = "https://git.example.com/team/site.git"
	}
	cfg.Normalize()
	raw, _ := json.Marshal(cfg)
	p, err := f.st.Projects()
	if err != nil || len(p) == 0 {
		f.t.Fatal("no project", err)
	}
	r, err := f.st.CreateResource(&store.Resource{EnvironmentID: p[0].Environments[0].ID, ServerID: f.db.ServerID, Kind: store.KindApp, Name: "site", Config: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	codes := map[string]string{pathInside: "0", pathOutside: "3", pathMissing: "4"}
	inner := healthyDocker(r.UUID)
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if i := strings.LastIndex(cmd, "\ngh_inside "); i >= 0 {
			for end, where := range leads {
				if strings.Contains(cmd[i:], end+"'; echo") {
					return "where=" + codes[where] + "\n", nil
				}
			}
			return "where=0\n", nil
		}
		if strings.Contains(cmd, "git log -1") {
			return "0123456789abcdef0123456789abcdef01234567\nfirst commit\n", nil
		}
		if strings.HasPrefix(cmd, "command -v nixpacks") {
			return "", errors.New("exit status 1")
		}
		if strings.HasPrefix(cmd, "test -f ") {
			for end, where := range leads {
				if where == pathMissing && strings.HasSuffix(cmd, end+"'") {
					return "", errors.New("exit status 1")
				}
			}
		}
		return inner(ctx, cmd)
	}
	return r
}

// command returns the first command the server was given that contains substr.
func (f *fakeExec) command(substr string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.Contains(c, substr) {
			return c
		}
	}
	return ""
}

// A repository can hold a symbolic link under any name: what GET.host generates for a build is
// written next to the checkout, never into it.
func TestGeneratedBuildFilesStayOutOfTheCheckout(t *testing.T) {
	for _, pack := range []string{"static", "auto"} {
		f := newFixture(t)
		r := f.gitApp(docker.AppConfig{BuildPack: pack, BaseDir: "/web"}, map[string]string{"/web/Dockerfile": pathMissing, "/web/package.json": pathMissing})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "success")

		work := "/srv/gethost/builds/" + d.UUID
		f.ex.mu.Lock()
		for p := range f.ex.files {
			if strings.HasPrefix(p, work+"/src/") || p == work+"/src" {
				t.Errorf("%s: %s was written into the checkout", pack, p)
			}
		}
		f.ex.mu.Unlock()
		if _, ok := f.ex.file(work + "/build/Dockerfile"); !ok {
			t.Errorf("%s: no Dockerfile in %s/build", pack, work)
		}
		build := f.ex.command("docker build")
		if !strings.Contains(build, "cd '"+work+"/src/web' && docker build") || !strings.HasSuffix(build, " -f '"+work+"/build/Dockerfile' .") {
			t.Errorf("%s: build command: %s", pack, build)
		}
		rules := f.ex.command("Dockerfile.dockerignore")
		if !strings.HasSuffix(rules, " > '"+work+"/build/Dockerfile.dockerignore'") {
			t.Errorf("%s: the ignore file is not written next to the Dockerfile: %s", pack, rules)
		}
		// the repository's own rules are kept
		if !strings.Contains(rules, "cat '"+work+"/src/web/.dockerignore'") || !strings.Contains(rules, "'.git'") {
			t.Errorf("%s: ignore rules: %s", pack, rules)
		}
		f.ex.mu.Lock()
		for _, c := range f.ex.cmds {
			if strings.Contains(c, "Dockerfile.gethost") {
				t.Errorf("%s: a build file inside the checkout is still mentioned: %s", pack, c)
			}
		}
		f.ex.mu.Unlock()
	}
}

func TestBuildDoesNotReadAnIgnoreFileThatLeavesTheRepository(t *testing.T) {
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "static"}, map[string]string{"/src/.dockerignore": pathOutside})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	rules := f.ex.command("Dockerfile.dockerignore")
	if rules == "" || strings.Contains(rules, "cat ") {
		t.Errorf("the linked ignore file was read: %s", rules)
	}
	if !strings.Contains(f.logs(d), ".dockerignore is a symbolic link that leads out of the repository") {
		t.Errorf("no warning in the log:\n%s", f.logs(d))
	}

	// and a repository without one builds without one
	f = newFixture(t)
	r = f.gitApp(docker.AppConfig{BuildPack: "static"}, map[string]string{"/src/.dockerignore": pathMissing})
	f.start()
	if d, err = f.e.Enqueue(r, "manual", "", ""); err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	if rules := f.ex.command("Dockerfile.dockerignore"); rules == "" || strings.Contains(rules, "cat ") || strings.Contains(f.logs(d), "WARNING") {
		t.Errorf("rules: %s\nlog:\n%s", rules, f.logs(d))
	}
}

func TestBuildRefusesWhatLeavesTheRepository(t *testing.T) {
	cases := []struct {
		name  string
		cfg   docker.AppConfig
		leads map[string]string
		want  string
	}{
		{"linked base directory", docker.AppConfig{BuildPack: "static", BaseDir: "/site"},
			map[string]string{"/src/site": pathOutside}, "base directory /site is a symbolic link that leads out of the repository"},
		{"missing base directory", docker.AppConfig{BuildPack: "static", BaseDir: "/site"},
			map[string]string{"/src/site": pathMissing}, "base directory /site does not exist in the repository"},
		{"linked Dockerfile", docker.AppConfig{BuildPack: "dockerfile", DockerfilePath: "docker/Dockerfile"},
			map[string]string{"/src/docker/Dockerfile": pathOutside}, "docker/Dockerfile is a symbolic link that leads out of the repository"},
		{"missing Dockerfile", docker.AppConfig{BuildPack: "dockerfile"},
			map[string]string{"/src/Dockerfile": pathMissing}, "Dockerfile not found in the repository"},
	}
	for _, c := range cases {
		f := newFixture(t)
		r := f.gitApp(c.cfg, c.leads)
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "failed")
		if !strings.Contains(f.logs(d), c.want) {
			t.Errorf("%s: log does not say %q:\n%s", c.name, c.want, f.logs(d))
		}
		if f.ex.ran("docker build") || f.ex.ran("docker run") {
			t.Errorf("%s: a build or a container was started anyway", c.name)
		}
	}
}

// Submodule addresses come from the repository: a path on the server itself is accepted only for the
// repository somebody configured.
func TestGitTransports(t *testing.T) {
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "static"}, nil)
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	fetch := f.ex.command(" fetch ")
	if fetch == "" {
		t.Fatal("nothing was fetched")
	}
	if strings.Contains(fetch, "GIT_ALLOW_PROTOCOL") {
		t.Errorf("GIT_ALLOW_PROTOCOL opens every listed transport to submodules as well: %s", fetch)
	}
	for _, part := range []string{" fetch ", " submodule update "} {
		i := strings.Index(fetch, part)
		if i < 0 {
			t.Fatalf("no %q in: %s", part, fetch)
		}
		git := fetch[strings.LastIndex(fetch[:i], "git -c "):i]
		for _, opt := range []string{"-c protocol.allow=never", "-c protocol.https.allow=always", "-c protocol.ssh.allow=always", "-c protocol.file.allow=user"} {
			if !strings.Contains(git, opt) {
				t.Errorf("%s runs without %s: %s", strings.TrimSpace(part), opt, git)
			}
		}
		if strings.Contains(git, "protocol.file.allow=always") || strings.Contains(git, "protocol.ext") {
			t.Errorf("%s: %s", strings.TrimSpace(part), git)
		}
	}
}
