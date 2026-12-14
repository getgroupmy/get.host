package deploy

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
)

func TestRestingStatus(t *testing.T) {
	for _, c := range []struct{ observed, before, want string }{
		{"exited", "stopped", "stopped"},  // stopped on purpose: still down, as intended
		{"unknown", "stopped", "stopped"}, // … and a server that does not answer changes nothing about that
		{"stopped", "stopped", "stopped"},
		{"running", "stopped", "running"}, // somebody started it
		{"degraded", "stopped", "degraded"},
		{"restarting", "stopped", "restarting"},
		{"exited", "running", "exited"}, // went down by itself
		{"exited", "", "exited"},
		{"exited", "unknown", "exited"},
		{"exited", "exited", "exited"},
		{"unknown", "running", "unknown"},
		{"stopped", "running", "stopped"}, // no container left at all
	} {
		if got := RestingStatus(c.observed, c.before); got != c.want {
			t.Errorf("RestingStatus(%q, %q) = %q, want %q", c.observed, c.before, got, c.want)
		}
	}
}

// containers answers "docker ps" with the state the test sets, and lets "docker stop" and
// "docker start" change it as Docker would.
type containers struct {
	mu    sync.Mutex
	state string // of the resource's only container: "running", "exited" …
	note  string
	fail  map[string]error // by action: the command fails
}

func (c *containers) set(state, note string) {
	c.mu.Lock()
	c.state, c.note = state, note
	c.mu.Unlock()
}

func (f *fixture) containers(state, note string) *containers {
	c := &containers{state: state, note: note, fail: map[string]error{}}
	f.ex.mu.Lock()
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case cmd == docker.PSCommand:
			if c.state == "" {
				return "", c.fail["ps"]
			}
			return f.db.UUID + "||" + c.state + "|" + c.note + "\n", c.fail["ps"]
		case cmd == docker.ActionCommand(f.db.UUID, "stop"):
			if err := c.fail["stop"]; err != nil {
				return "", err
			}
			if c.state == "running" {
				c.state, c.note = "exited", "Exited (137) 1 second ago"
			}
		case cmd == docker.ActionCommand(f.db.UUID, "start"):
			if err := c.fail["start"]; err != nil {
				return "", err
			}
			c.state, c.note = "running", "Up 1 second"
		}
		return "", nil
	}
	f.ex.mu.Unlock()
	return c
}

func (f *fixture) resourceStatus() string {
	f.t.Helper()
	cur, err := f.st.ResourceByID(f.db.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return cur.Status
}

// The Stop button leaves a resource "stopped": its containers are down because that was asked
// for. "exited" is for containers that went down by themselves.
func TestStopLeavesTheResourceStopped(t *testing.T) {
	for _, note := range []string{"Exited (137) 1 second ago", "Exited (0) 1 second ago", "Exited (143) 1 second ago"} {
		f := newFixture(t)
		c := f.containers("running", "Up 2 hours")
		f.st.SetResourceStatus(f.db.ID, "running")
		c.mu.Lock()
		inner := f.ex.handle
		c.mu.Unlock()
		f.ex.mu.Lock()
		f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
			out, err := inner(ctx, cmd)
			if cmd == docker.ActionCommand(f.db.UUID, "stop") {
				c.set("exited", note)
			}
			return out, err
		}
		f.ex.mu.Unlock()
		if _, err := f.e.Action(context.Background(), f.db, "stop"); err != nil {
			t.Fatal(err)
		}
		if got := f.resourceStatus(); got != "stopped" {
			t.Errorf("after a stop that ended with %q the status is %q, want stopped", note, got)
		}
	}
}

func TestStopOfWhatAlreadyWentDownIsAStopToo(t *testing.T) {
	f := newFixture(t)
	f.containers("exited", "Exited (1) 3 minutes ago")
	f.st.SetResourceStatus(f.db.ID, "exited")
	if _, err := f.e.Action(context.Background(), f.db, "stop"); err != nil {
		t.Fatal(err)
	}
	if got := f.resourceStatus(); got != "stopped" {
		t.Errorf("status %q, want stopped", got)
	}
}

