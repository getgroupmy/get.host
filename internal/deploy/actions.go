package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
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

func labelFilter(r *store.Resource) string {
	return fmt.Sprintf("--filter label=%s=%s", docker.LabelResource, r.UUID)
}

// Action performs start | stop | restart on a resource's containers.
func (e *Engine) Action(ctx context.Context, r *store.Resource, action string) (string, error) {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return "", err
	}
	var cmd string
	if isCompose(r) {
		switch action {
		case "start", "stop", "restart":
			cmd = fmt.Sprintf("docker compose -p %s %s", docker.ContainerName(r.UUID), action)
		}
	} else {
		ids := fmt.Sprintf("$(docker ps -aq %s)", labelFilter(r))
		switch action {
		case "start":
			cmd = "ids=" + ids + `; if [ -z "$ids" ]; then echo "nothing deployed yet"; exit 3; fi; docker start $ids`
		case "stop":
			cmd = "ids=" + ids + `; [ -z "$ids" ] || docker stop $ids`
		case "restart":
			cmd = "ids=" + ids + `; if [ -z "$ids" ]; then echo "nothing deployed yet"; exit 3; fi; docker restart $ids`
		}
	}
	if cmd == "" {
		return "", fmt.Errorf("unknown action %q", action)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	out, err := ex.Output(ctx, cmd)
	e.RefreshResourceStatus(context.Background(), r)
	return out, err
}

