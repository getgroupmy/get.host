package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/getgroupmy/get.host/internal/store"
)

const sessionTTL = 14 * 24 * time.Hour

func (s *Server) authState(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.currentUser(r)
	out := map[string]any{"needs_setup": s.Store.CountUsers() == 0, "version": s.Version}
	for k, v := range s.signupState() {
		out[k] = v
	}
	if err == nil {
		out["user"] = u
		out["instance_name"] = s.Store.Setting("instance_name", "")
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

// bcrypt reads at most 72 bytes of a password, and letters outside the basic Latin alphabet take
// two to four of them.
const passwordRule = "the password must be 8 to 72 characters long (accented and non-Latin letters count as two or more)"

func validPassword(p string) bool { return utf8.RuneCountInString(p) >= 8 && len(p) <= 72 }

func validEmail(e string) bool {
	at := strings.LastIndexByte(e, '@')
	return at > 0 && at < len(e)-1 && len(e) <= 254 && !strings.ContainsAny(e, " \t\r\n<>")
}

func hashPassword(p string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(h), err
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := readJSON(r, &c); err != nil {
		fail(w, err)
		return
	}
	c.clean()
	if !validEmail(c.Email) || !validPassword(c.Password) {
		writeErr(w, 400, "enter a valid email; "+passwordRule)
		return
	}
	hash, err := hashPassword(c.Password)
	if err != nil {
		fail(w, err)
		return
	}
	// one at a time: two simultaneous requests must not both find "no users yet"
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.Store.CountUsers() > 0 {
		writeErr(w, 403, "already set up")
		return
	}
	u, err := s.Store.CreateUser(c.Email, hash, true)
	if err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "setup", "instance")
	key, err := s.startSession(w, r, u)
	if err != nil {
		fail(w, err)
		return
	}
	s.markDevice(w, r, u.ID)
	writeJSON(w, 200, signedIn{User: u, SessionKey: key})
}

// ---------------- login throttling ----------------

const (
	loginWindow      = 15 * time.Minute
	loginMaxFailures = 10
	loginMaxKeys     = 20000
)

// loginLimiter counts failed sign-ins per client. A client is an address, or a browser that has
// signed in successfully before (see deviceID): behind a NAT or a proxy that hides addresses, many
// people share one address, and strangers guessing passwords must not lock the owner out.
type loginLimiter struct {
	mu      sync.Mutex
	fails   map[string][]time.Time
	cleared time.Time // failures before this moment were forgiven (see forgetBefore)
}

func (l *loginLimiter) recent(key string, now time.Time) []time.Time {
	list := l.fails[key]
	keep := list[:0]
	for _, t := range list {
		if now.Sub(t) < loginWindow {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.fails, key)
		return nil
	}
	l.fails[key] = keep
	return keep
}

// forgetBefore drops what was counted before t. The owner who reset a password on the command
// line is not kept out by the guesses made before that.
func (l *loginLimiter) forgetBefore(t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !t.After(l.cleared) {
		return
	}
	l.cleared = t
	for key, list := range l.fails {
		keep := list[:0]
		for _, at := range list {
			if at.After(t) {
				keep = append(keep, at)
			}
		}
		if len(keep) == 0 {
			delete(l.fails, key)
		} else {
			l.fails[key] = keep
		}
	}
}

func (l *loginLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.recent(key, time.Now())) >= loginMaxFailures {
		return true
	}
	// so many different clients failing at once is an attack: admit no new ones until it subsides
	_, known := l.fails[key]
	return !known && len(l.fails) >= loginMaxKeys
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.fails == nil {
		l.fails = map[string][]time.Time{}
	}
	if len(l.fails) >= loginMaxKeys/2 {
		for k := range l.fails {
			l.recent(k, now)
		}
	}
	l.fails[key] = append(l.recent(key, now), now)
}

const deviceCookie = "gethost_device"

