package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

// ---------------- helpers ----------------

// probeEnd is how a command ends that asks a container something and prints "yes" or "no" (see asker).
const probeEnd = ` >/dev/null 2>&1 && echo yes || echo no'`

// fakeExec stands in for a server: it records commands and answers them with a handler.
type fakeExec struct {
	mu     sync.Mutex
	cmds   []string
	files  map[string]string
	handle func(ctx context.Context, cmd string) (string, error)
	base   string // the folder GET.host works in on this server ("" for /srv/gethost)
}

func (f *fakeExec) Run(ctx context.Context, cmd string, out io.Writer) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	h := f.handle
	f.mu.Unlock()
	var text string
	var err error
	if h != nil {
		text, err = h(ctx, cmd)
	}
	if err == nil && text == "" && strings.HasSuffix(cmd, probeEnd) {
		text = "yes\n" // what is asked answers, unless a test says otherwise
	}
	if out != nil && text != "" {
		io.WriteString(out, text)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (f *fakeExec) Output(ctx context.Context, cmd string) (string, error) {
	var b bytes.Buffer
	err := f.Run(ctx, cmd, &b)
	return strings.TrimSpace(b.String()), err
}

func (f *fakeExec) WriteFile(_ context.Context, p string, content []byte, _ os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[p] = string(content)
	return nil
}

func (f *fakeExec) OS(context.Context) string { return "linux" }

func (f *fakeExec) BaseDir() string {
	if f.base != "" {
		return f.base
	}
	return "/srv/gethost"
}

func (f *fakeExec) ran(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func (f *fakeExec) file(suffix string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for p, c := range f.files {
		if strings.HasSuffix(p, suffix) {
			return c, true
		}
	}
	return "", false
}

// healthyDocker answers the questions a deployment asks as a working Docker host would.
func healthyDocker(uuid string) func(ctx context.Context, cmd string) (string, error) {
	return func(_ context.Context, cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "{{.State.Status}}|"):
			return "running|healthy|0|0\n", nil
		case cmd == docker.PSCommand:
			return uuid + "||running|Up 3 seconds\n", nil
		case strings.Contains(cmd, "{{.LoggingDriver}}"):
			return "json-file\n", nil
		case strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}'"):
			return "null\n", nil // an image without labels
		case cmd == docker.ContainerExists(docker.ContainerName(uuid)), cmd == docker.ContainerRunning(docker.ContainerName(uuid)):
			return "c0ffee\n", nil // the resource has a running container of its own name (a database)
		}
		return "", nil
	}
}

type notes struct {
	mu     sync.Mutex
	events []string
}

func (n *notes) Notify(event, _, _ string) {
	n.mu.Lock()
	n.events = append(n.events, event)
	n.mu.Unlock()
}

func (n *notes) has(event string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range n.events {
		if e == event {
			return true
		}
	}
	return false
}

