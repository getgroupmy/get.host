package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

func isCompose(r *store.Resource) bool {
	if r.Kind == store.KindService {
		return true
	}
	if r.Kind == store.KindApp {
		if c, err := docker.ParseApp(r.Config); err == nil && c.BuildPack == "compose" {
			return true
		}
	}
	return false
}

// Action performs start | stop | restart on a resource's containers. It returns ErrBusy while a
// deployment runs and ErrNotDeployed when there is nothing to start.
func (e *Engine) Action(ctx context.Context, r *store.Resource, action string) (string, error) {
	cmd := docker.ActionCommand(r.UUID, action)
	if cmd == "" {
		return "", fmt.Errorf("unknown action %q", action)
	}
	var out string
	err := e.Exclusive(r.ID, func() error {
		// the status is brought up to date before the resource is released: a deployment that
		// starts right after sets its own. Containers that are down after a stop were stopped,
		// they did not fail.
		before := ""
		defer func() { e.refreshStatus(context.Background(), r, before) }()
		ex, _, err := e.ExecutorForResource(r)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if r.Kind == store.KindDatabase {
			// The action finds its containers by label. A container that a replacement left set
			// aside carries that label too, and two containers of one database must never run.
			if err := e.settleAside(ctx, ex, r, e.swapVerified(r.ID, 0), func(string) {}); err != nil {
				return err
			}
		}
		out, err = ex.Output(ctx, cmd)
		if strings.Contains(out, docker.NotDeployed) {
			return ErrNotDeployed
		}
		if err == nil && action == "stop" {
			before = "stopped"
		}
		return err
	})
	return out, err
}

// CleanupError means the containers or files of a resource could not be removed from its server.
type CleanupError struct{ Err error }

func (c *CleanupError) Error() string { return c.Err.Error() }
func (c *CleanupError) Unwrap() error { return c.Err }

// Delete removes a resource: it cancels its deployments, deletes its containers (and, if asked, its
// data) and finally the database record. Nothing can start a deployment for it in between.
// When the clean-up on the server fails, the record stays and a *CleanupError is returned — unless
// force is set, which deletes the record regardless (for servers that no longer exist).
func (e *Engine) Delete(ctx context.Context, r *store.Resource, volumes, force bool) error {
	e.CancelResource(ctx, r.ID)
	return e.Exclusive(r.ID, func() error {
		if err := e.remove(ctx, r, volumes); err != nil && !force {
			return &CleanupError{err}
		}
		return e.Store.DeleteResource(r.ID)
	})
}

