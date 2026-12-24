// Package deploy runs deployments and lifecycle actions for resources.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

type Notifier interface {
	Notify(event, title, message string)
}

// Reporter tells the git host of an application how a deployment of one of its commits goes:
// state is pending once the commit is known, then success, failure or error (cancelled).
type Reporter interface {
	Report(r *store.Resource, d *store.Deployment, sha, state string) error
}

var (
	// ErrBusy means a deployment or another operation currently owns the resource.
	ErrBusy = errors.New("a deployment or another operation is in progress for this resource — wait for it or cancel the deployment")
	// ErrNotDeployed means the resource has no containers yet.
	ErrNotDeployed = errors.New("nothing is deployed yet")
)

const (
	deployTimeout   = 60 * time.Minute
	keepDeployments = 50 // finished deployments (with logs) kept per resource
	// wrapUpWait is how long an action waits for a deployment whose result is already recorded
	// to let go of the resource. Looking at the containers once more takes that deployment 20
	// seconds at most.
	wrapUpWait = 30 * time.Second
)

// job is a running deployment.
type job struct {
	cancel    context.CancelFunc
	done      chan struct{}
	cancelled atomic.Bool // a user asked for it
	over      atomic.Bool // its result is recorded: it only tidies up and frees the resource soon
	serverID  int64
}

type Engine struct {
	Store    *store.Store
	DataDir  string // base dir for the local server
	Notifier Notifier
	Reporter Reporter // may be nil

	mu     sync.Mutex
	queue  []int64             // deployment ids waiting for a worker
	jobs   map[int64]*job      // running deployments by id
	busy   map[int64]int64     // resource id -> running deployment id (0: held by an action)
	freed  map[int64]time.Time // resource id -> when it was last released
	parked map[int64][]int64   // resource id -> deployments waiting for the resource
	dbJobs map[int64]bool      // databases with a backup or restore in progress
	wake   chan struct{}
	wg     sync.WaitGroup
	ctx    context.Context // ends when GET.host shuts down

	// Dial, when set, replaces how servers are reached. Tests use it to stand in for Docker hosts.
	Dial func(sv *store.Server) (executor.Executor, error)

	keyMu sync.Mutex
	key   string // see routeKey

	installMu  sync.Mutex
	installing map[int64]bool // servers on which Docker is being installed right now
}

// routeKey returns the value by which the proxies of this installation recognise the containers
// they may route to (see docker.RouteLabels). It is made on first use and kept in the database.
func (e *Engine) routeKey() (string, error) {
	e.keyMu.Lock()
	defer e.keyMu.Unlock()
	if e.key == "" {
		k := e.Store.Setting("route_key", "")
		if k == "" {
			k = store.RandomHex(16)
			if err := e.Store.SetSetting("route_key", k); err != nil {
				return "", fmt.Errorf("could not store the route key of the proxy: %w", err)
			}
		}
		e.key = k
	}
	return e.key, nil
}

func New(s *store.Store, dataDir string, n Notifier) *Engine {
	return &Engine{
		Store: s, DataDir: dataDir, Notifier: n,
		jobs:   map[int64]*job{},
		busy:   map[int64]int64{},
		freed:  map[int64]time.Time{},
		parked: map[int64][]int64{},
		dbJobs: map[int64]bool{},
		wake:   make(chan struct{}, 1),
		ctx:    context.Background(),
	}
}

// ExecutorFor returns the command executor for a server.
func (e *Engine) ExecutorFor(sv *store.Server) (executor.Executor, error) {
	if e.Dial != nil {
		return e.Dial(sv)
	}
	if sv.IsLocal {
		return &executor.Local{Base: e.DataDir}, nil
	}
	if sv.KeyID == nil {
		return nil, errors.New("server has no SSH key configured")
	}
	k, err := e.Store.KeyByID(*sv.KeyID)
	if err != nil {
		return nil, fmt.Errorf("ssh key: %w", err)
	}
	id, user, port := sv.ID, sv.User, sv.Port
	if user == "" {
		user = "root"
	}
	if port == 0 {
		port = 22
	}
	return executor.SSHFor(executor.SSHConfig{
		ID: id, Host: sv.Host, Port: port, User: user, PrivateKey: []byte(k.PrivateKey), HostKey: sv.HostKey,
		// trust on first use: remember the key the server presented, refuse any other key later
		OnHostKey: func(key string) string {
			stored, err := e.Store.PinServerHostKey(id, key)
			if err != nil {
				return key
			}
			return stored
		},
	}), nil
}

