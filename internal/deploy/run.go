package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

var q = executor.Quote

type run struct {
	e   *Engine
	ex  executor.Executor
	sv  *store.Server
	r   *store.Resource
	d   *store.Deployment
	log *logWriter
}

// sh runs a command, echoing it and streaming its output into the deployment log.
func (r *run) sh(ctx context.Context, c string) error {
	r.log.Cmd(c)
	return r.ex.Run(ctx, c, r.log)
}

// quiet runs a command without logging the command line (output still logged).
func (r *run) quiet(ctx context.Context, c string, out io.Writer) error {
	return r.ex.Run(ctx, c, out)
}

func (r *run) vars() (runtime, build map[string]string, err error) {
	list, err := r.e.Store.EnvVars(r.r.ID)
	if err != nil {
		return nil, nil, err
	}
	runtime, build = map[string]string{}, map[string]string{}
	for _, v := range list {
		runtime[v.Key] = v.Value
		if v.IsBuild {
			build[v.Key] = v.Value
		}
	}
	return
}

// ---------------- applications ----------------

func (r *run) application(ctx context.Context) error {
	cfg, err := docker.ParseApp(r.r.Config)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	runtimeEnv, buildEnv, err := r.vars()
	if err != nil {
		return err
	}
	if _, ok := runtimeEnv["PORT"]; !ok {
		runtimeEnv["PORT"] = strconv.Itoa(cfg.Port)
	}
	if err := r.quiet(ctx, docker.EnsureNetwork(), r.log); err != nil {
		return fmt.Errorf("docker network: %w (is Docker running?)", err)
	}

	base := r.ex.BaseDir()
	work := path.Join(base, "builds", r.d.UUID)
	defer r.ex.Run(context.Background(), "rm -rf "+q(work), nil)

	var image string
	switch {
	case r.d.RollbackOf != "":
		prev, err := r.e.Store.DeploymentByUUID(r.d.RollbackOf)
		if err != nil || prev.Image == "" {
			return fmt.Errorf("deployment %s has no image to roll back to", r.d.RollbackOf)
		}
		image = prev.Image
		r.e.Store.SetDeploymentCommit(r.d.ID, prev.CommitSHA, "rollback: "+prev.CommitMessage)
		r.log.Logf("Rolling back to image %s", image)
		if err := r.quiet(ctx, "docker image inspect "+q(image)+" >/dev/null 2>&1", nil); err != nil {
			if cfg.Source != "image" {
				return fmt.Errorf("image %s no longer exists on the server (only the last %d builds are kept)", image, cfg.KeepImages)
			}
			if err := r.sh(ctx, "docker pull "+q(image)); err != nil {
				return err
			}
		}
	case cfg.Source == "image":
		image = cfg.Image
		r.log.Logf("Pulling image %s", image)
		pull := "docker pull "
		if cfg.Platform != "" {
			pull += "--platform " + q(cfg.Platform) + " "
		}
		if err := r.sh(ctx, pull+q(image)); err != nil {
			if r.quiet(ctx, "docker image inspect "+q(image)+" >/dev/null 2>&1", nil) != nil {
				return err
			}
			r.log.Logf("Pull failed; using the copy of %s already on the server.", image)
		}
		if digest, err := r.ex.Output(ctx, "docker image inspect -f '{{index .RepoDigests 0}}' "+q(image)+" 2>/dev/null"); err == nil && digest != "" {
			r.e.Store.SetDeploymentCommit(r.d.ID, shortDigest(digest), image)
		}
	default:
		src := path.Join(work, "src")
		sha, err := r.clone(ctx, cfg, work, src)
		if err != nil {
			return err
		}
		ctxDir := path.Join(src, strings.Trim(cfg.BaseDir, "/"))
		pack := cfg.BuildPack
		if pack == "compose" {
			return r.composeProject(ctx, composeSpec{
				dir: ctxDir, composeFile: cfg.ComposePath, service: cfg.ComposeService,
				port: cfg.Port, domains: cfg.Domains, interp: runtimeEnv, runtimeEnv: runtimeEnv, build: true,
			})
		}
		if pack == "auto" {
			pack = r.detect(ctx, ctxDir, cfg)
			r.log.Logf("Detected build pack: %s", pack)
		}
		if pack == "static" && cfg.Port != 80 {
			r.log.Logf("Static sites are served by nginx on port 80 (configured port %d ignored).", cfg.Port)
			cfg.Port = 80
		}
		tag := sha
		if len(tag) > 12 {
			tag = tag[:12]
		}
		if tag == "" {
			tag = r.d.UUID
		}
		image = fmt.Sprintf("gh-%s:%s", r.r.UUID, tag)
		if err := r.build(ctx, pack, cfg, ctxDir, image, buildEnv); err != nil {
			return err
		}
	}
	r.e.Store.SetDeploymentImage(r.d.ID, image)
	if err := r.rollout(ctx, cfg, image, runtimeEnv); err != nil {
		return err
	}
	r.pruneImages(ctx, cfg, image)
	return nil
}

