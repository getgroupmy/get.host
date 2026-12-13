// Package deploy runs deployments and lifecycle actions for resources.
package deploy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

type Notifier interface {
	Notify(event, title, message string)
}

type Engine struct {
	Store    *store.Store
	DataDir  string // base dir for the local server
	Notifier Notifier

	queue   chan int64
	mu      sync.Mutex
	cancels map[int64]context.CancelFunc
	busy    map[int64]bool // resource IDs with a running deployment
	pending map[int64][]int64
}

func New(s *store.Store, dataDir string, n Notifier) *Engine {
	return &Engine{
		Store: s, DataDir: dataDir, Notifier: n,
		queue:   make(chan int64, 1024),
		cancels: map[int64]context.CancelFunc{},
		busy:    map[int64]bool{},
		pending: map[int64][]int64{},
	}
}

// ExecutorFor returns the command executor for a server.
func (e *Engine) ExecutorFor(sv *store.Server) (executor.Executor, error) {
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
	return executor.SSHFor(sv.Host, sv.Port, sv.User, []byte(k.PrivateKey)), nil
}

func (e *Engine) ExecutorForResource(r *store.Resource) (executor.Executor, *store.Server, error) {
	sv, err := e.Store.ServerByID(r.ServerID)
	if err != nil {
		return nil, nil, err
	}
	ex, err := e.ExecutorFor(sv)
	return ex, sv, err
}

// Start launches worker goroutines and re-queues deployments interrupted by a restart.
func (e *Engine) Start(ctx context.Context, workers int) {
	if running, err := e.Store.DeploymentsByStatus("running"); err == nil {
		for _, d := range running {
			e.Store.AppendDeploymentLog(d.ID, "\n[gethost] deployment interrupted by a GET.host restart\n")
			e.Store.FinishDeployment(d.ID, "failed")
		}
	}
	if queued, err := e.Store.DeploymentsByStatus("queued"); err == nil {
		for _, d := range queued {
			e.queue <- d.ID
		}
	}
	for i := 0; i < workers; i++ {
		go e.worker(ctx)
	}
}

// Enqueue creates and queues a deployment.
func (e *Engine) Enqueue(r *store.Resource, trigger, commit, rollbackOf string) (*store.Deployment, error) {
	d, err := e.Store.CreateDeployment(r.ID, trigger, commit, rollbackOf)
	if err != nil {
		return nil, err
	}
	e.queue <- d.ID
	return d, nil
}

// Cancel stops a queued or running deployment.
func (e *Engine) Cancel(d *store.Deployment) {
	e.mu.Lock()
	cancel := e.cancels[d.ID]
	e.mu.Unlock()
	if cancel != nil {
		cancel()
		return
	}
	if d.Status == "queued" {
		e.Store.AppendDeploymentLog(d.ID, "[gethost] cancelled before start\n")
		e.Store.FinishDeployment(d.ID, "cancelled")
	}
}

func (e *Engine) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-e.queue:
			e.process(ctx, id)
		}
	}
}