func (e *Engine) ExecutorForResource(r *store.Resource) (executor.Executor, *store.Server, error) {
	sv, err := e.Store.ServerByID(r.ServerID)
	if err != nil {
		return nil, nil, err
	}
	ex, err := e.ExecutorFor(sv)
	return ex, sv, err
}

// Start launches the workers. Whatever a previous run of GET.host left unfinished is settled first.
func (e *Engine) Start(ctx context.Context, workers int) {
	e.ctx = ctx
	e.Store.ResetDeployingResources()
	e.Store.FailRunningBackups()
	if running, err := e.Store.DeploymentsByStatus("running"); err == nil {
		for i := range running {
			d := &running[i]
			if d.Phase == store.PhaseSwitched {
				e.Store.AppendDeploymentLog(d.ID, "[gethost] GET.host was restarted just after the new container had taken over: the deployment counts as finished\n")
				e.Store.FinishDeployment(d.ID, "success")
			} else {
				e.Store.AppendDeploymentLog(d.ID, "[gethost] interrupted: GET.host was restarted while this deployment was running\n")
				e.Store.FinishDeployment(d.ID, "failed")
			}
			e.settleInterrupted(d)
		}
	}
	if queued, err := e.Store.DeploymentsByStatus("queued"); err == nil {
		for _, d := range queued {
			e.push(d.ID)
		}
	}
	for i := 0; i < workers; i++ {
		e.wg.Add(1)
		go e.worker(ctx)
	}
}

// How long the server of an interrupted deployment is given to answer. GET.host may start together
// with the machine, before Docker is up.
var (
	settleAttempts = 20
	settleEvery    = 15 * time.Second
)

// What GET.host was doing when it died goes on without it: a command it had started runs to its
// end, and so does Docker. A container that was being stopped still runs for up to 30 seconds; one
// that was being created may appear a moment later. An interrupted rollout is watched this long.
var (
	undoWatch = 40 * time.Second
	undoStep  = 2 * time.Second
)

// settleInterrupted puts the server right after a deployment that was cut off when GET.host died.
// An application rollout is finished, if the new container had already taken over, and undone
// otherwise; a database whose container was being replaced is brought back up. The resource is
// held meanwhile, so that its next deployment starts from a settled state.
func (e *Engine) settleInterrupted(d *store.Deployment) {
	if d.Phase == "" {
		return // it had not touched a container yet
	}
	r, err := e.Store.ResourceByID(d.ResourceID)
	if err != nil {
		return
	}
	settle := e.settle
	switch r.Kind {
	case store.KindApp:
	case store.KindDatabase:
		settle = e.settleDatabase
	default:
		return // compose projects are brought up to date in place by docker compose
	}
	e.mu.Lock()
	if _, taken := e.busy[r.ID]; taken {
		e.mu.Unlock()
		return
	}
	e.busy[r.ID] = 0
	e.mu.Unlock()
	e.background(func(ctx context.Context) {
		defer e.release(r.ID)
		for attempt := 1; ; attempt++ {
			err := settle(ctx, r, d)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				e.RefreshResourceStatus(ctx, r)
				return
			}
			if attempt >= settleAttempts {
				log.Printf("deployment %s of %s was interrupted, and its server could not be tidied up: %v", d.UUID, r.Name, err)
				return
			}
			if sleep(ctx, settleEvery) != nil {
				return
			}
		}
	})
}

// Placement is where a resource's containers go and what they may reach.
type Placement struct {
	Nets docker.Networks
	// Member: the resource belongs to an account that is not an administrator. Its containers are on
	// that account's networks only, are not told the address of the host (host.docker.internal),
	// and run at most MemberPids processes.
	Member bool
}

// MemberPids caps the processes of each container of a member: a fork bomb stays in its container.
const MemberPids = 512

