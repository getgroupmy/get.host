// Package api exposes GET.host's REST API, webhooks and the embedded dashboard.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/mail"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/update"
)

type Server struct {
	Store   *store.Store
	Engine  *deploy.Engine
	Web     fs.FS
	Port    int
	Version string

	// ProxySecret is what GET.host's own proxy sends along (see docker.ProxyHeader); requests that
	// carry it are believed about the client address in X-Forwarded-For.
	ProxySecret string
	// TrustedProxies are the addresses of other reverse proxies the operator put in front of GET.host.
	TrustedProxies []*net.IPNet
	// DeviceKey signs the cookie that marks a browser as one that has signed in before.
	DeviceKey []byte
	// SessionKey is what the keys of browser sessions are made with (see sessionKey). Left empty, one
	// is made up for this run, and browsers sign in again after a restart.
	SessionKey []byte
	// Updates finds and installs new releases; nil where this run cannot (tests).
	Updates *update.Auto
	// GitHubAPI replaces GitHub's API address (tests).
	GitHubAPI string
	// SendMail replaces sending email through the SMTP server of the settings (tests).
	SendMail func(context.Context, mail.Config, mail.Message) error
	// VerifyHuman replaces asking Cloudflare Turnstile about a sign-up (tests).
	VerifyHuman func(ctx context.Context, secret, token, ip string) (bool, error)

	limiter     loginLimiter
	signups     rateLimiter // sign-ups and confirmation emails per address (see signup.go)
	setupMu     sync.Mutex
	madeUpKey   sync.Once
	fallbackKey []byte
	tickets     ticketBox
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()

	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	// auth
	m.HandleFunc("GET /api/auth/state", s.authState)
	m.HandleFunc("POST /api/auth/setup", ownPage(s.setup))
	m.HandleFunc("POST /api/auth/login", ownPage(s.login))
	m.HandleFunc("POST /api/auth/logout", ownPage(s.logout))
	m.HandleFunc("POST /api/auth/signup", ownPage(s.signup))
	m.HandleFunc("POST /api/auth/verify", ownPage(s.verify))

	// webhooks (authenticated by per-app secret)
	m.HandleFunc("POST /webhooks/github/{uuid}", s.githubWebhook)
	m.HandleFunc("POST /webhooks/gitlab/{uuid}", s.gitlabWebhook)
	m.HandleFunc("POST /webhooks/deploy/{uuid}", s.genericWebhook)

	a := func(pattern string, h func(http.ResponseWriter, *http.Request, *store.User)) {
		m.HandleFunc(pattern, s.auth(h, false))
	}
	admin := func(pattern string, h func(http.ResponseWriter, *http.Request, *store.User)) {
		m.HandleFunc(pattern, s.auth(h, true))
	}

	a("GET /api/me", func(w http.ResponseWriter, r *http.Request, u *store.User) { writeJSON(w, 200, u) })
	a("POST /api/me/password", s.changePassword)
	admin("GET /api/users", s.listUsers)
	admin("POST /api/users", s.createUser)
	admin("DELETE /api/users/{id}", s.deleteUser)
	admin("PUT /api/users/{id}/suspended", s.setSuspended)
	a("GET /api/tokens", s.listTokens)
	a("POST /api/tokens", s.createToken)
	a("DELETE /api/tokens/{id}", s.deleteToken)
	a("GET /api/settings", s.getSettings)
	admin("PUT /api/settings", s.putSettings)
	a("GET /api/changelog", s.getChangelog)
	a("GET /api/updates", s.getUpdates)
	admin("POST /api/updates/check", s.checkUpdates)
	admin("POST /api/updates/install", s.installUpdate)
	admin("GET /api/github", s.getGitHub)
	admin("PUT /api/github", s.putGitHub)
	admin("POST /api/settings/test-notification", s.testNotification)
	a("GET /api/audit", s.audit)
	a("GET /api/overview", s.overview)
	a("GET /api/templates", s.listTemplates)
	a("GET /api/engines", s.listEngines)

	a("GET /api/keys", s.listKeys)
	a("POST /api/keys", s.createKey)
	a("DELETE /api/keys/{uuid}", s.deleteKey)

	// members see only the name of the machine they deploy to (see access.go)
	a("GET /api/servers", s.listServers)
	admin("POST /api/servers", s.createServer)
	admin("GET /api/servers/{uuid}", s.getServer)
	admin("PUT /api/servers/{uuid}", s.updateServer)
	admin("DELETE /api/servers/{uuid}", s.deleteServer)
	admin("POST /api/servers/{uuid}/validate", s.validateServer)
	admin("POST /api/servers/{uuid}/forget-host-key", s.forgetHostKey)
	admin("POST /api/servers/{uuid}/install-docker", s.installDocker)
	admin("POST /api/servers/{uuid}/proxy/start", s.startProxy)
	admin("POST /api/servers/{uuid}/proxy/stop", s.stopProxy)
	admin("GET /api/servers/{uuid}/metrics", s.serverMetrics)
	admin("POST /api/servers/{uuid}/cleanup", s.serverCleanup)

	a("GET /api/projects", s.listProjects)
	a("POST /api/projects", s.createProject)
	a("GET /api/projects/{uuid}", s.getProject)
	a("PUT /api/projects/{uuid}", s.updateProject)
	a("DELETE /api/projects/{uuid}", s.deleteProject)
	a("POST /api/projects/{uuid}/environments", s.createEnvironment)
	a("GET /api/environments/{uuid}", s.getEnvironment)
	a("DELETE /api/environments/{uuid}", s.deleteEnvironment)
	a("POST /api/environments/{uuid}/resources", s.createResource)

	a("GET /api/resources", s.listResources)
	a("GET /api/resources/{uuid}", s.getResource)
	a("PUT /api/resources/{uuid}", s.updateResource)
	a("DELETE /api/resources/{uuid}", s.deleteResource)
	a("POST /api/resources/{uuid}/deploy", s.deployResource)
	a("POST /api/resources/{uuid}/{action}", s.resourceAction)
	a("GET /api/resources/{uuid}/logs", s.resourceLogs)
	a("GET /api/resources/{uuid}/env", s.getEnv)
	a("PUT /api/resources/{uuid}/env", s.putEnv)
	a("GET /api/resources/{uuid}/deployments", s.listDeployments)
	a("GET /api/deployments/{uuid}", s.getDeployment)
	a("POST /api/deployments/{uuid}/cancel", s.cancelDeployment)
	a("POST /api/deployments/{uuid}/rollback", s.rollbackDeployment)
	a("GET /api/resources/{uuid}/backups", s.listBackups)
	a("POST /api/resources/{uuid}/backups", s.createBackup)
	a("POST /api/backups/{uuid}/restore", s.restoreBackup)
	a("POST /api/backups/{uuid}/download-ticket", s.backupTicket)
	m.HandleFunc("GET /api/backups/{uuid}/download", s.downloadRoute)
	a("DELETE /api/backups/{uuid}", s.deleteBackup)

	// anything else below /api and /webhooks is an error, not the dashboard
	notFound := func(w http.ResponseWriter, r *http.Request) { writeErr(w, 404, "not found") }
	m.HandleFunc("/api/", notFound)
	m.HandleFunc("/webhooks/", notFound)

	// dashboard (single page app)
	static := http.FileServer(http.FS(s.Web))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeErr(w, 405, "method not allowed")
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		if r.URL.Path != "/" {
			if _, err := fs.Stat(s.Web, strings.TrimPrefix(r.URL.Path, "/")); err == nil {
				static.ServeHTTP(w, r)
				return
			}
		}
		b, _ := fs.ReadFile(s.Web, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	})

	return securityHeaders(logRequests(m))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		if trustworthyOrigin(r) {
			// browsers honour it only there; anywhere else they ignore it and say so in the console
			w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		}
		// Cloudflare Turnstile (the sign-up form's check against scripts) is a script and a frame of its own
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
			"script-src 'self' "+turnstileOrigin+"; frame-src "+turnstileOrigin+"; "+
			"connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.ServeHTTP(w, r)
	})
}

