package scheduler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

// fakeServer answers commands with a handler, as a server would.
type fakeServer struct {
	handle func(cmd string) (string, error)
}

func (f *fakeServer) Run(ctx context.Context, cmd string, out io.Writer) error {
	text, err := f.handle(cmd)
	if out != nil {
		io.WriteString(out, text)
	}
	return err
}

func (f *fakeServer) Output(ctx context.Context, cmd string) (string, error) {
	var b bytes.Buffer
	err := f.Run(ctx, cmd, &b)
	return strings.TrimSpace(b.String()), err
}

func (f *fakeServer) WriteFile(context.Context, string, []byte, os.FileMode) error { return nil }
func (f *fakeServer) OS(context.Context) string                                    { return "linux" }
func (f *fakeServer) BaseDir() string                                              { return "/srv/gethost" }

type world struct {
	st *store.Store
	sv *store.Server
	r  *store.Resource
	ex *fakeServer
	s  *Scheduler
}

func newWorld(t *testing.T) *world {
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
	r, err := st.CreateResource(&store.Resource{EnvironmentID: p.Environments[0].ID, ServerID: sv.ID, Kind: store.KindApp, Name: "web", Config: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	w := &world{st: st, sv: sv, r: r, ex: &fakeServer{}}
	e := deploy.New(st, t.TempDir(), nil)
	e.Dial = func(*store.Server) (executor.Executor, error) { return w.ex, nil }
	w.s = &Scheduler{Store: st, Engine: e, servers: map[int64]*serverState{}}
	return w
}

func (w *world) status(t *testing.T) string {
	t.Helper()
	cur, err := w.st.ResourceByID(w.r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return cur.Status
}

// The status sync writes down what the containers say.
func TestSyncRecordsWhatTheServerSays(t *testing.T) {
	w := newWorld(t)
	w.st.SetResourceStatus(w.r.ID, "running")
	w.ex.handle = func(cmd string) (string, error) {
		if cmd == docker.PSCommand {
			return w.r.UUID + "||exited|Exited (1) 2 seconds ago\n", nil
		}
		return "", nil
	}
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "exited" {
		t.Fatalf("status %q, want exited", got)
	}
}

// While the sync looks at the server, an action starts the application and records "running".
// What the sync saw is older than that and must not turn the application into a stopped one.
func TestSyncDoesNotOverwriteANewerStatusWithAnOlderLook(t *testing.T) {
	w := newWorld(t)
	w.st.SetResourceStatus(w.r.ID, "exited")
	w.ex.handle = func(cmd string) (string, error) {
		if cmd != docker.PSCommand {
			return "", nil
		}
		answer := w.r.UUID + "||exited|Exited (1) 2 seconds ago\n" // the look, taken now
		// … and before the answer arrives, the application is started
		if err := w.s.Engine.Exclusive(w.r.ID, func() error {
			w.st.SetResourceStatus(w.r.ID, "running")
			return nil
		}); err != nil {
			t.Error(err)
		}
		return answer, nil
	}
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "running" {
		t.Fatalf("status %q: an older look overwrote what the action recorded", got)
	}

	// the next round sees the server as it is now and is believed again
	w.ex.handle = func(cmd string) (string, error) {
		if cmd == docker.PSCommand {
			return w.r.UUID + "||exited|Exited (1) 1 second ago\n", nil
		}
		return "", nil
	}
	time.Sleep(2 * time.Millisecond)
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "exited" {
		t.Fatalf("status %q: a fresh look was not believed", got)
	}
}

// A resource that is being worked on right now is left alone.
func TestSyncLeavesAHeldResourceAlone(t *testing.T) {
	w := newWorld(t)
	w.st.SetResourceStatus(w.r.ID, "deploying")
	w.ex.handle = func(cmd string) (string, error) { return "", nil } // no container yet
	inside, leave, left := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		w.s.Engine.Exclusive(w.r.ID, func() error { close(inside); <-leave; return nil })
		close(left)
	}()
	<-inside
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	close(leave)
	<-left
	if got := w.status(t); got != "deploying" {
		t.Fatalf("status %q: the sync wrote over a resource that was being worked on", got)
	}
}

func TestBackupInterval(t *testing.T) {
	for schedule, want := range map[string]time.Duration{
		"hourly": time.Hour, "daily": 24 * time.Hour, "weekly": 7 * 24 * time.Hour, "off": 0, "": 0, "yearly": 0,
	} {
		if got := backupInterval(schedule); got != want {
			t.Errorf("backupInterval(%q) = %v, want %v", schedule, got, want)
		}
	}
}

func TestBackupDue(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	// history is newest first; each entry is a status and how long ago the backup was made
	type past struct {
		status string
		ago    time.Duration
	}
	day := 24 * time.Hour
	cases := []struct {
		name    string
		every   time.Duration
		history []past
		want    bool
	}{
		{"schedule off", 0, nil, false},
		{"never backed up", day, nil, true},
		{"backed up an hour ago", day, []past{{"success", time.Hour}}, false},
		{"backed up a day ago", day, []past{{"success", day}}, true},
		{"one is running", day, []past{{"running", 3 * day}, {"success", 4 * day}}, false},
		{"failed half an hour ago", day, []past{{"failed", 30 * time.Minute}, {"success", day}}, false},
		{"failed an hour ago: try again", day, []past{{"failed", time.Hour}, {"success", day + time.Hour}}, true},
		{"failed three times: one more early try", day, []past{{"failed", time.Hour}, {"failed", 2 * time.Hour}, {"failed", 3 * time.Hour}, {"success", 2 * day}}, true},
		{"failed four times: back to the normal rhythm", day, []past{{"failed", time.Hour}, {"failed", 2 * time.Hour}, {"failed", 3 * time.Hour}, {"failed", 4 * time.Hour}}, false},
		{"failed four times, a day ago", day, []past{{"failed", day}, {"failed", day + time.Hour}, {"failed", day + 2*time.Hour}, {"failed", day + 3*time.Hour}}, true},
		{"an old failure before a success does not count", day, []past{{"success", 2 * time.Hour}, {"failed", 3 * time.Hour}}, false},
		{"hourly, failed 20 minutes ago", time.Hour, []past{{"failed", 20 * time.Minute}}, false},
		{"hourly, failed an hour ago", time.Hour, []past{{"failed", time.Hour}}, true},
	}
	for _, c := range cases {
		var history []store.Backup
		for _, p := range c.history {
			history = append(history, store.Backup{Status: p.status, CreatedAt: now.Add(-p.ago)})
		}
		if got := backupDue(history, c.every, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// What was stopped on purpose is not reported as a failure: Docker says "exited" for a stopped
// container, and the status sync leaves "stopped" in place for as long as nothing runs.
func TestSyncKeepsAStoppedResourceStopped(t *testing.T) {
	w := newWorld(t)
	notes := &recorder{}
	w.s.Notifier = notes
	w.st.SetResourceStatus(w.r.ID, "stopped")
	answer := w.r.UUID + "||exited|Exited (137) 2 minutes ago\n"
	w.ex.handle = func(cmd string) (string, error) {
		if cmd == docker.PSCommand {
			return answer, nil
		}
		return "", nil
	}
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "stopped" {
		t.Fatalf("status %q, want stopped", got)
	}

	// somebody starts it by hand: that is seen …
	answer = w.r.UUID + "||running|Up 1 second\n"
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "running" {
		t.Fatalf("status %q, want running", got)
	}
	// … and when it goes down by itself afterwards, that is a failure worth telling about
	answer = w.r.UUID + "||exited|Exited (1) 1 second ago\n"
	w.s.syncServer(context.Background(), w.sv, &serverState{})
	if got := w.status(t); got != "exited" {
		t.Fatalf("status %q, want exited", got)
	}
	if len(notes.events) != 1 || notes.events[0] != "resource_down" {
		t.Fatalf("notifications %v, want one resource_down", notes.events)
	}
}

// A server that stops answering turns what ran into "unknown" — but what was stopped is still
// stopped when the server is back.
func TestSyncKeepsAStoppedResourceStoppedWhileItsServerIsAway(t *testing.T) {
	w := newWorld(t)
	w.st.SetResourceStatus(w.r.ID, "stopped")
	other, err := w.st.CreateResource(&store.Resource{EnvironmentID: w.r.EnvironmentID, ServerID: w.sv.ID, Kind: store.KindApp, Name: "api", Config: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	w.st.SetResourceStatus(other.ID, "running")
	down := true
	w.ex.handle = func(cmd string) (string, error) {
		if down {
			return "", errors.New("Cannot connect to the Docker daemon")
		}
		if cmd == docker.PSCommand {
			return w.r.UUID + "||exited|Exited (137) 3 hours ago\n" + other.UUID + "||running|Up 3 hours\n", nil
		}
		return "", nil
	}
	st := &serverState{}
	for i := 0; i < failuresBeforeDown+1; i++ {
		w.s.syncServer(context.Background(), w.sv, st)
	}
	if cur, _ := w.st.ResourceByID(other.ID); cur.Status != "unknown" {
		t.Fatalf("the running application is %q while the server does not answer, want unknown", cur.Status)
	}
	if got := w.status(t); got != "stopped" {
		t.Fatalf("the stopped application is %q while the server does not answer, want stopped", got)
	}
	down = false
	w.s.syncServer(context.Background(), w.sv, st)
	if cur, _ := w.st.ResourceByID(other.ID); cur.Status != "running" {
		t.Fatalf("the running application is %q after the server came back", cur.Status)
	}
	if got := w.status(t); got != "stopped" {
		t.Fatalf("the stopped application is %q after the server came back, want stopped", got)
	}
}

type recorder struct{ events []string }

func (r *recorder) Notify(event, _, _ string) { r.events = append(r.events, event) }