// Placement finds where the containers of a resource go, from the account its project belongs to.
// A resource whose owner cannot be read is treated as a member's: the cautious way.
func (e *Engine) Placement(r *store.Resource) Placement {
	owner, err := e.Store.EnvironmentOwner(r.EnvironmentID)
	if err != nil {
		return Placement{Nets: docker.MemberNetworks(0), Member: true}
	}
	if owner == 0 { // for administrators only
		return Placement{Nets: docker.DefaultNetworks}
	}
	if u, err := e.Store.UserByID(owner); err == nil && u.IsAdmin {
		return Placement{Nets: docker.DefaultNetworks}
	}
	return Placement{Nets: docker.MemberNetworks(owner), Member: true}
}

func (e *Engine) settle(ctx context.Context, r *store.Resource, d *store.Deployment) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, undoWatch+2*time.Minute)
	defer cancel()
	s := &settler{ctx: ctx, ex: ex, e: e, d: d, nets: e.Placement(r).Nets,
		// Containers of application rollouts carry the deployment label; compose projects do not,
		// and are left alone.
		ofApp: fmt.Sprintf("--filter label=%s=%s --filter label=%s", docker.LabelResource, r.UUID, docker.LabelDeploy),
		own:   fmt.Sprintf("--filter label=%s=%s", docker.LabelDeploy, d.UUID),
	}
	if d.Phase == store.PhaseSwitched {
		return s.finish()
	}
	return s.undo()
}

// How an interrupted replacement of a database container is watched: the container may still be
// on its way down (docker stop gives it a minute), or about to be started by a command that
// outlived GET.host. One that stays away is deployed again.
var (
	dbWatch = 75 * time.Second
	dbGone  = 10 * time.Second
)

// settleDatabase makes sure a database runs again after the replacement of its container was cut
// off. If the new container had proven itself, the previous one — set aside until then — is
// removed. If it had not, it goes and the previous one is put back. A stopped container is started,
// and a database that has no container at all (its first one was being created) is deployed again.
// The data volume is never touched.
func (e *Engine) settleDatabase(ctx context.Context, r *store.Resource, d *store.Deployment) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, dbWatch+2*time.Minute)
	defer cancel()
	s := &settler{ctx: ctx, ex: ex, e: e, d: d, nets: e.Placement(r).Nets}
	name := docker.ContainerName(r.UUID)
	verified := d.Phase == store.PhaseSwitched
	if verified {
		// only the tidying up was missing: nothing to watch
		return e.settleAside(ctx, ex, r, true, s.say)
	}
	const gone = "gone"
	state := fmt.Sprintf("docker info >/dev/null 2>&1 || exit 1; docker inspect -f '{{.State.Status}}' %s 2>/dev/null || echo %s", q(name), gone)
	missing := time.Duration(0)
	for waited := time.Duration(0); ; waited += undoStep {
		// A container that is set aside means the new one never proved itself: it goes (also one
		// that a command which outlived GET.host creates a moment from now), the previous one
		// gets its name back and is started below.
		if err := e.settleAside(ctx, ex, r, false, s.say); err != nil {
			return err
		}
		out, err := ex.Output(ctx, state)
		if err != nil {
			return errors.New(firstLine(out, err))
		}
		switch out {
		case "running", "restarting", "paused":
			missing = 0
		case gone:
			if missing += undoStep; missing >= dbGone {
				if _, err := e.Enqueue(r, "after an interruption", "", ""); err != nil {
					return err
				}
				s.say("the database container was gone: deploying the database again")
				return nil
			}
		default: // exited, created …
			missing = 0
			if err := s.docker("start", []string{q(name)}); err != nil {
				return err
			}
			s.say("started the database again")
		}
		if waited >= dbWatch {
			return nil
		}
		if err := sleep(ctx, undoStep); err != nil {
			return err
		}
	}
}

type settler struct {
	ctx        context.Context
	ex         executor.Executor
	e          *Engine
	d          *store.Deployment
	nets       docker.Networks // of the resource
	ofApp, own string          // docker ps filters: the application's containers, and those of the deployment
	said       map[string]bool
}

func (s *settler) list(filters string) ([]string, error) {
	out, err := s.ex.Output(s.ctx, "docker ps -aq "+filters)
	if err != nil {
		return nil, errors.New(firstLine(out, err))
	}
	return strings.Fields(out), nil
}