// trustworthyOrigin reports whether the browser treats the address the request was made to as a
// secure context: HTTPS, or this machine itself.
func trustworthyOrigin(r *http.Request) bool {
	if secureRequest(r) {
		return true
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != "GET" || strings.HasPrefix(r.URL.Path, "/webhooks/") {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

// ---------------- auth middleware ----------------

const sessionCookie = "gethost_session"

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// currentUser tells who sent a request: the owner of the API token it carries, or of the browser
// session it belongs to. A session is a cookie together with its key (see sessionKey): a cookie
// that comes alone, or with another key, is nobody's.
func (s *Server) currentUser(r *http.Request) (*store.User, bool, error) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		u, err := s.Store.APITokenUser(hashToken(strings.TrimPrefix(h, "Bearer ")))
		return u, true, err
	}
	tok, found := s.sessionToken(r)
	if !found {
		return nil, false, store.ErrNotFound
	}
	u, err := s.Store.SessionUser(hashToken(tok))
	return u, false, err
}

// ownPage guards the requests that work without a session: creating the first account, signing in
// and out. They carry the header of the dashboard like every other request it sends. A page on
// another site cannot add it without a CORS preflight, which GET.host never grants, so it can
// neither set up a fresh instance with a password of its choosing nor sign a visitor in or out.
func ownPage(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(dashboardHeader) == "" {
			writeErr(w, 403, "missing "+dashboardHeader+" header")
			return
		}
		h(w, r)
	}
}

