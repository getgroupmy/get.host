package api

import (
	"context"
	"log"
	"net/http"
	"time"

	gethost "github.com/getgroupmy/get.host"
	"github.com/getgroupmy/get.host/internal/changelog"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/update"
)

// updatesView is what the Changelog page shows about updates.
type updatesView struct {
	update.Status
	Mode string `json:"mode"` // off | notify | auto
	Hour int    `json:"hour"`
}

func (s *Server) updatesView() updatesView {
	mode, hour := update.Mode(s.Store)
	v := updatesView{Mode: mode, Hour: hour}
	if s.Updates != nil {
		v.Status = s.Updates.Updater.Status()
	} else {
		v.Status = update.Status{Current: s.Version, Reason: "Updates are not available in this run of GET.host."}
	}
	return v
}

func (s *Server) getUpdates(w http.ResponseWriter, r *http.Request, u *store.User) {
	writeJSON(w, 200, s.updatesView())
}

// checkUpdates asks GitHub now. A failure is part of the answer (check_error), not an error.
func (s *Server) checkUpdates(w http.ResponseWriter, r *http.Request, u *store.User) {
	if s.Updates == nil {
		writeErr(w, 503, "updates are not available in this run of GET.host")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	s.Updates.Updater.Check(ctx)
	writeJSON(w, 200, s.updatesView())
}

// installUpdate puts the newest release in place and restarts GET.host, once the answer is out.
func (s *Server) installUpdate(w http.ResponseWriter, r *http.Request, u *store.User) {
	if s.Updates == nil {
		writeErr(w, 503, "updates are not available in this run of GET.host")
		return
	}
	if !s.Updates.Idle() {
		writeErr(w, 409, "deployments, backups or other jobs are running: GET.host restarts after an update, so try again once they have finished")
		return
	}
	// not the request's context: a closed tab must not leave half an installation
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	from := s.Version
	version, err := s.Updates.Updater.Install(ctx)
	if err == update.ErrBusy {
		writeErr(w, 409, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.Updates.Installed(version)
	s.Store.Audit(u.Email, "update GET.host", from+" → v"+version)
	log.Printf("%s installed GET.host %s: restarting", u.Email, version)
	writeJSON(w, 200, map[string]string{"version": version})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(time.Second) // the answer reaches the browser before the server stops
		s.Updates.Restart()
	}()
}

// getChangelog returns the released versions in CHANGELOG.md, newest first.
func (s *Server) getChangelog(w http.ResponseWriter, r *http.Request, u *store.User) {
	entries, err := changelog.Parse(gethost.Changelog)
	if err != nil {
		writeErr(w, 500, "the changelog cannot be read: "+err.Error())
		return
	}
	released := changelog.Released(entries)
	if released == nil {
		released = []changelog.Entry{}
	}
	writeJSON(w, 200, released)
}