func (s *settler) docker(cmd string, ids []string) error {
	if out, err := s.ex.Output(s.ctx, "docker "+cmd+" "+strings.Join(ids, " ")+" 2>&1 >/dev/null"); err != nil {
		return errors.New(firstLine(out, err))
	}
	return nil
}

// say adds a line to the log of the deployment, once.
func (s *settler) say(line string) {
	if s.said == nil {
		s.said = map[string]bool{}
	}
	if !s.said[line] {
		s.said[line] = true
		s.e.Store.AppendDeploymentLog(s.d.ID, "[gethost] "+line+"\n")
	}
}

// others returns the application's containers matching filters that are not the deployment's own.
func (s *settler) others(own []string, filters string) ([]string, error) {
	all, err := s.list(s.ofApp + filters)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(id string) bool { return slices.Contains(own, id) }), nil
}

// finish completes a switch: the new container answers, and the ones it replaced go — which is
// also what the commands that were under way when GET.host died are doing.
func (s *settler) finish() error {
	own, err := s.list(s.own)
	if err != nil || len(own) == 0 {
		return err
	}
	old, err := s.others(own, "")
	if err != nil || len(old) == 0 {
		return err
	}
	ids := strings.Join(old, " ")
	// gone already is fine: something else may be removing them at this moment
	s.ex.Run(s.ctx, fmt.Sprintf("docker stop -t 15 %s >/dev/null 2>&1; docker rm -f -v %s >/dev/null 2>&1", ids, ids), nil)
	if left, err := s.others(own, ""); err != nil || len(left) > 0 {
		if err == nil {
			err = fmt.Errorf("could not remove the previous container (%s)", strings.Join(left, " "))
		}
		return err
	}
	s.say("removed the previous container")
	return nil
}

// undo makes the server match a deployment that is recorded as failed: the container it had
// started is gone, and the version that answered before answers again — if the deployment had
// stopped it to make room, it is started.
//
// It never takes an application down: a container that is the only one the application has ever
// had stays (the first deployment).
func (s *settler) undo() error {
	// Containers on the ingress network have answered for the application, or do.
	answered := " --filter network=" + s.nets.Ingress
	for waited := time.Duration(0); ; waited += undoStep {
		own, err := s.list(s.own)
		if err != nil {
			return err
		}
		if len(own) > 0 {
			previous, err := s.others(own, answered)
			if err != nil {
				return err
			}
			if len(previous) == 0 {
				s.say("its container is the only one this application has: left as it is")
				return nil
			}
			if err := s.docker("rm -f -v", own); err != nil {
				return err
			}
			s.say("removed the container this deployment had started")
		}
		up, err := s.list(s.ofApp + " --filter status=running --filter status=restarting")
		if err != nil {
			return err
		}
		if len(up) == 0 {
			stopped, err := s.list(s.ofApp + answered + " --filter status=exited")
			if err != nil {
				return err
			}
			if len(stopped) > 0 {
				if err := s.docker("start", stopped); err != nil {
					return err
				}
				s.say("started the previous container again")
			}
		}
		if waited >= undoWatch {
			return nil
		}
		if err := sleep(s.ctx, undoStep); err != nil {
			return err
		}
	}
}

// Wait blocks until the workers and background jobs have stopped (after the context given to Start
// ended) or the timeout passed. It reports whether everything stopped in time.
func (e *Engine) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Idle reports whether nothing is running or waiting: no deployment, action, backup, restore or
// Docker install. A restart of GET.host at such a moment interrupts nothing.
func (e *Engine) Idle() bool {
	e.mu.Lock()
	idle := len(e.queue) == 0 && len(e.jobs) == 0 && len(e.busy) == 0 && len(e.parked) == 0 && len(e.dbJobs) == 0
	e.mu.Unlock()
	e.installMu.Lock()
	defer e.installMu.Unlock()
	return idle && len(e.installing) == 0
}

// background runs fn as a tracked job that Wait waits for.
func (e *Engine) background(fn func(ctx context.Context)) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		fn(e.ctx)
	}()
}

func (e *Engine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) push(ids ...int64) {
	if len(ids) == 0 {
		return
	}
	e.mu.Lock()
	e.queue = append(e.queue, ids...)
	e.mu.Unlock()
	e.signal()
}