// remove deletes containers, networks and images of a resource and, with volumes, all of its data.
// Without volumes, everything the containers wrote stays: named volumes, backups, and the files in
// the project directory of a compose project.
func (e *Engine) remove(ctx context.Context, r *store.Resource, volumes bool) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmds := docker.RemoveCommands(r.UUID, volumes)
	base := ex.BaseDir()
	areas := []string{"databases"}
	if volumes {
		areas = append(areas, "apps", "services", "backups")
	}
	for _, area := range areas {
		dir, err := areaDir(base, area, r.UUID)
		if err != nil {
			return err
		}
		cmds = append(cmds, "rm -rf "+q(dir))
	}
	if !volumes {
		// keep data, drop only what GET.host generated (the directories go if nothing else is in them)
		for _, area := range []string{"apps", "services"} {
			dir, err := areaDir(base, area, r.UUID)
			if err != nil {
				return err
			}
			gen := []string{"compose.env", "compose.override.yml", "compose.resolved.json", "docker-compose.gethost.yml", ".gethost.env", ".gethost.runtime.env"}
			if area == "services" {
				gen = append(gen, "docker-compose.yml")
			}
			var files []string
			for _, f := range gen {
				files = append(files, q(path.Join(dir, f)))
			}
			cmds = append(cmds, fmt.Sprintf("rm -f %s; rmdir %s 2>/dev/null || true", strings.Join(files, " "), q(dir)))
		}
	}
	var errs []string
	for _, c := range cmds {
		if out, err := ex.Output(ctx, c); err != nil {
			errs = append(errs, firstLine(out, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("cleanup reported errors: %s", strings.Join(errs, "; "))
	}
	return nil
}

// Logs streams recent container logs for a resource.
func (e *Engine) Logs(ctx context.Context, r *store.Resource, tail int, w io.Writer) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	if tail <= 0 || tail > 5000 {
		tail = 300
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return ex.Run(ctx, docker.LogsCommand(r.UUID, tail, isCompose(r)), w)
}

// ---------------- servers ----------------

type ServerCheck struct {
	Reachable     bool   `json:"reachable"`
	DockerVersion string `json:"docker_version"`
	Compose       string `json:"compose_version"`
	Buildx        string `json:"buildx_version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	Git           bool   `json:"git"`
	Nixpacks      bool   `json:"nixpacks"`
	ProxyRunning  bool   `json:"proxy_running"`
	Error         string `json:"error,omitempty"`
}

func (e *Engine) CheckServer(parent context.Context, sv *store.Server) ServerCheck {
	res := ServerCheck{}
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		res.Error = err.Error()
		e.Store.SetServerStatus(sv.ID, "unreachable", "")
		return res
	}
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	osArch, err := ex.Output(ctx, "uname -sm")
	if parent.Err() != nil {
		res.Error = "the check was interrupted"
		return res // says nothing about the server: nothing is written down
	}
	if err != nil {
		res.Error = err.Error()
		e.Store.SetServerStatus(sv.ID, "unreachable", "")
		return res
	}
	res.Reachable = true
	if f := strings.Fields(osArch); len(f) == 2 {
		res.OS, res.Arch = f[0], f[1]
	}
	res.DockerVersion, err = ex.Output(ctx, "docker version --format '{{.Server.Version}}'")
	if err != nil {
		res.Error = "Docker is not running, not installed, or this user may not use it: " + firstLine(res.DockerVersion, err)
		res.DockerVersion = ""
	}
	res.Compose, _ = ex.Output(ctx, "docker compose version --short 2>/dev/null")
	// "github.com/docker/buildx v0.20.1 8e5d…": without the plugin Docker builds with its old builder
	if out, err := ex.Output(ctx, "docker buildx version 2>/dev/null"); err == nil {
		if f := strings.Fields(out); len(f) >= 2 {
			res.Buildx = f[1]
		} else {
			res.Buildx = out
		}
	}
	res.Git = ex.Run(ctx, docker.HasGit, nil) == nil
	res.Nixpacks = ex.Run(ctx, "command -v nixpacks >/dev/null", nil) == nil
	st, _ := ex.Output(ctx, docker.ProxyState())
	res.ProxyRunning = st == "running"
	if parent.Err() != nil {
		res.Error = "the check was interrupted"
		return res // what was seen is incomplete: nothing is written down
	}
	status := "ready"
	if res.DockerVersion == "" {
		status = "no-docker"
	}
	e.Store.SetServerStatus(sv.ID, status, res.DockerVersion)
	if res.ProxyRunning {
		e.Store.SetProxyStatus(sv.ID, "running")
	} else {
		e.Store.SetProxyStatus(sv.ID, "stopped")
	}
	return res
}

// InstallDocker installs Docker and git on a Linux server. On macOS it explains what to install.
// ErrInstalling means Docker is being installed on the server already.
var ErrInstalling = errors.New("Docker is already being installed on this server — wait for that to finish, then click Validate")

func (e *Engine) InstallDocker(ctx context.Context, sv *store.Server, w io.Writer) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	// two package managers at once would fight over their lock
	e.installMu.Lock()
	if e.installing[sv.ID] {
		e.installMu.Unlock()
		return ErrInstalling
	}
	if e.installing == nil {
		e.installing = map[int64]bool{}
	}
	e.installing[sv.ID] = true
	e.installMu.Unlock()
	defer func() {
		e.installMu.Lock()
		delete(e.installing, sv.ID)
		e.installMu.Unlock()
	}()
	if ex.OS(ctx) == "darwin" {
		fmt.Fprintln(w, "On macOS install a Docker runtime yourself, then click Validate:")
		fmt.Fprintln(w, "  brew install --cask orbstack        # recommended on Apple silicon")
		fmt.Fprintln(w, "  # or Docker Desktop: brew install --cask docker")
		fmt.Fprintln(w, "  # or Colima, with Docker's command line tools from Homebrew:")
		fmt.Fprintln(w, "  brew install colima docker docker-compose docker-buildx")
		fmt.Fprintln(w, "  # Docker looks for its plugins in ~/.docker/cli-plugins, not where Homebrew puts them:")
		fmt.Fprintln(w, "  mkdir -p ~/.docker/cli-plugins")
		fmt.Fprintln(w, `  ln -sfn "$(brew --prefix)/bin/docker-compose" ~/.docker/cli-plugins/docker-compose`)
		fmt.Fprintln(w, `  ln -sfn "$(brew --prefix)/bin/docker-buildx" ~/.docker/cli-plugins/docker-buildx`)
		fmt.Fprintln(w, "  colima start --vm-type vz --cpu 4 --memory 8   # its defaults, 2 CPUs and 2 GB, are small for builds")
		fmt.Fprintln(w, "  # Colima shares only your home folder with its containers: keep GET.host's data there.")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	// sudo -n: fail instead of waiting for a password nobody can type
	return ex.Run(ctx, `SUDO=""; [ "$(id -u)" = 0 ] || SUDO="sudo -n"; `+
		`command -v docker >/dev/null || { curl -fsSL https://get.docker.com | $SUDO sh; } || exit 1; `+
		`$SUDO systemctl enable --now docker 2>/dev/null || true; `+
		`command -v git >/dev/null || { $SUDO apt-get update -y && $SUDO apt-get install -y git; } || true; `+
		`docker version`, w)
}

// acmeEmail returns the contact address for Let's Encrypt: the configured one, else the first
// administrator's — unless that is a placeholder, which Let's Encrypt would reject.
func (e *Engine) acmeEmail() string {
	if v := strings.TrimSpace(e.Store.Setting("acme_email", "")); v != "" {
		return v
	}
	users, _ := e.Store.Users()
	for _, u := range users {
		if u.IsAdmin && realEmail(u.Email) {
			return u.Email
		}
	}
	return ""
}

func realEmail(a string) bool {
	at := strings.LastIndexByte(a, '@')
	if at < 1 {
		return false
	}
	host := strings.ToLower(a[at+1:])
	if !strings.Contains(host, ".") {
		return false
	}
	for _, placeholder := range []string{"example.com", "example.org", "example.net", "example", "local", "localhost", "test", "invalid", "lan", "internal"} {
		if host == placeholder || strings.HasSuffix(host, "."+placeholder) {
			return false
		}
	}
	return true
}

func (e *Engine) StartProxy(ctx context.Context, sv *store.Server, instanceDomain string, instancePort int) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dyn := path.Join(ex.BaseDir(), "proxy", "dynamic")
	if sv.IsLocal {
		if err := e.WriteInstanceRoute(instanceDomain, instancePort); err != nil {
			return err
		}
	}
	// Fixes for the proxy arrive as patch releases under the same tag. Without a registry in reach
	// (offline, rate limited) the image already on the server is used.
	pull, cancelPull := context.WithTimeout(ctx, 2*time.Minute)
	ex.Output(pull, "docker pull -q "+docker.ProxyImage)
	cancelPull()
	driver, _ := ex.Output(ctx, "docker info --format '{{.LoggingDriver}}'")
	key, err := e.routeKey()
	if err != nil {
		return err
	}
	httpPort := atoiDefault(e.Store.Setting("proxy_http_port", "80"), 80)
	httpsPort := atoiDefault(e.Store.Setting("proxy_https_port", "443"), 443)
	cmd := docker.StartProxy(docker.ProxyOptions{
		RouteKey:    key,
		ACMEEmail:   e.acmeEmail(),
		DynamicDir:  dyn,
		HTTPPort:    httpPort,
		HTTPSPort:   httpsPort,
		LogRotation: docker.SupportsLogRotation(driver),
	})
	if out, err := ex.Output(ctx, docker.PrivateDir(ex.BaseDir())+" && "+cmd); err != nil {
		e.Store.SetProxyStatus(sv.ID, "stopped")
		why := whyDockerFailed(out, err)
		if portTaken(why) {
			why += fmt.Sprintf(". Something else on this server uses port %d or %d: stop it, or give the proxy other ports in the settings "+
				"(Proxy HTTP port, Proxy HTTPS port)", httpPort, httpsPort)
		}
		return fmt.Errorf("could not start the proxy: %s", why)
	}
	// a wrong flag or a missing socket makes Traefik exit right away: look again before reporting success
	sleep(ctx, proxySettle)
	if st, _ := ex.Output(ctx, docker.ProxyState()); st != "running" {
		logs, _ := ex.Output(ctx, "docker logs --tail 15 "+docker.ProxyContainer+" 2>&1")
		e.Store.SetProxyStatus(sv.ID, "stopped")
		return fmt.Errorf("the proxy stopped right after starting: %s", logs)
	}
	// It runs — but does it see its folder? See docker.ProxySeesFolder for when it does not.
	if seen, err := ex.Output(ctx, docker.ProxySeesFolder()); err == nil && seen == "no" {
		ex.Run(ctx, docker.StopProxy()+" >/dev/null 2>&1", nil)
		e.Store.SetProxyStatus(sv.ID, "stopped")
		return fmt.Errorf("Docker hands the folder %s to its containers empty or unreadable: the proxy would never see what GET.host writes there, "+
			"and compose projects would find the folders they mount empty. "+
			"On a Mac, share the folder with Docker's virtual machine (Colima shares only your home folder unless its configuration lists more under “mounts”; "+
			"Docker Desktop: Settings → Resources → File sharing) or keep GET.host's data in your home folder. "+
			"If GET.host itself runs in a container, mount its data directory at the same path as on the host. The proxy was stopped again", dyn)
	}
	e.Store.SetProxyStatus(sv.ID, "running")
	return nil
}

// proxySettle is how long a proxy that was just started is left alone before it is looked at.
var proxySettle = 2 * time.Second

// whyDockerFailed picks, from what a chain of docker commands printed, the line that gives the reason
// for its failure. Docker's client closes some failures with a line that only names the container
// ("failed to start containers: gethost-proxy") after the reason the daemon gave, and a first pull
// puts its progress in front of both: then neither the first line nor the last says what went wrong.
func whyDockerFailed(out string, err error) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); strings.Contains(line, "Error response from daemon") {
			return line
		}
	}
	return firstLine(lastLine(out), err)
}