func (e *Engine) process(parent context.Context, id int64) {
	var d *store.Deployment
	rows, err := e.Store.DB.Query(`SELECT uuid FROM deployments WHERE id=?`, id)
	if err == nil {
		var u string
		if rows.Next() {
			rows.Scan(&u)
		}
		rows.Close()
		d, err = e.Store.DeploymentByUUID(u)
	}
	if err != nil || d.Status != "queued" {
		return
	}
	// one deployment per resource at a time: park it until the current one finishes
	e.mu.Lock()
	if e.busy[d.ResourceID] {
		e.pending[d.ResourceID] = append(e.pending[d.ResourceID], d.ID)
		e.mu.Unlock()
		return
	}
	e.busy[d.ResourceID] = true
	ctx, cancel := context.WithTimeout(parent, 60*time.Minute)
	e.cancels[d.ID] = cancel
	e.mu.Unlock()

	defer func() {
		cancel()
		e.mu.Lock()
		delete(e.cancels, d.ID)
		delete(e.busy, d.ResourceID)
		next := e.pending[d.ResourceID]
		delete(e.pending, d.ResourceID)
		e.mu.Unlock()
		for _, n := range next {
			e.queue <- n
		}
	}()

	r, err := e.Store.ResourceByID(d.ResourceID)
	if err != nil {
		e.Store.FinishDeployment(d.ID, "failed")
		return
	}
	lw := newLogWriter(e.Store, d.ID)
	defer lw.Close()
	e.Store.StartDeployment(d.ID)
	e.Store.SetResourceStatus(r.ID, "deploying")
	lw.Logf("Deployment %s of %s (%s) — trigger: %s", d.UUID, r.Name, r.Kind, d.Trigger)

	ex, sv, err := e.ExecutorForResource(r)
	if err == nil {
		lw.Logf("Target server: %s (%s)", sv.Name, sv.Host)
		run := &run{e: e, ex: ex, sv: sv, r: r, d: d, log: lw}
		if vars, verr := e.Store.EnvVars(r.ID); verr == nil {
			for _, v := range vars {
				if v.IsSecret && len(v.Value) >= 4 {
					lw.Redact(v.Value)
				}
			}
		}
		switch r.Kind {
		case store.KindApp:
			err = run.application(ctx)
		case store.KindDatabase:
			err = run.database(ctx)
		case store.KindService:
			err = run.service(ctx)
		default:
			err = fmt.Errorf("unknown resource kind %q", r.Kind)
		}
	}
	status := "success"
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		status = "cancelled"
		lw.Logf("Deployment cancelled.")
	case err != nil:
		status = "failed"
		lw.Logf("ERROR: %v", err)
		lw.Logf("Deployment failed.")
	default:
		lw.Logf("Deployment finished successfully.")
	}
	lw.Close()
	e.Store.FinishDeployment(d.ID, status)
	e.RefreshResourceStatus(context.Background(), r)
	if e.Notifier != nil {
		title := fmt.Sprintf("%s: deployment %s", r.Name, status)
		e.Notifier.Notify("deployment_"+status, title, fmt.Sprintf("Resource %s (%s), deployment %s", r.Name, r.Kind, d.UUID))
	}
	log.Printf("deployment %s of %s: %s", d.UUID, r.Name, status)
}

// RefreshResourceStatus inspects containers on the server and stores an aggregate status.
func (e *Engine) RefreshResourceStatus(ctx context.Context, r *store.Resource) {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	states, err := ContainerStates(ctx, ex)
	if err != nil {
		return
	}
	e.Store.SetResourceStatus(r.ID, AggregateStatus(states[r.UUID]))
}

// ContainerStates returns resource uuid -> container states on one server.
func ContainerStates(ctx context.Context, ex executor.Executor) (map[string][]string, error) {
	out, err := ex.Output(ctx, `docker ps -a --format '{{.Label "host.get.resource"}}|{{.Label "com.docker.compose.project"}}|{{.State}}'`)
	if err != nil {
		return nil, err
	}
	res := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		p := strings.Split(strings.TrimSpace(line), "|")
		if len(p) != 3 {
			continue
		}
		id := p[0]
		if id == "" && strings.HasPrefix(p[1], "gh-") {
			id = strings.TrimPrefix(p[1], "gh-")
		}
		if id == "" {
			continue
		}
		res[id] = append(res[id], p[2])
	}
	return res, nil
}

func AggregateStatus(states []string) string {
	if len(states) == 0 {
		return "stopped"
	}
	running, restarting := 0, 0
	for _, s := range states {
		switch s {
		case "running":
			running++
		case "restarting":
			restarting++
		}
	}
	switch {
	case restarting > 0:
		return "restarting"
	case running == len(states):
		return "running"
	case running > 0:
		return "degraded"
	default:
		return "exited"
	}
}