func (e *Engine) pop() (int64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.queue) == 0 {
		return 0, false
	}
	id := e.queue[0]
	e.queue = e.queue[1:]
	if len(e.queue) > 0 {
		e.signal() // more work: wake another worker
	}
	return id, true
}

func (e *Engine) worker(ctx context.Context) {
	defer e.wg.Done()
	for {
		if ctx.Err() != nil {
			return
		}
		id, ok := e.pop()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-e.wake:
			}
			continue
		}
		e.process(ctx, id)
	}
}

// Enqueue creates and queues a deployment. Older deployments of the same resource that have not
// started yet are dropped: only the newest request is worth deploying.
func (e *Engine) Enqueue(r *store.Resource, trigger, commit, rollbackOf string) (*store.Deployment, error) {
	d, err := e.Store.CreateDeployment(r.ID, trigger, commit, rollbackOf)
	if err != nil {
		return nil, err
	}
	e.Store.SupersedeQueued(r.ID, d.ID)
	e.push(d.ID)
	return d, nil
}

// Cancel stops a queued or running deployment. It reports whether there was something to cancel.
func (e *Engine) Cancel(d *store.Deployment) bool {
	if e.cancelJob(d.ID) {
		return true
	}
	if e.Store.CancelQueuedDeployment(d.ID, "[gethost] cancelled before it started\n") {
		return true
	}
	// a worker may have picked it up in between: a job is registered before its status changes
	return e.cancelJob(d.ID)
}

// cancelJob stops a running deployment and reports whether there was one.
func (e *Engine) cancelJob(id int64) bool {
	e.mu.Lock()
	j := e.jobs[id]
	e.mu.Unlock()
	if j == nil {
		return false
	}
	j.cancelled.Store(true)
	j.cancel()
	return true
}

// CancelResource cancels everything queued or running for a resource and waits until the running
// deployment has wound down (or ctx ends).
func (e *Engine) CancelResource(ctx context.Context, resourceID int64) {
	if active, err := e.Store.ActiveDeployments(resourceID); err == nil {
		for i := range active {
			e.Cancel(&active[i])
		}
	}
	e.mu.Lock()
	j := e.jobs[e.busy[resourceID]]
	e.mu.Unlock()
	if j != nil {
		j.cancelled.Store(true)
		j.cancel()
		select {
		case <-j.done:
		case <-ctx.Done():
		}
	}
}

// Deploying reports whether a deployment is running for the resource right now.
func (e *Engine) Deploying(resourceID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.busy[resourceID] != 0
}

// Settled reports whether nothing has worked on the resource since the given moment: no deployment
// or action holds it now, and none has let go of it since. What was observed on the server at that
// moment is then still true of the resource.
func (e *Engine) Settled(resourceID int64, since time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, taken := e.busy[resourceID]; taken {
		return false
	}
	return !e.freed[resourceID].After(since)
}

// serverBusy reports whether a deployment is running on the server.
func (e *Engine) serverBusy(serverID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.serverID == serverID {
			return true
		}
	}
	return false
}

// Exclusive runs fn while nothing else works on the resource. Deployments requested in the
// meantime wait until fn returns. It returns ErrBusy if the resource is taken.
//
// A deployment whose result is already recorded still holds the resource for a moment (it looks at
// the containers once more). Whoever saw that deployment finish and acts on it is not turned away:
// Exclusive waits for that moment to pass.
func (e *Engine) Exclusive(resourceID int64, fn func() error) error {
	for {
		e.mu.Lock()
		id, taken := e.busy[resourceID]
		if !taken {
			e.busy[resourceID] = 0
			e.mu.Unlock()
			break
		}
		j := e.jobs[id]
		e.mu.Unlock()
		if j == nil || !j.over.Load() {
			return ErrBusy
		}
		select {
		case <-j.done:
		case <-time.After(wrapUpWait):
			return ErrBusy
		}
	}
	defer e.release(resourceID)
	return fn()
}