// portTaken tells whether Docker could not publish a port because something else has it: another
// container ("port is already allocated"), a program on the machine ("address already in use") or,
// in the words of Docker Desktop, "Ports are not available".
func portTaken(reason string) bool {
	for _, s := range []string{"port is already allocated", "address already in use", "Ports are not available"} {
		if strings.Contains(reason, s) {
			return true
		}
	}
	return false
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// WriteInstanceRoute refreshes the dashboard route on the local proxy. The file carries the secret
// the proxy presents to GET.host (see docker.ProxyHeader), so only the owner may read it.
func (e *Engine) WriteInstanceRoute(instanceDomain string, port int) error {
	l := &executor.Local{Base: e.DataDir}
	route := docker.InstanceRoute(instanceDomain, port, e.Store.Setting("proxy_secret", ""))
	return l.WriteFile(context.Background(), path.Join(e.DataDir, "proxy", "dynamic", "gethost.yml"), []byte(route), 0o600)
}

func (e *Engine) StopProxy(ctx context.Context, sv *store.Server) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if st, _ := ex.Output(ctx, docker.ProxyState()); st == "" {
		e.Store.SetProxyStatus(sv.ID, "stopped")
		return nil // nothing to stop
	}
	out, err := ex.Output(ctx, docker.StopProxy())
	if err != nil {
		return fmt.Errorf("could not stop the proxy: %s", firstLine(out, err))
	}
	e.Store.SetProxyStatus(sv.ID, "stopped")
	return nil
}