type fixture struct {
	t  *testing.T
	st *store.Store
	e  *Engine
	ex *fakeExec
	n  *notes
	db *store.Resource // a PostgreSQL database resource
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	sv, err := st.CreateServer(&store.Server{Name: "local", Host: "localhost", IsLocal: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProject(0, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(docker.DatabaseConfig{Engine: "postgresql", DBName: "app", User: "app", Password: "s3cret-pass-word", RootPassword: "root-pass-word"})
	r, err := st.CreateResource(&store.Resource{EnvironmentID: p.Environments[0].ID, ServerID: sv.ID, Kind: store.KindDatabase, Name: "pg", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, st: st, ex: &fakeExec{}, n: &notes{}, db: r}
	f.ex.handle = healthyDocker(r.UUID)
	f.e = New(st, t.TempDir(), f.n)
	f.e.Dial = func(*store.Server) (executor.Executor, error) { return f.ex, nil }
	return f
}

func (f *fixture) start() context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	f.e.Start(ctx, 2)
	f.t.Cleanup(func() {
		cancel()
		if !f.e.Wait(10 * time.Second) {
			f.t.Error("engine did not stop")
		}
	})
	return cancel
}

func (f *fixture) status(d *store.Deployment) string {
	cur, err := f.st.DeploymentByID(d.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return cur.Status
}

// waitStatus waits for a deployment to reach a status. For a result it also waits until the engine
// is done with the deployment: the result is visible a moment before the engine has looked at the
// containers once more and sent the notification, and a test that checks those must not be early.
func (f *fixture) waitStatus(d *store.Deployment, want string) {
	f.t.Helper()
	result := want == "success" || want == "failed" || want == "cancelled"
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.status(d) == want && !(result && f.working(d)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	logs, _, _ := f.st.DeploymentLogs(d.ID, 0)
	f.t.Fatalf("deployment %d: status %q (engine still at work: %v), want %q\n%s", d.ID, f.status(d), f.working(d), want, logs)
}

// waitVisible waits for the status alone: for tests about the moment in which a result can be seen
// while the engine still holds the resource.
func (f *fixture) waitVisible(d *store.Deployment, want string) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.status(d) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	logs, _, _ := f.st.DeploymentLogs(d.ID, 0)
	f.t.Fatalf("deployment %d: status %q, want %q\n%s", d.ID, f.status(d), want, logs)
}

// working tells whether the engine still runs a job for the deployment.
func (f *fixture) working(d *store.Deployment) bool {
	f.e.mu.Lock()
	defer f.e.mu.Unlock()
	_, ok := f.e.jobs[d.ID]
	return ok
}

func (f *fixture) logs(d *store.Deployment) string {
	logs, _, err := f.st.DeploymentLogs(d.ID, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return logs
}

// blockOn makes commands containing substr wait until release is closed (or the command is cancelled).
func (f *fixture) blockOn(substr string) (entered chan struct{}, release chan struct{}) {
	entered, release = make(chan struct{}, 16), make(chan struct{})
	inner := f.ex.handle
	f.ex.mu.Lock()
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if strings.Contains(cmd, substr) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return inner(ctx, cmd)
	}
	f.ex.mu.Unlock()
	return
}

// reached waits until a command that blockOn holds has been run, and fails the test where none is
// within ten seconds: an engine that leaves the command out would otherwise keep the test waiting
// until the time for the whole package is over, and the failure would not name the test.
func (f *fixture) reached(entered <-chan struct{}, substr string) {
	f.t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		f.ex.mu.Lock()
		cmds := strings.Join(f.ex.cmds, "\n")
		f.ex.mu.Unlock()
		f.t.Fatalf("no command containing %q was run within 10s:\n%s", substr, cmds)
	}
}

// ---------------- engine ----------------

func TestDeploymentSucceeds(t *testing.T) {
	f := newFixture(t)
	f.start()
	d, err := f.e.Enqueue(f.db, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	logs := f.logs(d)
	for _, want := range []string{"Target server: local", "Starting postgresql container", "Database is ready.", "Deployment finished successfully."} {
		if !strings.Contains(logs, want) {
			t.Errorf("log misses %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "s3cret-pass-word") || strings.Contains(logs, "root-pass-word") {
		t.Errorf("password in the log:\n%s", logs)
	}
	for _, c := range f.ex.cmds {
		if strings.Contains(c, "s3cret-pass-word") {
			t.Errorf("password on a command line: %s", c)
		}
	}
	env, ok := f.ex.file(d.UUID + ".env")
	if !ok || !strings.Contains(env, "POSTGRES_PASSWORD=s3cret-pass-word") {
		t.Errorf("env file: %q", env)
	}
	if !f.ex.ran("rm -f '/srv/gethost/databases/" + f.db.UUID + "/" + d.UUID + ".env'") {
		t.Error("the env file was not removed after the deployment")
	}
	if !f.ex.ran("rm -rf '/srv/gethost/builds/" + d.UUID + "'") {
		t.Error("the work directory was not removed")
	}
	if r, _ := f.st.ResourceByID(f.db.ID); r.Status != "running" {
		t.Errorf("resource status %q", r.Status)
	}
	if !f.n.has("deployment_success") {
		t.Error("no notification")
	}
}

func TestDeploymentFailureIsReported(t *testing.T) {
	f := newFixture(t)
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if strings.HasPrefix(cmd, "docker run ") {
			return "docker: Error response from daemon: port is already allocated.\n", errors.New("exit status 125")
		}
		return inner(ctx, cmd)
	}
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitStatus(d, "failed")
	logs := f.logs(d)
	if !strings.Contains(logs, "port is already allocated") || !strings.Contains(logs, "Deployment failed.") {
		t.Errorf("log:\n%s", logs)
	}
	if !f.n.has("deployment_failed") {
		t.Error("no notification")
	}
}

func TestOneDeploymentPerResourceAndSupersede(t *testing.T) {
	f := newFixture(t)
	entered, release := f.blockOn("docker run ")
	f.start()

	first, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(entered, "docker run ") // the first deployment is inside docker run
	if !f.e.Deploying(f.db.ID) {
		t.Fatal("Deploying should report the running deployment")
	}
	second, _ := f.e.Enqueue(f.db, "push", "", "")
	third, _ := f.e.Enqueue(f.db, "push", "", "")

	// the second request was replaced by the third before it could start
	f.waitStatus(second, "cancelled")
	if !strings.Contains(f.logs(second), "superseded") {
		t.Errorf("log of the superseded deployment: %q", f.logs(second))
	}
	time.Sleep(100 * time.Millisecond)
	if got := f.status(third); got != "queued" {
		t.Fatalf("third deployment must wait for the first, status %q", got)
	}
	if err := f.e.Exclusive(f.db.ID, func() error { return nil }); !errors.Is(err, ErrBusy) {
		t.Fatalf("Exclusive during a deployment: %v", err)
	}
	if _, err := f.e.Action(context.Background(), f.db, "restart"); !errors.Is(err, ErrBusy) {
		t.Fatalf("Action during a deployment: %v", err)
	}

	close(release)
	f.waitStatus(first, "success")
	f.waitStatus(third, "success")
}

func TestCancelRunningAndQueued(t *testing.T) {
	f := newFixture(t)
	entered, _ := f.blockOn("docker run ")
	f.start()

	running, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(entered, "docker run ")
	queued, _ := f.e.Enqueue(f.db, "manual", "", "")

	if !f.e.Cancel(queued) {
		t.Fatal("cancelling a queued deployment should succeed")
	}
	f.waitStatus(queued, "cancelled")
	if !f.e.Cancel(running) {
		t.Fatal("cancelling a running deployment should succeed")
	}
	f.waitStatus(running, "cancelled")
	if !strings.Contains(f.logs(running), "Deployment cancelled.") {
		t.Errorf("log:\n%s", f.logs(running))
	}
	if f.e.Cancel(running) {
		t.Error("nothing left to cancel")
	}
	if f.n.has("deployment_cancelled") {
		t.Error("a cancellation needs no notification")
	}
	// the resource is free again
	deadline := time.Now().Add(5 * time.Second)
	for f.e.Deploying(f.db.ID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.e.Exclusive(f.db.ID, func() error { return nil }); err != nil {
		t.Fatalf("resource still busy: %v", err)
	}
}

func TestExclusiveParksDeployments(t *testing.T) {
	f := newFixture(t)
	f.start()
	hold, held := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.e.Exclusive(f.db.ID, func() error {
			close(held)
			<-hold
			return nil
		})
	}()
	<-held
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	time.Sleep(150 * time.Millisecond)
	if got := f.status(d); got != "queued" {
		t.Fatalf("deployment must wait for the action, status %q", got)
	}
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
}

func TestDeleteCancelsAndRemoves(t *testing.T) {
	f := newFixture(t)
	entered, _ := f.blockOn("docker run ")
	f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(entered, "docker run ")
	if err := f.e.Delete(context.Background(), f.db, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ResourceByID(f.db.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resource still exists: %v", err)
	}
	if _, err := f.st.DeploymentByID(d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deployment still exists: %v", err)
	}
	if !f.ex.ran("docker volume") || !f.ex.ran("rm -rf '/srv/gethost/backups/"+f.db.UUID+"'") {
		t.Errorf("data was not removed: %q", f.ex.cmds)
	}
}

func TestDeleteKeepsRecordWhenCleanupFails(t *testing.T) {
	f := newFixture(t)
	f.ex.handle = func(context.Context, string) (string, error) {
		return "Cannot connect to the Docker daemon\n", errors.New("exit status 1")
	}
	var ce *CleanupError
	if err := f.e.Delete(context.Background(), f.db, false, false); !errors.As(err, &ce) {
		t.Fatalf("want a CleanupError, got %v", err)
	}
	if _, err := f.st.ResourceByID(f.db.ID); err != nil {
		t.Fatalf("the record must stay: %v", err)
	}
	if err := f.e.Delete(context.Background(), f.db, false, true); err != nil {
		t.Fatalf("forced delete: %v", err)
	}
	if _, err := f.st.ResourceByID(f.db.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resource still exists: %v", err)
	}
}

func TestDeleteWithoutVolumesKeepsData(t *testing.T) {
	f := newFixture(t)
	if err := f.e.Delete(context.Background(), f.db, false, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.ex.cmds {
		if strings.Contains(c, "docker volume rm") || strings.Contains(c, "/backups/") {
			t.Errorf("data touched without being asked: %s", c)
		}
	}
}

func TestStartSettlesInterruptedWork(t *testing.T) {
	f := newFixture(t)
	interrupted, _ := f.st.CreateDeployment(f.db.ID, "manual", "", "")
	f.st.StartDeployment(interrupted.ID)
	f.st.SetResourceStatus(f.db.ID, "deploying")
	b, _ := f.st.CreateBackup(f.db.ID, "x.sql.gz")
	waiting, _ := f.st.CreateDeployment(f.db.ID, "manual", "", "")

	f.start()
	f.waitStatus(interrupted, "failed")
	if !strings.Contains(f.logs(interrupted), "restarted") {
		t.Errorf("log: %q", f.logs(interrupted))
	}
	f.waitStatus(waiting, "success")
	if got, _ := f.st.BackupByUUID(b.UUID); got.Status != "failed" {
		t.Errorf("backup status %q", got.Status)
	}
}

func TestShutdownInterruptsDeployment(t *testing.T) {
	f := newFixture(t)
	entered, _ := f.blockOn("docker run ")
	stop := f.start()
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(entered, "docker run ")
	stop()
	if !f.e.Wait(10 * time.Second) {
		t.Fatal("engine did not stop")
	}
	if got := f.status(d); got != "cancelled" {
		t.Fatalf("status %q", got)
	}
	if !strings.Contains(f.logs(d), "shutting down") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if f.n.has("deployment_cancelled") {
		t.Error("no notification expected for a shutdown")
	}
}

func TestActionNotDeployed(t *testing.T) {
	f := newFixture(t)
	f.ex.handle = func(_ context.Context, cmd string) (string, error) {
		if cmd == docker.ActionCommand(f.db.UUID, "start") {
			return docker.NotDeployed + "\n", errors.New("exit status 1")
		}
		return "", nil
	}
	if _, err := f.e.Action(context.Background(), f.db, "start"); !errors.Is(err, ErrNotDeployed) {
		t.Fatalf("got %v", err)
	}
	if _, err := f.e.Action(context.Background(), f.db, "explode"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

// ---------------- backups ----------------

func waitBackup(t *testing.T, st *store.Store, uuid string) *store.Backup {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := st.BackupByUUID(uuid); err == nil && b.Status != "running" {
			return b
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("backup did not finish")
	return nil
}

func TestBackupLifecycle(t *testing.T) {
	f := newFixture(t)
	entered, release := f.blockOn("pg_dump")
	inner := f.ex.handle
	f.ex.mu.Lock()
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if strings.HasPrefix(cmd, "wc -c") {
			return "  4096\n", nil
		}
		return inner(ctx, cmd)
	}
	f.ex.mu.Unlock()
	f.start()

	b, err := f.e.StartBackup(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "running" || !strings.HasSuffix(b.Filename, docker.BackupExtension("postgresql")) {
		t.Fatalf("backup: %+v", b)
	}
	handed := *b
	f.reached(entered, "pg_dump")
	if _, err := f.e.StartBackup(f.db); !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("second backup: %v", err)
	}
	if _, err := f.e.Restore(context.Background(), f.db, &store.Backup{Status: "success", Filename: "a.sql.gz"}); !errors.Is(err, ErrBackupRunning) {
		t.Fatalf("restore during a backup: %v", err)
	}
	close(release)
	done := waitBackup(t, f.st, b.UUID)
	if done.Status != "success" || done.Size != 4096 {
		t.Fatalf("backup: %+v", done)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !f.n.has("backup_success") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !f.n.has("backup_success") {
		t.Error("no notification")
	}
	// what StartBackup handed out is the caller's: the API is still writing it into its answer
	// when a quick dump ends, so the engine must not write into it
	if *b != handed {
		t.Errorf("the engine changed the backup it had handed out: %+v, was %+v", *b, handed)
	}
	for _, c := range f.ex.cmds {
		if strings.Contains(c, "s3cret-pass-word") {
			t.Errorf("password on a command line: %s", c)
		}
	}
}

func TestBackupFailureIsRecordedWithoutSecrets(t *testing.T) {
	f := newFixture(t)
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if strings.Contains(cmd, "pg_dump") {
			return "", errors.New("pg_dump: connection failed for password s3cret-pass-word")
		}
		return inner(ctx, cmd)
	}
	f.start()
	b, err := f.e.StartBackup(f.db)
	if err != nil {
		t.Fatal(err)
	}
	done := waitBackup(t, f.st, b.UUID)
	if done.Status != "failed" || strings.Contains(done.Message, "s3cret-pass-word") || !strings.Contains(done.Message, "connection failed") {
		t.Fatalf("backup: %+v", done)
	}
	if !f.ex.ran(".part") {
		t.Error("the partial file was not removed")
	}
}

func TestPruneBackups(t *testing.T) {
	f := newFixture(t)
	cfg := &docker.DatabaseConfig{Engine: "postgresql", BackupRetention: 2}
	var all []*store.Backup
	for i := 0; i < 5; i++ {
		b, _ := f.st.CreateBackup(f.db.ID, "b"+string(rune('0'+i))+".sql.gz")
		f.st.FinishBackup(b.ID, "success", "", 10)
		all = append(all, b)
	}
	failed, _ := f.st.CreateBackup(f.db.ID, "failed.sql.gz")
	f.st.FinishBackup(failed.ID, "failed", "boom", 0)
	f.e.pruneBackups(f.ex, f.db, cfg)
	left, _ := f.st.Backups(f.db.ID)
	names := []string{}
	for _, b := range left {
		names = append(names, b.Filename)
	}
	if got := strings.Join(names, ","); got != "failed.sql.gz,b4.sql.gz,b3.sql.gz" {
		t.Fatalf("kept %s", got)
	}
	if !f.ex.ran("rm -f '/srv/gethost/backups/" + f.db.UUID + "/b0.sql.gz'") {
		t.Errorf("old file not removed: %q", f.ex.cmds)
	}
	_ = all
}

func TestBackupPathStaysInsideBackupDir(t *testing.T) {
	f := newFixture(t)
	p, err := f.e.BackupPath(f.ex, f.db, "../../etc/passwd")
	if err != nil || p != "/srv/gethost/backups/"+f.db.UUID+"/passwd" {
		t.Fatalf("%q %v", p, err)
	}
}

// ---------------- status ----------------

func TestAggregateStatus(t *testing.T) {
	cases := []struct {
		want string
		in   []string
	}{
		{"stopped", nil},
		{"running", []string{"running", "running"}},
		{"running", []string{"running", "completed"}},
		{"degraded", []string{"running", "exited"}},
		{"exited", []string{"exited"}},
		{"exited", []string{"completed"}},
		{"restarting", []string{"running", "restarting"}},
		{"unhealthy", []string{"running", "unhealthy"}},
		{"exited", []string{"created"}},
	}
	for _, c := range cases {
		if got := AggregateStatus(c.in); got != c.want {
			t.Errorf("%v: got %s want %s", c.in, got, c.want)
		}
	}
}

func TestContainerStates(t *testing.T) {
	ex := &fakeExec{handle: func(context.Context, string) (string, error) {
		return strings.Join([]string{
			"app1||running|Up 2 hours",
			"app1||exited|Exited (0) 2 hours ago",
			"|gh-svc1|running|Up 5 minutes (unhealthy)",
			"|gh-svc1|exited|Exited (137) 1 minute ago",
			"|someone-elses-project|running|Up 1 day",
			"||running|Up 1 day",
			"garbage",
		}, "\n"), nil
	}}
	got, err := ContainerStates(context.Background(), ex)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got["app1"], ",") != "running,completed" || strings.Join(got["svc1"], ",") != "unhealthy,exited" || len(got) != 2 {
		t.Fatalf("%v", got)
	}
}

func TestVerdict(t *testing.T) {
	cases := []struct {
		in      string
		up      bool
		failure bool
	}{
		{"running|none|0|0", true, false},
		{"running|healthy|0|0", true, false},
		{"running|starting|0|0", false, false},
		{"running|unhealthy|0|0", false, true},
		{"exited|none|0|1", false, true},
		{"restarting|none|1|1", false, false},
		{"restarting|none|3|1", false, true},
		{"created|none|0|0", false, false},
	}
	for _, c := range cases {
		st, ok := parseState(c.in)
		if !ok {
			t.Fatalf("parse %q", c.in)
		}
		up, failure := st.verdict()
		if up != c.up || (failure != "") != c.failure {
			t.Errorf("%s: up=%v failure=%q", c.in, up, failure)
		}
	}
	if _, ok := parseState("nonsense"); ok {
		t.Error("nonsense parsed")
	}
}

// ---------------- small pieces ----------------

func TestAreaDir(t *testing.T) {
	if got, err := areaDir("/srv/gethost/", "apps", "abc"); err != nil || got != "/srv/gethost/apps/abc" {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range [][2]string{{"", "abc"}, {"/", "abc"}, {"relative", "abc"}, {"/srv", ""}, {"/srv", ".."}, {"/srv", "."}, {"/srv", "a/b"}, {"/srv", "a b"}, {"//", "abc"}} {
		if got, err := areaDir(bad[0], "apps", bad[1]); err == nil {
			t.Errorf("areaDir(%q, %q) = %q, want an error", bad[0], bad[1], got)
		}
	}
	// A data directory may have a name with spaces and apostrophes in it (a Mac's folders often do) …
	if got, err := areaDir("/Users/me/GET host's data", "apps", "abc"); err != nil || got != "/Users/me/GET host's data/apps/abc" {
		t.Errorf("%q %v", got, err)
	}
	// … but not one that Docker's -v, a compose file or ssh would read as something else.
	for _, base := range []string{"/srv/a:b", `/srv/a"b`, `/srv/a\b`, "/srv/50%", "/srv/$HOME", "/srv/a\nb", "/srv/a\tb"} {
		if got, err := areaDir(base, "apps", "abc"); err == nil {
			t.Errorf("areaDir(%q) = %q, want an error", base, got)
		}
	}
}

func TestGeneratedDockerfile(t *testing.T) {
	cfg := &docker.AppConfig{Port: 3000, BuildCommand: "npm run build", PublishDir: "dist"}

	df, ignore := generatedDockerfile("static", cfg, []string{"VITE_API_URL", "bad key"})
	install := strings.Index(df, "RUN if [ -f pnpm-lock.yaml ]")
	nodeEnv := strings.Index(df, "ARG NODE_ENV=production")
	build := strings.Index(df, "RUN npm run build")
	if install < 0 || nodeEnv < install || build < nodeEnv {
		t.Errorf("NODE_ENV=production must come after the install step and before the build:\n%s", df)
	}
	if !strings.Contains(df, "ARG VITE_API_URL\n") || strings.Contains(df, "bad key") {
		t.Errorf("build variables not declared:\n%s", df)
	}
	if !strings.Contains(df, `COPY --from=build ["/app/dist", "/usr/share/nginx/html"]`) {
		t.Errorf("publish dir:\n%s", df)
	}
	spaced := *cfg
	spaced.PublishDir = "build output/web"
	if df, _ := generatedDockerfile("static", &spaced, nil); !strings.Contains(df, `COPY --from=build ["/app/build output/web", "/usr/share/nginx/html"]`) {
		t.Errorf("a publish directory with a space in its name:\n%s", df)
	}
	if strings.Join(ignore, ",") != ".git,node_modules" {
		t.Errorf("ignore: %v", ignore)
	}

	df, _ = generatedDockerfile("static", cfg, []string{"NODE_ENV"})
	if strings.Contains(df, "NODE_ENV=production") || !strings.Contains(df, "ARG NODE_ENV\n") {
		t.Errorf("the user's NODE_ENV must win:\n%s", df)
	}

	df, ignore = generatedDockerfile("static", &docker.AppConfig{Port: 80}, nil)
	if !strings.HasPrefix(df, "FROM nginx:alpine\nCOPY . /usr/share/nginx/html\n") {
		t.Errorf("plain static site:\n%s", df)
	}
	if !strings.Contains(strings.Join(ignore, ","), ".env") {
		t.Errorf("a plain static site must not publish .env: %v", ignore)
	}
	// Docker's old builder (no buildx plugin) knows no ignore file next to a Dockerfile: what must not
	// be published is removed in the image as well, name by name.
	if want := "RUN cd /usr/share/nginx/html && rm -rf " + strings.Join(ignore, " ") + "\n"; !strings.HasSuffix(df, want) || len(ignore) < 5 {
		t.Errorf("plain static site: the ignored names are not removed in the image:\n%s", df)
	}

	df, _ = generatedDockerfile("node", &docker.AppConfig{Port: 8080}, []string{"NPM_TOKEN"})
	for _, want := range []string{"ARG NPM_TOKEN\nCOPY . .", "EXPOSE 8080", `LABEL host.get.init="1"`, `CMD ["sh", "-c", "exec npm start"]`, "ENV NODE_ENV=production"} {
		if !strings.Contains(df, want) {
			t.Errorf("node Dockerfile misses %q:\n%s", want, df)
		}
	}
	df, _ = generatedDockerfile("node", &docker.AppConfig{Port: 8080, StartCommand: `node server.js && echo "bye"`}, nil)
	if !strings.Contains(df, `CMD ["sh", "-c", "node server.js && echo \"bye\""]`) {
		t.Errorf("a compound start command must stay as it is:\n%s", df)
	}
}

func TestRealEmail(t *testing.T) {
	for addr, want := range map[string]bool{
		"me@gmail.com": true, "ops@sub.company.io": true,
		"admin@example.com": false, "a@b.example.org": false, "admin@localhost": false, "x@mac.local": false,
		"nobody": false, "@gmail.com": false, "a@test": false, "a@host.internal": false,
	} {
		if got := realEmail(addr); got != want {
			t.Errorf("realEmail(%q) = %v", addr, got)
		}
	}
}

func TestPublicHost(t *testing.T) {
	if got := PublicHost(&store.Server{IsLocal: true, Host: "localhost"}); got != "localhost" {
		t.Error(got)
	}
	if got := PublicHost(&store.Server{Host: "203.0.113.7"}); got != "203.0.113.7" {
		t.Error(got)
	}
	if got := PublicHost(&store.Server{Host: "db.example.com"}); got != "db.example.com" {
		t.Error(got)
	}
}

func TestShortDigest(t *testing.T) {
	if got := shortDigest("nginx@sha256:0123456789abcdef0123456789abcdef"); got != "0123456789ab" {
		t.Error(got)
	}
	if got := shortDigest("nginx:alpine"); got != "" {
		t.Error(got)
	}
}

// ---------------- log writer ----------------

type memSink struct {
	mu     sync.Mutex
	chunks []string
}

func (m *memSink) AppendDeploymentLog(_ int64, text string) {
	m.mu.Lock()
	m.chunks = append(m.chunks, text)
	m.mu.Unlock()
}

func (m *memSink) text() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.chunks, "")
}

func TestLogWriterLinesAndMasking(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	w.Redact("hunter2-token")
	w.Redact("short") // too short to mask safely
	w.Redact("-----BEGIN KEY-----\nabcdefghijklmnop\n-----END KEY-----")

	w.Write([]byte("first line\npart"))
	w.Write([]byte("ial hunter"))
	w.Write([]byte("2-token end\r\n")) // the secret arrives split over two writes
	w.Write([]byte("progress 10%\rprogress 100%\n"))
	w.Write([]byte("key: abcdefghijklmnop\n"))
	w.Write([]byte("bad \xff\xfe bytes\n"))
	w.Write([]byte("clone https://user:tok3n@github.com/a/b.git and https://x-token@host/r\n"))
	w.Write([]byte("no newline at the end"))
	w.Close()
	w.Write([]byte("ignored after close\n"))
	w.Logf("ignored too")

	got := sink.text()
	want := "first line\n" +
		"partial ******** end\n" +
		"progress 100%\n" +
		"key: ********\n" +
		"bad \uFFFD bytes\n" +
		"clone https://user:********@github.com/a/b.git and https://x-token@host/r\n" +
		"no newline at the end\n"
	if got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
	for _, c := range sink.chunks {
		if !strings.HasSuffix(c, "\n") {
			t.Errorf("chunk does not end with a newline: %q", c)
		}
	}
}

func TestLogWriterCmdMasksBeforeShortening(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	secret := "SECRETSECRETSECRET"
	w.Redact(secret)
	// the secret straddles the display limit
	w.Cmd(strings.Repeat("x", maxCmdDisplay-8) + secret + " tail\nsecond line")
	w.Close()
	got := sink.text()
	if strings.Contains(got, "SECRET") {
		t.Errorf("part of the secret leaked: %q", got)
	}
	if !strings.HasPrefix(got, "$ xxx") || !strings.HasSuffix(got, " …\n") || strings.Count(got, "\n") != 1 {
		t.Errorf("unexpected command line: %q", got)
	}
}

func TestLogWriterCapKeepsStatusLines(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	line := []byte(strings.Repeat("a", 1023) + "\n")
	for i := 0; i < (maxLogBytes/1024)+200; i++ {
		w.Write(line)
	}
	w.Logf("Deployment failed.")
	w.Write([]byte("more output\n"))
	w.Close()
	got := sink.text()
	if len(got) > maxLogBytes+1024 {
		t.Errorf("log grew to %d bytes", len(got))
	}
	if strings.Count(got, "output truncated") != 1 {
		t.Errorf("want exactly one truncation notice, got %d", strings.Count(got, "output truncated"))
	}
	if !strings.HasSuffix(got, "Deployment failed.\n") {
		t.Errorf("the status line after the cap is missing: %q", got[len(got)-80:])
	}
}

func TestLogWriterLongLineIsCutAtCharacterBoundary(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	w.Write([]byte(strings.Repeat("é", maxLineBytes))) // 2 bytes each, no newline
	w.Close()
	got := sink.text()
	if strings.ContainsRune(got, '\uFFFD') {
		t.Error("a character was cut in half")
	}
	if strings.Count(got, "é") != maxLineBytes {
		t.Errorf("lost characters: %d", strings.Count(got, "é"))
	}
	if strings.Count(got, "\n") < 2 {
		t.Error("the long line was not split")
	}
}

func TestLogWriterKeepsOrderUnderConcurrentFlush(t *testing.T) {
	sink := &memSink{}
	w := newLogWriter(sink, 1)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				w.flush()
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		w.Write([]byte{byte('a' + i%26), '\n'})
	}
	wg.Wait()
	w.Close()
	got := strings.ReplaceAll(sink.text(), "\n", "")
	if len(got) != 2000 {
		t.Fatalf("lost output: %d", len(got))
	}
	for i := 0; i < len(got); i++ {
		if got[i] != byte('a'+i%26) {
			t.Fatalf("output out of order at %d", i)
		}
	}
}

// ---------------- rollout ----------------

// appFixture adds an application that runs an image, and a Docker that answers for it: old lists the
// containers of the application before the deployment (ids, space separated), running those of them
// that are running, labels their labels (JSON) and state what docker inspect says about the new one.
type appDocker struct {
	old, running, labels, state string
	live                        string // ids of running containers that answer to the live name
	image                       string // labels of the image (JSON)
}

func (f *fixture) app(cfg docker.AppConfig, d *appDocker) *store.Resource {
	f.t.Helper()
	cfg.Source, cfg.Image = "image", "nginx:alpine"
	cfg.Normalize()
	raw, _ := json.Marshal(cfg)
	p, err := f.st.Projects()
	if err != nil || len(p) == 0 {
		f.t.Fatal("no project", err)
	}
	r, err := f.st.CreateResource(&store.Resource{EnvironmentID: p[0].Environments[0].ID, ServerID: f.db.ServerID, Kind: store.KindApp, Name: "web", Config: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	inner := healthyDocker(r.UUID)
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "docker ps -aq --filter label="+docker.LabelResource+"="):
			return d.old, nil
		case strings.HasPrefix(cmd, "docker ps -q --filter label="+docker.LabelResource+"="):
			return d.running, nil
		case strings.HasPrefix(cmd, "docker inspect -f '{{if index .NetworkSettings.Networks \""+docker.IngressNetwork+"\"}}yes{{end}}' "):
			for _, id := range strings.Fields(d.live) {
				if strings.Contains(cmd, " '"+id+"' ") {
					return "yes\n", nil
				}
			}
			return "", nil
		case strings.HasPrefix(cmd, "docker image inspect -f '{{json .Config.Labels}}'") && d.image != "":
			return d.image, nil
		case strings.HasPrefix(cmd, "docker inspect -f '{{json .Config.Labels}}'"):
			return d.labels, nil
		case strings.HasPrefix(cmd, "docker inspect -f '{{.Name}}' "):
			// a container of these tests is named like its id
			names := ""
			for _, id := range strings.Fields(strings.TrimPrefix(cmd, "docker inspect -f '{{.Name}}' ")) {
				names += "/" + strings.Trim(id, "'") + "\n"
			}
			return names, nil
		case strings.Contains(cmd, "{{.State.Status}}|") && d.state != "":
			return d.state, nil
		}
		return inner(ctx, cmd)
	}
	return r
}

// step returns the position of the first command containing substr, or -1.
func (f *fakeExec) step(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.cmds {
		if strings.Contains(c, substr) {
			return i
		}
	}
	return -1
}

// lastStep returns the position of the last command containing substr, or -1.
func (f *fakeExec) lastStep(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.cmds) - 1; i >= 0; i-- {
		if strings.Contains(f.cmds[i], substr) {
			return i
		}
	}
	return -1
}

func liveLabels(uuid string, port int) string {
	m := map[string]string{docker.LabelResource: uuid}
	for _, l := range docker.TraefikLabels(uuid, []string{"https://web.example.com"}, port) {
		k, v, _ := strings.Cut(l, "=")
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func TestRolloutFirstContainerIsLiveFromTheStart(t *testing.T) {
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &appDocker{})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	start := f.ex.step("docker create --name '" + name + "'")
	if start < 0 || f.ex.ran("docker run -d --name '"+name+"'") {
		t.Fatalf("nothing answers yet, so the container is created, connected and started:\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	cmd := f.ex.cmds[start]
	for _, want := range []string{
		"--network gethost --restart unless-stopped --network-alias 'gh-" + r.UUID + "'",
		"loadbalancer.server.url=http://gh-" + r.UUID + "-live:80'",
		" >/dev/null && docker network connect --alias 'gh-" + r.UUID + "-live' gethost-ingress '" + name + "' && docker start '" + name + "'",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("%q missing in %s", want, cmd)
		}
	}
	if f.ex.ran("docker stop") {
		t.Error("there is nothing to stop")
	}
}

func TestRolloutKeepsTheOldContainerAnsweringUntilTheNewOneIsHealthy(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "old1 gone2", running: "old1", live: "old1"}
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 80)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	start := f.ex.step("docker run -d --name '" + name + "'")
	healthy := f.ex.step("{{.State.Status}}|")
	goLive := f.ex.step("docker network connect --alias 'gh-" + r.UUID + "-live' gethost-ingress '" + name + "'")
	remove := f.ex.step("docker stop -t 15 old1 gone2 >/dev/null 2>&1; docker rm -f -v old1 gone2")
	if !(start >= 0 && start < healthy && healthy < goLive && goLive < remove) {
		t.Fatalf("order: start %d, health %d, new answers %d, old removed %d\n%s",
			start, healthy, goLive, remove, strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("gethost-ingress 'old1'") {
		t.Error("the container that answers already needs no connecting")
	}
	if strings.Contains(f.ex.cmds[start], docker.IngressNetwork) {
		t.Errorf("the new container must start off the ingress network: %s", f.ex.cmds[start])
	}
	if !strings.Contains(f.logs(d), "The new container takes requests now.") {
		t.Errorf("log:\n%s", f.logs(d))
	}
}

func TestRolloutUnhealthyVersionNeverAnswers(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", live: "old1", state: "exited|none|0|1\n"}
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 80)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	if f.ex.ran("gethost-ingress '" + name + "'") {
		t.Error("a container that failed its start must never be put behind the live name")
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old1") {
		t.Error("the running container must be left alone")
	}
	if f.ex.lastStep("docker rm -f -v '"+name+"' >/dev/null 2>&1") < f.ex.step("docker run -d --name '"+name+"'") {
		t.Error("the failed container must be removed")
	}
	if !strings.Contains(f.logs(d), "the container exited during startup (exit code 1)") {
		t.Errorf("log:\n%s", f.logs(d))
	}
}

func TestRolloutStopsFirstWhenThePortChanges(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", live: "old1"}
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 8080) // the running container listens on another port
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	stop, start := f.ex.step("docker stop -t 30 old1"), f.ex.step("docker create --name '"+name+"'")
	if stop < 0 || start < 0 || stop > start {
		t.Fatalf("the old container is stopped (%d) before the new one starts (%d)\n%s", stop, start, strings.Join(f.ex.cmds, "\n"))
	}
	if !strings.Contains(f.logs(d), "The port changed") {
		t.Errorf("log:\n%s", f.logs(d))
	}

	// a container without routes, or one routed to the same port, is replaced side by side
	for _, labels := range []string{`{"host.get.resource":"x"}`, `{"traefik.http.services.gh-x.loadbalancer.server.port":"80"}`} {
		f := newFixture(t)
		r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &appDocker{old: "old1", running: "old1", live: "old1", labels: labels})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "success")
		if f.ex.ran("docker stop -t 30") || !f.ex.ran("docker run -d --name") {
			t.Errorf("labels %s: expected a side-by-side rollout", labels)
		}
	}
}

// A container can be running without answering to the live name: one left behind by a deployment that
// was cut off before its container had proven itself, or one started before the live name existed.
// It is never given the name; the new container takes it as it starts, and the other is removed.
func TestRolloutNeverPromotesAContainerThatDidNotProveItself(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "stray1", running: "stray1"} // running, but not live
	r := f.app(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 8080)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	if f.ex.ran("gethost-ingress 'stray1'") {
		t.Errorf("the stray container was connected to the ingress network:\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	start, remove := f.ex.step("docker create --name '"+name+"'"), f.ex.step("docker rm -f -v stray1")
	if start < 0 || remove < start || f.ex.ran("docker stop -t 30") {
		t.Errorf("the new container starts live (%d), then the stray one is removed (%d)\n%s", start, remove, strings.Join(f.ex.cmds, "\n"))
	}
}

func TestRolloutWithVolumesBringsTheOldContainerBack(t *testing.T) {
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", state: "exited|none|0|1\n"}
	r := f.app(docker.AppConfig{Port: 80, Volumes: []string{"data:/data"}}, dock)
	dock.labels = `{}`
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	stop, back := f.ex.step("docker stop -t 30 old1"), f.ex.step("docker start old1")
	if stop < 0 || back < stop {
		t.Fatalf("stopped first (%d), started again after the failure (%d)\n%s", stop, back, strings.Join(f.ex.cmds, "\n"))
	}
}

// ---------------- deployments cut off by a crash ----------------

// crashed describes what Docker holds after GET.host died during the rollout of an application.
// Every list is what docker ps answers poll after poll; the last answer repeats.
type crashed struct {
	phase    string
	own      []string // containers of the deployment
	all      []string // all containers of the application
	answered []string // those that have answered for it (on the ingress network), in any state
	up       []string // the running ones
	stopped  []string // those that answered and are stopped

	mu    sync.Mutex
	asked map[string]int
}

func (c *crashed) next(key string, answers []string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.asked == nil {
		c.asked = map[string]int{}
	}
	c.asked[key]++
	if len(answers) == 0 {
		return "", nil
	}
	return answers[min(c.asked[key], len(answers))-1], nil
}

func (c *crashed) polls(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked[key]
}

// interrupted records an application deployment that was running when GET.host died.
func (f *fixture) interrupted(c *crashed) (*store.Resource, *store.Deployment) {
	f.t.Helper()
	every, watch, step := settleEvery, undoWatch, undoStep
	settleEvery, undoWatch, undoStep = 20*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond
	f.t.Cleanup(func() { settleEvery, undoWatch, undoStep = every, watch, step })
	r := f.app(docker.AppConfig{Port: 80}, &appDocker{})
	d, err := f.st.CreateDeployment(r.ID, "manual", "", "")
	if err != nil {
		f.t.Fatal(err)
	}
	f.st.StartDeployment(d.ID)
	f.st.SetResourceStatus(r.ID, "deploying")
	if err := f.st.SetDeploymentPhase(d.ID, c.phase); err != nil {
		f.t.Fatal(err)
	}
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		ofApp := "docker ps -aq --filter label=" + docker.LabelResource + "=" + r.UUID + " --filter label=" + docker.LabelDeploy
		switch cmd {
		case "docker ps -aq --filter label=" + docker.LabelDeploy + "=" + d.UUID:
			return c.next("own", c.own)
		case ofApp:
			return c.next("all", c.all)
		case ofApp + " --filter network=" + docker.IngressNetwork:
			return c.next("answered", c.answered)
		case ofApp + " --filter status=running --filter status=restarting":
			return c.next("up", c.up)
		case ofApp + " --filter network=" + docker.IngressNetwork + " --filter status=exited":
			return c.next("stopped", c.stopped)
		}
		return inner(ctx, cmd)
	}
	return r, d
}

func (f *fixture) waitFor(what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %s\n%s", what, strings.Join(f.ex.cmds, "\n"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// free waits until the application is no longer held by the clean-up.
func (f *fixture) free(r *store.Resource) {
	f.t.Helper()
	f.waitFor("the application to be free again", func() bool {
		return !errors.Is(f.e.Exclusive(r.ID, func() error { return nil }), ErrBusy)
	})
}

func (f *fixture) held(r *store.Resource) bool {
	return errors.Is(f.e.Exclusive(r.ID, func() error { return nil }), ErrBusy)
}

// The new container was still proving itself next to the running version: it is removed, and the
// version that was running keeps running.
func TestInterruptedRolloutLeavesNoContainerBehind(t *testing.T) {
	f := newFixture(t)
	c := &crashed{phase: store.PhaseRollout, own: []string{"new1", ""}, answered: []string{"old1"}, up: []string{"old1"}}
	r, d := f.interrupted(c)
	f.start()
	f.waitStatus(d, "failed")
	f.free(r)
	if !f.ex.ran("docker rm -f -v new1") || !strings.Contains(f.logs(d), "removed the container this deployment had started") {
		t.Errorf("the container of the interrupted deployment stays\n%s\n%s", f.logs(d), strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker start") {
		t.Errorf("nothing to start: the previous version is running\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if c.polls("up") < 5 {
		t.Errorf("watched for %d polls only", c.polls("up"))
	}
}

// The deployment had stopped the previous container to take its place (volumes, host ports): that
// one is started again, as after any failed deployment.
func TestInterruptedRolloutBringsThePreviousContainerBack(t *testing.T) {
	f := newFixture(t)
	c := &crashed{phase: store.PhaseRollout, own: []string{"new1", ""}, answered: []string{"old1\nnew1"},
		up: []string{"", "old1"}, stopped: []string{"old1"}}
	r, d := f.interrupted(c)
	f.start()
	f.free(r)
	if remove, back := f.ex.step("docker rm -f -v new1"), f.ex.step("docker start old1"); remove < 0 || back < remove {
		t.Errorf("removed (%d), then started the previous one (%d)\n%s", remove, back, strings.Join(f.ex.cmds, "\n"))
	}
	if !strings.Contains(f.logs(d), "started the previous container again") || strings.Count(f.logs(d), "started the previous") != 1 {
		t.Errorf("log:\n%s", f.logs(d))
	}
}

// What GET.host was doing when it died goes on without it. The previous container was being stopped:
// Docker finishes that a few seconds later, and the container is started again. The new container
// was being created: it appears a moment later, and is removed.
func TestInterruptedRolloutWatchesWhatWasUnderWay(t *testing.T) {
	f := newFixture(t)
	c := &crashed{phase: store.PhaseRollout, own: []string{"", "", "new1", ""}, answered: []string{"old1"},
		up: []string{"old1", "", "old1"}, stopped: []string{"old1"}}
	r, _ := f.interrupted(c)
	f.start()
	f.free(r)
	if !f.ex.ran("docker start old1") || !f.ex.ran("docker rm -f -v new1") {
		t.Errorf("polls: %d\n%s", c.polls("up"), strings.Join(f.ex.cmds, "\n"))
	}
}

// A container that is all the application has is never taken away (the first deployment).
func TestInterruptedRolloutNeverTakesTheApplicationDown(t *testing.T) {
	f := newFixture(t)
	r, d := f.interrupted(&crashed{phase: store.PhaseRollout, own: []string{"new1"}, answered: []string{"new1"}, up: []string{"new1"}})
	f.start()
	f.free(r)
	for _, c := range []string{"docker rm -f -v", "docker start"} {
		if f.ex.ran(c) {
			t.Errorf("unexpected %q\n%s", c, strings.Join(f.ex.cmds, "\n"))
		}
	}
	if !strings.Contains(f.logs(d), "left as it is") {
		t.Errorf("log:\n%s", f.logs(d))
	}
}

// The new container had taken over; only the old one was left to remove. The deployment counts as
// what it was, a success, and the start finishes the job.
func TestInterruptedSwitchIsFinished(t *testing.T) {
	f := newFixture(t)
	c := &crashed{phase: store.PhaseSwitched, own: []string{"new1"}, all: []string{"old1\nnew1", "new1"}}
	r, d := f.interrupted(c)
	f.start()
	f.waitStatus(d, "success")
	f.free(r)
	if !f.ex.ran("docker stop -t 15 old1 >/dev/null 2>&1; docker rm -f -v old1") {
		t.Errorf("the old container stays\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.ran("docker rm -f -v new1") || f.ex.ran("docker start") {
		t.Errorf("the new container must stay as it is\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	logs := f.logs(d)
	if !strings.Contains(logs, "had taken over") || !strings.Contains(logs, "removed the previous container") || strings.Contains(logs, "interrupted") {
		t.Errorf("log:\n%s", logs)
	}
}

// The commands that were under way may have removed the old container already.
func TestInterruptedSwitchWithNothingLeftToDo(t *testing.T) {
	f := newFixture(t)
	r, d := f.interrupted(&crashed{phase: store.PhaseSwitched, own: []string{"new1"}, all: []string{"new1"}})
	f.start()
	f.waitStatus(d, "success")
	f.free(r)
	for _, c := range []string{"docker stop", "docker rm", "docker start"} {
		if f.ex.ran(c) {
			t.Errorf("unexpected %q\n%s", c, strings.Join(f.ex.cmds, "\n"))
		}
	}
}

// Cut off while it was still building: no container was touched, so there is nothing to look at —
// the application is not even held.
func TestInterruptedBuildTouchesNothing(t *testing.T) {
	f := newFixture(t)
	r, d := f.interrupted(&crashed{phase: ""})
	f.start()
	f.waitStatus(d, "failed")
	if f.held(r) {
		t.Error("the application is held although the deployment had not touched a container")
	}
	if f.ex.ran("label=" + docker.LabelDeploy) {
		t.Errorf("unexpected clean-up\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// GET.host may start before Docker does. The clean-up is tried again, and the next deployment of the
// application waits for it.
func TestInterruptedRolloutWaitsForTheServer(t *testing.T) {
	f := newFixture(t)
	r, d := f.interrupted(&crashed{phase: store.PhaseRollout, own: []string{"new1", ""}, answered: []string{"old1"}, up: []string{"old1"}})
	var mu sync.Mutex
	failures := 3
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		mu.Lock()
		down := failures > 0
		if down && strings.HasPrefix(cmd, "docker ps -aq --filter label="+docker.LabelDeploy+"=") {
			failures--
		}
		mu.Unlock()
		if down {
			return "Cannot connect to the Docker daemon", errors.New("exit status 1")
		}
		return inner(ctx, cmd)
	}
	next, _ := f.st.CreateDeployment(r.ID, "manual", "", "")
	f.start()
	f.waitStatus(d, "failed")
	f.waitStatus(next, "success")
	undone, deployed := f.ex.step("docker rm -f -v new1"), f.ex.step("docker create --name")
	if undone < 0 || deployed < undone {
		t.Errorf("the interrupted deployment is undone (%d) before the next one starts (%d)\n%s", undone, deployed, strings.Join(f.ex.cmds, "\n"))
	}
}

// A rollout records how far it got, so that a start after a crash knows what to do.
func TestRolloutRecordsItsPhases(t *testing.T) {
	f := newFixture(t)
	r := f.app(docker.AppConfig{Port: 80}, &appDocker{old: "old1", running: "old1", live: "old1"})
	var atCreate, atRemove string
	inner := f.ex.handle
	var d *store.Deployment
	var mu sync.Mutex
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		mu.Lock()
		cur := d
		mu.Unlock()
		if cur != nil {
			if now, err := f.st.DeploymentByID(cur.ID); err == nil {
				mu.Lock()
				switch {
				case strings.HasPrefix(cmd, "docker run -d"):
					atCreate = now.Phase
				case strings.HasPrefix(cmd, "docker stop -t 15 old1"):
					atRemove = now.Phase
				}
				mu.Unlock()
			}
		}
		return inner(ctx, cmd)
	}
	mu.Lock()
	d, _ = f.st.CreateDeployment(r.ID, "manual", "", "")
	mu.Unlock()
	f.start()
	f.waitStatus(d, "success")
	mu.Lock()
	defer mu.Unlock()
	if atCreate != store.PhaseRollout || atRemove != store.PhaseSwitched {
		t.Errorf("phase when the container was started: %q, when the old one was removed: %q\n%s", atCreate, atRemove, strings.Join(f.ex.cmds, "\n"))
	}
}

// Databases and compose projects are not rolled out container by container: nothing is undone.
func TestInterruptedDatabaseDeploymentIsOnlyRecorded(t *testing.T) {
	f := newFixture(t)
	d, _ := f.st.CreateDeployment(f.db.ID, "manual", "", "")
	f.st.StartDeployment(d.ID)
	f.start()
	f.waitStatus(d, "failed")
	if f.held(f.db) {
		t.Error("the database is held although there is nothing to undo")
	}
	if f.ex.ran("label=" + docker.LabelDeploy) {
		t.Errorf("unexpected clean-up\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// ---------------- the moment after a deployment ----------------

// Whoever sees a deployment finish may act on the resource at once. The engine still looks at the
// containers at that moment: the action waits for that instead of being turned away.
func TestActionRightAfterADeploymentIsNotTurnedAway(t *testing.T) {
	f := newFixture(t)
	f.start()
	looking, goOn := f.blockOn(docker.PSCommand)
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.waitVisible(d, "success")
	f.reached(looking, docker.PSCommand) // the result is recorded, the engine has not let go of the resource yet

	done := make(chan error, 1)
	go func() {
		_, err := f.e.Action(context.Background(), f.db, "restart")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the action did not wait for the engine: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(goOn)
	if err := <-done; err != nil {
		t.Fatalf("an action right after the deployment finished: %v", err)
	}
	if !f.ex.ran(docker.ActionCommand(f.db.UUID, "restart")) {
		t.Error("the action never ran")
	}
}

// A deployment that is still at work turns actions away at once, as before.
func TestActionDuringADeploymentIsTurnedAway(t *testing.T) {
	f := newFixture(t)
	f.start()
	entered, release := f.blockOn("docker run")
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(entered, "docker run")
	began := time.Now()
	if _, err := f.e.Action(context.Background(), f.db, "restart"); !errors.Is(err, ErrBusy) {
		t.Fatalf("got %v, want ErrBusy", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("the refusal took %v", took)
	}
	close(release)
	f.waitStatus(d, "success")
}

// ---------------- databases: nothing may leave one stopped ----------------

// databaseStarted tells whether the container of the test database was started.
func (f *fixture) databaseStarted() bool {
	return f.ex.ran("docker run -d --name " + q(docker.ContainerName(f.db.UUID)))
}

// databaseBack tells whether the container that was set aside got its name back and was started.
func (f *fixture) databaseBack() bool {
	return f.ex.ran(docker.PutBack(f.db.UUID, true))
}

// A deployment that is cancelled while the running container is being stopped does not end there:
// the cancellation must not leave the database down. Nothing new is started any more — the
// container that was running runs again.
func TestCancelDoesNotLeaveADatabaseStopped(t *testing.T) {
	f := newFixture(t)
	f.start()
	stopping, goOn := f.blockOn("docker stop -t 60")
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(stopping, "docker stop -t 60")
	if !f.e.Cancel(d) {
		t.Fatal("cancelling a running deployment should succeed")
	}
	time.Sleep(100 * time.Millisecond)
	if got := f.status(d); got != "running" {
		t.Fatalf("the deployment ended (%s) while the database was stopped", got)
	}
	close(goOn)
	f.waitStatus(d, "cancelled")
	if !f.databaseBack() {
		t.Errorf("the database was stopped and never started again\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.databaseStarted() {
		t.Errorf("a new container was started for a cancelled deployment\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// The same when GET.host shuts down in that moment: it waits for the new container.
func TestShutdownDoesNotLeaveADatabaseStopped(t *testing.T) {
	f := newFixture(t)
	stop := f.start()
	stopping, goOn := f.blockOn("docker stop -t 60")
	d, _ := f.e.Enqueue(f.db, "manual", "", "")
	f.reached(stopping, "docker stop -t 60")
	stop()
	if f.e.Wait(150 * time.Millisecond) {
		t.Fatal("the engine stopped while the database was down")
	}
	close(goOn)
	if !f.e.Wait(10 * time.Second) {
		t.Fatal("engine did not stop")
	}
	if got := f.status(d); got != "cancelled" {
		t.Errorf("status %q", got)
	}
	if !f.databaseBack() {
		t.Errorf("the database was stopped and never started again\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// A running container that cannot be stopped, or cannot be set aside, keeps serving, and the
// deployment says why it failed.
func TestDatabaseThatCannotBeReplacedKeepsRunning(t *testing.T) {
	for _, step := range []string{"docker stop -t 60", "docker rename"} {
		f := newFixture(t)
		inner := f.ex.handle
		name := q(docker.ContainerName(f.db.UUID))
		f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
			if strings.HasPrefix(cmd, step+" "+name) {
				return "", errors.New("exit status 1")
			}
			return inner(ctx, cmd)
		}
		f.start()
		d, _ := f.e.Enqueue(f.db, "manual", "", "")
		f.waitStatus(d, "failed")
		if f.databaseStarted() {
			t.Errorf("%s fails: a second container was started although the first one is still there", step)
		}
		if !f.ex.ran("docker start " + name) {
			t.Errorf("%s fails: the container was not started again\n%s", step, strings.Join(f.ex.cmds, "\n"))
		}
		if !strings.Contains(f.logs(d), "(it was started again)") {
			t.Errorf("%s fails: log:\n%s", step, f.logs(d))
		}
		if f.ex.ran("docker rm ") {
			t.Errorf("%s fails: a container was removed\n%s", step, strings.Join(f.ex.cmds, "\n"))
		}
	}
}

// dbInterrupted records a database deployment that was replacing the container when GET.host
// died. The container is then found in the given states, one answer per look.
func (f *fixture) dbInterrupted(states ...string) (*store.Deployment, *crashed) {
	f.t.Helper()
	every, watch, gone, step := settleEvery, dbWatch, dbGone, undoStep
	settleEvery, dbWatch, dbGone, undoStep = 20*time.Millisecond, 120*time.Millisecond, 30*time.Millisecond, 10*time.Millisecond
	f.t.Cleanup(func() { settleEvery, dbWatch, dbGone, undoStep = every, watch, gone, step })
	d, err := f.st.CreateDeployment(f.db.ID, "manual", "", "")
	if err != nil {
		f.t.Fatal(err)
	}
	f.st.StartDeployment(d.ID)
	f.st.SetResourceStatus(f.db.ID, "deploying")
	if err := f.st.SetDeploymentPhase(d.ID, store.PhaseRollout); err != nil {
		f.t.Fatal(err)
	}
	c := &crashed{}
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if strings.Contains(cmd, "docker inspect -f '{{.State.Status}}' "+q(docker.ContainerName(f.db.UUID))) {
			return c.next("state", states)
		}
		return inner(ctx, cmd)
	}
	return d, c
}

func (f *fixture) deployments(r *store.Resource) []store.Deployment {
	f.t.Helper()
	all, err := f.st.Deployments(r.ID, 50)
	if err != nil {
		f.t.Fatal(err)
	}
	return all
}

// GET.host died after the new container was started: there is nothing to repair.
func TestInterruptedDatabaseSwapThatWasDone(t *testing.T) {
	f := newFixture(t)
	d, c := f.dbInterrupted("running")
	f.start()
	f.waitStatus(d, "failed")
	if !f.held(f.db) {
		t.Error("the database is not held while it is watched")
	}
	f.free(f.db)
	if c.polls("state") < 3 {
		t.Errorf("the container was looked at %d times: it was not watched", c.polls("state"))
	}
	if f.ex.ran("docker start ") || len(f.deployments(f.db)) != 1 {
		t.Errorf("a running database was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if cur, _ := f.st.ResourceByID(f.db.ID); cur.Status != "running" {
		t.Errorf("status %q after the clean-up", cur.Status)
	}
}

// GET.host died while the running container was being stopped: the container is started again.
func TestInterruptedDatabaseSwapStartsTheStoppedContainer(t *testing.T) {
	f := newFixture(t)
	d, _ := f.dbInterrupted("running", "exited", "running")
	f.start()
	f.waitStatus(d, "failed")
	f.free(f.db)
	if !f.ex.ran("docker start " + q(docker.ContainerName(f.db.UUID))) {
		t.Fatalf("the stopped database was not started\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if !strings.Contains(f.logs(d), "started the database again") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if len(f.deployments(f.db)) != 1 {
		t.Error("the database was deployed again although its container only had to be started")
	}
}

// GET.host died between removing the old container and starting the new one: the database is
// deployed again, on its untouched data volume.
func TestInterruptedDatabaseSwapDeploysAMissingContainerAgain(t *testing.T) {
	f := newFixture(t)
	d, _ := f.dbInterrupted("gone")
	f.start()
	f.waitStatus(d, "failed")
	f.waitFor("a new deployment of the database", func() bool { return len(f.deployments(f.db)) == 2 })
	var again store.Deployment
	for _, x := range f.deployments(f.db) {
		if x.ID != d.ID {
			again = x
		}
	}
	if again.Trigger != "after an interruption" {
		t.Errorf("trigger %q", again.Trigger)
	}
	f.waitStatus(&again, "success")
	if !f.databaseStarted() {
		t.Errorf("no container was started\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if !strings.Contains(f.logs(d), "deploying the database again") {
		t.Errorf("log:\n%s", f.logs(d))
	}
	if f.ex.ran("docker volume rm") {
		t.Error("the data volume was touched")
	}
}

// A container that is missing for a moment (it is being replaced by a command that survived the
// crash) is not taken for a lost database.
func TestInterruptedDatabaseSwapIgnoresAShortGap(t *testing.T) {
	f := newFixture(t)
	d, _ := f.dbInterrupted("gone", "running")
	f.start()
	f.waitStatus(d, "failed")
	f.free(f.db)
	if len(f.deployments(f.db)) != 1 || f.ex.ran("docker start ") {
		t.Errorf("a container that was only missing for a moment was replaced\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// ---------------- what the status sync may believe ----------------

// Settled tells the status sync whether a look at the containers is still worth anything: not
// while the resource is worked on, and not when that work ended after the look.
func TestSettled(t *testing.T) {
	f := newFixture(t)
	early := time.Now()
	if !f.e.Settled(f.db.ID, early) {
		t.Fatal("a resource nothing ever worked on is not settled")
	}
	inside, leave, left := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		f.e.Exclusive(f.db.ID, func() error { close(inside); <-leave; return nil })
		close(left)
	}()
	<-inside
	if f.e.Settled(f.db.ID, time.Now()) {
		t.Error("settled while an action holds the resource")
	}
	close(leave)
	<-left
	if f.e.Settled(f.db.ID, early) {
		t.Error("a look from before the action is still believed")
	}
	time.Sleep(2 * time.Millisecond)
	if !f.e.Settled(f.db.ID, time.Now()) {
		t.Error("a look from after the action is not believed")
	}
}

// An action records the new status before it lets go of the resource, so nothing that starts
// right after it (a deployment, the status sync) is overwritten by a late look.
func TestActionRecordsTheStatusBeforeLettingGo(t *testing.T) {
	f := newFixture(t)
	looking, goOn := f.blockOn(docker.PSCommand)
	done := make(chan error, 1)
	go func() {
		_, err := f.e.Action(context.Background(), f.db, "restart")
		done <- err
	}()
	f.reached(looking, docker.PSCommand)
	if !f.held(f.db) {
		t.Error("the resource was released before its status was recorded")
	}
	close(goOn)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if cur, _ := f.st.ResourceByID(f.db.ID); cur.Status != "running" {
		t.Errorf("status %q after the action", cur.Status)
	}
	if f.held(f.db) {
		t.Error("the resource is still held after the action")
	}
}

// A member's database runs on the member's own network, with a cap on its processes; an
// administrator's on the shared one, as before.
func TestMembersResourcesGetTheirOwnNetworks(t *testing.T) {
	f := newFixture(t)
	if p := f.e.Placement(f.db); p.Member || p.Nets != docker.DefaultNetworks {
		t.Errorf("a project of nobody's: %+v", p)
	}
	admin, _ := f.st.CreateUser("admin@example.com", "x", true)
	member, _ := f.st.CreateUser("member@example.com", "x", false)
	own := func(u *store.User) {
		if _, err := f.st.DB.Exec(`UPDATE projects SET owner_id=?`, u.ID); err != nil {
			t.Fatal(err)
		}
	}
	own(admin)
	if p := f.e.Placement(f.db); p.Member || p.Nets != docker.DefaultNetworks {
		t.Errorf("an administrator's project: %+v", p)
	}
	own(member)
	want := docker.MemberNetworks(member.ID)
	if p := f.e.Placement(f.db); !p.Member || p.Nets != want {
		t.Errorf("a member's project: %+v", p)
	}

	f.start()
	d, err := f.e.Enqueue(f.db, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.waitStatus(d, "success")
	all := strings.Join(f.ex.cmds, "\n")
	for _, s := range []string{"docker network create -o com.docker.network.bridge.name=ghm2 " + want.Shared, "docker network create -o com.docker.network.bridge.name=ghmi2 " + want.Ingress, "--network " + want.Shared + " ", "--pids-limit 512"} {
		if !strings.Contains(all, s) {
			t.Errorf("the member's deployment does not %q", s)
		}
	}
	if strings.Contains(all, "--network gethost ") {
		t.Error("the member's database joined the shared network")
	}
}
