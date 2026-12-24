package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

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
	// the checkout as well: where git-lfs is set up, it downloads the files kept in Git LFS
	for _, part := range []string{" fetch ", " checkout ", " submodule update "} {
		i := strings.Index(fetch, part)
		if i < 0 {
			t.Fatalf("no %q in: %s", part, fetch)
		}
		start := strings.LastIndex(fetch[:i], "git -c ")
		git := fetch[start:i]
		// nobody is asked for a password: not in a terminal, not in a window, not the machine's keychain
		env := strings.LastIndex(fetch[:start], "GIT_TERMINAL_PROMPT=0 GIT_ASKPASS= GIT_SSH_COMMAND='ssh -o BatchMode=yes ")
		if env < 0 || strings.ContainsAny(fetch[env:start], "&|;{") {
			t.Errorf("%s could stop to ask for a password: %s", strings.TrimSpace(part), fetch[:start])
		}
		if !regexp.MustCompile(`-c credential\.helper=( |$)`).MatchString(git) {
			t.Errorf("%s may ask the credential helpers of the machine (on a Mac, the keychain): %s", strings.TrimSpace(part), git)
		}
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

// sshArgs returns the arguments ssh is started with for the first command that fetches: the shell
// takes the command line apart, and git hands GIT_SSH_COMMAND to a shell once more.
func sshArgs(t *testing.T, fetch string) []string {
	t.Helper()
	start := strings.Index(fetch, "GIT_TERMINAL_PROMPT=0 ")
	end := strings.Index(fetch, "git -c protocol.allow=never")
	if start < 0 || end < start {
		t.Fatalf("no git environment in: %s", fetch)
	}
	out, err := exec.Command("/bin/sh", "-c", fetch[start:end]+`sh -c 'eval "set -- $GIT_SSH_COMMAND"; printf "%s\n" "$@"'`).Output()
	if err != nil {
		t.Fatalf("the environment of git is no shell: %v\n%s", err, fetch[start:end])
	}
	return strings.Split(strings.TrimRight(string(out), "\n"), "\n")
}

// ssh reads the value of an -o option like a line of its configuration file and takes it apart at
// spaces. The file in which the keys of git hosts are pinned has to arrive there as one name, whatever
// the data directory is called — or no key is ever stored, and every connection trusts whoever answers.
func TestKnownHostsFileSurvivesTheWayToSSH(t *testing.T) {
	for _, base := range []string{"/srv/gethost", "/Users/me/GET host's data"} {
		f := newFixture(t)
		f.ex.base = base
		key, err := f.st.CreateKey(0, "deploy", "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----", "ssh-ed25519 AAAA")
		if err != nil {
			t.Fatal(err)
		}
		r := f.gitApp(docker.AppConfig{BuildPack: "static", GitURL: "git@git.example.com:team/site.git", GitKeyID: &key.ID}, nil)
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "success")
		args := sshArgs(t, f.ex.command(" fetch "))
		has := func(want ...string) bool {
			for i := 0; i+len(want) <= len(args); i++ {
				if strings.Join(args[i:i+len(want)], "\x00") == strings.Join(want, "\x00") {
					return true
				}
			}
			return false
		}
		// the inner quotes are ssh's own: it takes them off after splitting
		if !has("-o", `UserKnownHostsFile="`+base+`/ssh/known_hosts"`) {
			t.Errorf("%s: ssh does not get the file of pinned keys as one name: %q", base, args)
		}
		if !has("-i", base+"/builds/"+d.UUID+"/deploy_key") || !has("-o", "StrictHostKeyChecking=accept-new") || !has("-o", "BatchMode=yes") {
			t.Errorf("%s: ssh arguments: %q", base, args)
		}
		if args[0] != "ssh" {
			t.Errorf("%s: %q", base, args)
		}
	}
}

// Without git-lfs on the server, git checks out pointer files where the repository keeps files in
// Git LFS, and says nothing: the deployment log does.
func TestGitLFSPointersAreReported(t *testing.T) {
	for _, pointers := range []bool{true, false} {
		f := newFixture(t)
		r := f.gitApp(docker.AppConfig{BuildPack: "static"}, nil)
		inner := f.ex.handle
		f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
			if strings.HasSuffix(cmd, " && "+lfsPointersLeft) {
				if pointers {
					return "pointers\n", nil
				}
				return "", errors.New("exit status 1") // no attributes file names the filter
			}
			return inner(ctx, cmd)
		}
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "success")
		if !f.ex.ran("/src' && " + lfsPointersLeft) {
			t.Fatal("the checkout was not asked about Git LFS")
		}
		if warned := strings.Contains(f.logs(d), "keeps files in Git LFS"); warned != pointers {
			t.Errorf("pointer files left: %v, warning in the log: %v\n%s", pointers, warned, f.logs(d))
		}
	}
}

// On a Mac, "git" is always found: without Apple's developer tools it is a stand-in that opens an
// installer window. A server without a git that works is told so before anything is fetched.
func TestBuildNeedsAGitThatWorks(t *testing.T) {
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "static"}, nil)
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if cmd == docker.HasGit {
			return "", errors.New("exit status 1")
		}
		return inner(ctx, cmd)
	}
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if !strings.Contains(f.logs(d), "git is not installed on this server (macOS: xcode-select --install") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if f.ex.ran(" fetch ") || f.ex.ran("git -c init.defaultBranch") {
		t.Error("git was started although the server has none that works")
	}
}

// fakeReporter records what the engine tells the git host.
type fakeReporter struct {
	mu     sync.Mutex
	states []string
	fail   bool
}

func (f *fakeReporter) Report(_ *store.Resource, _ *store.Deployment, sha, state string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = append(f.states, sha[:7]+" "+state)
	if f.fail {
		return errors.New("GitHub does not accept the token")
	}
	return nil
}

// await waits until the reports are want, and fails the test where they are not within ten seconds.
func (f *fakeReporter) await(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.seen() != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := f.seen(); got != want {
		t.Fatalf("reported %q, want %q", got, want)
	}
}

func (f *fakeReporter) seen() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.states, ", ")
}

// The git host hears that a commit is being deployed once it is checked out, and then how that
// ended; a failure to tell it lands in the deployment's log and changes nothing else.
func TestDeploymentsAreReportedToTheGitHost(t *testing.T) {
	f := newFixture(t)
	rep := &fakeReporter{}
	f.e.Reporter = rep
	r := f.gitApp(docker.AppConfig{BuildPack: "dockerfile"}, nil)
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	rep.await(t, "0123456 pending, 0123456 success")

	rep.mu.Lock()
	rep.fail, rep.states = true, nil
	rep.mu.Unlock()
	d, err = f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	rep.await(t, "0123456 pending, 0123456 success")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(f.logs(d), "the result could not be reported") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := f.logs(d)
	for _, want := range []string{"could not be reported to the git host: GitHub does not accept the token", "the result could not be reported"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log misses %q:\n%s", want, logs)
		}
	}
}