func shortDigest(d string) string {
	if i := strings.Index(d, "sha256:"); i >= 0 && len(d) >= i+7+12 {
		return d[i+7 : i+7+12]
	}
	return ""
}

func (r *run) clone(ctx context.Context, cfg *docker.AppConfig, work, src string) (string, error) {
	// only allow normal transports (blocks ext:: and friends)
	gitEnv := "GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=https:http:ssh:git:file "
	if cfg.GitKeyID != nil {
		k, err := r.e.Store.KeyByID(*cfg.GitKeyID)
		if err != nil {
			return "", fmt.Errorf("deploy key: %w", err)
		}
		keyPath := path.Join(work, ".deploy_key")
		if err := r.ex.WriteFile(ctx, keyPath, []byte(strings.TrimSpace(k.PrivateKey)+"\n"), 0o600); err != nil {
			return "", err
		}
		gitEnv += "GIT_SSH_COMMAND=" + q("ssh -i "+keyPath+" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null") + " "
	}
	r.log.Logf("Cloning %s (branch %s)", redactURL(cfg.GitURL), cfg.Branch)
	cmd := fmt.Sprintf("mkdir -p %s && %sgit clone --depth 1 --single-branch --branch %s -- %s %s",
		q(work), gitEnv, q(cfg.Branch), q(cfg.GitURL), q(src))
	if r.d.CommitSHA != "" {
		if !regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`).MatchString(r.d.CommitSHA) {
			return "", fmt.Errorf("invalid commit %q", r.d.CommitSHA)
		}
		cmd += fmt.Sprintf(" && cd %s && %sgit fetch --depth 1 origin %s && git checkout -q FETCH_HEAD", q(src), gitEnv, r.d.CommitSHA)
	}
	r.log.Cmd(strings.Replace(cmd, cfg.GitURL, redactURL(cfg.GitURL), 1))
	if err := r.quiet(ctx, cmd, r.log); err != nil {
		return "", fmt.Errorf("git clone failed: %w", err)
	}
	info, err := r.ex.Output(ctx, "cd "+q(src)+" && git log -1 --pretty=format:'%H%n%s'")
	if err != nil {
		return "", err
	}
	parts := strings.SplitN(info, "\n", 2)
	sha, msg := parts[0], ""
	if len(parts) > 1 {
		msg = parts[1]
	}
	r.e.Store.SetDeploymentCommit(r.d.ID, sha, msg)
	r.log.Logf("Commit %s: %s", sha, msg)
	return sha, nil
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.User("***")
	return u.String()
}

func (r *run) detect(ctx context.Context, dir string, cfg *docker.AppConfig) string {
	if r.quiet(ctx, "test -f "+q(path.Join(dir, cfg.DockerfilePath)), nil) == nil {
		return "dockerfile"
	}
	if r.quiet(ctx, "command -v nixpacks >/dev/null", nil) == nil {
		return "nixpacks"
	}
	if r.quiet(ctx, "test -f "+q(path.Join(dir, "package.json")), nil) == nil {
		return "node"
	}
	if r.quiet(ctx, "test -f "+q(path.Join(dir, "index.html")), nil) == nil {
		return "static"
	}
	return "unknown"
}

func (r *run) build(ctx context.Context, pack string, cfg *docker.AppConfig, dir, image string, buildEnv map[string]string) error {
	platform := ""
	if cfg.Platform != "" {
		platform = " --platform " + q(cfg.Platform)
	}
	buildArgs := ""
	for k, v := range buildEnv {
		buildArgs += " --build-arg " + q(k+"="+v)
	}
	labels := fmt.Sprintf(" --label %s --label %s", q(docker.LabelManaged+"=true"), q(docker.LabelResource+"="+r.r.UUID))
	r.log.Logf("Building image %s with %s", image, pack)
	switch pack {
	case "dockerfile":
		return r.sh(ctx, fmt.Sprintf("cd %s && docker build%s%s%s -t %s -f %s .", q(dir), platform, labels, buildArgs, q(image), q(cfg.DockerfilePath)))
	case "nixpacks":
		if r.quiet(ctx, "command -v nixpacks >/dev/null", nil) != nil {
			return fmt.Errorf("nixpacks is not installed on this server (macOS: brew install nixpacks; Linux: curl -sSL https://nixpacks.com/install.sh | bash) — or add a Dockerfile")
		}
		c := fmt.Sprintf("nixpacks build %s --name %s", q(dir), q(image))
		if cfg.Platform != "" {
			c += " --platform " + q(cfg.Platform)
		}
		if cfg.InstallCommand != "" {
			c += " --install-cmd " + q(cfg.InstallCommand)
		}
		if cfg.BuildCommand != "" {
			c += " --build-cmd " + q(cfg.BuildCommand)
		}
		if cfg.StartCommand != "" {
			c += " --start-cmd " + q(cfg.StartCommand)
		}
		for k, v := range buildEnv {
			c += " --env " + q(k+"="+v)
		}
		return r.sh(ctx, c)
	case "static", "node":
		df := generatedDockerfile(pack, cfg)
		dfPath := path.Join(dir, "Dockerfile.gethost")
		if err := r.ex.WriteFile(ctx, dfPath, []byte(df), 0o644); err != nil {
			return err
		}
		r.log.Logf("Generated Dockerfile:\n%s", df)
		return r.sh(ctx, fmt.Sprintf("cd %s && docker build%s%s%s -t %s -f Dockerfile.gethost .", q(dir), platform, labels, buildArgs, q(image)))
	}
	return fmt.Errorf("could not detect how to build this repository: add a Dockerfile, install nixpacks, or choose the static build pack")
}

// generatedDockerfile covers the common no-Dockerfile cases without extra tooling.
func generatedDockerfile(pack string, cfg *docker.AppConfig) string {
	install := cfg.InstallCommand
	if install == "" {
		install = "if [ -f pnpm-lock.yaml ]; then corepack enable && pnpm install --frozen-lockfile; elif [ -f yarn.lock ]; then corepack enable && yarn install --frozen-lockfile; elif [ -f package-lock.json ]; then npm ci; else npm install; fi"
	}
	if pack == "static" {
		if cfg.BuildCommand == "" {
			return "FROM nginx:alpine\nCOPY . /usr/share/nginx/html\nRUN rm -f /usr/share/nginx/html/Dockerfile.gethost\n"
		}
		return fmt.Sprintf(`FROM node:22-alpine AS build
WORKDIR /app
COPY . .
ARG NODE_ENV=production
RUN %s
RUN %s

FROM nginx:alpine
COPY --from=build /app/%s /usr/share/nginx/html
RUN printf 'server {\n listen 80;\n root /usr/share/nginx/html;\n location / { try_files $uri $uri/ /index.html; }\n}\n' > /etc/nginx/conf.d/default.conf
`, install, cfg.BuildCommand, strings.Trim(cfg.PublishDir, "/"))
	}
	start := cfg.StartCommand
	if start == "" {
		start = "npm start"
	}
	build := cfg.BuildCommand
	if build == "" {
		build = "npm run build --if-present"
	}
	return fmt.Sprintf(`FROM node:22-alpine
WORKDIR /app
COPY . .
RUN %s
RUN %s
ENV NODE_ENV=production
EXPOSE %d
CMD ["sh", "-c", %q]
`, install, build, cfg.Port, start)
}

// rollout starts the new container, waits for it to be healthy and only then removes the old one.
func (r *run) rollout(ctx context.Context, cfg *docker.AppConfig, image string, env map[string]string) error {
	name := docker.ContainerName(r.r.UUID)
	newName := name + "-" + r.d.UUID[:8]
	old, _ := r.ex.Output(ctx, fmt.Sprintf("docker ps -aq --filter label=%s=%s", docker.LabelResource, r.r.UUID))
	oldIDs := strings.Fields(old)

	if len(cfg.PortMappings) > 0 && len(oldIDs) > 0 {
		r.log.Logf("Host port mappings are set: stopping the previous container first (brief downtime).")
		r.quiet(ctx, "docker stop "+strings.Join(oldIDs, " ")+" >/dev/null", r.log)
	}

	envContent, multiline := docker.EnvFile(env)
	envPath := path.Join(r.ex.BaseDir(), "apps", r.r.UUID, r.d.UUID+".env")
	if err := r.ex.WriteFile(ctx, envPath, []byte(envContent), 0o600); err != nil {
		return err
	}
	defer r.ex.Run(context.Background(), "rm -f "+q(envPath), nil)

	labels := []string{docker.LabelManaged + "=true", docker.LabelResource + "=" + r.r.UUID, docker.LabelDeploy + "=" + r.d.UUID}
	labels = append(labels, docker.TraefikLabels(name, cfg.Domains, cfg.Port)...)
	vols := make([]string, 0, len(cfg.Volumes))
	for _, v := range cfg.Volumes {
		if !strings.HasPrefix(v, "/") && !strings.HasPrefix(v, ".") && !strings.HasPrefix(v, "~") {
			v = name + "-" + v // namespace named volumes per resource
		}
		vols = append(vols, v)
	}
	spec := docker.RunSpec{
		Name: newName, Alias: name, Image: image, EnvFile: envPath, Env: multiline,
		Labels: labels, Ports: cfg.PortMappings, Volumes: vols,
		Memory: cfg.MemoryLimit, CPUs: cfg.CPULimit, Platform: cfg.Platform,
	}
	r.log.Logf("Starting container %s", newName)
	r.quiet(ctx, "docker rm -f "+q(newName)+" >/dev/null 2>&1", nil)
	if err := r.sh(ctx, spec.Command()); err != nil {
		r.restartOld(oldIDs, cfg)
		return fmt.Errorf("docker run failed: %w", err)
	}
	if err := r.waitHealthy(ctx, newName, cfg); err != nil {
		r.log.Logf("New container is unhealthy — last log lines:")
		r.quiet(context.Background(), "docker logs --tail 40 "+q(newName)+" 2>&1", r.log)
		r.ex.Run(context.Background(), "docker rm -f "+q(newName), nil)
		r.restartOld(oldIDs, cfg)
		return err
	}
	var toRemove []string
	newID, _ := r.ex.Output(ctx, "docker inspect -f '{{.Id}}' "+q(newName))
	for _, id := range oldIDs {
		if !strings.HasPrefix(newID, id) {
			toRemove = append(toRemove, id)
		}
	}
	if len(toRemove) > 0 {
		if len(cfg.Domains) > 0 && sameRouting(ctx, r.ex, toRemove, labels) {
			sleep(ctx, 3*time.Second) // let the proxy register the new container first
		} else if len(cfg.Domains) > 0 {
			r.log.Logf("Routing changed: switching traffic to the new container immediately.")
		}
		r.log.Logf("Removing %d previous container(s)", len(toRemove))
		stop := "docker stop -t 15 "
		if !sameRouting(ctx, r.ex, toRemove, labels) {
			stop = "docker stop -t 2 "
		}
		r.quiet(ctx, stop+strings.Join(toRemove, " ")+" >/dev/null; docker rm -f "+strings.Join(toRemove, " ")+" >/dev/null", r.log)
	}
	for _, d := range cfg.Domains {
		r.log.Logf("Live at %s", d)
	}
	return nil
}

// sameRouting reports whether the old containers carry exactly the same Traefik labels as the new one.
// Differing definitions under the same router names conflict in Traefik, so the overlap must be short.
func sameRouting(ctx context.Context, ex executor.Executor, ids []string, labels []string) bool {
	want := map[string]string{}
	for _, l := range labels {
		if k, v, ok := strings.Cut(l, "="); ok && strings.HasPrefix(k, "traefik.") {
			want[k] = v
		}
	}
	for _, id := range ids {
		out, err := ex.Output(ctx, "docker inspect -f '{{json .Config.Labels}}' "+q(id))
		if err != nil {
			return false
		}
		var got map[string]string
		if json.Unmarshal([]byte(out), &got) != nil {
			return false
		}
		n := 0
		for k, v := range got {
			if strings.HasPrefix(k, "traefik.") {
				if want[k] != v {
					return false
				}
				n++
			}
		}
		if n != len(want) {
			return false
		}
	}
	return true
}

func (r *run) restartOld(ids []string, cfg *docker.AppConfig) {
	if len(ids) > 0 && len(cfg.PortMappings) > 0 {
		r.log.Logf("Restarting the previous container.")
		r.ex.Run(context.Background(), "docker start "+strings.Join(ids, " "), r.log)
	}
}

func (r *run) waitHealthy(ctx context.Context, container string, cfg *docker.AppConfig) error {
	r.log.Logf("Waiting for the container to become healthy…")
	stable := 0
	for i := 0; i < 30; i++ {
		out, err := r.ex.Output(ctx, "docker inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "+q(container))
		if err != nil {
			return err
		}
		f := strings.Fields(out)
		if len(f) == 2 {
			switch {
			case f[0] == "exited" || f[0] == "dead":
				return fmt.Errorf("container exited during startup")
			case f[1] == "unhealthy":
				return fmt.Errorf("container reported unhealthy")
			case f[0] == "running" && (f[1] == "healthy" || f[1] == "none"):
				stable++
			default:
				stable = 0
			}
		}
		if stable >= 3 {
			break
		}
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
	if stable < 3 {
		return fmt.Errorf("container did not become ready in time")
	}
	if cfg.HealthPath == "" {
		return nil
	}
	hp := "/" + strings.TrimLeft(cfg.HealthPath, "/")
	probe := fmt.Sprintf("docker run --rm --network %s busybox:1.36 wget -q -O /dev/null -T 3 %s",
		docker.Network, q(fmt.Sprintf("http://%s:%d%s", container, cfg.Port, hp)))
	r.log.Logf("Health check: GET %s on port %d", hp, cfg.Port)
	for i := 0; i < 20; i++ {
		if r.quiet(ctx, probe, nil) == nil {
			r.log.Logf("Health check passed.")
			return nil
		}
		if err := sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
	return fmt.Errorf("health check %s failed", hp)
}

func (r *run) pruneImages(ctx context.Context, cfg *docker.AppConfig, current string) {
	if cfg.Source == "image" {
		return
	}
	out, err := r.ex.Output(ctx, "docker images --format '{{.Repository}}:{{.Tag}}' "+q("gh-"+r.r.UUID))
	if err != nil {
		return
	}
	kept := 0
	for _, img := range strings.Fields(out) {
		if img == current {
			kept++
			continue
		}
		if kept < cfg.KeepImages {
			kept++
			continue
		}
		r.ex.Run(ctx, "docker rmi "+q(img)+" >/dev/null 2>&1", nil)
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ---------------- compose projects (services & compose apps) ----------------

type composeSpec struct {
	dir         string
	composeFile string
	service     string
	port        int
	domains     []string
	interp      map[string]string // .env for ${VAR} interpolation
	runtimeEnv  map[string]string // injected into the main service via env_file (compose apps only)
	build       bool
}

func (r *run) composeProject(ctx context.Context, c composeSpec) error {
	if r.quiet(ctx, "docker compose version >/dev/null 2>&1", nil) != nil {
		return fmt.Errorf("docker compose plugin is not available on this server")
	}
	project := docker.ContainerName(r.r.UUID)
	interp := map[string]string{}
	for k, v := range c.interp {
		interp[k] = v
	}
	if len(c.domains) > 0 {
		interp["GH_URL"] = strings.TrimRight(c.domains[0], "/")
		if u, err := url.Parse(c.domains[0]); err == nil {
			interp["GH_HOST"] = u.Hostname()
		}
	} else {
		interp["GH_URL"] = "http://localhost"
		interp["GH_HOST"] = "localhost"
	}
	if err := r.ex.WriteFile(ctx, path.Join(c.dir, ".gethost.env"), []byte(docker.ComposeEnvFile(interp)), 0o600); err != nil {
		return err
	}
	override := docker.ComposeOverride(c.service, docker.TraefikLabels(project, c.domains, c.port), r.r.UUID)
	if c.runtimeEnv != nil && c.service != "" {
		content, _ := docker.EnvFile(c.runtimeEnv)
		if err := r.ex.WriteFile(ctx, path.Join(c.dir, ".gethost.runtime.env"), []byte(content), 0o600); err != nil {
			return err
		}
		override = strings.Replace(override, "    labels:\n", "    env_file:\n      - .gethost.runtime.env\n    labels:\n", 1)
	}
	if err := r.ex.WriteFile(ctx, path.Join(c.dir, "docker-compose.gethost.yml"), []byte(override), 0o644); err != nil {
		return err
	}
	if err := r.quiet(ctx, docker.EnsureNetwork(), r.log); err != nil {
		return err
	}
	build := ""
	if c.build {
		build = " --build"
	}
	cmd := fmt.Sprintf("cd %s && docker compose -p %s --env-file .gethost.env -f %s -f docker-compose.gethost.yml up -d --remove-orphans%s",
		q(c.dir), project, q(c.composeFile), build)
	if err := r.sh(ctx, cmd); err != nil {
		return err
	}
	r.log.Logf("Waiting for services to settle…")
	sleep(ctx, 5*time.Second)
	r.sh(ctx, fmt.Sprintf("docker compose -p %s ps --format 'table {{.Service}}\t{{.State}}\t{{.Status}}'", project))
	for _, d := range c.domains {
		r.log.Logf("Live at %s", d)
	}
	return nil
}

func (r *run) service(ctx context.Context) error {
	cfg, err := docker.ParseService(r.r.Config)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	vars, _, err := r.vars()
	if err != nil {
		return err
	}
	dir := path.Join(r.ex.BaseDir(), "services", r.r.UUID)
	if err := r.ex.WriteFile(ctx, path.Join(dir, "docker-compose.yml"), []byte(cfg.Compose), 0o644); err != nil {
		return err
	}
	port := cfg.Port
	if port == 0 {
		port = 80
	}
	return r.composeProject(ctx, composeSpec{
		dir: dir, composeFile: "docker-compose.yml", service: cfg.MainService,
		port: port, domains: cfg.Domains, interp: vars,
	})
}

// ---------------- databases ----------------

func (r *run) database(ctx context.Context) error {
	cfg, err := docker.ParseDB(r.r.Config)
	if err != nil {
		return err
	}
	r.log.Redact(cfg.Password)
	r.log.Redact(cfg.RootPassword)
	cmd, err := docker.DatabaseRun(r.r.UUID, cfg)
	if err != nil {
		return err
	}
	r.log.Logf("Starting %s container", cfg.Engine)
	if err := r.sh(ctx, cmd); err != nil {
		return err
	}
	name := docker.ContainerName(r.r.UUID)
	for i := 0; i < 15; i++ {
		st, _ := r.ex.Output(ctx, "docker inspect -f '{{.State.Status}}' "+name)
		if st == "running" && i >= 2 {
			r.log.Logf("Database container is running.")
			return nil
		}
		if st == "exited" {
			r.quiet(ctx, "docker logs --tail 30 "+name+" 2>&1", r.log)
			return fmt.Errorf("database container exited")
		}
		sleep(ctx, 2*time.Second)
	}
	return fmt.Errorf("database did not start in time")
}

// PublicHost picks the hostname shown in public connection strings.
func PublicHost(sv *store.Server) string {
	if sv.IsLocal && (sv.Host == "" || sv.Host == "localhost") {
		return "localhost"
	}
	if ip := net.ParseIP(sv.Host); ip != nil {
		return ip.String()
	}
	return sv.Host
}
