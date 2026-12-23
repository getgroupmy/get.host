package api

import (
	"net/http"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

// A download cannot carry the key of the session: the browser fetches the file by itself, the way
// it follows any link, and adds nothing but cookies. So the dashboard first asks for a ticket — a
// request like all its others — and is given a link that opens that one backup for a minute.
// Scripts need none of this: they download with their API token.
//
// The link works more than once within its minute, on purpose. What fetches a download is not always
// one request: some browsers ask a second time once the user has agreed to the download, and download
// managers look at the file first (HEAD) and then fetch it themselves.

var ticketTTL = time.Minute

// maxTickets bounds how many links can be open at a time.
const maxTickets = 1000

type ticket struct {
	backup  string // uuid
	userID  int64
	expires time.Time
}

type ticketBox struct {
	mu      sync.Mutex
	waiting map[string]ticket // by the hash of the ticket
}

// issue returns a new ticket for a backup, or "" while too many are open.
func (b *ticketBox) issue(backup string, userID int64) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for k, t := range b.waiting {
		if !now.Before(t.expires) {
			delete(b.waiting, k)
		}
	}
	if len(b.waiting) >= maxTickets {
		return ""
	}
	if b.waiting == nil {
		b.waiting = map[string]ticket{}
	}
	id := store.RandomHex(24)
	b.waiting[hashToken(id)] = ticket{backup: backup, userID: userID, expires: now.Add(ticketTTL)}
	return id
}

// holder tells whose ticket this is, if it is a valid one for this backup.
func (b *ticketBox) holder(id, backup string) (userID int64, valid bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := hashToken(id)
	t, found := b.waiting[k]
	if !found {
		return 0, false
	}
	if !time.Now().Before(t.expires) {
		delete(b.waiting, k)
		return 0, false
	}
	if t.backup != backup {
		return 0, false
	}
	return t.userID, true
}

func (s *Server) backupTicket(w http.ResponseWriter, r *http.Request, u *store.User) {
	// Whether there is something to download is found out now. What the download itself answers is
	// shown by the browser in place of the dashboard.
	b, _, stream := s.openBackup(w, r, u)
	if stream == nil {
		return
	}
	id := s.tickets.issue(b.UUID, u.ID)
	if id == "" {
		w.Header().Set("Retry-After", "60")
		writeErr(w, 429, "too many downloads were started at once — try again in a minute")
		return
	}
	writeJSON(w, 201, map[string]string{"url": "/api/backups/" + b.UUID + "/download?ticket=" + id})
}

// downloadRoute serves a backup to whoever is signed in like for every other request, or shows a
// ticket.
func (s *Server) downloadRoute(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("ticket")
	if id == "" {
		s.auth(s.downloadBackup, false)(w, r)
		return
	}
	var u *store.User
	userID, valid := s.tickets.holder(id, r.PathValue("uuid"))
	if valid {
		var err error
		u, err = s.Store.UserByID(userID) // an account removed meanwhile downloads nothing
		valid = err == nil
	}
	if !valid {
		writeErr(w, 403, "this download link is older than a minute — start the download again in the dashboard")
		return
	}
	s.downloadBackup(w, r, u)
}