// A stop that did not work says nothing about what the user wanted to be true.
func TestFailedStopIsNotAStop(t *testing.T) {
	f := newFixture(t)
	c := f.containers("running", "Up 2 hours")
	f.st.SetResourceStatus(f.db.ID, "running")
	c.fail["stop"] = errors.New("cannot stop container: permission denied")
	if _, err := f.e.Action(context.Background(), f.db, "stop"); err == nil {
		t.Fatal("the failed stop was reported as done")
	}
	if got := f.resourceStatus(); got != "running" {
		t.Errorf("status %q after a stop that failed, want running", got)
	}

	// … and one that leaves a container running is not called stopped either
	f = newFixture(t)
	c = f.containers("running", "Up 2 hours")
	f.st.SetResourceStatus(f.db.ID, "running")
	f.ex.mu.Lock()
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if cmd == docker.ActionCommand(f.db.UUID, "stop") {
			return "", nil // answers "done", but the container is still there
		}
		return inner(ctx, cmd)
	}
	f.ex.mu.Unlock()
	_ = c
	if _, err := f.e.Action(context.Background(), f.db, "stop"); err != nil {
		t.Fatal(err)
	}
	if got := f.resourceStatus(); got != "running" {
		t.Errorf("status %q although the container still runs", got)
	}
}

// Starting brings the truth back: what runs is running, what falls over again has exited.
func TestStartAfterAStop(t *testing.T) {
	f := newFixture(t)
	c := f.containers("running", "Up 2 hours")
	if _, err := f.e.Action(context.Background(), f.db, "stop"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Action(context.Background(), f.db, "start"); err != nil {
		t.Fatal(err)
	}
	if got := f.resourceStatus(); got != "running" {
		t.Fatalf("status %q after start, want running", got)
	}

	// stopped, started — and the container falls over at once: that is not "stopped"
	if _, err := f.e.Action(context.Background(), f.db, "stop"); err != nil {
		t.Fatal(err)
	}
	f.ex.mu.Lock()
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		out, err := inner(ctx, cmd)
		if cmd == docker.ActionCommand(f.db.UUID, "start") {
			c.set("exited", "Exited (1) Less than a second ago")
		}
		return out, err
	}
	f.ex.mu.Unlock()
	if _, err := f.e.Action(context.Background(), f.db, "start"); err != nil {
		t.Fatal(err)
	}
	if got := f.resourceStatus(); got != "exited" {
		t.Errorf("status %q for a container that fell over after start, want exited", got)
	}
}

// A deployment that fails without bringing anything up leaves a stopped resource stopped; one
// that was running and is down afterwards has exited.
func TestFailedDeploymentKeepsAStoppedResourceStopped(t *testing.T) {
	for _, c := range []struct{ before, want string }{{"stopped", "stopped"}, {"running", "exited"}} {
		f := newFixture(t)
		f.st.SetResourceStatus(f.db.ID, c.before)
		f.ex.mu.Lock()
		f.ex.handle = func(_ context.Context, cmd string) (string, error) {
			switch {
			case cmd == docker.PSCommand:
				return f.db.UUID + "||exited|Exited (1) 5 minutes ago\n", nil
			case strings.HasPrefix(cmd, "docker pull"):
				return "", errors.New("pull access denied")
			}
			return "", nil
		}
		f.ex.mu.Unlock()
		f.start()
		d, err := f.e.Enqueue(f.db, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "failed")
		// the deployment's result is visible a moment before the resource's status
		for deadline := time.Now().Add(5 * time.Second); f.resourceStatus() == "deploying" && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		if got := f.resourceStatus(); got != c.want {
			t.Errorf("a resource that was %s is %q after a failed deployment, want %s\n%s", c.before, got, c.want, f.logs(d))
		}
	}
}

