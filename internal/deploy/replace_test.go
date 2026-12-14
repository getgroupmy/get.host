package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

// answer puts answers of its own in front of the fixture's Docker: h says what a command prints, and
// whether it knows the command at all.
func (f *fixture) answer(h func(cmd string) (out string, known bool, err error)) {
	f.ex.mu.Lock()
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if out, known, err := h(cmd); known {
			return out, err
		}
		return inner(ctx, cmd)
	}
	f.ex.mu.Unlock()
}

// exact returns the position of the first command that is exactly cmd, or -1.
func (f *fakeExec) exact(cmd string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.cmds {
		if c == cmd {
			return i
		}
	}
	return -1
}

func (f *fixture) phase(d *store.Deployment) string {
	f.t.Helper()
	cur, err := f.st.DeploymentByID(d.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return cur.Phase
}

func (f *fixture) image(d *store.Deployment) string {
	f.t.Helper()
	cur, err := f.st.DeploymentByID(d.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return cur.Image
}

func (f *fixture) hasLog(d *store.Deployment, wants ...string) {
	f.t.Helper()
	logs := f.logs(d)
	for _, want := range wants {
		if !strings.Contains(logs, want) {
			f.t.Errorf("the log misses %q:\n%s", want, logs)
		}
	}
}

// ---------------- databases: the running container is set aside, not removed ----------------

// dbNames returns the quoted names of the database's container and of the one that is set aside.
func (f *fixture) dbNames() (name, aside string) {
	return q(docker.ContainerName(f.db.UUID)), q(docker.AsideName(f.db.UUID))
}

// The running container is stopped and kept under another name until the new one accepts
// connections. Only then is it removed.
func TestDatabaseContainerIsKeptUntilTheNewOneIsReady(t *testing.T) {
	f := newFixture(t)
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "success")
	name, aside := f.dbNames()
	stop := f.ex.exact("docker stop -t 60 " + name + " >/dev/null")
	rename := f.ex.exact("docker rename " + name + " " + aside)
	run := f.ex.step("docker run -d --name " + name)
	ready := f.ex.step("{{.State.Status}}|")
	remove := f.ex.exact("docker rm -f -v " + aside + " >/dev/null")
	if !(stop >= 0 && stop < rename && rename < run && run < ready && ready < remove) {
		t.Fatalf("order: stop %d, set aside %d, start %d, ready %d, remove the previous one %d\n%s",
			stop, rename, run, ready, remove, strings.Join(f.ex.cmds, "\n"))
	}
	if got := f.phase(d); got != store.PhaseSwitched {
		t.Errorf("phase %q after a deployment that succeeded", got)
	}
	if f.ex.ran("docker rename " + aside) {
		t.Error("the previous container was put back after a deployment that succeeded")
	}
	f.hasLog(d, "It is kept until the new one accepts connections", "Database is ready.")
}

// Docker refuses to start the new container (a port that is taken, a version that does not exist):
// the previous one gets its name back and runs again.
func TestDatabaseThatCannotStartWithNewSettingsKeepsItsContainer(t *testing.T) {
	f := newFixture(t)
	name, aside := f.dbNames()
	f.answer(func(cmd string) (string, bool, error) {
		if strings.HasPrefix(cmd, "docker run -d --name "+name) {
			return "docker: Error response from daemon: port is already allocated.\n", true, errors.New("exit status 125")
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "failed")
	if !f.databaseBack() {
		t.Errorf("the previous container was not put back\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker rm -f -v " + aside) {
		t.Error("the previous container was removed although the new one never started")
	}
	if got := f.phase(d); got != store.PhaseRollout {
		t.Errorf("phase %q: the new container never took over", got)
	}
	f.hasLog(d, "port is already allocated", "Putting the previous container back.", "so the previous container runs again")
}

// The new container starts, but never accepts connections.
func TestDatabaseThatNeverBecomesReadyKeepsItsContainer(t *testing.T) {
	f := newFixture(t)
	_, aside := f.dbNames()
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, "{{.State.Status}}|") {
			return "exited|none|0|1\n", true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "failed")
	run, back := f.ex.step("docker run -d --name "), f.ex.exact(docker.PutBack(f.db.UUID, true))
	if run < 0 || back < run {
		t.Fatalf("started (%d), then put back (%d)\n%s", run, back, strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker rm -f -v " + aside) {
		t.Error("the previous container was removed although the new one never became ready")
	}
	f.hasLog(d, "The database did not become ready", "the container exited during startup (exit code 1) — the previous container runs again")
}

// A database that is deployed for the first time has no container to fall back on.
func TestFirstDatabaseContainer(t *testing.T) {
	first := func(t *testing.T) *fixture {
		f := newFixture(t)
		name := docker.ContainerName(f.db.UUID)
		f.answer(func(cmd string) (string, bool, error) {
			if cmd == docker.ContainerExists(name) || cmd == docker.ContainerRunning(name) {
				return "", true, nil
			}
			return "", false, nil
		})
		return f
	}
	t.Run("starts", func(t *testing.T) {
		f := first(t)
		f.start()
		d, _ := f.e.Enqueue(f.db, "manual", "", "")
		f.waitStatus(d, "success")
		if !f.databaseStarted() || f.ex.ran("docker stop -t 60") || f.ex.ran("docker rename") || f.ex.ran("docker rm -f -v") {
			t.Errorf("there was nothing to stop, set aside or remove\n%s", strings.Join(f.ex.cmds, "\n"))
		}
	})
	t.Run("refused by Docker", func(t *testing.T) {
		f := first(t)
		name, _ := f.dbNames()
		f.answer(func(cmd string) (string, bool, error) {
			if strings.HasPrefix(cmd, "docker run -d --name "+name) {
				return "", true, errors.New("exit status 125")
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(f.db, "manual", "", "")
		f.waitStatus(d, "failed")
		if f.ex.exact("docker rm -f -v "+name+" >/dev/null 2>&1") < 0 || f.ex.ran("docker rename") {
			t.Errorf("what Docker created but could not start is removed, and nothing else\n%s", strings.Join(f.ex.cmds, "\n"))
		}
		f.hasLog(d, "fix the settings and deploy again")
	})
	t.Run("never ready", func(t *testing.T) {
		f := first(t)
		name, _ := f.dbNames()
		f.answer(func(cmd string) (string, bool, error) {
			if strings.Contains(cmd, "{{.State.Status}}|") {
				return "exited|none|0|1\n", true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(f.db, "manual", "", "")
		f.waitStatus(d, "failed")
		if f.ex.ran("docker rm -f -v "+name) || f.ex.ran("docker rename") {
			t.Errorf("the container stays, for its log\n%s", strings.Join(f.ex.cmds, "\n"))
		}
	})
}

// Docker cannot say whether the database has a container: nothing is touched.
func TestDatabaseIsNotTouchedWhenDockerCannotBeAsked(t *testing.T) {
	f := newFixture(t)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == docker.ContainerExists(docker.ContainerName(f.db.UUID)) {
			return "Cannot connect to the Docker daemon\n", true, errors.New("exit status 1")
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "failed")
	if f.ex.ran("docker stop") || f.ex.ran("docker rename") || f.ex.ran("docker run -d") {
		t.Errorf("containers were touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if got := f.phase(d); got != "" {
		t.Errorf("phase %q although no container was touched", got)
	}
	f.hasLog(d, "could not ask Docker about container")
}

// A database that was stopped is replaced like a running one — but a deployment that fails leaves
// it stopped: it puts back what was there.
func TestFailedDeploymentDoesNotStartAStoppedDatabase(t *testing.T) {
	f := newFixture(t)
	name, _ := f.dbNames()
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == docker.ContainerRunning(docker.ContainerName(f.db.UUID)):
			return "", true, nil
		case strings.HasPrefix(cmd, "docker run -d --name "+name):
			return "", true, errors.New("exit status 125")
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "failed")
	if f.ex.exact(docker.PutBack(f.db.UUID, false)) < 0 || f.databaseBack() || f.ex.ran("docker start ") {
		t.Errorf("the container is put back, and not started\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "Setting the stopped postgresql container aside", "(stopped, as it was)")
}

// asideLeft makes Docker report a container that an earlier replacement left set aside, for as
// long as it is neither removed nor given its name back.
func (f *fixture) asideLeft() {
	name, aside := f.dbNames()
	f.answer(func(cmd string) (string, bool, error) {
		if cmd != docker.ContainerExists(docker.AsideName(f.db.UUID)) {
			return "", false, nil
		}
		if f.ex.ran("docker rm -f -v "+aside) || f.ex.ran("docker rename "+aside+" "+name) {
			return "", true, nil
		}
		return "5e7a51de\n", true, nil
	})
}

// earlier records a deployment of the database that got as far as the given phase.
func (f *fixture) earlier(phase, status string) *store.Deployment {
	f.t.Helper()
	d, err := f.st.CreateDeployment(f.db.ID, "manual", "", "")
	if err != nil {
		f.t.Fatal(err)
	}
	f.st.StartDeployment(d.ID)
	if phase != "" {
		if err := f.st.SetDeploymentPhase(d.ID, phase); err != nil {
			f.t.Fatal(err)
		}
	}
	f.st.FinishDeployment(d.ID, status)
	return d
}

// A replacement can leave a container set aside: its last step failed, or GET.host died. The next
// deployment settles that before it touches anything — which way depends on whether the container
// that has the name now had proven itself.
func TestDeploymentSettlesAContainerLeftSetAside(t *testing.T) {
	t.Run("the new container never proved itself", func(t *testing.T) {
		f := newFixture(t)
		f.earlier(store.PhaseRollout, "failed")
		f.asideLeft()
		f.start()
		d, _ := f.e.Enqueue(f.db, "manual", "", "")
		f.waitStatus(d, "success")
		name, _ := f.dbNames()
		back, stop := f.ex.exact(docker.PutBack(f.db.UUID, false)+" 2>&1"), f.ex.exact("docker stop -t 60 "+name+" >/dev/null")
		if back < 0 || stop < back {
			t.Fatalf("put back (%d) before the replacement begins (%d)\n%s", back, stop, strings.Join(f.ex.cmds, "\n"))
		}
		f.hasLog(d, "Before the start: put the previous container back in place of one that never became ready.")
	})
	for _, last := range []string{"", "a later deployment that touched nothing"} {
		t.Run("the new container had taken over "+last, func(t *testing.T) {
			f := newFixture(t)
			f.earlier(store.PhaseSwitched, "success")
			if last != "" {
				f.earlier("", "failed")
			}
			f.asideLeft()
			f.start()
			d, _ := f.e.Enqueue(f.db, "manual", "", "")
			f.waitStatus(d, "success")
			name, aside := f.dbNames()
			gone, stop := f.ex.exact("docker rm -f -v "+aside+" 2>&1 >/dev/null"), f.ex.exact("docker stop -t 60 "+name+" >/dev/null")
			if gone < 0 || stop < gone {
				t.Fatalf("removed (%d) before the replacement begins (%d)\n%s", gone, stop, strings.Join(f.ex.cmds, "\n"))
			}
			if f.ex.exact(docker.PutBack(f.db.UUID, false)+" 2>&1") >= 0 {
				t.Error("a container that had been replaced for good was put back")
			}
			f.hasLog(d, "Before the start: removed the previous container, which was still there.")
		})
	}
}

// GET.host died after the previous container had been set aside and before the new one had proven
// itself: the new one goes, the previous one has its name back and runs.
func TestInterruptedDatabaseSwapPutsThePreviousContainerBack(t *testing.T) {
	f := newFixture(t)
	d, _ := f.dbInterrupted("exited", "running")
	f.asideLeft()
	f.start()
	f.waitStatus(d, "failed")
	f.free(f.db)
	name, _ := f.dbNames()
	back, start := f.ex.exact(docker.PutBack(f.db.UUID, false)+" 2>&1"), f.ex.step("docker start "+name)
	if back < 0 || start < back {
		t.Fatalf("put back (%d), then started (%d)\n%s", back, start, strings.Join(f.ex.cmds, "\n"))
	}
	if len(f.deployments(f.db)) != 1 {
		t.Error("the database was deployed again although its previous container was there")
	}
	f.hasLog(d, "put the previous container back in place of one that never became ready", "started the database again")
}

// GET.host died after the new container had proven itself: only the previous one was left to remove.
func TestInterruptedDatabaseSwitchRemovesThePreviousContainer(t *testing.T) {
	f := newFixture(t)
	d, _ := f.dbInterrupted("running")
	if err := f.st.SetDeploymentPhase(d.ID, store.PhaseSwitched); err != nil {
		t.Fatal(err)
	}
	f.asideLeft()
	f.start()
	f.waitStatus(d, "success")
	f.free(f.db)
	_, aside := f.dbNames()
	if f.ex.exact("docker rm -f -v "+aside+" 2>&1 >/dev/null") < 0 || f.ex.ran("docker rename") || f.ex.ran("docker start ") {
		t.Errorf("the previous container is removed, and nothing else happens\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// Start, stop and restart find the containers of a database by label, and a container that was set
// aside carries that label too. It is settled first: two containers of one database never run.
func TestActionSettlesAContainerLeftSetAside(t *testing.T) {
	t.Run("put back", func(t *testing.T) {
		f := newFixture(t)
		f.earlier(store.PhaseRollout, "failed")
		f.asideLeft()
		if _, err := f.e.Action(context.Background(), f.db, "start"); err != nil {
			t.Fatal(err)
		}
		back, act := f.ex.exact(docker.PutBack(f.db.UUID, false)+" 2>&1"), f.ex.exact(docker.ActionCommand(f.db.UUID, "start"))
		if back < 0 || act < back {
			t.Fatalf("put back (%d) before the start (%d)\n%s", back, act, strings.Join(f.ex.cmds, "\n"))
		}
	})
	t.Run("removed", func(t *testing.T) {
		f := newFixture(t)
		f.earlier(store.PhaseSwitched, "success")
		f.asideLeft()
		if _, err := f.e.Action(context.Background(), f.db, "restart"); err != nil {
			t.Fatal(err)
		}
		_, aside := f.dbNames()
		gone, act := f.ex.exact("docker rm -f -v "+aside+" 2>&1 >/dev/null"), f.ex.exact(docker.ActionCommand(f.db.UUID, "restart"))
		if gone < 0 || act < gone {
			t.Fatalf("removed (%d) before the restart (%d)\n%s", gone, act, strings.Join(f.ex.cmds, "\n"))
		}
	})
	t.Run("not settled, so nothing is started", func(t *testing.T) {
		f := newFixture(t)
		f.asideLeft()
		f.answer(func(cmd string) (string, bool, error) {
			if cmd == docker.PutBack(f.db.UUID, false)+" 2>&1" {
				return "Error response from daemon: conflict\n", true, errors.New("exit status 1")
			}
			return "", false, nil
		})
		_, err := f.e.Action(context.Background(), f.db, "start")
		if err == nil || !strings.Contains(err.Error(), "could not put the previous container") {
			t.Fatalf("got %v", err)
		}
		if f.ex.exact(docker.ActionCommand(f.db.UUID, "start")) >= 0 {
			t.Error("the containers were started although one of them is a leftover")
		}
	})
}

// Redis and Valkey are stopped for a restore. A stop that fails changes nothing — and the database
// is started again, also when Docker goes on stopping it although the command was cut off.
func TestRestoreThatCannotStopTheDatabaseStartsItAgain(t *testing.T) {
	f := newFixture(t)
	cfg, _ := json.Marshal(docker.DatabaseConfig{Engine: "redis", Password: "redis-pass-word"})
	p, err := f.st.Projects()
	if err != nil || len(p) == 0 {
		t.Fatal("no project", err)
	}
	r, err := f.st.CreateResource(&store.Resource{EnvironmentID: p[0].Environments[0].ID, ServerID: f.db.ServerID, Kind: store.KindDatabase, Name: "cache", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	name := q(docker.ContainerName(r.UUID))
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == "docker stop -t 60 "+name {
			return "", true, errors.New("signal: killed")
		}
		return "", false, nil
	})
	_, err = f.e.Restore(context.Background(), r, &store.Backup{Status: "success", Filename: "a" + docker.BackupExtension("redis")})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed, and it was started again") {
		t.Fatalf("got %v", err)
	}
	if f.ex.exact("docker stop -t 60 "+name+" >/dev/null 2>&1; docker start "+name+" >/dev/null") < 0 {
		t.Errorf("the database was not started again\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker run --rm -i --network none") {
		t.Error("the backup was loaded although the database could not be stopped")
	}
}

// A backup file is read to its end before the database is touched: except for PostgreSQL the
// engines cannot take back what they loaded from a file that turns out to be cut short.
func TestRestoreReadsTheBackupToItsEndFirst(t *testing.T) {
	f := newFixture(t)
	src := "/srv/gethost/backups/" + f.db.UUID + "/a.dump.gz"
	b := &store.Backup{Status: "success", Filename: "a.dump.gz"}
	if _, err := f.e.Restore(context.Background(), f.db, b); err != nil {
		t.Fatal(err)
	}
	check, load := f.ex.exact(docker.BackupIntact(src)), f.ex.step("pg_restore")
	if check < 0 || load < 0 || check > load {
		t.Fatalf("checked at %d, loaded at %d\n%s", check, load, strings.Join(f.ex.cmds, "\n"))
	}

	// a damaged file: nothing is loaded, and for Redis the database is not even stopped
	damaged := func(cmd string) (string, bool, error) {
		if strings.HasPrefix(cmd, "gunzip -t ") {
			return "gzip: unexpected end of file\n", true, errors.New("exit status 1")
		}
		return "", false, nil
	}
	f = newFixture(t)
	f.answer(damaged)
	_, err := f.e.Restore(context.Background(), f.db, b)
	if err == nil || !strings.Contains(err.Error(), "the backup file is damaged, so nothing was restored") {
		t.Fatalf("got %v", err)
	}
	if f.ex.ran("pg_restore") || f.ex.ran("docker exec") {
		t.Errorf("a damaged backup was loaded\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	f = newFixture(t)
	cfg, _ := json.Marshal(docker.DatabaseConfig{Engine: "redis", Password: "redis-pass-word"})
	p, err := f.st.Projects()
	if err != nil || len(p) == 0 {
		t.Fatal("no project", err)
	}
	r, err := f.st.CreateResource(&store.Resource{EnvironmentID: p[0].Environments[0].ID, ServerID: f.db.ServerID, Kind: store.KindDatabase, Name: "cache", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	f.answer(damaged)
	_, err = f.e.Restore(context.Background(), r, &store.Backup{Status: "success", Filename: "a" + docker.BackupExtension("redis")})
	if err == nil || !strings.Contains(err.Error(), "the backup file is damaged") {
		t.Fatalf("got %v", err)
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker run") {
		t.Errorf("the database was stopped for a backup that cannot be read\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// PostgreSQL loads a backup in one transaction, and every large object holds a lock until its end.
// Where that is more than the server allows, the restore fails with a hint only an administrator of
// PostgreSQL can read: the way out is added to it.
func TestRestoreExplainsTooManyLargeObjects(t *testing.T) {
	f := newFixture(t)
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, "pg_restore") {
			return "", true, errors.New("exit status 1: ERROR:  out of shared memory\nHINT:  You might need to increase \"max_locks_per_transaction\".")
		}
		return "", false, nil
	})
	_, err := f.e.Restore(context.Background(), f.db, &store.Backup{Status: "success", Filename: "a.dump.gz"})
	if err == nil || !strings.Contains(err.Error(), "out of shared memory") || !strings.Contains(err.Error(), "Nothing was changed.") ||
		!strings.Contains(err.Error(), "ALTER SYSTEM SET max_locks_per_transaction = 1024;") {
		t.Fatalf("got %v", err)
	}
	// any other failure is passed on as it is
	f = newFixture(t)
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, "pg_restore") {
			return "", true, errors.New("exit status 1: pg_restore: error: could not read from input file: end of file")
		}
		return "", false, nil
	})
	_, err = f.e.Restore(context.Background(), f.db, &store.Backup{Status: "success", Filename: "a.dump.gz"})
	if err == nil || strings.Contains(err.Error(), "large objects") {
		t.Fatalf("got %v", err)
	}
}

// ---------------- applications ----------------

// The stop of the previous container is cut off — the deployment is cancelled, the connection
// drops — and Docker goes on stopping it. It is started again once it is down: a start that arrives
// before that does nothing.
func TestStopThatWasCutOffFinishesBeforeTheStart(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", labels: `{}`}
	r := f.app(docker.AppConfig{Port: 80, Volumes: []string{"data:/data"}}, dock)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == "docker stop -t 30 old1 >/dev/null" {
			return "", true, errors.New("signal: killed")
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	if f.ex.exact("docker stop -t 30 old1 >/dev/null 2>&1; docker start old1 >/dev/null") < 0 {
		t.Errorf("the previous container was not started again after its stop\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker run -d --name") || f.ex.ran("docker create --name") {
		t.Error("a new container was started although the previous one could not be stopped")
	}
	f.hasLog(d, "could not stop the previous container")
}

// Every build gets a tag of its own: the same commit built again (other variables, another base
// image) is another image, and a rollback means one of them.
func TestEveryBuildHasItsOwnImage(t *testing.T) {
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Port: 3000}, nil)
	f.start()
	a, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(a, "success")
	b, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(b, "success")
	first, second := f.image(a), f.image(b)
	if want := "gh-" + r.UUID + ":0123456789ab-" + a.UUID[:8]; first != want {
		t.Errorf("image %q, want %q", first, want)
	}
	if first == second || !strings.HasSuffix(second, "-"+b.UUID[:8]) {
		t.Errorf("two builds of one commit share an image: %q and %q", first, second)
	}
	if !f.ex.ran("-t '"+first+"' ") || !f.ex.ran("-t '"+second+"' ") {
		t.Errorf("the builds were not tagged with these names\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// What is kept for rollbacks goes by the deployments, newest first. The age of an image says
// nothing: a build that came out of the cache is as old as the first build of its commit.
func TestPruneKeepsTheBuildsOfTheNewestDeployments(t *testing.T) {
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Port: 3000, KeepImages: 2}, nil)
	repo := "gh-" + r.UUID
	for _, old := range [][2]string{{"aaa", "success"}, {"bbb", "success"}, {"ccc", "failed"}} {
		d, err := f.st.CreateDeployment(r.ID, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.st.StartDeployment(d.ID)
		f.st.SetDeploymentImage(d.ID, repo+":"+old[0])
		f.st.FinishDeployment(d.ID, old[1])
	}
	d, _ := f.e.Enqueue(r, "manual", "", "") // nothing runs yet: the engine is started below
	current := repo + ":0123456789ab-" + d.UUID[:8]
	f.answer(func(cmd string) (string, bool, error) {
		if strings.HasPrefix(cmd, "docker images --format") {
			return strings.Join([]string{repo + ":aaa", repo + ":bbb", repo + ":ccc", repo + ":<none>", current}, "\n") + "\n", true, nil
		}
		return "", false, nil
	})
	f.start()
	f.waitStatus(d, "success")
	f.waitFor("the old builds to be removed", func() bool { return f.ex.ran("docker rmi '" + repo + ":ccc'") })
	for _, gone := range []string{"aaa", "ccc"} {
		if !f.ex.ran("docker rmi '" + repo + ":" + gone + "'") {
			t.Errorf("%s was kept", gone)
		}
	}
	for _, kept := range []string{repo + ":bbb", current, repo + ":<none>"} {
		if f.ex.ran("docker rmi '" + kept + "'") {
			t.Errorf("%s was removed", kept)
		}
	}
}

// The builds kept are those of the newest successful deployments, each counted once, together with
// the one that is succeeding right now.
func TestKeptImages(t *testing.T) {
	dep := func(status, image string) store.Deployment { return store.Deployment{Status: status, Image: image} }
	newestFirst := []store.Deployment{
		dep("running", "new"), // built, not yet answering
		dep("success", "b"),   // a rollback to the build below
		dep("success", "d"),
		dep("failed", "c"),
		dep("success", ""), // recorded no image
		dep("success", "b"),
		dep("cancelled", "x"),
		dep("success", "a"),
	}
	cases := []struct {
		keep    int
		current string
		want    string
	}{
		{1, "", "b"},
		{2, "", "b d"},
		{3, "", "a b d"},
		{4, "", "a b d"},
		{0, "", ""},
		{1, "new", "new"},
		{2, "new", "b new"},
		{3, "new", "b d new"},
		{2, "b", "b d"}, // the current one is one of them, not one more
	}
	for _, c := range cases {
		var got []string
		for image := range KeptImages(newestFirst, c.keep, c.current) {
			got = append(got, image)
		}
		sort.Strings(got)
		if strings.Join(got, " ") != c.want {
			t.Errorf("keep %d with %q succeeding: %q, want %q", c.keep, c.current, strings.Join(got, " "), c.want)
		}
	}
}

// A static site is served on port 80 whatever port is configured. A rollback starts no build that
// could tell it so: it goes by the build pack, or by what the image says about itself.
func TestRollbackOfAStaticSiteUsesThePortOfTheBuild(t *testing.T) {
	for _, pack := range []string{"static", "auto"} {
		f := newFixture(t)
		r := f.gitApp(docker.AppConfig{BuildPack: pack, Port: 3000, Domains: []string{"https://web.example.com"}},
			map[string]string{"/Dockerfile": pathMissing, "/package.json": pathMissing})
		f.answer(func(cmd string) (string, bool, error) {
			// what the build wrote into the image
			if strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}' 'gh-"+r.UUID+":") {
				return `{"` + docker.LabelPort + `":"80"}` + "\n", true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "success")
		if build := f.ex.command("docker build"); !strings.Contains(build, " --label '"+docker.LabelPort+"=80' ") {
			t.Errorf("%s: the build does not say which port it serves on: %s", pack, build)
		}

		back, _ := f.e.Enqueue(r, "rollback", "", d.UUID)
		f.waitStatus(back, "success")
		start := f.ex.command("docker create --name 'gh-" + r.UUID + "-" + back.UUID[:8] + "'")
		if !strings.Contains(start, "loadbalancer.server.url=http://gh-"+r.UUID+"-live:80'") {
			t.Errorf("%s: the rollback is routed to another port than the image serves on: %s", pack, start)
		}
		if env, _ := f.ex.file(back.UUID + ".env"); !strings.Contains(env, "PORT=80\n") {
			t.Errorf("%s: env of the rollback: %q", pack, env)
		}
		f.hasLog(back, "This build serves on port 80 (configured port 3000 ignored).")
	}

	// any other build serves on the configured port
	f := newFixture(t)
	r := f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Port: 3000, Domains: []string{"https://web.example.com"}}, nil)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	if build := f.ex.command("docker build"); strings.Contains(build, docker.LabelPort) {
		t.Errorf("a Dockerfile build was given a port: %s", build)
	}
	back, _ := f.e.Enqueue(r, "rollback", "", d.UUID)
	f.waitStatus(back, "success")
	if start := f.ex.command("docker create --name 'gh-" + r.UUID + "-" + back.UUID[:8] + "'"); !strings.Contains(start, "-live:3000'") {
		t.Errorf("rollback of a Dockerfile build: %s", start)
	}
}

// A branch is fetched by its full name. Given the bare name, git takes a tag of that name first.
func TestBranchIsFetchedByItsFullName(t *testing.T) {
	const url = "https://git.example.com/team/my%20site.git" // a percent sign must stay what it is
	fetch := func(depth, ref string) string {
		return "fetch --no-tags --force --depth " + depth + " -- '" + url + "' " + ref
	}
	checkout := func(branch, commit string) string {
		t.Helper()
		f := newFixture(t)
		r := f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Branch: branch, GitURL: url}, nil)
		f.start()
		d, err := f.e.Enqueue(r, "manual", commit, "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "success")
		cmd := f.ex.command("git -c init.defaultBranch=main init")
		if strings.Contains(cmd, "%!") {
			t.Errorf("the URL was read as a format: %s", cmd)
		}
		return cmd
	}

	cmd := checkout("v2", "")
	full, bare := strings.Index(cmd, " "+fetch("1", "'refs/heads/v2' 2>/dev/null || ")), strings.Index(cmd, " "+fetch("1", "'v2'; } && GIT_TERMINAL_PROMPT=0 "))
	if full < 0 || bare < full {
		t.Errorf("a branch is asked for by its full name (%d), then by the bare one (%d): %s", full, bare, cmd)
	}
	// what is named in full is asked for as it is
	cmd = checkout("refs/tags/v1.0", "")
	if !strings.Contains(cmd, fetch("1", "'refs/tags/v1.0' && ")) || strings.Contains(cmd, "refs/heads/") {
		t.Errorf("a full reference: %s", cmd)
	}
	if !strings.Contains(cmd, " -c credential.helper= checkout -q -f --detach FETCH_HEAD && ") {
		t.Errorf("what was fetched is checked out: %s", cmd)
	}
	// one commit: by its id, or else from the recent history of the branch
	const sha = "0123456789abcdef0123456789abcdef01234567"
	cmd = checkout("v2", sha)
	if !strings.Contains(cmd, fetch("1", sha+" 2>/dev/null || { ")) ||
		!strings.Contains(cmd, fetch("200", "'refs/heads/v2' 2>/dev/null || ")) || !strings.Contains(cmd, fetch("200", "'v2'; }; }")) {
		t.Errorf("a commit: %s", cmd)
	}
	if !strings.Contains(cmd, " -c credential.helper= checkout -q -f --detach "+sha+" && ") {
		t.Errorf("the commit is checked out: %s", cmd)
	}
}

// ---------------- compose ----------------

// Docker counts the restarts of a container for as long as nobody starts it by hand. A service that
// crashed a few times long ago, and has run since, does not fail a deployment that leaves it alone.
func TestComposeCountsOnlyRestartsSinceTheDeployment(t *testing.T) {
	deploy := func(w *composeWorld) (*fixture, *store.Deployment) {
		t.Helper()
		f := newFixture(t)
		w.model = twoServices
		w.image = "null"
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080}, w)
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d
	}
	// five restarts before, five now: nothing crashed
	f, d := deploy(&composeWorld{before: web1 + "|5\n", states: web1 + "|web|/gh-x-web-1|running|none|5|0\n"})
	f.waitStatus(d, "success")

	// three more since the deployment began
	f, d = deploy(&composeWorld{before: web1 + "|5\n", states: web1 + "|web|/gh-x-web-1|running|none|8|0\n"})
	f.waitStatus(d, "failed")
	f.hasLog(d, "service web: the container keeps crashing (restarted 3 times)")

	// a container that compose created anew has no earlier count
	f, d = deploy(&composeWorld{before: web1 + "|5\n", states: web2 + "|web|/gh-x-web-1|running|none|3|0\n"})
	f.waitStatus(d, "failed")

	// a count below the earlier one was reset by a start: it is taken as it is
	f, d = deploy(&composeWorld{before: web1 + "|5\n", states: web1 + "|web|/gh-x-web-1|running|none|1|0\n"})
	f.waitStatus(d, "success")
	f, d = deploy(&composeWorld{before: web1 + "|5\n", states: web1 + "|web|/gh-x-web-1|running|none|3|0\n"})
	f.waitStatus(d, "failed")
}

// An application that gives up because its database is still setting itself up is started again by
// Docker until the database answers. Next to other containers, such restarts are no crash while the
// others have their time. Found with Ghost and MySQL on a real server: Ghost had restarted three
// times within five seconds, the deployment was called failed, and Ghost ran ten seconds later.
func TestComposeServiceMayRestartWhileAnotherStarts(t *testing.T) {
	const db1 = "2026-03-01T08:00:00.4Z/gh-x-db-1"
	both := func(webStatus string, webRestarts int) string {
		return fmt.Sprintf("%s|web|/gh-x-web-1|%s|none|%d|0\n%s|db|/gh-x-db-1|running|none|0|0\n", web1, webStatus, webRestarts, db1)
	}
	deploy := func(grace time.Duration, statesAt func(look int) string) (*fixture, *store.Deployment, *composeWorld) {
		t.Helper()
		was := crashGrace
		crashGrace = grace
		t.Cleanup(func() { crashGrace = was })
		f := newFixture(t)
		w := &composeWorld{model: twoServices, image: "null", statesAt: statesAt}
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080}, w)
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d, w
	}
	const told, crashed = "Service web has restarted ", "service web: the container keeps crashing (restarted "

	// six restarts while the database starts, then it stays up: a success, and the log said what it saw
	f, d, _ := deploy(time.Hour, func(look int) string {
		if look <= 6 {
			return both([]string{"running", "restarting"}[look%2], look)
		}
		return both("running", 6)
	})
	f.waitStatus(d, "success")
	logs := f.logs(d)
	if strings.Count(logs, told) != 1 || !strings.Contains(logs, told+"3 times so far. It may be waiting for another service") ||
		!strings.Contains(logs, "only if it is still restarting 1h0m0s after the start") || strings.Contains(logs, crashed) {
		t.Errorf("the log says once that the service restarts, and how long that may go on:\n%s", logs)
	}
	if !f.ex.ran("docker logs --tail 15 'gh-x-web-1' 2>&1") {
		t.Errorf("the log shows what the restarting service printed\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// it never stops restarting: a failure once the others had their time, after the log said so
	const grace = 300 * time.Millisecond
	f, d, _ = deploy(grace, func(look int) string {
		if look == 4 {
			time.Sleep(grace) // their time is over when this look returns
		}
		return both("running", look)
	})
	f.waitStatus(d, "failed")
	logs = f.logs(d)
	if at, failed := strings.Index(logs, told+"3 times"), strings.Index(logs, crashed); at < 0 || failed < at {
		t.Errorf("the log says that the service restarts (%d) before it gives up on it (%d):\n%s", at, failed, logs)
	}

	// A restart that the first look after that time shows may have happened before its end: the
	// look takes its time here, and returns when the time is over. No crash, and the service stays up.
	f, d, _ = deploy(grace, func(look int) string {
		if look == 1 {
			return both("running", 3)
		}
		if look == 2 {
			time.Sleep(grace + 100*time.Millisecond)
		}
		return both("running", 4)
	})
	f.waitStatus(d, "success")
	if logs := f.logs(d); strings.Contains(logs, crashed) {
		t.Errorf("a restart from before the end of the time given counts as a crash:\n%s", logs)
	}

	// … the one after it happened later for certain: the look before the one that shows it was
	// taken after that time.
	f, d, w := deploy(grace, func(look int) string {
		if look == 2 {
			time.Sleep(grace + 100*time.Millisecond)
		}
		if look < 4 {
			return both("running", 3)
		}
		return both("running", 4)
	})
	f.waitStatus(d, "failed")
	f.hasLog(d, crashed+"4 times)")
	if n := w.looks.Load(); n != 4 {
		t.Errorf("given up at look %d, want 4", n)
	}

	// the only container of a project waits for no other: three restarts are a crash at first sight
	f, d, w = deploy(time.Hour, func(look int) string { return web1 + "|web|/gh-x-web-1|running|none|3|0\n" })
	f.waitStatus(d, "failed")
	f.hasLog(d, crashed+"3 times)")
	if n := w.looks.Load(); n != 1 || strings.Contains(f.logs(d), told) {
		t.Errorf("given up at look %d, want 1:\n%s", n, f.logs(d))
	}
	// a job that has ended is a container of the project too: what it prepared may be what was missing
	f, d, _ = deploy(time.Hour, func(look int) string {
		job := "2026-03-01T08:00:00.3Z/gh-x-migrate-1|migrate|/gh-x-migrate-1|exited|none|0|0\n"
		if look <= 3 {
			return job + web1 + fmt.Sprintf("|web|/gh-x-web-1|running|none|%d|0\n", look)
		}
		return job + web1 + "|web|/gh-x-web-1|running|none|3|0\n"
	})
	f.waitStatus(d, "success")
}

// Docker counts the restarts of a container from zero again when somebody starts it, and compose does
// that with a container that was stopped. What Docker says from then on has nothing of the count from
// before the deployment in it — also not once it has grown past that count. Taken off again there, the
// restarts of a container that crashes would drop back to none, and it would be waited for until the
// time for the whole project is over.
func TestARestartCountThatBeganAnewIsCountedInFull(t *testing.T) {
	const db1 = "2026-03-01T08:00:00.4Z/gh-x-db-1"
	const grace = 300 * time.Millisecond
	was := crashGrace
	crashGrace = grace
	t.Cleanup(func() { crashGrace = was })
	f := newFixture(t)
	// Nine restarts before this deployment. Started anew, the service restarts ten times while the
	// others have their time and three times after it, and stays down.
	w := &composeWorld{model: twoServices, image: "null", before: web1 + "|9\n" + db1 + "|0\n", statesAt: func(look int) string {
		if look == 12 {
			time.Sleep(grace)
		}
		return fmt.Sprintf("%s|web|/gh-x-web-1|restarting|none|%d|1\n%s|db|/gh-x-db-1|running|none|0|0\n", web1, min(look-1, 13), db1)
	}}
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080}, w)
	quick(t, 3*time.Second)
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	if logs := f.logs(d); !strings.Contains(logs, "service web: the container keeps crashing (restarted ") || strings.Contains(logs, "did not come up within") {
		t.Errorf("a service that never stops restarting was waited for until the time was over:\n%s", logs)
	}
}

// The rule itself, with the clock in hand.
func TestRestartsAreACrashOnlyAfterTheOthersHadTheirTime(t *testing.T) {
	start := time.Now()
	graceEnd := start.Add(2 * time.Minute)
	at := func(d time.Duration) time.Time { return start.Add(d) }

	alone := &restartWatch{}
	if alone.crashing(2, start, true, graceEnd) || !alone.crashing(3, at(time.Second), true, graceEnd) {
		t.Error("alone: three restarts are a crash, two are not")
	}

	w := &restartWatch{}
	for n, look := range []time.Duration{0, 2 * time.Second, 30 * time.Second, 119 * time.Second} {
		if w.crashing(3+n, at(look), false, graceEnd) {
			t.Errorf("next to others, restart %d seen after a look at %v is a crash", 3+n, look)
		}
	}
	// no new restart: time alone makes no crash of the old ones
	if w.crashing(6, at(10*time.Minute), false, graceEnd) {
		t.Error("restarts from the first two minutes are a crash ten minutes later")
	}
	// one more, after a look that was taken when the time was over
	if !w.crashing(7, at(2*time.Minute+time.Second), false, graceEnd) {
		t.Error("a restart after the others had their time is no crash")
	}
	// fewer than three never are
	few := &restartWatch{}
	if few.crashing(2, at(5*time.Minute), false, graceEnd) {
		t.Error("two restarts are a crash")
	}
	if !few.crashing(3, at(6*time.Minute), false, graceEnd) {
		t.Error("the third restart, long after the others had their time, is no crash")
	}
}

// A service for which the compose file names no restart policy would stay down after a restart of
// Docker or of the machine. Once the project is up, what still runs of such services is given the
// policy of every other container — never a service the file says anything about, or a job.
func TestComposeServicesWithoutRestartPolicyStartWithDocker(t *testing.T) {
	const update = "docker update --restart unless-stopped"
	deploy := func(model string, running string, fails error) (*fixture, *store.Deployment) {
		t.Helper()
		f := newFixture(t)
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080}, &composeWorld{model: model, image: "null"})
		f.answer(func(cmd string) (string, bool, error) {
			if strings.Contains(cmd, update) {
				return running, true, fails
			}
			return "", false, nil
		})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.waitStatus(d, "success")
		return f, d
	}
	const model = `{"services":{"web":{"image":"example/web:1","depends_on":{"migrate":{"condition":"service_completed_successfully"}}},` +
		`"worker":{"image":"example/web:1"},"migrate":{"image":"example/web:1"},"db":{"image":"postgres:17","restart":"always"},"cron":{"image":"example/web:1","restart":"no"}}}`

	// "worker" has ended by now (a job that nobody waits for): Docker lists only "web" as running
	f, d := deploy(model, "web\n", nil)
	cmd := f.ex.command(update)
	if !strings.HasPrefix(cmd, "for s in 'web' 'worker'; do ids=$(docker ps -q ") {
		t.Errorf("asked of the services without a policy that are no jobs, and of what runs: %s", cmd)
	}
	up, set := f.ex.lastStep("{{.State.Status}}|"), f.ex.step(update)
	if up < 0 || set < up {
		t.Errorf("the policy is set (%d) once the services are up (%d)\n%s", set, up, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, `The compose file names no restart policy for web: set to "unless-stopped"`)
	if strings.Contains(f.logs(d), "worker") {
		t.Errorf("a service that had ended is named as set:\n%s", f.logs(d))
	}

	// every service says what it wants: nothing is asked of Docker
	f, d = deploy(`{"services":{"web":{"image":"example/web:1","restart":"no"},"db":{"image":"postgres:17","restart":"always"}}}`, "", nil)
	if f.ex.ran(update) || strings.Contains(f.logs(d), "restart policy") {
		t.Errorf("a compose file that names its policies was touched:\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// Docker refuses: the services are up all the same, and the log says what that means
	f, d = deploy(oneService, "", errors.New("exit status 1: Error response from daemon: not supported"))
	f.hasLog(d, "WARNING: could not set a restart policy for web (exit status 1: Error response from daemon: not supported)")
}

// composeGitApp adds an application that brings its own compose file, on a server where it ran as
// a single container until now: previous lists that container as appDocker does.
func (f *fixture) composeGitApp(cfg docker.AppConfig, w *composeWorld, previous *appDocker) *store.Resource {
	f.t.Helper()
	cfg.BuildPack, cfg.ComposeService = "compose", "web"
	r := f.gitApp(cfg, nil)
	every := pollEvery
	pollEvery = time.Millisecond
	f.t.Cleanup(func() { pollEvery = every })
	ofApp := "--filter label=" + docker.LabelResource + "=" + r.UUID + " --filter label=" + docker.LabelDeploy
	w.files = f.ex.file
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == "docker ps -aq "+ofApp:
			return previous.old, true, nil
		case cmd == "docker ps -q "+ofApp:
			return previous.running, true, nil
		case cmd == "docker ps -q --filter label="+docker.LabelResource+"="+r.UUID+" --filter network="+docker.IngressNetwork:
			// what of the application is on the proxy's network: the previous container, if it is
			return strings.TrimSpace(previous.live + " " + w.inPlace), true, nil
		case strings.HasPrefix(cmd, "docker inspect -f '{{json .Config.Labels}}'"):
			return previous.labels, true, nil
		}
		return w.answer(cmd)
	})
	return r
}

const oneService = `{"services":{"web":{"image":"example/web:1"}}}`

// An application whose build pack is changed to compose still has its single container, which
// still answers for the domains. It goes once the services are up.
func TestSwitchToComposeRemovesThePreviousContainer(t *testing.T) {
	f := newFixture(t)
	prev := &appDocker{old: "old1", running: "old1"}
	r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &composeWorld{model: oneService}, prev)
	prev.labels = liveLabels(r.UUID, 80)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	up, look := f.ex.step(" up -d "), f.ex.lastStep("{{.State.Status}}|")
	gone := f.ex.exact("docker stop -t 15 old1 >/dev/null 2>&1; docker rm -f -v old1 >/dev/null")
	if up < 0 || look < up || gone < look {
		t.Fatalf("services started (%d) and up (%d), then the previous container goes (%d)\n%s", up, look, gone, strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker stop -t 30 old1") {
		t.Error("the previous container was stopped before the services were up, although the port is the same")
	}
	f.hasLog(d, "This application ran as a single container until now", "Removing the application's previous container")
}

// If the services do not come up, they go again and the single container keeps answering. Nothing of
// them stays: they would count as a part of the application that is down, and the next "Restart"
// would start them next to the previous container.
func TestSwitchToComposeThatFailsKeepsThePreviousContainer(t *testing.T) {
	f := newFixture(t)
	prev := &appDocker{old: "old1", running: "old1"}
	r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}},
		&composeWorld{model: oneService, states: web1 + "|web|/gh-x-web-1|exited|none|0|1\n"}, prev)
	prev.labels = liveLabels(r.UUID, 80)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	if f.ex.exact(removeServices(r)) < 0 {
		t.Errorf("the services were left next to the previous container\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker rm -f -v old1") || f.ex.ran("docker stop -t 15 old1") || f.ex.ran("docker stop -t 30 old1") {
		t.Error("the previous container was touched although the services never came up")
	}
	f.hasLog(d, "Removing the services again: the application's previous container keeps answering")
}

// removeServices and stopServices are what happens to the services of a move to compose that failed.
func removeServices(r *store.Resource) string {
	return `ids=$(docker ps -aq --filter label=` + docker.ComposeProjectLabel + `=gh-` + r.UUID + `); [ -z "$ids" ] || { docker stop -t 15 $ids >/dev/null 2>&1; docker rm -f -v $ids >/dev/null; }`
}

func stopServices(r *store.Resource) string {
	return `ids=$(docker ps -q --filter label=` + docker.ComposeProjectLabel + `=gh-` + r.UUID + `); [ -z "$ids" ] || docker stop -t 15 $ids >/dev/null`
}

// Services that were there before the deployment are not its to remove — and neither is anything
// when Docker could not tell what was there: they are stopped.
func TestSwitchToComposeThatFailsOnlyStopsServicesFromBefore(t *testing.T) {
	for name, w := range map[string]*composeWorld{
		"services from before": {model: oneService, before: web1 + "|0\n", states: web1 + "|web|/gh-x-web-1|exited|none|0|1\n"},
		"nobody knows":         {model: oneService, unlisted: true, states: web1 + "|web|/gh-x-web-1|exited|none|0|1\n"},
	} {
		f := newFixture(t)
		prev := &appDocker{old: "old1", running: "old1"}
		r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, w, prev)
		prev.labels = liveLabels(r.UUID, 80)
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "failed")
		if f.ex.exact(stopServices(r)) < 0 || f.ex.ran("docker rm -f -v $ids") {
			t.Errorf("%s: the services were not stopped, or were removed\n%s", name, strings.Join(f.ex.cmds, "\n"))
		}
		f.hasLog(d, "Stopping the services again: the application's previous container keeps answering")
	}
}

// An image that compose builds is built before any container is created, and looked at under the
// name compose gives it: a refused one changes nothing about what runs.
func TestComposeBuildsFirstAndRefusesBeforeAnythingChanges(t *testing.T) {
	const built = `{"services":{"web":{"build":{"context":"."}},"db":{"image":"postgres:17"}}}`
	for _, name := range []string{"-web", "_web"} { // what compose calls the image today, and what it called it before 2022
		f := newFixture(t)
		w := &composeWorld{model: built, named: map[string]string{}}
		r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, w, &appDocker{})
		image := "gh-" + r.UUID + name
		w.named[image] = `{"traefik.http.routers.x.rule":"Host(` + "`dash.example.com`" + `)"}`
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "failed")
		build, look := f.ex.step(" -f '/srv/gethost/apps/"+r.UUID+"/compose.override.yml' build"), f.ex.step("docker image inspect -f '{{json .Config.Labels}}' '"+image+"'")
		if build < 0 || look < build {
			t.Fatalf("%s: built (%d), then looked at (%d)\n%s", name, build, look, strings.Join(f.ex.cmds, "\n"))
		}
		if f.ex.ran(" create --remove-orphans") || f.ex.ran(" up -d ") || f.ex.ran("docker rm -f") {
			t.Errorf("%s: compose changed containers although the image was refused\n%s", name, strings.Join(f.ex.cmds, "\n"))
		}
		f.hasLog(d, "Building images", "image "+image+" brings its own rules for the proxy (labels traefik.http.routers.x.rule)")
	}

	// An image that is fine: built once, then the containers are created from what was looked at. One
	// under the older name is not the image of this build, whatever it says.
	f := newFixture(t)
	w := &composeWorld{model: built, named: map[string]string{}}
	r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, w, &appDocker{})
	w.named["gh-"+r.UUID+"-web"], w.named["gh-"+r.UUID+"_web"] = "null", `{"traefik.enable":"true"}`
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	build, create := f.ex.step("/compose.override.yml' build"), f.ex.step(" create --remove-orphans")
	if build < 0 || create < build || !strings.HasSuffix(f.ex.command(" create --remove-orphans"), " create --remove-orphans") {
		t.Errorf("built (%d), created (%d) with: %s", build, create, f.ex.command(" create --remove-orphans"))
	}

	// nothing to build: compose is not asked to
	f = newFixture(t)
	r = f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &composeWorld{model: oneService}, &appDocker{})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	if f.ex.ran("/compose.override.yml' build") {
		t.Errorf("compose was asked to build a project without a build section\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// Labels in the build section of a compose file are the compose file's as well: the image that
// GET.host builds from that section has them with its values. An image that was merely found on the
// server under the name is not known to have been built that way.
func TestComposeBuildSectionMayAddressTheProxy(t *testing.T) {
	const model = `{"services":{"web":{"build":{"context":".","labels":{"traefik.http.middlewares.login.basicauth.users":"me:hash"}}}}}`
	deploy := func(image string) (*fixture, *store.Deployment, string) {
		t.Helper()
		f := newFixture(t)
		w := &composeWorld{model: model, image: image, named: map[string]string{}}
		r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, w, &appDocker{})
		w.named["gh-"+r.UUID+"-web"] = image
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d, "gh-" + r.UUID + "-web"
	}
	f, d, _ := deploy(`{"traefik.http.middlewares.login.basicauth.users":"me:hash"}`)
	f.waitStatus(d, "success")
	if f.ex.step("/compose.override.yml' build") < 0 || f.ex.step(lookAtContainers) < 0 {
		t.Errorf("the image was not built by GET.host, or the containers were not looked at\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	// a label of the image's own next to it is refused as ever, and it is the only one named
	f, d, image := deploy(`{"traefik.http.middlewares.login.basicauth.users":"me:hash","traefik.http.routers.own.rule":"Host(` + "`dash.example.com`" + `)"}`)
	f.waitStatus(d, "failed")
	f.hasLog(d, "image "+image+" brings its own rules for the proxy (labels traefik.http.routers.own.rule)")
	if f.ex.ran(" create --remove-orphans") {
		t.Error("containers were created although the image was refused")
	}

	// a service is not built by GET.host: whatever stands under the name was only found there
	f = newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: model, image: `{"traefik.http.middlewares.login.basicauth.users":"somebody-else:hash"}`})
	f.start()
	d, err := f.e.Enqueue(r, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "failed")
	f.hasLog(d, "image of service web brings its own rules for the proxy (labels traefik.http.middlewares.login.basicauth.users)")
	if f.ex.ran(" up -d ") {
		t.Error("the containers were started although their image was refused")
	}
}

// A service with a build section, an image name and a pull policy that pulls whatever is there runs
// what the registry holds under the name, not the build: compose fetches it when it creates the
// containers. The labels of the build section say nothing about that image.
func TestComposeThatPullsOverItsBuildIsNotBelievedItsBuildLabels(t *testing.T) {
	const label = `{"traefik.http.middlewares.login.basicauth.users":"somebody-else:hash"}`
	for policy, pulls := range map[string]bool{
		"always": true, "refresh": true, "daily": true, "weekly": true, "every_12h": true,
		"": false, "missing": false, "if_not_present": false, "never": false, "build": false,
	} {
		model := `{"services":{"web":{"image":"example/web:1","pull_policy":"` + policy +
			`","build":{"context":".","labels":{"traefik.http.middlewares.login.basicauth.users":"me:hash"}}}}}`
		f := newFixture(t)
		r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}},
			&composeWorld{model: model, image: label, named: map[string]string{"example/web:1": label}}, &appDocker{})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !pulls {
			f.waitStatus(d, "success")
			continue
		}
		f.waitStatus(d, "failed")
		f.hasLog(d, "image example/web:1 brings its own rules for the proxy (labels traefik.http.middlewares.login.basicauth.users)")
		if f.ex.ran(" create --remove-orphans") || f.ex.ran(" up -d ") {
			t.Errorf("pull_policy %s: containers were made from an image that was refused\n%s", policy, strings.Join(f.ex.cmds, "\n"))
		}
	}
}