type ContainerStat struct {
	Name   string `json:"name"`
	CPU    string `json:"cpu"`
	Mem    string `json:"mem"`
	MemPct string `json:"mem_pct"`
	Net    string `json:"net"`
}

type ServerMetrics struct {
	Containers []ContainerStat `json:"containers"`
	Disk       string          `json:"disk"`
	Load       string          `json:"load"`
	Memory     string          `json:"memory"`
}

func (e *Engine) Metrics(ctx context.Context, sv *store.Server) (*ServerMetrics, error) {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := ex.Output(ctx, "docker stats --no-stream --format '{{.Name}}|{{.CPUPerc}}|{{.MemUsage}}|{{.MemPerc}}|{{.NetIO}}'")
	if err != nil {
		return nil, err
	}
	m := &ServerMetrics{Containers: []ContainerStat{}}
	for _, l := range strings.Split(out, "\n") {
		p := strings.Split(l, "|")
		if len(p) == 5 {
			m.Containers = append(m.Containers, ContainerStat{p[0], p[1], p[2], p[3], p[4]})
		}
	}
	m.Disk, _ = ex.Output(ctx, "{ df -h "+q(ex.BaseDir())+" 2>/dev/null || df -h /; } | tail -1")
	m.Load, _ = ex.Output(ctx, "uptime")
	m.Memory, _ = ex.Output(ctx, "docker info --format '{{.NCPU}} CPUs, {{.MemTotal}} bytes RAM available to Docker'")
	if f := strings.Fields(m.Memory); len(f) > 4 {
		if b, err := strconv.ParseFloat(f[2], 64); err == nil {
			m.Memory = fmt.Sprintf("%s CPUs, %.1f GiB RAM available to Docker", f[0], b/(1<<30))
		}
	}
	return m, nil
}