// release frees a resource and re-queues the deployments that were waiting for it. The deployment
// that held the resource stops being a running job in the same step, so nobody finds the resource
// taken by a job that no longer exists.
func (e *Engine) release(resourceID int64) {
	e.mu.Lock()
	delete(e.jobs, e.busy[resourceID]) // no job has the id 0 that an action holds a resource with
	delete(e.busy, resourceID)
	e.freed[resourceID] = time.Now()
	next := e.parked[resourceID]
	delete(e.parked, resourceID)
	e.queue = append(e.queue, next...)
	e.mu.Unlock()
	if len(next) > 0 {
		e.signal()
	}
}

func (e *Engine) process(parent context.Context, id int64) {
	d, err := e.Store.DeploymentByID(id)
	if err != nil || d.Status != "queued" {
		return
	}
	r, err := e.Store.ResourceByID(d.ResourceID)
	if err != nil {
		e.Store.CancelQueuedDeployment(d.ID, "[gethost] the resource no longer exists\n")
		return
	}
	// one deployment per resource at a time: park it until the resource is free
	e.mu.Lock()
	if _, taken := e.busy[r.ID]; taken {
		e.parked[r.ID] = append(e.parked[r.ID], d.ID)
		e.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(parent, deployTimeout)
	j := &job{cancel: cancel, done: make(chan struct{}), serverID: r.ServerID}
	e.busy[r.ID] = d.ID
	e.jobs[d.ID] = j
	e.mu.Unlock()
	defer func() {
		cancel()
		e.release(r.ID)
		close(j.done)
	}()

	if !e.Store.StartDeployment(d.ID) {
		return // cancelled or superseded while it waited
	}
	before := r.Status
	e.Store.SetResourceStatus(r.ID, "deploying")
	lw := newLogWriter(e.Store, d.ID)
	defer lw.Close()
	lw.Logf("Deployment %s of %s (%s) — trigger: %s", d.UUID, r.Name, r.Kind, d.Trigger)

	err = e.execute(ctx, r, d, lw)

	status := "success"
	switch {
	case err == nil:
		lw.Logf("Deployment finished successfully.")
	case j.cancelled.Load():
		status = "cancelled"
		lw.Logf("Deployment cancelled.")
	case parent.Err() != nil:
		status = "cancelled"
		lw.Logf("GET.host is shutting down — deployment interrupted.")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status = "failed"
		lw.Logf("ERROR: the deployment did not finish within %v and was stopped.", deployTimeout)
	default:
		status = "failed"
		lw.Logf("ERROR: %v", err)
		lw.Logf("Deployment failed.")
	}
	lw.Close()
	// The result becomes visible now. What follows only tidies up, and Exclusive waits for it.
	j.over.Store(true)
	e.Store.FinishDeployment(d.ID, status)
	e.Store.PruneDeployments(r.ID, keepDeployments)
	e.refreshStatus(context.Background(), r, before)
	e.reportEnd(r, d.ID, status)
	if e.Notifier != nil && status != "cancelled" { // whoever cancelled it knows
		title := fmt.Sprintf("%s: deployment %s", r.Name, status)
		e.Notifier.Notify("deployment_"+status, title, fmt.Sprintf("Resource %s (%s), deployment %s", r.Name, r.Kind, d.UUID))
	}
	log.Printf("deployment %s of %s: %s", d.UUID, r.Name, status)
}

// reportEnd tells the git host how a deployment that checked out a commit ended. A rollback built
// nothing new and is not reported: its commit was reported when it was first deployed.
func (e *Engine) reportEnd(r *store.Resource, id int64, status string) {
	if e.Reporter == nil {
		return
	}
	d, err := e.Store.DeploymentByID(id)
	if err != nil || d.CommitSHA == "" || d.RollbackOf != "" {
		return
	}
	state := map[string]string{"success": "success", "failed": "failure"}[status]
	if state == "" {
		state = "error"
	}
	// tracked, so that a shutdown waits for it instead of closing the database under it
	e.background(func(context.Context) {
		if err := e.Reporter.Report(r, d, d.CommitSHA, state); err != nil {
			e.Store.AppendDeploymentLog(d.ID, "[gethost] the result could not be reported to the git host: "+err.Error()+"\n")
		}
	})
}

func (e *Engine) execute(ctx context.Context, r *store.Resource, d *store.Deployment, lw *logWriter) error {
	ex, sv, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	lw.Logf("Target server: %s (%s)", sv.Name, sv.Host)
	run := &run{e: e, ex: ex, sv: sv, r: r, d: d, log: lw, place: e.Placement(r)}
	run.base = ex.BaseDir()
	run.work, err = areaDir(run.base, "builds", d.UUID)
	if err != nil {
		return err
	}
	if out, err := ex.Output(ctx, docker.PrivateDir(run.base)); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("cannot prepare the GET.host directory %s on this server: %s", run.base, firstLine(out, err))
	}
	defer run.removeWork()
	if vars, err := e.Store.EnvVars(r.ID); err == nil {
		for _, v := range vars {
			if v.IsSecret {
				lw.Redact(v.Value)
			}
		}
	}
	switch r.Kind {
	case store.KindApp:
		return run.application(ctx)
	case store.KindDatabase:
		return run.database(ctx)
	case store.KindService:
		return run.service(ctx)
	}
	return fmt.Errorf("unknown resource kind %q", r.Kind)
}

