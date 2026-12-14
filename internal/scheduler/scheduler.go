// Package scheduler runs periodic background jobs: status sync, server checks and database backups.
package scheduler

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
)

type Notifier interface {
	Notify(event, title, message string)
}

type Scheduler struct {
	Store    *store.Store
	Engine   *deploy.Engine
	Notifier Notifier

	mu      sync.Mutex
	servers map[int64]*serverState
	wg      sync.WaitGroup
}

// serverState is what the scheduler remembers about a server between rounds.
type serverState struct {
	syncing  bool   // a check is still running: do not start another one
	state    string // ready | unreachable | no-docker ("" until the first check)
	failures int    // consecutive failed checks
}

const (
	statusEvery = 20 * time.Second
	syncTimeout = 40 * time.Second
	// A single failed check may be a hiccup; the second one in a row counts.
	failuresBeforeDown = 2
)

// Run blocks until ctx ends and the checks in flight have stopped.
func (s *Scheduler) Run(ctx context.Context) {
	s.servers = map[int64]*serverState{}
	statusTick := time.NewTicker(statusEvery)
	backupTick := time.NewTicker(time.Minute)
	pruneTick := time.NewTicker(6 * time.Hour)
	defer statusTick.Stop()
	defer backupTick.Stop()
	defer pruneTick.Stop()
	defer s.wg.Wait()
	s.Store.Prune()
	s.syncStatuses(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-statusTick.C:
			s.syncStatuses(ctx)
		case <-backupTick.C:
			s.runBackups()
		case <-pruneTick.C:
			s.Store.Prune()
		}
	}
}

// syncStatuses checks every server on its own, so one that hangs cannot delay the others.
func (s *Scheduler) syncStatuses(ctx context.Context) {
	servers, err := s.Store.Servers()
	if err != nil {
		return
	}
	known := map[int64]bool{}
	for i := range servers {
		sv := servers[i]
		known[sv.ID] = true
		s.mu.Lock()
		st := s.servers[sv.ID]
		if st == nil {
			st = &serverState{}
			s.servers[sv.ID] = st
		}
		if st.syncing {
			s.mu.Unlock()
			continue
		}
		st.syncing = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				st.syncing = false
				s.mu.Unlock()
			}()
			s.syncServer(ctx, &sv, st)
		}()
	}
	s.mu.Lock()
	for id := range s.servers {
		if !known[id] {
			delete(s.servers, id) // the server was removed
		}
	}
	s.mu.Unlock()
}

// syncServer maps live container states back onto the resources of one server.
func (s *Scheduler) syncServer(parent context.Context, sv *store.Server, st *serverState) {
	ctx, cancel := context.WithTimeout(parent, syncTimeout)
	defer cancel()
	seen := time.Now() // what the server says below is how things were at this moment, or later
	state := "ready"
	var states map[string][]string
	ex, err := s.Engine.ExecutorFor(sv)
	if err == nil {
		states, err = deploy.ContainerStates(ctx, ex)
	}
	if parent.Err() != nil {
		return // shutting down: an interrupted check says nothing about the server
	}
	if err != nil {
		state = "unreachable"
		if ex != nil && ex.Run(ctx, "true", nil) == nil {
			state = "no-docker" // the machine answers, Docker does not
		}
		if parent.Err() != nil {
			return
		}
	}

	s.mu.Lock()
	prev := st.state
	if state == "ready" {
		st.failures = 0
	} else {
		st.failures++
		if st.failures < failuresBeforeDown && prev != state {
			s.mu.Unlock()
			return // wait for the next round before believing it
		}
	}
	st.state = state
	s.mu.Unlock()

	// tell about going down and coming back, not about one kind of "down" turning into another
	if prev != "" && (prev == "ready") != (state == "ready") && s.Notifier != nil {
		switch {
		case state == "ready":
			s.Notifier.Notify("server_ready", "Server "+sv.Name+" is back", "Host: "+sv.Host)
		case state == "no-docker":
			s.Notifier.Notify("server_unreachable", "Docker is not responding on "+sv.Name, "Host: "+sv.Host+" — the machine answers, but Docker does not.")
		default:
			s.Notifier.Notify("server_unreachable", "Server "+sv.Name+" is unreachable", "Host: "+sv.Host)
		}
	}
	s.Store.SetServerState(sv.ID, state)

	resources, err := s.Store.ResourcesByServer(sv.ID)
	if err != nil {
		return
	}
	for i := range resources {
		r := &resources[i]
		// A deployment or an action that worked on the resource since has recorded its own, newer
		// status: what was seen before it finished would turn a running application into a stopped one.
		if !s.Engine.Settled(r.ID, seen) {
			continue
		}
		now := "unknown" // nobody can tell while the server does not answer
		if state == "ready" {
			now = deploy.AggregateStatus(states[r.UUID])
		}
		now = deploy.RestingStatus(now, r.Status) // what was stopped on purpose has not failed
		if now == r.Status {
			continue
		}
		// only if nothing else (a deployment, a stop button) changed the status meanwhile
		if !s.Store.CompareAndSetResourceStatus(r.ID, r.Status, now) {
			continue
		}
		if r.Status == "running" && s.Notifier != nil {
			switch now {
			case "exited", "restarting", "degraded", "unhealthy", "stopped":
				s.Notifier.Notify("resource_down", r.Name+" is "+now, "It was running on "+sv.Name+" until now.")
			}
		}
	}
}

// backupInterval is the time between two scheduled backups ("" and "off": none).
func backupInterval(schedule string) time.Duration {
	switch schedule {
	case "hourly":
		return time.Hour
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	}
	return 0
}

// backupDue decides whether a database needs a scheduled backup now. history is newest first.
// A failed backup is retried after an hour — three times, then the normal rhythm applies again,
// so a database that cannot be backed up does not send an alert every hour forever.
func backupDue(history []store.Backup, every time.Duration, now time.Time) bool {
	if every <= 0 {
		return false
	}
	if len(history) == 0 {
		return true
	}
	last := history[0]
	if last.Status == "running" {
		return false
	}
	failures := 0
	for _, b := range history {
		if b.Status != "failed" {
			break
		}
		failures++
	}
	wait := every
	if failures > 0 && failures <= 3 && wait > time.Hour {
		wait = time.Hour
	}
	return now.Sub(last.CreatedAt) >= wait
}

func (s *Scheduler) runBackups() {
	resources, err := s.Store.AllResources()
	if err != nil {
		return
	}
	for i := range resources {
		r := &resources[i]
		if r.Kind != store.KindDatabase || r.Status != "running" {
			continue
		}
		cfg, err := docker.ParseDB(r.Config)
		if err != nil {
			continue
		}
		every := backupInterval(cfg.BackupSchedule)
		if every == 0 {
			continue
		}
		history, err := s.Store.Backups(r.ID)
		if err != nil || !backupDue(history, every, time.Now()) {
			continue
		}
		// runs in the background; the engine records the result and sends the notification
		if _, err := s.Engine.StartBackup(r); err != nil && !errors.Is(err, deploy.ErrBackupRunning) {
			log.Printf("scheduled backup of %s: %v", r.Name, err)
		}
	}
}
