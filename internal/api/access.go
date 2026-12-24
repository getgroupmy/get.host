package api

import (
	"net/http"

	"github.com/getgroupmy/get.host/internal/store"
)

// Who may reach what.
//
// An administrator sees and changes everything. Every other account (a member) sees and changes
// only the projects it owns, with their environments, resources, deployments and backups, and its
// own deploy keys and API tokens. Servers, settings, accounts, updates and the GitHub token are
// for administrators. Something a member may not reach is answered as if it did not exist (404),
// so the ids of other accounts' things cannot be probed.

// owns reports whether u may see and change what belongs to the account owner. Owner 0 (nobody)
// is for administrators only.
func owns(u *store.User, owner int64) bool {
	return u.IsAdmin || (owner != 0 && owner == u.ID)
}

// ownsResource reports whether u may see and change a resource: it belongs to whoever owns its
// project.
func (s *Server) ownsResource(u *store.User, res *store.Resource) bool {
	if u.IsAdmin {
		return true
	}
	owner, err := s.Store.EnvironmentOwner(res.EnvironmentID)
	return err == nil && owns(u, owner)
}

// projectFromPath finds the project the path names, if u may reach it; otherwise it answers.
func (s *Server) projectFromPath(w http.ResponseWriter, r *http.Request, u *store.User) *store.Project {
	p, err := s.Store.ProjectByUUID(r.PathValue("uuid"))
	if err == nil && !owns(u, p.OwnerID) {
		err = store.ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return nil
	}
	return p
}

// environmentFromPath finds the environment the path names, if u may reach it; otherwise it answers.
func (s *Server) environmentFromPath(w http.ResponseWriter, r *http.Request, u *store.User) *store.Environment {
	e, err := s.Store.EnvironmentByUUID(r.PathValue("uuid"))
	if err == nil && !u.IsAdmin {
		var owner int64
		if owner, err = s.Store.EnvironmentOwner(e.ID); err == nil && !owns(u, owner) {
			err = store.ErrNotFound
		}
	}
	if err != nil {
		fail(w, err)
		return nil
	}
	return e
}

// resourceFromPath finds the resource the path names, if u may reach it; otherwise it answers.
func (s *Server) resourceFromPath(w http.ResponseWriter, r *http.Request, u *store.User) *store.Resource {
	res, err := s.Store.ResourceByUUID(r.PathValue("uuid"))
	if err == nil && !s.ownsResource(u, res) {
		err = store.ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return nil
	}
	return res
}

// deploymentFromPath finds the deployment the path names and its resource, if u may reach them;
// otherwise it answers.
func (s *Server) deploymentFromPath(w http.ResponseWriter, r *http.Request, u *store.User) (*store.Deployment, *store.Resource) {
	d, err := s.Store.DeploymentByUUID(r.PathValue("uuid"))
	var res *store.Resource
	if err == nil {
		res, err = s.Store.ResourceByID(d.ResourceID)
	}
	if err == nil && !s.ownsResource(u, res) {
		err = store.ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return nil, nil
	}
	return d, res
}

// keyFromPath finds the deploy key the path names, if u may reach it; otherwise it answers.
func (s *Server) keyFromPath(w http.ResponseWriter, r *http.Request, u *store.User) *store.Key {
	k, err := s.Store.KeyByUUID(r.PathValue("uuid"))
	if err == nil && !owns(u, k.OwnerID) {
		err = store.ErrNotFound
	}
	if err != nil {
		fail(w, err)
		return nil
	}
	return k
}

// memberServer is what a member is shown of a server: enough to pick where to deploy, nothing of
// how GET.host reaches it.
type memberServer struct {
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	IsLocal bool   `json:"is_local"`
	Status  string `json:"status"`
}

// mayDeployTo reports whether u may put resources on sv: members only on the machine GET.host
// runs on.
func mayDeployTo(u *store.User, sv *store.Server) bool {
	return u.IsAdmin || sv.IsLocal
}