// RefreshResourceStatus inspects containers on the server and stores an aggregate status.
// When the server cannot be asked, the last known status stays — unless it says "deploying",
// which would otherwise never go away.
func (e *Engine) RefreshResourceStatus(ctx context.Context, r *store.Resource) {
	e.refreshStatus(ctx, r, "")
}

// refreshStatus is RefreshResourceStatus for a resource whose status was before until now (see
// RestingStatus).
func (e *Engine) refreshStatus(ctx context.Context, r *store.Resource, before string) {
	status := "unknown"
	if ex, _, err := e.ExecutorForResource(r); err == nil {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if states, err := ContainerStates(ctx, ex); err == nil {
			status = AggregateStatus(states[r.UUID])
		}
	}
	status = RestingStatus(status, before)
	if status == "unknown" {
		if cur, err := e.Store.ResourceByID(r.ID); err != nil || cur.Status != "deploying" {
			return
		}
	}
	e.Store.SetResourceStatus(r.ID, status)
}

// ContainerStates returns resource uuid -> container states on one server. States are Docker's
// (running, exited, restarting …) with two refinements: "completed" for containers that exited
// with code 0 and "unhealthy" for running containers whose health check fails.
func ContainerStates(ctx context.Context, ex executor.Executor) (map[string][]string, error) {
	out, err := ex.Output(ctx, docker.PSCommand)
	if err != nil {
		return nil, err
	}
	res := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		p := strings.SplitN(strings.TrimSpace(line), "|", 4)
		if len(p) != 4 {
			continue
		}
		id := p[0]
		if id == "" && strings.HasPrefix(p[1], "gh-") {
			id = strings.TrimPrefix(p[1], "gh-")
		}
		if id == "" {
			continue
		}
		state := p[2]
		switch {
		case state == "exited" && strings.HasPrefix(p[3], "Exited (0)"):
			state = "completed"
		case state == "running" && strings.Contains(p[3], "(unhealthy)"):
			state = "unhealthy"
		}
		res[id] = append(res[id], state)
	}
	return res, nil
}

// RestingStatus tells a resource that was stopped on purpose from one whose containers went down
// by themselves. Docker reports "exited" for both. A resource that is "stopped" — by the Stop
// button, or because it was never deployed — stays so for as long as nothing of it runs, also
// while its server does not answer: it needs nobody's attention.
func RestingStatus(observed, before string) string {
	if before == "stopped" && (observed == "exited" || observed == "unknown") {
		return "stopped"
	}
	return observed
}

// AggregateStatus condenses container states into one resource status.
func AggregateStatus(states []string) string {
	if len(states) == 0 {
		return "stopped"
	}
	running, restarting, unhealthy, completed := 0, 0, 0, 0
	for _, s := range states {
		switch s {
		case "running":
			running++
		case "restarting":
			restarting++
		case "unhealthy":
			unhealthy++
		case "completed":
			completed++
		}
	}
	switch {
	case restarting > 0:
		return "restarting"
	case unhealthy > 0:
		return "unhealthy"
	case running > 0 && running+completed == len(states):
		return "running" // one-shot containers (migrations, setup jobs) that finished are fine
	case running > 0:
		return "degraded"
	default:
		return "exited"
	}
}