func (s *Server) signDevice(id string, userID int64) string {
	mac := hmac.New(sha256.New, s.DeviceKey)
	mac.Write([]byte(id + "." + strconv.FormatInt(userID, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// deviceID returns the id of this browser if the given account signed in from it before, else "".
// The cookie is bound to the account: having an account of one's own earns no extra guesses at
// somebody else's password.
func (s *Server) deviceID(r *http.Request, userID int64) string {
	c, err := r.Cookie(deviceCookie)
	if err != nil || len(s.DeviceKey) == 0 {
		return ""
	}
	id, sig, found := strings.Cut(c.Value, ".")
	if !found || len(id) != 32 || !hmac.Equal([]byte(sig), []byte(s.signDevice(id, userID))) {
		return ""
	}
	return id
}

func (s *Server) markDevice(w http.ResponseWriter, r *http.Request, userID int64) {
	if len(s.DeviceKey) == 0 || s.deviceID(r, userID) != "" {
		return
	}
	id := store.RandomHex(16)
	http.SetCookie(w, &http.Cookie{
		Name: deviceCookie, Value: id + "." + s.signDevice(id, userID), Path: "/", HttpOnly: true,
		Secure: secureRequest(r), SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600,
	})
}

// limiterKey identifies who is trying to sign in to the account u (nil: no such account).
func (s *Server) limiterKey(r *http.Request, u *store.User) string {
	if u != nil {
		if id := s.deviceID(r, u.ID); id != "" {
			return "device:" + id
		}
	}
	ip := net.ParseIP(s.clientIP(r))
	if ip == nil {
		return "addr:" + s.clientIP(r)
	}
	if ip.To4() == nil {
		// one customer usually holds a whole /64
		return "addr:" + ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return "addr:" + ip.String()
}

var (
	dummyHashOnce sync.Once
	dummyHash     []byte
)

// checkPassword takes the same time whether or not the account exists.
func checkPassword(u *store.User, password string) bool {
	if u == nil {
		dummyHashOnce.Do(func() { dummyHash, _ = bcrypt.GenerateFromPassword([]byte("no such account"), bcrypt.DefaultCost) })
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := readJSON(r, &c); err != nil {
		fail(w, err)
		return
	}
	c.clean()
	u, err := s.Store.UserByEmail(c.Email)
	if err != nil {
		u = nil
	}
	key := s.limiterKey(r, u)
	if at, err := time.Parse(time.RFC3339Nano, s.Store.Setting(store.SettingPasswordReset, "")); err == nil {
		s.limiter.forgetBefore(at)
	}
	if s.limiter.blocked(key) {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow.Seconds())))
		writeErr(w, 429, "too many failed attempts, try again in 15 minutes")
		return
	}
	if !checkPassword(u, c.Password) {
		s.limiter.fail(key)
		writeErr(w, 401, "invalid email or password")
		return
	}
	if u.Suspended {
		writeErr(w, 403, "this account is suspended")
		return
	}
	if !u.Verified {
		// the link may be lost or out of date: a new one, a few times an hour at most
		msg := "confirm your email address first: we sent you a new link"
		if k := "verify " + u.Email; s.signups.blocked(k) {
			msg = "confirm your email address first, with the link we sent you"
		} else {
			s.signups.fail(k)
			if err := s.sendVerification(r.Context(), u); err != nil {
				log.Printf("login: confirmation email: %v", err)
				msg = "confirm your email address first, with the link we sent you"
			}
		}
		writeErr(w, 403, msg)
		return
	}
	sessionKey, err := s.startSession(w, r, u)
	if err != nil {
		fail(w, err)
		return
	}
	s.markDevice(w, r, u.ID)
	s.Store.Audit(u.Email, "login", s.clientIP(r))
	writeJSON(w, 200, signedIn{User: u, SessionKey: sessionKey})
}

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// dashboardHeader is the header that the dashboard's own page sends with every request. A page on
// another website cannot add it: the browser would ask GET.host for permission first (a CORS
// preflight), and GET.host never gives it.
const dashboardHeader = "X-GetHost"

// signedIn answers setup and login: the account, and the key of the session that has just begun.
type signedIn struct {
	*store.User
	SessionKey string `json:"session_key"`
}

// sessionSecret is SessionKey, or a secret made up for this run where none was configured: whoever
// holds only a cookie must never be able to work out the key that belongs to it.
func (s *Server) sessionSecret() []byte {
	if len(s.SessionKey) > 0 {
		return s.SessionKey
	}
	s.madeUpKey.Do(func() { s.fallbackKey = []byte(store.RandomHex(32)) })
	return s.fallbackKey
}

// sessionKey is the second half of a browser session. The first is the cookie, and a browser sends
// that to everything that answers under the dashboard's host name, on any port and path — to an
// application that was given the same name, too, which could then use the dashboard as whoever is
// signed in. The key goes to the dashboard's page when it signs in. The page keeps it in storage
// that only pages of the dashboard's own address (scheme, name and port) can read, and sends it in
// dashboardHeader with every request. A cookie without its key is not a session.
func (s *Server) sessionKey(token string) string {
	mac := hmac.New(sha256.New, s.sessionSecret())
	mac.Write([]byte("session key\n" + token))
	return hex.EncodeToString(mac.Sum(nil))
}

// sessionCookieName names the session cookie of the address a request came to. A browser keeps
// cookies per host name, whatever the scheme and the port, while the key of a session stays with
// one address. Opened at two addresses under one name — through the proxy and directly at its
// port, say — the dashboard holds two sessions, and with one cookie for both, signing in at either
// would end the other. Worse, a browser lets a page that was loaded without HTTPS not replace a
// cookie that was set with it: while the HTTPS address is signed in, the plain one could not sign
// in at all — the address that is left when the proxy is down.
func sessionCookieName(r *http.Request) string {
	name := sessionCookie
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" && len(port) <= 5 && strings.Trim(port, "0123456789") == "" {
		name += "_" + port
	}
	if secureRequest(r) {
		name += "_tls"
	}
	return name
}

// isSessionCookie reports whether a cookie is the session cookie of one of the dashboard's addresses.
func isSessionCookie(name string) bool {
	return name == sessionCookie || strings.HasPrefix(name, sessionCookie+"_")
}

// sessionToken returns the token of the session a request belongs to: that of the cookie which the
// key in the header was made for. (The cookies of the dashboard's other addresses come along, and a
// site under the same domain can hand the browser one more. None of them fits the key, so they are
// passed over.)
func (s *Server) sessionToken(r *http.Request) (string, bool) {
	key := []byte(r.Header.Get(dashboardHeader))
	if len(key) == 0 {
		return "", false
	}
	for _, c := range r.Cookies() {
		if isSessionCookie(c.Name) && hmac.Equal(key, []byte(s.sessionKey(c.Value))) {
			return c.Value, true
		}
	}
	return "", false
}

// hasSessionCookie reports whether a request carries a session cookie at all.
func hasSessionCookie(r *http.Request) bool {
	for _, c := range r.Cookies() {
		if isSessionCookie(c.Name) {
			return true
		}
	}
	return false
}

// startSession signs the browser in and returns the key of the new session.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User) (string, error) {
	tok := store.RandomHex(32)
	if err := s.Store.CreateSession(hashToken(tok), u.ID, sessionTTL); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName(r), Value: tok, Path: "/", HttpOnly: true,
		Secure: secureRequest(r), SameSite: http.SameSiteLaxMode, MaxAge: int(sessionTTL.Seconds()),
	})
	return s.sessionKey(tok), nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	// like everything else, ending a session takes its key: the cookie alone ends nothing
	if tok, found := s.sessionToken(r); found {
		s.Store.DeleteSession(hashToken(tok))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName(r), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: secureRequest(r)})
	writeJSON(w, 200, ok)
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
	key := "password:" + strconv.FormatInt(u.ID, 10)
	if s.limiter.blocked(key) {
		writeErr(w, 429, "too many failed attempts, try again in 15 minutes")
		return
	}
	if !checkPassword(u, body.Current) {
		s.limiter.fail(key)
		writeErr(w, 400, "current password is wrong")
		return
	}
	if !validPassword(body.New) {
		writeErr(w, 400, passwordRule)
		return
	}
	hash, err := hashPassword(body.New)
	if err != nil {
		fail(w, err)
		return
	}
	if err := s.Store.UpdatePassword(u.ID, hash); err != nil {
		fail(w, err)
		return
	}
	// whoever else is signed in with the old password is signed out
	keep := ""
	if tok, found := s.sessionToken(r); found {
		keep = hashToken(tok)
	}
	s.Store.DeleteUserSessions(u.ID, keep)
	s.Store.Audit(u.Email, "change password", u.Email)
	writeJSON(w, 200, ok)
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
	if !validEmail(body.Email) || !validPassword(body.Password) {
		writeErr(w, 400, "enter a valid email; "+passwordRule)
		return
	}
	hash, err := hashPassword(body.Password)
	if err != nil {
		fail(w, err)
		return
	}
	nu, err := s.Store.CreateUser(body.Email, hash, body.IsAdmin)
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
	target, err := s.Store.UserByID(id)
	if err != nil {
		fail(w, err)
		return
	}
	// what an account owns would be left to nobody: administrators only, out of everyone's lists
	projects, keys, err := s.Store.Owned(id)
	if err != nil {
		fail(w, err)
		return
	}
	if projects > 0 || keys > 0 {
		writeErr(w, 409, fmt.Sprintf("%s still owns %d projects and %d deploy keys — delete them first", target.Email, projects, keys))
		return
	}
	if err := s.Store.DeleteUser(id); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "delete user", target.Email)
	writeJSON(w, 200, ok)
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
	if err := readJSON(r, &body); err != nil {
		fail(w, err)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" || utf8.RuneCountInString(body.Name) > 100 {
		writeErr(w, 400, "give the token a name (up to 100 characters)")
		return
	}
	tok := "gh_" + store.RandomHex(24)
	if err := s.Store.CreateAPIToken(u.ID, body.Name, hashToken(tok)); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "create API token", body.Name)
	writeJSON(w, 201, map[string]string{"token": tok})
}

func (s *Server) deleteToken(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	if err := s.Store.DeleteAPIToken(u.ID, id); err != nil {
		fail(w, err)
		return
	}
	s.Store.Audit(u.Email, "revoke API token", strconv.FormatInt(id, 10))
	writeJSON(w, 200, ok)
}
