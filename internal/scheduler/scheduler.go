// Package scheduler runs periodic background jobs: status sync, server checks and database backups.
package scheduler

import (
	"context"
	"log"
	"time"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/store"
)

type Scheduler struct {
	Store    *store.Store
	Engine   *deploy.Engine
	Notifier *notify.Notifier

	lastServerState map[int64]string
}

func (s *Scheduler) Run(ctx context.Context) {
	s.lastServerState = map[int64]string{}
	statusTick := time.NewTicker(20 * time.Second)
	backupTick := time.NewTicker(time.Minute)
	defer statusTick.Stop()
	defer backupTick.Stop()
	s.syncStatuses(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-statusTick.C:
			s.syncStatuses(ctx)
		case <-backupTick.C:
			s.runBackups(ctx)
		}
	}
}

// syncStatuses maps live container states back onto resources for every server.
func (s *Scheduler) syncStatuses(ctx context.Context) {
	servers, err := s.Store.Servers()
	if err != nil {
		return
	}
	for _, sv := range servers {
		sv := sv
		ex, err := s.Engine.ExecutorFor(&sv)
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		states, err := deploy.ContainerStates(cctx, ex)
		cancel()
		state := "ready"
		if err != nil {
			state = "unreachable"
		}
		if prev, ok := s.lastServerState[sv.ID]; ok && prev != state {
			s.Notifier.Notify("server_"+state, "Server "+sv.Name+" is "+state, "Host: "+sv.Host)
		}
		s.lastServerState[sv.ID] = state
		if err != nil {
			s.Store.SetServerStatus(sv.ID, "unreachable", sv.DockerVersion)
			continue
		}
		if sv.Status != "ready" {
			s.Store.SetServerStatus(sv.ID, "ready", sv.DockerVersion)
		}
		resources, err := s.Store.ResourcesByServer(sv.ID)
		if err != nil {
			continue
		}
		for _, r := range resources {
			if r.Status == "deploying" {
				continue
			}
			st := deploy.AggregateStatus(states[r.UUID])
			if st != r.Status {
				if r.Status == "running" && (st == "exited" || st == "restarting" || st == "degraded") {
					s.Notifier.Notify("resource_down", r.Name+" is "+st, "Its containers stopped running on "+sv.Name+".")
				}
				s.Store.SetResourceStatus(r.ID, st)
			}
		}
	}
}

func (s *Scheduler) runBackups(ctx context.Context) {
	resources, err := s.Store.AllResources()
	if err != nil {
		return
	}
	for _, r := range resources {
		if r.Kind != store.KindDatabase || r.Status != "running" {
			continue
		}
		cfg, err := docker.ParseDB(r.Config)
		if err != nil {
			continue
		}
		var every time.Duration
		switch cfg.BackupSchedule {
		case "hourly":
			every = time.Hour
		case "daily":
			every = 24 * time.Hour
		case "weekly":
			every = 7 * 24 * time.Hour
		default:
			continue
		}
		if last, ok := s.Store.LastBackupTime(r.ID); ok && time.Since(last) < every {
			continue
		}
		r := r
		go func() {
			if _, err := s.Engine.Backup(ctx, &r); err != nil {
				log.Printf("scheduled backup of %s failed: %v", r.Name, err)
				s.Notifier.Notify("backup_failed", "Backup of "+r.Name+" failed", err.Error())
			} else {
				s.Notifier.Notify("backup_success", "Backup of "+r.Name+" finished", "")
			}
		}()
	}
}
