// Package api exposes GET.host's REST API, webhooks and the embedded dashboard.
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/store"
)

type Server struct {
	Store    *store.Store
	Engine   *deploy.Engine
	Notifier *notify.Notifier
	Web      fs.FS
	Port     int
	Version  string

	mux       *http.ServeMux
	loginMu   sync.Mutex
	loginFail map[string][]time.Time
}

type ctxKey struct{}

func (s *Server) Handler() http.Handler {
	s.loginFail = map[string][]time.Time{}
	m := http.NewServeMux()
	s.mux = m

	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	// auth
	m.HandleFunc("GET /api/auth/state", s.authState)
	m.HandleFunc("POST /api/auth/setup", s.setup)
	m.HandleFunc("POST /api/auth/login", s.login)
	m.HandleFunc("POST /api/auth/logout", s.logout)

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
	a("GET /api/tokens", s.listTokens)
	a("POST /api/tokens", s.createToken)
	a("DELETE /api/tokens/{id}", s.deleteToken)
	a("GET /api/settings", s.getSettings)
	admin("PUT /api/settings", s.putSettings)
	admin("POST /api/settings/test-notification", s.testNotification)
	a("GET /api/audit", s.audit)
	a("GET /api/overview", s.overview)
	a("GET /api/templates", s.listTemplates)
	a("GET /api/engines", s.listEngines)

	a("GET /api/keys", s.listKeys)
	a("POST /api/keys", s.createKey)
	a("DELETE /api/keys/{uuid}", s.deleteKey)

	a("GET /api/servers", s.listServers)
	a("POST /api/servers", s.createServer)
	a("GET /api/servers/{uuid}", s.getServer)
	a("PUT /api/servers/{uuid}", s.updateServer)
	a("DELETE /api/servers/{uuid}", s.deleteServer)
	a("POST /api/servers/{uuid}/validate", s.validateServer)
	a("POST /api/servers/{uuid}/install-docker", s.installDocker)
	a("POST /api/servers/{uuid}/proxy/start", s.startProxy)
	a("POST /api/servers/{uuid}/proxy/stop", s.stopProxy)
	a("GET /api/servers/{uuid}/metrics", s.serverMetrics)
	a("POST /api/servers/{uuid}/cleanup", s.serverCleanup)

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
	a("GET /api/backups/{uuid}/download", s.downloadBackup)
	a("DELETE /api/backups/{uuid}", s.deleteBackup)

	// dashboard (single page app)
	static := http.FileServer(http.FS(s.Web))
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			if _, err := fs.Stat(s.Web, strings.TrimPrefix(r.URL.Path, "/")); err == nil {
				w.Header().Set("Cache-Control", "no-cache")
				static.ServeHTTP(w, r)
				return
			}
		}
		b, _ := fs.ReadFile(s.Web, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	})

	return securityHeaders(logRequests(m))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; connect-src 'self'")
		h.ServeHTTP(w, r)
	})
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

func (s *Server) currentUser(r *http.Request) (*store.User, bool, error) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		u, err := s.Store.APITokenUser(hashToken(strings.TrimPrefix(h, "Bearer ")))
		return u, true, err
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, false, store.ErrNotFound
	}
	u, err := s.Store.SessionUser(hashToken(c.Value))
	return u, false, err
}

func (s *Server) auth(h func(http.ResponseWriter, *http.Request, *store.User), adminOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, viaToken, err := s.currentUser(r)
		if err != nil {
			writeErr(w, 401, "authentication required")
			return
		}
		// CSRF: cookie-authenticated mutations must carry the custom header set by the dashboard.
		if !viaToken && r.Method != http.MethodGet && r.Header.Get("X-GetHost") != "1" {
			writeErr(w, 403, "missing X-GetHost header")
			return
		}
		if adminOnly && !u.IsAdmin {
			writeErr(w, 403, "admin only")
			return
		}
		h(w, r, u)
	}
}

// ---------------- helpers ----------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func fail(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "not found")
		return
	}
	writeErr(w, 400, err.Error())
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	if err := dec.Decode(v); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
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

func newStream(w http.ResponseWriter) *streamWriter {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	f, _ := w.(http.Flusher)
	return &streamWriter{w: w, f: f}
}