func (s *Server) auth(h func(http.ResponseWriter, *http.Request, *store.User), adminOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A browser session counts only with its key in the dashboard's header, whatever the method.
		// That also keeps other websites out: they can make a browser send the cookie, never the header.
		u, _, err := s.currentUser(r)
		if err != nil {
			msg := "authentication required"
			if hasSessionCookie(r) && r.Header.Get("Authorization") == "" {
				msg = "sign in again: a session cookie counts only together with the key that signing in returns " +
					"(the dashboard sends it in the " + dashboardHeader + " header) — scripts use an API token"
			}
			writeErr(w, 401, msg)
			return
		}
		if u.Suspended || !u.Verified {
			// an API token outlives the sessions that suspending ends; a token needs a session to be made
			writeErr(w, 401, "this account is suspended")
			return
		}
		if adminOnly && !u.IsAdmin {
			writeErr(w, 403, "only administrators can do this")
			return
		}
		h(w, r, u)
	}
}

// ---------------- helpers ----------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// fail answers with the status that fits the error.
func fail(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 404, "not found")
	case errors.Is(err, deploy.ErrBusy), errors.Is(err, deploy.ErrBackupRunning):
		writeErr(w, 409, err.Error())
	case errors.As(err, &tooLarge):
		writeErr(w, 413, "request body too large")
	case errors.Is(err, io.EOF):
		writeErr(w, 400, "the request has no JSON body")
	case store.IsFailure(err):
		log.Printf("database error: %v", err)
		writeErr(w, 500, "GET.host could not read or write its database — see its log")
	default:
		writeErr(w, 400, err.Error())
	}
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	if err := dec.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, io.EOF) {
			return err
		}
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

// readOptionalJSON is readJSON for requests that may come without a body.
func readOptionalJSON(r *http.Request, v any) error {
	if err := readJSON(r, v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// clientIP is the address a request came from. Forwarding headers are believed only from GET.host's
// own proxy and from proxies the operator listed; anyone else could put any address in them.
func (s *Server) clientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if !s.fromTrustedProxy(r, peer) {
		return peer
	}
	// the last entry is what the trusted proxy itself saw; earlier ones are the client's own claims
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return peer
	}
	parts := strings.Split(values[len(values)-1], ",")
	if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
		return ip.String()
	}
	return peer
}

func (s *Server) fromTrustedProxy(r *http.Request, peer string) bool {
	if s.ProxySecret != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(docker.ProxyHeader)), []byte(s.ProxySecret)) == 1 {
		return true
	}
	if ip := net.ParseIP(peer); ip != nil {
		for _, n := range s.TrustedProxies {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// ParseTrustedProxies reads a comma-separated list of addresses and networks (10.0.0.0/8, 127.0.0.1).
func ParseTrustedProxies(list string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !strings.Contains(item, "/") {
			ip := net.ParseIP(item)
			if ip == nil {
				return nil, errors.New("invalid trusted proxy address " + item)
			}
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			item = ip.String() + "/" + strconv.Itoa(bits)
		}
		_, n, err := net.ParseCIDR(item)
		if err != nil {
			return nil, errors.New("invalid trusted proxy network " + item)
		}
		out = append(out, n)
	}
	return out, nil
}

// streamWriter flushes command output to the client as it arrives.
type streamWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (s *streamWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if s.f != nil {
		s.f.Flush()
	}
	return n, err
}

// patient takes output whether or not anybody still reads it, so that the command producing it is
// not cut off when its listener leaves.
type patient struct{ w io.Writer }

func (p patient) Write(b []byte) (int, error) {
	p.w.Write(b)
	return len(b), nil
}

func newStream(w http.ResponseWriter) *streamWriter {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	f, _ := w.(http.Flusher)
	return &streamWriter{w: w, f: f}
}