// Cleanup frees disk space without touching anything that is still useful: it removes dangling images
// (left behind when a tag moves to a newer build), build cache older than a day and build directories
// of deployments that were interrupted. Tagged images — the builds kept for rollbacks, and whatever
// else is on the machine — are not touched.
func (e *Engine) Cleanup(ctx context.Context, sv *store.Server, w io.Writer) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := ex.Run(ctx, "echo 'Removing dangling images…'; docker image prune -f", w); err != nil {
		return err
	}
	if e.serverBusy(sv.ID) {
		fmt.Fprintln(w, "A deployment is running on this server: build cache and build directories are left alone. Run the clean-up again later.")
		return nil
	}
	if err := ex.Run(ctx, "echo 'Removing build cache older than 24 hours…'; docker builder prune -f --filter until=24h", w); err != nil {
		return err
	}
	builds, err := areaDir(ex.BaseDir(), "builds", "x")
	if err != nil {
		return err
	}
	builds = path.Dir(builds)
	return ex.Run(ctx, fmt.Sprintf("echo 'Removing leftover build directories…'; [ ! -d %[1]s ] || find %[1]s -mindepth 1 -maxdepth 1 -mmin +120 -exec rm -rf {} +; echo Done.", q(builds)), w)
}

// ---------------- backups ----------------

// ErrBackupRunning means the database already has a backup or restore in progress.
var ErrBackupRunning = errors.New("a backup or restore is already running for this database")

func (e *Engine) beginDBJob(resourceID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dbJobs[resourceID] {
		return false
	}
	e.dbJobs[resourceID] = true
	return true
}

func (e *Engine) endDBJob(resourceID int64) {
	e.mu.Lock()
	delete(e.dbJobs, resourceID)
	e.mu.Unlock()
}

// StartBackup records a backup and runs the dump in the background. The returned backup has the
// status "running" and belongs to the caller: how the dump ended is written to the store alone.
func (e *Engine) StartBackup(r *store.Resource) (*store.Backup, error) {
	if r.Kind != store.KindDatabase {
		return nil, errors.New("only databases can be backed up")
	}
	cfg, err := docker.ParseDB(r.Config)
	if err != nil {
		return nil, err
	}
	if _, ok := docker.EngineByID(cfg.Engine); !ok {
		return nil, fmt.Errorf("unknown database engine %q", cfg.Engine)
	}
	if !e.beginDBJob(r.ID) {
		return nil, ErrBackupRunning
	}
	fname := time.Now().UTC().Format("20060102-150405") + "-" + store.RandomHex(2) + docker.BackupExtension(cfg.Engine)
	b, err := e.Store.CreateBackup(r.ID, fname)
	if err != nil {
		e.endDBJob(r.ID)
		return nil, err
	}
	e.background(func(ctx context.Context) {
		defer e.endDBJob(r.ID)
		err := e.runBackup(ctx, r, cfg, b)
		if e.Notifier == nil || ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("backup of %s failed: %v", r.Name, err)
			e.Notifier.Notify("backup_failed", "Backup of "+r.Name+" failed", err.Error())
		} else {
			e.Notifier.Notify("backup_success", "Backup of "+r.Name+" finished", b.Filename)
		}
	})
	return b, nil
}