// Docker is installed by a package manager, and two of them at once fight over their lock.
func TestInstallDockerOnceAtATime(t *testing.T) {
	f := newFixture(t)
	sv, err := f.st.ServerByID(f.db.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := f.blockOn("get.docker.com")
	first := make(chan error, 1)
	go func() { first <- f.e.InstallDocker(context.Background(), sv, io.Discard) }()
	f.reached(entered, "get.docker.com")
	if err := f.e.InstallDocker(context.Background(), sv, io.Discard); !errors.Is(err, ErrInstalling) {
		t.Errorf("a second installation next to the first: %v, want ErrInstalling", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	// once it is over, it can be asked for again
	if err := f.e.InstallDocker(context.Background(), sv, io.Discard); err != nil {
		t.Errorf("after the first installation finished: %v", err)
	}
}

// A check that is interrupted has learned nothing about the server and writes nothing down.
func TestInterruptedCheckRecordsNothing(t *testing.T) {
	f := newFixture(t)
	sv, err := f.st.ServerByID(f.db.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	f.st.SetServerStatus(sv.ID, "ready", "29.0.0")
	f.st.SetProxyStatus(sv.ID, "running")
	for _, at := range []string{"uname -sm", "docker version"} {
		entered, release := f.blockOn(at)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan ServerCheck, 1)
		go func() { done <- f.e.CheckServer(ctx, sv) }()
		f.reached(entered, at)
		cancel()
		res := <-done
		close(release)
		if res.Error == "" {
			t.Errorf("interrupted at %q: the check reports no error", at)
		}
		cur, _ := f.st.ServerByID(sv.ID)
		if cur.Status != "ready" || cur.DockerVersion != "29.0.0" || cur.ProxyStatus != "running" {
			t.Errorf("interrupted at %q: recorded status %q, docker %q, proxy %q", at, cur.Status, cur.DockerVersion, cur.ProxyStatus)
		}
		f.ex.mu.Lock()
		f.ex.handle = healthyDocker(f.db.UUID)
		f.ex.mu.Unlock()
	}
	// a check that runs to its end does write down what it finds
	f.ex.mu.Lock()
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		if cmd == "uname -sm" {
			return "", errors.New("ssh: connect to host 203.0.113.9 port 22: connection refused")
		}
		return "", nil
	}
	f.ex.mu.Unlock()
	f.e.CheckServer(context.Background(), sv)
	if cur, _ := f.st.ServerByID(sv.ID); cur.Status != "unreachable" {
		t.Errorf("a server that does not answer is recorded as %q", cur.Status)
	}
}

// A backup is forgotten only together with its file.
func TestBackupRecordGoesOnlyWithItsFile(t *testing.T) {
	f := newFixture(t)
	b, err := f.st.CreateBackup(f.db.ID, "pg-20260101-000000.sql.gz")
	if err != nil {
		t.Fatal(err)
	}
	f.st.FinishBackup(b.ID, "success", "", 10)
	refuse := errors.New("ssh: connect to host 203.0.113.9 port 22: connection refused")
	f.ex.mu.Lock()
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		if strings.HasPrefix(cmd, "rm -f ") {
			return "", refuse
		}
		return "", nil
	}
	f.ex.mu.Unlock()
	if err := f.e.DeleteBackupFile(f.db, b); err == nil {
		t.Error("a file that could not be removed is reported as removed")
	}
	f.ex.mu.Lock()
	f.ex.handle = healthyDocker(f.db.UUID)
	f.ex.mu.Unlock()
	if err := f.e.DeleteBackupFile(f.db, b); err != nil {
		t.Errorf("removing the file: %v", err)
	}
	if !f.ex.ran("rm -f '/srv/gethost/backups/" + f.db.UUID + "/pg-20260101-000000.sql.gz'") {
		t.Errorf("the file was not removed where it lies: %v", f.ex.cmds)
	}
}

// What Validate reports about the tools of a server.
func TestCheckServerReportsTheBuildTools(t *testing.T) {
	f := newFixture(t)
	sv, err := f.st.ServerByID(f.db.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	world := map[string]string{
		"uname -sm": "Darwin arm64",
		"docker version --format '{{.Server.Version}}'": "29.1.2",
		"docker compose version --short 2>/dev/null":    "5.7.1",
		"docker buildx version 2>/dev/null":             "github.com/docker/buildx v0.39.0 0a1b2c3d",
		docker.HasGit:                                   "",
	}
	f.ex.mu.Lock()
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		if out, ok := world[cmd]; ok {
			return out + "\n", nil
		}
		return "", errors.New("exit status 127")
	}
	f.ex.mu.Unlock()
	res := f.e.CheckServer(context.Background(), sv)
	if res.OS != "Darwin" || res.Arch != "arm64" || res.DockerVersion != "29.1.2" || res.Compose != "5.7.1" || res.Buildx != "v0.39.0" || !res.Git || res.Nixpacks || res.Error != "" {
		t.Errorf("%+v", res)
	}
	// a Mac whose git is only Apple's stand-in (HasGit fails), and a Docker without the buildx plugin
	delete(world, docker.HasGit)
	delete(world, "docker buildx version 2>/dev/null")
	res = f.e.CheckServer(context.Background(), sv)
	if res.Git || res.Buildx != "" || res.DockerVersion != "29.1.2" || res.Error != "" {
		t.Errorf("%+v", res)
	}
	if f.ex.ran("command -v git") && !f.ex.ran(docker.HasGit) {
		t.Error("git is looked for by name only: on a Mac that finds Apple's stand-in, which opens an installer window")
	}
}