// Remove deletes containers (and optionally volumes and images) belonging to a resource.
func (e *Engine) Remove(ctx context.Context, r *store.Resource, volumes bool) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	name := docker.ContainerName(r.UUID)
	var cmds []string
	if isCompose(r) {
		v := ""
		if volumes {
			v = " -v"
		}
		cmds = append(cmds, fmt.Sprintf("docker compose -p %s down --remove-orphans%s", name, v))
	}
	cmds = append(cmds, fmt.Sprintf("ids=$(docker ps -aq %s); [ -z \"$ids\" ] || docker rm -f $ids", labelFilter(r)))
	if volumes {
		cmds = append(cmds, fmt.Sprintf("vols=$(docker volume ls -q | grep '^%s-'); [ -z \"$vols\" ] || docker volume rm $vols", name))
	}
	cmds = append(cmds,
		fmt.Sprintf("imgs=$(docker images -q %s | sort -u); [ -z \"$imgs\" ] || docker rmi -f $imgs", q(name)),
		"rm -rf "+q(path.Join(ex.BaseDir(), "services", r.UUID))+" "+q(path.Join(ex.BaseDir(), "apps", r.UUID)),
	)
	if volumes {
		cmds = append(cmds, "rm -rf "+q(path.Join(ex.BaseDir(), "backups", r.UUID)))
	}
	var errs []string
	for _, c := range cmds {
		if out, err := ex.Output(ctx, c); err != nil {
			errs = append(errs, out)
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
	var cmd string
	if isCompose(r) {
		cmd = fmt.Sprintf("docker compose -p %s logs --no-color --timestamps --tail %d 2>&1", docker.ContainerName(r.UUID), tail)
	} else {
		cmd = fmt.Sprintf("c=$(docker ps -a %s --format '{{.Names}}' | head -n1); if [ -z \"$c\" ]; then echo 'No container found — deploy first.'; else docker logs --timestamps --tail %d \"$c\" 2>&1; fi", labelFilter(r), tail)
	}
	return ex.Run(ctx, cmd, w)
}

// ---------------- servers ----------------

type ServerCheck struct {
	Reachable     bool   `json:"reachable"`
	DockerVersion string `json:"docker_version"`
	Compose       string `json:"compose_version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	Git           bool   `json:"git"`
	Nixpacks      bool   `json:"nixpacks"`
	ProxyRunning  bool   `json:"proxy_running"`
	Error         string `json:"error,omitempty"`
}

func (e *Engine) CheckServer(ctx context.Context, sv *store.Server) ServerCheck {
	res := ServerCheck{}
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		res.Error = err.Error()
		e.Store.SetServerStatus(sv.ID, "unreachable", "")
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	osArch, err := ex.Output(ctx, "uname -sm")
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
		res.Error = "Docker is not running or not installed: " + res.DockerVersion
		res.DockerVersion = ""
	}
	res.Compose, _ = ex.Output(ctx, "docker compose version --short 2>/dev/null")
	res.Git = ex.Run(ctx, "command -v git >/dev/null", nil) == nil
	res.Nixpacks = ex.Run(ctx, "command -v nixpacks >/dev/null", nil) == nil
	st, _ := ex.Output(ctx, "docker inspect -f '{{.State.Status}}' "+docker.ProxyContainer+" 2>/dev/null")
	res.ProxyRunning = st == "running"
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

// InstallDocker installs Docker on a remote Linux server. On macOS it explains what to install.
func (e *Engine) InstallDocker(ctx context.Context, sv *store.Server, w io.Writer) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	if ex.OS(ctx) == "darwin" {
		fmt.Fprintln(w, "On macOS install a Docker runtime yourself, then click Validate:")
		fmt.Fprintln(w, "  brew install --cask orbstack        # recommended on Apple silicon")
		fmt.Fprintln(w, "  # or Docker Desktop: brew install --cask docker")
		fmt.Fprintln(w, "  # or Colima: brew install colima docker docker-compose && colima start --arch aarch64 --vm-type vz")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	sudo := ""
	if sv.User != "root" {
		sudo = "sudo "
	}
	return ex.Run(ctx, "command -v docker >/dev/null || (curl -fsSL https://get.docker.com | "+sudo+"sh); "+
		sudo+"systemctl enable --now docker 2>/dev/null || true; command -v git >/dev/null || ("+sudo+"apt-get update -y && "+sudo+"apt-get install -y git) || true; docker version", w)
}

func (e *Engine) StartProxy(ctx context.Context, sv *store.Server, instanceDomain string, instancePort int) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	dyn := path.Join(ex.BaseDir(), "proxy", "dynamic")
	if sv.IsLocal {
		if err := ex.WriteFile(ctx, path.Join(dyn, "gethost.yml"), []byte(docker.InstanceRoute(instanceDomain, instancePort)), 0o644); err != nil {
			return err
		}
	}
	cmd := docker.StartProxy(docker.ProxyOptions{
		ACMEEmail:  e.Store.Setting("acme_email", ""),
		DynamicDir: dyn,
		HTTPPort:   atoiDefault(e.Store.Setting("proxy_http_port", "80"), 80),
		HTTPSPort:  atoiDefault(e.Store.Setting("proxy_https_port", "443"), 443),
	})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, err := ex.Output(ctx, cmd)
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	e.Store.SetProxyStatus(sv.ID, "running")
	return nil
}

// WriteInstanceRoute refreshes the dashboard route on the local proxy (if it runs).
func (e *Engine) WriteInstanceRoute(instanceDomain string, port int) error {
	p := filepath.Join(e.DataDir, "proxy", "dynamic", "gethost.yml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(docker.InstanceRoute(instanceDomain, port)), 0o644)
}

func (e *Engine) StopProxy(ctx context.Context, sv *store.Server) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	_, err = ex.Output(ctx, docker.StopProxy())
	e.Store.SetProxyStatus(sv.ID, "stopped")
	return err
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
	m.Disk, _ = ex.Output(ctx, "df -h "+q(ex.BaseDir())+" 2>/dev/null | tail -1 || df -h / | tail -1")
	m.Load, _ = ex.Output(ctx, "uptime")
	m.Memory, _ = ex.Output(ctx, "docker info --format '{{.NCPU}} CPUs, {{.MemTotal}} bytes RAM available to Docker'")
	if f := strings.Fields(m.Memory); len(f) > 4 {
		if b, err := strconv.ParseFloat(f[2], 64); err == nil {
			m.Memory = fmt.Sprintf("%s CPUs, %.1f GiB RAM available to Docker", f[0], b/(1<<30))
		}
	}
	return m, nil
}

// Cleanup prunes unused images, build cache and stopped helper containers.
func (e *Engine) Cleanup(ctx context.Context, sv *store.Server, w io.Writer) error {
	ex, err := e.ExecutorFor(sv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return ex.Run(ctx, "docker image prune -af --filter 'until=24h' && docker builder prune -af --filter 'until=24h' && rm -rf "+q(path.Join(ex.BaseDir(), "builds"))+"/*", w)
}

// ---------------- backups ----------------

func (e *Engine) Backup(ctx context.Context, r *store.Resource) (*store.Backup, error) {
	cfg, err := docker.ParseDB(r.Config)
	if err != nil {
		return nil, err
	}
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return nil, err
	}
	ext := ".sql.gz"
	switch cfg.Engine {
	case "mongodb":
		ext = ".archive.gz"
	case "redis", "valkey":
		ext = ".rdb.gz"
	}
	fname := time.Now().UTC().Format("20060102-150405") + ext
	b, err := e.Store.CreateBackup(r.ID, fname)
	if err != nil {
		return nil, err
	}
	dest := e.BackupPath(ex, r, fname)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	out, err := ex.Output(ctx, docker.BackupCommand(r.UUID, cfg, dest))
	if err != nil {
		e.Store.FinishBackup(b.ID, "failed", redactAll(out, cfg.Password, cfg.RootPassword), 0)
		ex.Run(context.Background(), "rm -f "+q(dest), nil)
		b.Status = "failed"
		return b, fmt.Errorf("backup failed: %s", redactAll(out, cfg.Password, cfg.RootPassword))
	}
	sizeStr, _ := ex.Output(ctx, "wc -c < "+q(dest))
	size, _ := strconv.ParseInt(strings.TrimSpace(sizeStr), 10, 64)
	e.Store.FinishBackup(b.ID, "success", "", size)
	b.Status, b.Size = "success", size
	e.pruneBackups(ex, r, cfg)
	return b, nil
}

func redactAll(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "********")
		}
	}
	return s
}

func (e *Engine) BackupPath(ex executor.Executor, r *store.Resource, fname string) string {
	return path.Join(ex.BaseDir(), "backups", r.UUID, path.Base(fname))
}

func (e *Engine) pruneBackups(ex executor.Executor, r *store.Resource, cfg *docker.DatabaseConfig) {
	keep := cfg.BackupRetention
	if keep <= 0 {
		keep = 7
	}
	list, err := e.Store.Backups(r.ID)
	if err != nil {
		return
	}
	n := 0
	for _, b := range list {
		if b.Status != "success" {
			continue
		}
		n++
		if n > keep {
			ex.Run(context.Background(), "rm -f "+q(e.BackupPath(ex, r, b.Filename)), nil)
			e.Store.DeleteBackup(b.ID)
		}
	}
}

func (e *Engine) Restore(ctx context.Context, r *store.Resource, b *store.Backup) (string, error) {
	cfg, err := docker.ParseDB(r.Config)
	if err != nil {
		return "", err
	}
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return "", err
	}
	cmd := docker.RestoreCommand(r.UUID, cfg, e.BackupPath(ex, r, b.Filename))
	if cmd == "" {
		return "", fmt.Errorf("in-place restore is not supported for %s; download the backup and restore manually", cfg.Engine)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	out, err := ex.Output(ctx, cmd)
	return redactAll(out, cfg.Password, cfg.RootPassword), err
}

func (e *Engine) StreamBackup(ctx context.Context, r *store.Resource, b *store.Backup, w io.Writer) error {
	ex, _, err := e.ExecutorForResource(r)
	if err != nil {
		return err
	}
	return ex.Run(ctx, "cat "+q(e.BackupPath(ex, r, b.Filename)), w)
}

func (e *Engine) DeleteBackupFile(ctx context.Context, r *store.Resource, b *store.Backup) {
	if ex, _, err := e.ExecutorForResource(r); err == nil {
		ex.Run(ctx, "rm -f "+q(e.BackupPath(ex, r, b.Filename)), nil)
	}
}

func atoiDefault(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return d
}