func (e *Engine) runBackup(ctx context.Context, r *store.Resource, cfg *docker.DatabaseConfig, b *store.Backup) error {
	fail := func(err error) error {
		msg := redactAll(err.Error(), cfg.Password, cfg.RootPassword)
		e.Store.FinishBackup(b.ID, "failed", msg, 0)
		return errors.New(msg)
	}
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	dest, err := e.BackupPath(ex, r, b.Filename)
	if err != nil {
		return fail(err)
	}
	if _, err := ex.Output(ctx, docker.BackupCommand(r.UUID, cfg, dest)); err != nil {
		c, cancel := cleanup()
		ex.Run(c, "rm -f "+q(dest+".part"), nil)
		cancel()
		if ctx.Err() != nil {
			return fail(errors.New("interrupted"))
		}
		return fail(err)
	}
	sizeStr, _ := ex.Output(ctx, "wc -c < "+q(dest))
	size, _ := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64)
	e.Store.FinishBackup(b.ID, "success", "", size)
	e.pruneBackups(ex, r, cfg)
	return nil
}

func redactAll(s string, secrets ...string) string {
	for _, x := range secrets {
		if len(x) >= minSecretLen {
			s = strings.ReplaceAll(s, x, redacted)
		}
	}
	return s
}

// BackupPath is where a backup file lives on the database's server.
func (e *Engine) BackupPath(ex executor.Executor, r *store.Resource, fname string) (string, error) {
	dir, err := areaDir(ex.BaseDir(), "backups", r.UUID)
	if err != nil {
		return "", err
	}
	return path.Join(dir, path.Base(fname)), nil
}

func (e *Engine) pruneBackups(ex executor.Executor, r *store.Resource, cfg *docker.DatabaseConfig) {
	keep := cfg.BackupRetention
	if keep <= 0 {
		keep = 7
	}
	list, err := e.Store.Backups(r.ID) // newest first
	if err != nil {
		return
	}
	n := 0
	for i := range list {
		b := &list[i]
		if b.Status == "running" {
			continue
		}
		if b.Status == "success" {
			n++
			if n <= keep {
				continue
			}
		} else if i < 20 {
			continue // keep recent failures visible; they have no file
		}
		// the record goes only with the file; what could not be removed is tried again next time
		if e.deleteBackupFile(ex, r, b) == nil {
			e.Store.DeleteBackup(b.ID)
		}
	}
}

func (e *Engine) deleteBackupFile(ex executor.Executor, r *store.Resource, b *store.Backup) error {
	p, err := e.BackupPath(ex, r, b.Filename)
	if err != nil {
		return nil // a name no backup file can have: there is nothing to remove
	}
	ctx, cancel := cleanup()
	defer cancel()
	return ex.Run(ctx, "rm -f "+q(p)+" "+q(p+".part"), nil)
}

// DeleteBackupFile removes the file of a backup from its server. A file that is already gone is
// no error; a server that cannot be asked is.
func (e *Engine) DeleteBackupFile(r *store.Resource, b *store.Backup) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	return e.deleteBackupFile(ex, r, b)
}