// Where an application comes from can be changed, and its older deployments stay what they were. A
// rollback goes by what the deployment ran: a build of this server is in no registry, and an image
// from a registry is fetched again when it is gone.
func TestRollbackGoesByWhatTheDeploymentRan(t *testing.T) {
	earlier := func(f *fixture, r *store.Resource, image string) *store.Deployment {
		t.Helper()
		d, err := f.st.CreateDeployment(r.ID, "test", "", "")
		if err != nil {
			t.Fatal(err)
		}
		f.st.StartDeployment(d.ID)
		f.st.SetDeploymentImage(d.ID, image)
		f.st.FinishDeployment(d.ID, "success")
		return d
	}
	gone := func(f *fixture, image string) {
		f.answer(func(cmd string) (string, bool, error) {
			if cmd == "docker image inspect '"+image+"' >/dev/null 2>&1" {
				return "", true, errors.New("exit status 1")
			}
			return "", false, nil
		})
	}

	// built here once, an image from a registry today: the build that is gone cannot be pulled
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80}, &appDocker{})
	build := "gh-" + r.UUID + ":0a1b2c3d"
	old := earlier(f, r, build)
	gone(f, build)
	f.start()
	back, err := f.e.Enqueue(r, "rollback", "", old.UUID)
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(back, "failed")
	f.hasLog(back, "image "+build+" no longer exists on the server")
	if f.ex.ran("docker pull") {
		t.Errorf("a build of this server was asked of a registry: %s", f.ex.command("docker pull"))
	}

	// an image from a registry once, built here today: what is gone is fetched again
	f = newFixture(t)
	r = f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Port: 3000}, nil)
	pinned := "nginx@sha256:" + strings.Repeat("ab", 32)
	old = earlier(f, r, pinned)
	gone(f, pinned)
	f.start()
	back, err = f.e.Enqueue(r, "rollback", "", old.UUID)
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(back, "success")
	if pull := f.ex.command("docker pull"); pull != "docker pull '"+pinned+"'" {
		t.Errorf("the image was not fetched again: %q\n%s", pull, strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker build") || f.ex.ran(" fetch ") {
		t.Errorf("a rollback built something\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// a build that is still here needs neither
	f = newFixture(t)
	r = f.gitApp(docker.AppConfig{BuildPack: "dockerfile", Port: 3000}, nil)
	old = earlier(f, r, "gh-"+r.UUID+":0a1b2c3d")
	f.start()
	back, _ = f.e.Enqueue(r, "rollback", "", old.UUID)
	f.waitStatus(back, "success")
	if f.ex.ran("docker pull") {
		t.Errorf("a build that is on the server was pulled: %s", f.ex.command("docker pull"))
	}
}

// Services that do not come up in time are shown with their last log lines: after a move to compose
// that failed, the containers are gone.
func TestComposeThatTakesTooLongShowsWhatIsNotUp(t *testing.T) {
	wait := startupWait
	startupWait = 20 * time.Millisecond
	t.Cleanup(func() { startupWait = wait })
	f := newFixture(t)
	states := web1 + "|web|/gh-x-web-1|running|starting|0|0\n" + "2026-03-01T08:00:01Z/gh-x-db-1|db|/gh-x-db-1|running|healthy|0|0\n"
	r := f.composeGitApp(docker.AppConfig{Port: 80}, &composeWorld{model: oneService, states: states}, &appDocker{})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "Service web is not up — its last log lines:", "the services did not come up within")
	if !f.ex.ran("docker logs --tail 20 'gh-x-web-1' 2>&1") || f.ex.ran("docker logs --tail 20 'gh-x-db-1'") {
		t.Errorf("the logs of what is not up, and of nothing else\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// Two versions that answer to the application's name on different ports cannot run side by side:
// the single container is stopped first, and started again if the services do not come up.
func TestSwitchToComposeOnAnotherPortStopsThePreviousContainerFirst(t *testing.T) {
	for _, states := range []string{"", web1 + "|web|/gh-x-web-1|exited|none|0|1\n"} {
		f := newFixture(t)
		prev := &appDocker{old: "old1", running: "old1"}
		r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &composeWorld{model: oneService, states: states}, prev)
		prev.labels = liveLabels(r.UUID, 8080) // the single container listens on another port
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		stop, up := -1, -1
		if states == "" {
			f.waitStatus(d, "success")
			if f.ex.exact("docker stop -t 15 old1 >/dev/null 2>&1; docker rm -f -v old1 >/dev/null") < 0 {
				t.Errorf("the previous container was not removed\n%s", strings.Join(f.ex.cmds, "\n"))
			}
		} else {
			f.waitStatus(d, "failed")
			if f.ex.exact("docker stop -t 30 old1 >/dev/null 2>&1; docker start old1 >/dev/null") < 0 || f.ex.ran("docker rm -f -v old1") {
				t.Errorf("the previous container was not started again\n%s", strings.Join(f.ex.cmds, "\n"))
			}
		}
		stop, up = f.ex.exact("docker stop -t 30 old1 >/dev/null"), f.ex.step(" up -d ")
		if stop < 0 || up < stop {
			t.Fatalf("the previous container is stopped (%d) before the services start (%d)\n%s", stop, up, strings.Join(f.ex.cmds, "\n"))
		}
		f.hasLog(d, "The port changed: stopping the application's previous container first")
	}
}

// A single container that was stopped answers for nothing: a failed start of the services is left
// as it is, as for any compose project.
func TestSwitchToComposeWithAStoppedPreviousContainer(t *testing.T) {
	f := newFixture(t)
	prev := &appDocker{old: "old1", labels: `{}`}
	r := f.composeGitApp(docker.AppConfig{Port: 80}, &composeWorld{model: oneService, states: web1 + "|web|/gh-x-web-1|exited|none|0|1\n"}, prev)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	if f.ex.ran("docker stop -t 15") || f.ex.ran("docker start old1") || f.ex.ran("docker rm -f -v old1") {
		t.Errorf("containers were stopped, started or removed\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// ---------------- how long a start may take ----------------

func TestHealthBudget(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":                        0,
		"null":                    0,
		"not json":                0,
		`{"Test":["NONE"]}`:       0,
		`{"Test":[]}`:             0,
		`{"Test":["CMD","true"]}`: 4*time.Minute + time.Minute, // Docker's defaults: 30s interval and timeout, 3 retries
		`{"Test":["CMD-SHELL","pg_isready"],"Interval":5000000000,"Timeout":3000000000,"StartPeriod":600000000000,"Retries":10}`: 10*time.Minute + 11*8*time.Second + time.Minute,
	} {
		if got := healthBudget(raw); got != want {
			t.Errorf("healthBudget(%s) = %v, want %v", raw, got, want)
		}
	}
}

// A container whose health check allows itself more than the usual five minutes gets them, up to a limit.
func TestStartupBudget(t *testing.T) {
	for health, want := range map[string]time.Duration{
		"null": startupWait,
		`{"Test":["CMD","true"],"Interval":1000000000,"Timeout":1000000000,"Retries":1}`: startupWait,
		`{"Test":["CMD","true"],"StartPeriod":900000000000}`:                             15*time.Minute + 4*time.Minute + time.Minute,
		`{"Test":["CMD","true"],"StartPeriod":86400000000000}`:                           maxStartup,
	} {
		ex := &fakeExec{handle: func(_ context.Context, cmd string) (string, error) {
			if cmd == "docker inspect -f '{{json .Config.Healthcheck}}' 'c1'" {
				return health + "\n", nil
			}
			return "", errors.New("unexpected command: " + cmd)
		}}
		if got := (&run{ex: ex}).startupBudget(context.Background(), q("c1")); got != want {
			t.Errorf("health check %s: %v, want %v", health, got, want)
		}
	}
	// Docker cannot be asked: the usual time
	ex := &fakeExec{handle: func(context.Context, string) (string, error) { return "", errors.New("exit status 1") }}
	if got := (&run{ex: ex}).startupBudget(context.Background(), q("c1")); got != startupWait {
		t.Errorf("without an answer: %v", got)
	}
}

// ---------------- the deployment log ----------------

// A command line spells a value with a single quote in it differently, and command lines are logged.
func TestLogWriterMasksASecretAsACommandLineSpellsIt(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	w.Redact("pa'ss w0rd")
	w.Cmd("docker run -e " + q("PW=pa'ss w0rd") + " img")
	w.Write([]byte("connecting with pa'ss w0rd\n"))
	w.Close()
	got := sink.text()
	if strings.Contains(got, "w0rd") || strings.Count(got, redacted) != 2 {
		t.Errorf("log:\n%s", got)
	}
}

// A long line without a line break is stored in pieces. Wherever a secret lies in it, and however
// the output arrives, no piece holds half of it.
func TestLogWriterDoesNotCutALongLineInsideASecret(t *testing.T) {
	const secret = "tok_0123456789abcdef"
	for offset := 0; offset <= len(secret); offset++ {
		line := strings.Repeat("x", maxLineBytes-offset) + secret + strings.Repeat("y", 100)
		for _, first := range []int{len(line), maxLineBytes - offset + 3, maxLineBytes + 1} {
			sink := &memSink{}
			w := newLogWriter(sink, 1)
			w.Redact(secret)
			w.Redact("short-one")
			w.Write([]byte(line[:first]))
			w.Write([]byte(line[first:]))
			w.Close()
			got := sink.text()
			joined := strings.ReplaceAll(got, "\n", "")
			if strings.Contains(joined, secret) || strings.Count(got, redacted) != 1 {
				t.Fatalf("offset %d, first write %d bytes: the secret was cut in two:\n…%s", offset, first, got[max(0, len(got)-200):])
			}
			if want := strings.Repeat("x", maxLineBytes-offset) + redacted + strings.Repeat("y", 100); joined != want {
				t.Fatalf("offset %d, first write %d bytes: output lost or changed (%d bytes, want %d)", offset, first, len(joined), len(want))
			}
		}
	}
	// a line without any secret is cut where it always was
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	w.Redact(secret)
	w.Write([]byte(strings.Repeat("z", 3*maxLineBytes)))
	w.Close()
	for _, l := range strings.Split(strings.TrimRight(sink.text(), "\n"), "\n") {
		if len(l) > maxLineBytes {
			t.Fatalf("a line of %d bytes", len(l))
		}
	}
}
