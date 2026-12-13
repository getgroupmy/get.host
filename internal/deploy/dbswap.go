package deploy

import (
	"context"
	"fmt"
	"strings"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

// How the container of a database is replaced.
//
// The running container is stopped and set aside under another name (docker.AsideName). The new one
// starts under the database's name, on the same data volume. Once it accepts connections the
// deployment has succeeded (store.PhaseSwitched) and the container that was set aside is removed.
// If the new one does not get that far — Docker refuses to start it, it never becomes ready, the
// deployment is cancelled — it is removed, and the previous container takes its name back and runs
// again: a setting that does not work costs a restart, not the database.
//
// Two containers of one database must never run at the same time: they would write to the same
// files. The one that is set aside is stopped before it gets that name, and it is either removed or
// given its name back before anything starts a container of the database by its label (settleAside).

// containerExists tells whether a container of exactly this name exists. An error means that
// Docker could not be asked, which is not the same as "no".
func containerExists(ctx context.Context, ex executor.Executor, name string) (bool, error) {
	out, err := ex.Output(ctx, docker.ContainerExists(name))
	if err != nil {
		return false, fmt.Errorf("could not ask Docker about container %s: %s", name, firstLine(out, err))
	}
	return strings.TrimSpace(out) != "", nil
}

// swapVerified reports whether the last replacement of the database's container got as far as a
// new container that accepted connections. The deployment with the id except is not looked at.
func (e *Engine) swapVerified(resourceID, except int64) bool {
	deps, err := e.Store.Deployments(resourceID, 50) // newest first
	if err != nil {
		return false
	}
	for _, d := range deps {
		if d.ID == except || d.Phase == "" {
			continue // it never touched the container
		}
		return d.Phase == store.PhaseSwitched
	}
	return false
}

// settleAside finishes a replacement that left a container set aside — which takes a command that
// failed at the wrong moment, or a GET.host that died in the middle. If the container that has the
// database's name had proven itself, the one set aside is removed. If not, it goes, and the one set
// aside gets the name back (stopped: starting it is up to the caller).
func (e *Engine) settleAside(ctx context.Context, ex executor.Executor, r *store.Resource, verified bool, say func(string)) error {
	aside := docker.AsideName(r.UUID)
	there, err := containerExists(ctx, ex, aside)
	if err != nil || !there {
		return err
	}
	if verified {
		if out, err := ex.Output(ctx, "docker rm -f -v "+q(aside)+" 2>&1 >/dev/null"); err != nil {
			return fmt.Errorf("could not remove the previous container %s: %s", aside, firstLine(out, err))
		}
		say("removed the previous container, which was still there")
		return nil
	}
	if out, err := ex.Output(ctx, docker.PutBack(r.UUID, false)+" 2>&1"); err != nil {
		return fmt.Errorf("could not put the previous container %s back: %s", aside, firstLine(out, err))
	}
	say("put the previous container back in place of one that never became ready")
	return nil
}