// Restore loads a backup into the database, replacing its current content. No deployment or other
// backup runs for the database meanwhile.
func (e *Engine) Restore(ctx context.Context, r *store.Resource, b *store.Backup) (string, error) {
	cfg, err := docker.ParseDB(r.Config)
	if err != nil {
		return "", err
	}
	if b.Status != "success" {
		return "", errors.New("only a finished backup can be restored")
	}
	if !e.beginDBJob(r.ID) {
		return "", ErrBackupRunning
	}
	defer e.endDBJob(r.ID)
	var out string
	err = e.Exclusive(r.ID, func() error {
		before := ""
		if cur, err := e.Store.ResourceByID(r.ID); err == nil {
			before = cur.Status
		}
		defer func() { e.refreshStatus(context.Background(), r, before) }() // before the resource is released
		ex, _, err := e.ExecutorForResource(r)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
		defer cancel()
		src, err := e.backupFile(ctx, ex, r, b)
		if err != nil {
			return err
		}
		// Read to its end before the database is touched: a file that is cut short or damaged
		// would otherwise be found out half-way, and only PostgreSQL takes back half a restore.
		if _, err := ex.Output(ctx, docker.BackupIntact(src)); err != nil {
			if ctx.Err() != nil {
				return err
			}
			return fmt.Errorf("the backup file is damaged, so nothing was restored: %w", err)
		}
		name := docker.ContainerName(r.UUID)
		if cmd := docker.RestoreCommand(r.UUID, cfg, src); cmd != "" {
			out, err = ex.Output(ctx, cmd)
			if err != nil && strings.Contains(err.Error(), "max_locks_per_transaction") {
				err = fmt.Errorf("%w\n%s", err, manyLargeObjects)
			}
			return err
		}
		// Redis and Valkey load a snapshot only at startup: stop, rewrite the data files, start.
		image, err := ex.Output(ctx, "docker inspect -f '{{.Config.Image}}' "+q(name))
		if err != nil {
			return errors.New("the database container does not exist: deploy the database first")
		}
		if _, err := ex.Output(ctx, "docker stop -t 60 "+q(name)); err != nil {
			// Nothing was restored, so the database goes on as it was. Docker may still be
			// stopping it although the command failed here: that is allowed to finish first, or
			// the start would do nothing and the database would stay down.
			c, cancelStart := cleanup()
			defer cancelStart()
			ex.Run(c, fmt.Sprintf("docker stop -t 60 %[1]s >/dev/null 2>&1; docker start %[1]s >/dev/null", q(name)), nil)
			return fmt.Errorf("could not stop the database for the restore (nothing was changed, and it was started again): %w", err)
		}
		out, err = ex.Output(ctx, docker.RedisRestoreCommand(r.UUID, image, src))
		c, cancelStart := cleanup()
		defer cancelStart()
		if _, startErr := ex.Output(c, "docker start "+q(name)); startErr != nil && err == nil {
			err = fmt.Errorf("restored, but the database did not start again: %w", startErr)
		}
		return err
	})
	out = redactAll(out, cfg.Password, cfg.RootPassword)
	if errors.Is(err, ErrBusy) {
		return out, err
	}
	if err != nil && !errors.Is(err, ErrBackupMissing) { // that one is told apart by callers, and holds no output
		err = errors.New(redactAll(err.Error(), cfg.Password, cfg.RootPassword))
	}
	return out, err
}

// manyLargeObjects explains the one error of a PostgreSQL restore that its own text does not: every
// large object takes a lock until the transaction ends, and the restore is one transaction.
const manyLargeObjects = "Nothing was changed. The backup holds more large objects than PostgreSQL loads in one transaction with its current settings: " +
	"run ALTER SYSTEM SET max_locks_per_transaction = 1024; in the database (more for more than a few ten thousand large objects), restart it and restore again."

// ErrBackupMissing means the backup's file is gone from the server.
var ErrBackupMissing = errors.New("the backup file no longer exists on the server")

// OpenBackup checks that a backup file exists and returns a function that streams it.
func (e *Engine) OpenBackup(ctx context.Context, r *store.Resource, b *store.Backup) (func(w io.Writer) error, error) {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return nil, err
	}
	p, err := e.backupFile(ctx, ex, r, b)
	if err != nil {
		return nil, err
	}
	return func(w io.Writer) error { return ex.Run(ctx, "cat "+q(p), w) }, nil
}

const fileMissing = "GETHOST_FILE_MISSING"

// backupFile returns where a backup's file is after checking that it is still there. A server that
// cannot be reached is reported as such, not as a missing file.
func (e *Engine) backupFile(ctx context.Context, ex executor.Executor, r *store.Resource, b *store.Backup) (string, error) {
	p, err := e.BackupPath(ex, r, b.Filename)
	if err != nil {
		return "", err
	}
	out, err := ex.Output(ctx, "[ -f "+q(p)+" ] || echo "+fileMissing)
	if err != nil {
		return "", err
	}
	if strings.Contains(out, fileMissing) {
		return "", ErrBackupMissing
	}
	return p, nil
}

func atoiDefault(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 65535 {
		return n
	}
	return d
}
