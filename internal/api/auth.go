package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/getgroupmy/get.host/internal/store"
)

const sessionTTL = 14 * 24 * time.Hour

func (s *Server) authState(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.currentUser(r)
	out := map[string]any{"needs_setup": s.Store.CountUsers() == 0, "version": s.Version}
	if err == nil {
		out["user"] = u
	}
	writeJSON(w, 200, out)
}

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (c *credentials) clean() {
	c.Email = strings.ToLower(strings.TrimSpace(c.Email))
}

func validPassword(p string) bool { return len(p) >= 8 && len(p) <= 128 }

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	if s.Store.CountUsers() > 0 {
		writeErr(w, 403, "already set up")
		return
	}
	var c credentials
	if err := readJSON(r, &c); err != nil {
		fail(w, err)
		return
	}
	c.clean()
	if !strings.Contains(c.Email, "@") || !validPassword(c.Password) {
		writeErr(w, 400, "enter a valid email and a password of at least 8 characters")
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(c.Password), bcrypt.DefaultCost)
	u, err := s.Store.CreateUser(c.Email, string(hash), true)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "setup", "instance")
	s.startSession(w, r, u)
	writeJSON(w, 200, u)
}

func (s *Server) tooManyAttempts(ip string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	cutoff := time.Now().Add(-15 * time.Minute)
	recent := s.loginFail[ip][:0]
	for _, t := range s.loginFail[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	s.loginFail[ip] = recent
	return len(recent) >= 10
}

func (s *Server) recordFailure(ip string) {
	s.loginMu.Lock()
	s.loginFail[ip] = append(s.loginFail[ip], time.Now())
	s.loginMu.Unlock()
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if s.tooManyAttempts(ip) {
		writeErr(w, 429, "too many failed attempts, try again in 15 minutes")
		return
	}
	var c credentials
	if err := readJSON(r, &c); err != nil {
		fail(w, err)
		return
	}
	c.clean()
	u, err := s.Store.UserByEmail(c.Email)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(c.Password)) != nil {
		s.recordFailure(ip)
		writeErr(w, 401, "invalid email or password")
		return
	}
	s.startSession(w, r, u)
	s.Store.Audit(u.Email, "login", ip)
	writeJSON(w, 200, u)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User) {
	tok := store.RandomHex(32)
	s.Store.CreateSession(hashToken(tok), u.ID, sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode, MaxAge: int(sessionTTL.Seconds()),
	})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.Store.DeleteSession(hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(body.Current)) != nil {
		writeErr(w, 400, "current password is wrong")
		return
	}
	if !validPassword(body.New) {
		writeErr(w, 400, "new password must be at least 8 characters")
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(body.New), bcrypt.DefaultCost)
	s.Store.UpdatePassword(u.ID, string(hash))
	s.Store.Audit(u.Email, "change password", u.Email)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request, u *store.User) {
	users, err := s.Store.Users()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, users)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body struct {
		credentials
		IsAdmin bool `json:"is_admin"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	body.clean()
	if !strings.Contains(body.Email, "@") || !validPassword(body.Password) {
		writeErr(w, 400, "enter a valid email and a password of at least 8 characters")
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	nu, err := s.Store.CreateUser(body.Email, string(hash), body.IsAdmin)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create user", nu.Email)
	writeJSON(w, 201, nu)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id == u.ID {
		writeErr(w, 400, "you cannot delete yourself")
		return
	}
	if err := s.Store.DeleteUser(id); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete user", strconv.FormatInt(id, 10))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request, u *store.User) {
	t, err := s.Store.APITokens(u.ID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, t)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, u *store.User) {
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeErr(w, 400, "name is required")
		return
	}
	tok := "gh_" + store.RandomHex(24)
	if err := s.Store.CreateAPIToken(u.ID, strings.TrimSpace(body.Name), hashToken(tok)); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create API token", body.Name)
	writeJSON(w, 201, map[string]string{"token": tok})
}

func (s *Server) deleteToken(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.Store.DeleteAPIToken(u.ID, id)
	writeJSON(w, 200, map[string]bool{"ok": true})
}
