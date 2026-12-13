package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/executor"
	"github.com/getgroupmy/get.host/internal/store"
)

var q = executor.Quote

// run is one deployment in progress.
type run struct {
	e    *Engine
	ex   executor.Executor
	sv   *store.Server
	r    *store.Resource
	d    *store.Deployment
	log  *logWriter
	base string // the server's GET.host directory
	work string // scratch directory of this deployment, removed when it ends
}

// areaDir returns <base>/<area>/<name> and refuses anything that could point elsewhere: these
// directories are created and deleted by GET.host.
func areaDir(base, area, name string) (string, error) {
	if !path.IsAbs(base) || path.Clean(base) == "/" || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\ \t\r\n") {
		return "", fmt.Errorf("refusing to work in %q/%s/%q", base, area, name)
	}
	if err := docker.UsableDir(path.Join(base, name)); err != nil {
		return "", err
	}
	return path.Join(path.Clean(base), area, name), nil
}

// cleanup returns a context for tidying up after the deployment's own context may have ended.
func cleanup() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

func (r *run) removeWork() {
	ctx, cancel := cleanup()
	defer cancel()
	r.ex.Run(ctx, "rm -rf "+q(r.work), nil)
}

// sh runs a command, echoing it and streaming its output into the deployment log.
func (r *run) sh(ctx context.Context, c string) error {
	r.log.Cmd(c)
	return r.ex.Run(ctx, c, r.log)
}

// quiet runs a command without logging the command line.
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

func (r *run) ensureNetwork(ctx context.Context) error {
	if out, err := r.ex.Output(ctx, docker.EnsureNetworks()); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not prepare the Docker networks on this server (is Docker running?): %s", firstLine(out, err))
	}
	return nil
}

func firstLine(out string, err error) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return err.Error()
	}
	if i := strings.IndexByte(out, '\n'); i >= 0 {
		out = out[:i]
	}
	return out
}

// logRotation reports whether containers can be started with a log size cap.
func (r *run) logRotation(ctx context.Context) bool {
	driver, err := r.ex.Output(ctx, "docker info --format '{{.LoggingDriver}}'")
	return err == nil && docker.SupportsLogRotation(driver)
}

// warnIfNoProxy tells the user why a domain will not answer.
func (r *run) warnIfNoProxy(ctx context.Context, domains []string) {
	if len(domains) == 0 {
		return
	}
	if state, _ := r.ex.Output(ctx, docker.ProxyState()); state != "running" {
		r.log.Logf("WARNING: the proxy is not running on this server, so the domains will not answer. Start it on the server page.")
	}
	// Nothing can be given the host name of the dashboard; a domain from before that rule may still
	// be here, and the proxy sends everything under that name to the dashboard (docker.InstanceRoute).
	if host := docker.DomainHost(r.e.Store.Setting("instance_domain", "")); host != "" {
		for _, d := range domains {
			if docker.DomainHost(d) == host {
				r.log.Logf("WARNING: %s is under the host name of the GET.host dashboard (%s). The proxy sends everything under that name "+
					"to the dashboard, so this address will not answer: give the resource another one.", d, host)
			}
		}
	}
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
	if err := r.ensureNetwork(ctx); err != nil {
		return err
	}
	if cfg.BuildPack == "compose" {
		return r.composeApp(ctx, cfg, runtimeEnv)
	}
	if _, ok := runtimeEnv["PORT"]; !ok {
		runtimeEnv["PORT"] = strconv.Itoa(cfg.Port)
	}

	// image is what the container runs; pinned, if set, names exactly this version of it (a digest),
	// which is what a later rollback needs: a tag like nginx:alpine moves on with every pull.
	var image, pinned string
	switch {
	case r.d.RollbackOf != "":
		prev, err := r.e.Store.DeploymentByUUID(r.d.RollbackOf)
		if err != nil || prev.ResourceID != r.r.ID || prev.Image == "" {
			return fmt.Errorf("deployment %s has no image to roll back to", r.d.RollbackOf)
		}
		image = prev.Image
		r.e.Store.SetDeploymentCommit(r.d.ID, prev.CommitSHA, "rollback: "+strings.TrimPrefix(prev.CommitMessage, "rollback: "))
		r.log.Logf("Rolling back to image %s", image)
		if r.quiet(ctx, "docker image inspect "+q(image)+" >/dev/null 2>&1", nil) != nil {
			// What the deployment ran decides, not where the application comes from today: that may
			// have changed since. A build of this server is in no registry.
			if docker.BuiltHere(r.r.UUID, image) {
				return fmt.Errorf("image %s no longer exists on the server (only the last %d builds are kept)", image, cfg.KeepImages)
			}
			pull := "docker pull "
			if cfg.Platform != "" {
				pull += "--platform " + q(cfg.Platform) + " "
			}
			if err := r.sh(ctx, pull+q(image)); err != nil {
				return err
			}
		}
		// A static site is served by nginx on port 80 whatever port is configured, and the
		// configuration is all a rollback has: the build says so itself (docker.LabelPort).
		port := 0
		if cfg.BuildPack == "static" {
			port = 80
		} else if labels, err := r.imageLabels(ctx, image); err == nil {
			if p, err := strconv.Atoi(labels[docker.LabelPort]); err == nil && p > 0 && p < 65536 {
				port = p
			}
		}
		if port != 0 && port != cfg.Port {
			r.log.Logf("This build serves on port %d (configured port %d ignored).", port, cfg.Port)
			cfg.Port = port
			runtimeEnv["PORT"] = strconv.Itoa(port)
		}
	case cfg.Source == "image":
		image = cfg.Image
		r.log.Logf("Pulling image %s", image)
		pull := "docker pull "
		if cfg.Platform != "" {
			pull += "--platform " + q(cfg.Platform) + " "
		}
		if err := r.sh(ctx, pull+q(image)); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.quiet(ctx, "docker image inspect "+q(image)+" >/dev/null 2>&1", nil) != nil {
				return fmt.Errorf("could not pull %s: %w", image, err)
			}
			r.log.Logf("Pull failed; using the copy of %s that is already on the server.", image)
		}
		if digests, err := r.ex.Output(ctx, "docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "+q(image)+" 2>/dev/null"); err == nil {
			if pinned = docker.PinnedImage(image, strings.Fields(digests)); pinned != "" {
				r.e.Store.SetDeploymentCommit(r.d.ID, shortDigest(pinned), image)
			}
		}
	default:
		src := path.Join(r.work, "src")
		sha, err := r.checkout(ctx, cfg, src, r.d.CommitSHA)
		if err != nil {
			return err
		}
		ctxDir := path.Join(src, strings.Trim(cfg.BaseDir, "/"))
		switch where, err := r.whereIs(ctx, src, ctxDir); {
		case err != nil:
			return err
		case where == pathOutside:
			return fmt.Errorf("base directory %s is a symbolic link that leads out of the repository", cfg.BaseDir)
		case where == pathMissing || r.quiet(ctx, "test -d "+q(ctxDir), nil) != nil:
			return fmt.Errorf("base directory %s does not exist in the repository", cfg.BaseDir)
		}
		pack := cfg.BuildPack
		if pack == "auto" {
			pack = r.detect(ctx, ctxDir, cfg)
			r.log.Logf("Detected build pack: %s", pack)
		}
		if pack == "static" && cfg.Port != 80 {
			r.log.Logf("Static sites are served by nginx on port 80 (configured port %d ignored).", cfg.Port)
			cfg.Port = 80
			runtimeEnv["PORT"] = "80"
		}
		// One tag per build, not per commit: the same commit built again with other settings (or
		// other base images) is another image, and a rollback has to find the one it means.
		tag := r.d.UUID[:8]
		if len(sha) >= 12 {
			tag = sha[:12] + "-" + tag
		}
		image = fmt.Sprintf("%s:%s", docker.ContainerName(r.r.UUID), tag)
		if err := r.build(ctx, pack, cfg, src, ctxDir, image, buildEnv); err != nil {
			return err
		}
	}
	if pinned == "" {
		pinned = image
	}
	r.e.Store.SetDeploymentImage(r.d.ID, pinned)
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

var reCommit = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// gitAccess prepares everything git needs to reach the repository without a prompt and without
// credentials on a command line: an SSH wrapper (deploy key, pinned host keys) and, for tokens
// embedded in an https URL, a private config file that adds them back to requests for that host.
type gitAccess struct {
	env   string // environment assignments placed before git
	opts  string // options placed right after "git"
	clean string // repository URL without credentials: safe to log and to store
}

func (r *run) gitAccess(ctx context.Context, cfg *docker.AppConfig) (*gitAccess, error) {
	// Never wait for a password prompt, in the terminal or in a window (an empty GIT_ASKPASS also
	// keeps git from the programs that core.askPass and SSH_ASKPASS name). Only ordinary transports
	// (no ext:: and friends) — and a path on the server itself only for the repository that was
	// configured, never for a submodule: its address comes from the repository, which could name any
	// other repository on this machine.
	a := &gitAccess{env: "GIT_TERMINAL_PROMPT=0 GIT_ASKPASS= ", opts: gitTransports, clean: cfg.GitURL}
	known, err := areaDir(r.base, "ssh", "known_hosts")
	if err != nil {
		return nil, err
	}
	// The first connection to a git host stores its key; a different key later is refused.
	// ssh takes the value of an option apart once more, at spaces: the file name stands in double
	// quotes of its own, or a data directory with a space in its name would be read as two files —
	// neither of which could be written, so no key would ever be stored. (areaDir has refused the
	// characters that would need more than quotes.)
	ssh := "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o " + q(`UserKnownHostsFile="`+known+`"`) +
		" -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=4"
	if cfg.GitKeyID != nil {
		k, err := r.e.Store.KeyByID(*cfg.GitKeyID)
		if err != nil {
			return nil, fmt.Errorf("deploy key: %w", err)
		}
		keyPath := path.Join(r.work, "deploy_key")
		if err := r.ex.WriteFile(ctx, keyPath, []byte(strings.TrimSpace(k.PrivateKey)+"\n"), 0o600); err != nil {
			return nil, err
		}
		ssh += " -i " + q(keyPath) + " -o IdentitiesOnly=yes"
	}
	a.env += "GIT_SSH_COMMAND=" + q(ssh) + " "
	if err := r.quiet(ctx, "mkdir -p "+q(path.Dir(known)), nil); err != nil {
		return nil, err
	}

	if u, err := url.Parse(cfg.GitURL); err == nil && u.User != nil && (u.Scheme == "https" || u.Scheme == "http") {
		if pw, ok := u.User.Password(); ok {
			r.log.Redact(pw)
		} else {
			r.log.Redact(u.User.Username()) // https://<token>@host/…
		}
		host := u.Scheme + "://" + u.Host + "/"
		withCreds := u.Scheme + "://" + u.User.String() + "@" + u.Host + "/"
		u.User = nil
		a.clean = u.String()
		cfgPath := path.Join(r.work, "git.config")
		content := fmt.Sprintf("[url %s]\n\tinsteadOf = %s\n", gitConfigQuote(withCreds), host)
		if err := r.ex.WriteFile(ctx, cfgPath, []byte(content), 0o600); err != nil {
			return nil, err
		}
		a.opts += " -c include.path=" + q(cfgPath)
	}
	return a, nil
}

// gitTransports are the options, placed right after "git", that say what a repository may be fetched
// over. They reach the commands git starts for submodules too. (GIT_ALLOW_PROTOCOL would be shorter,
// but it allows every listed transport to submodules as well.)
//
// credential.helper= empties the list of credential helpers that the machine's own git configuration
// may name (on a Mac, Apple's and Homebrew's git name the keychain): a repository is fetched with
// the token or key it was given in GET.host and nothing else, no token ends up in the keychain of
// whoever runs GET.host, and no window asks for the keychain's password on a Mac nobody sits at.
const gitTransports = " -c protocol.allow=never -c protocol.https.allow=always -c protocol.http.allow=always" +
	" -c protocol.ssh.allow=always -c protocol.git.allow=always -c protocol.file.allow=user -c credential.helper="

// lfsPointersLeft prints "pointers" in a checkout that holds a Git LFS pointer where the content of
// a file should be: a tracked file that starts like a pointer and that the repository's attributes
// hand to the lfs filter. It goes by the files, not by the configuration of git: a machine can have
// git-lfs and be told to skip downloads.
const lfsPointersLeft = `git grep -z -l -I -e '^version https://git-lfs.github.com/spec/v1$' 2>/dev/null | ` +
	`git check-attr -z --stdin filter 2>/dev/null | tr '\0' '\n' | grep -qx lfs && echo pointers`

func gitConfigQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// checkout brings dir to the configured branch — or to one commit — and returns that commit.
// dir may already hold an earlier checkout (compose apps keep theirs): tracked files are replaced,
// untracked ones (data written next to the code) are left alone.
func (r *run) checkout(ctx context.Context, cfg *docker.AppConfig, dir, commit string) (string, error) {
	if commit != "" && !reCommit.MatchString(commit) {
		return "", fmt.Errorf("invalid commit %q", commit)
	}
	if r.quiet(ctx, docker.HasGit, nil) != nil {
		return "", fmt.Errorf("git is not installed on this server (macOS: xcode-select --install; Debian/Ubuntu: apt-get install git)")
	}
	a, err := r.gitAccess(ctx, cfg)
	if err != nil {
		return "", err
	}
	// The checkout runs with the same environment and options as the fetch: where git-lfs is set up,
	// it is the checkout that downloads the files kept in Git LFS, with the same token.
	git := a.env + "git" + a.opts
	// A branch is asked for by its full name: given the bare name, git looks for a tag of that name
	// first. What is no branch (a tag, for one) is found by the bare name after that, and the
	// message of that second attempt is the one worth reading.
	fetchBranch := func(depth int) string {
		fetch := fmt.Sprintf("%s fetch --no-tags --force --depth %d -- %s ", git, depth, q(a.clean))
		if strings.HasPrefix(cfg.Branch, "refs/") {
			return fetch + q(cfg.Branch)
		}
		return "{ " + fetch + q("refs/heads/"+cfg.Branch) + " 2>/dev/null || " + fetch + q(cfg.Branch) + "; }"
	}
	steps := []string{
		"mkdir -p " + q(dir),
		"cd " + q(dir),
		"git -c init.defaultBranch=main init -q .",
		// no credentials here: the stored URL only serves relative submodule paths
		"git config remote.origin.url " + q(a.clean),
	}
	if commit == "" {
		r.log.Logf("Fetching %s (branch %s)", a.clean, cfg.Branch)
		steps = append(steps, fetchBranch(1), git+" checkout -q -f --detach FETCH_HEAD")
	} else {
		r.log.Logf("Fetching %s (commit %s)", a.clean, commit)
		// Not every server hands out a single commit by id: fall back to recent history of the branch.
		steps = append(steps, fmt.Sprintf("{ %s fetch --no-tags --force --depth 1 -- %s %s 2>/dev/null || %s; }",
			git, q(a.clean), commit, fetchBranch(200)),
			git+" checkout -q -f --detach "+commit)
	}
	steps = append(steps,
		// submodules, if the repository has any
		fmt.Sprintf("{ [ ! -f .gitmodules ] || %s submodule update --init --recursive --force --depth 1; }", git))
	cmd := strings.Join(steps, " && ")
	r.log.Cmd(cmd)
	if err := r.quiet(ctx, cmd, r.log); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if commit != "" {
			return "", fmt.Errorf("git could not check out commit %s: is it on branch %s? (%w)", commit, cfg.Branch, err)
		}
		return "", fmt.Errorf("git could not fetch the repository or one of its submodules — check the URL, the branch name and the credentials or deploy key (%w)", err)
	}
	// Files kept in Git LFS arrive with their content only where git-lfs is set up to download them;
	// everywhere else git checks out the small pointer files in their place without a word.
	if out, _ := r.ex.Output(ctx, "cd "+q(dir)+" && "+lfsPointersLeft); out == "pointers" {
		r.log.Logf("WARNING: this repository keeps files in Git LFS, and they were checked out as small pointer files, without their content: " +
			"git-lfs is missing on this server, or set up to skip downloads. " +
			"Install it and run “git lfs install” once (macOS: brew install git-lfs), then deploy again.")
	}
	info, err := r.ex.Output(ctx, "cd "+q(dir)+" && git log -1 --pretty=format:'%H%n%s'")
	if err != nil {
		return "", err
	}
	sha, msg, _ := strings.Cut(info, "\n")
	r.e.Store.SetDeploymentCommit(r.d.ID, sha, msg)
	r.log.Logf("Commit %s: %s", sha, msg)
	return sha, nil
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

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// build makes the image from the checkout at src; dir is the base directory inside it.
func (r *run) build(ctx context.Context, pack string, cfg *docker.AppConfig, src, dir, image string, buildEnv map[string]string) error {
	platform := ""
	if cfg.Platform != "" {
		platform = " --platform " + q(cfg.Platform)
	}
	buildArgs := ""
	for _, k := range sortedKeys(buildEnv) { // sorted: the same input gives the same command and cache key
		buildArgs += " --build-arg " + q(k+"="+buildEnv[k])
	}
	labels := fmt.Sprintf(" --label %s --label %s", q(docker.LabelManaged+"=true"), q(docker.LabelResource+"="+r.r.UUID))
	if pack == "static" {
		labels += " --label " + q(docker.LabelPort+"=80") // see the rollback in application
	}
	r.log.Logf("Building image %s with %s", image, pack)
	switch pack {
	case "dockerfile":
		dockerfile := path.Join(dir, cfg.DockerfilePath)
		switch where, err := r.whereIs(ctx, src, dockerfile); {
		case err != nil:
			return err
		case where == pathOutside:
			return fmt.Errorf("%s is a symbolic link that leads out of the repository", cfg.DockerfilePath)
		case where == pathMissing || r.quiet(ctx, "test -f "+q(dockerfile), nil) != nil:
			return fmt.Errorf("%s not found in the repository (base directory %s)", cfg.DockerfilePath, cfg.BaseDir)
		}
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
		for _, k := range sortedKeys(buildEnv) {
			c += " --env " + q(k+"="+buildEnv[k])
		}
		return r.sh(ctx, c)
	case "static", "node":
		df, ignore := generatedDockerfile(pack, cfg, sortedKeys(buildEnv))
		// The Dockerfile and its ignore file are kept next to the checkout, never in it: the
		// repository could hold a symbolic link under either name, and writing "into the checkout"
		// would then write wherever that link points.
		dockerfile := path.Join(r.work, "build", "Dockerfile")
		if err := r.ex.WriteFile(ctx, dockerfile, []byte(df), 0o644); err != nil {
			return err
		}
		// BuildKit reads <Dockerfile>.dockerignore instead of the repository's .dockerignore: keep the
		// repository's own rules, and keep git's metadata out of the image.
		rules := "printf '%s\\n' " + strings.Join(quoteAll(ignore), " ")
		own := path.Join(dir, ".dockerignore")
		switch where, err := r.whereIs(ctx, src, own); {
		case err != nil:
			return err
		case where == pathOutside:
			r.log.Logf("WARNING: .dockerignore is a symbolic link that leads out of the repository: it is not read.")
		case where == pathInside:
			rules += "; [ ! -f " + q(own) + " ] || cat " + q(own)
		}
		if err := r.quiet(ctx, "{ "+rules+"; } > "+q(dockerfile+".dockerignore"), r.log); err != nil {
			return err
		}
		r.log.Logf("Generated Dockerfile:\n%s", df)
		return r.sh(ctx, fmt.Sprintf("cd %s && docker build%s%s%s -t %s -f %s .", q(dir), platform, labels, buildArgs, q(image), q(dockerfile)))
	}
	return fmt.Errorf("could not detect how to build this repository: add a Dockerfile, install nixpacks, or choose the static build pack")
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = q(s)
	}
	return out
}

var reSimpleCommand = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+, -]+$`)

// generatedDockerfile covers the common no-Dockerfile cases without extra tooling. It also returns
// the patterns to keep out of the build context.
// buildVars are the names of the build-time variables: a Dockerfile only sees a --build-arg that it declares.
func generatedDockerfile(pack string, cfg *docker.AppConfig, buildVars []string) (dockerfile string, ignore []string) {
	ignore = []string{".git"}
	args, hasNodeEnv := "", false
	for _, k := range buildVars {
		if docker.ValidEnvKey(k) {
			args += "ARG " + k + "\n"
			hasNodeEnv = hasNodeEnv || k == "NODE_ENV"
		}
	}
	install := cfg.InstallCommand
	if install == "" {
		install = "if [ -f pnpm-lock.yaml ]; then corepack enable && pnpm install --frozen-lockfile; elif [ -f yarn.lock ]; then corepack enable && yarn install --frozen-lockfile; elif [ -f package-lock.json ]; then npm ci; else npm install; fi"
	}
	if pack == "static" {
		if cfg.BuildCommand == "" {
			// the repository itself is the site: do not publish what was never meant to be served
			ignore = append(ignore, ".gitignore", ".gitmodules", ".github", ".dockerignore", ".env", ".env.*", "node_modules")
			// (the rm is for builders that know no ignore file next to a Dockerfile: Docker's old
			// builder, which is what builds where the buildx plugin is missing)
			return "FROM nginx:alpine\nCOPY . /usr/share/nginx/html\nRUN cd /usr/share/nginx/html && rm -rf " + strings.Join(ignore, " ") + "\n", ignore
		}
		ignore = append(ignore, "node_modules")
		// development dependencies (the bundler) are needed for the build, so NODE_ENV=production
		// is set only after the install step
		nodeEnv := "ARG NODE_ENV=production\n"
		if hasNodeEnv {
			nodeEnv = ""
		}
		return fmt.Sprintf(`FROM node:22-alpine AS build
WORKDIR /app
%sCOPY . .
RUN %s
%sRUN %s

FROM nginx:alpine
COPY --from=build [%s, "/usr/share/nginx/html"]
RUN printf 'server {\n listen 80;\n root /usr/share/nginx/html;\n location / { try_files $uri $uri/ /index.html; }\n}\n' > /etc/nginx/conf.d/default.conf
`, args, install, nodeEnv, cfg.BuildCommand, jsonString("/app/"+strings.Trim(cfg.PublishDir, "/"))), ignore // the JSON form: the name may hold spaces
	}
	ignore = append(ignore, "node_modules")
	start := strings.TrimSpace(cfg.StartCommand)
	if start == "" {
		start = "npm start"
	}
	if reSimpleCommand.MatchString(start) {
		start = "exec " + start // no shell left between the init process and the app
	}
	build := cfg.BuildCommand
	if build == "" {
		build = "npm run build --if-present"
	}
	return fmt.Sprintf(`FROM node:22-alpine
WORKDIR /app
%sCOPY . .
RUN %s
RUN %s
ENV NODE_ENV=production
EXPOSE %d
LABEL %s="1"
CMD ["sh", "-c", %s]
`, args, install, build, cfg.Port, docker.LabelInit, jsonString(start)), ignore
}

// jsonString quotes s for the JSON form of a Dockerfile instruction (without turning & < > into escapes).
func jsonString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// rollout replaces the running container with one from the given image.
//
// The proxy sends requests to the application's live name. By default the new container starts next
// to the one that answers to that name, and joins it only once it is healthy; then the old one is
// stopped. A version that never becomes healthy is removed without having seen a request. With host
// ports, volumes, a changed port or on request the old container is stopped first and started again
// if the new one fails.
func (r *run) rollout(ctx context.Context, cfg *docker.AppConfig, image string, env map[string]string) error {
	name := docker.ContainerName(r.r.UUID)
	newName := name + "-" + r.d.UUID[:8]
	labels := []string{docker.LabelManaged + "=true", docker.LabelResource + "=" + r.r.UUID, docker.LabelDeploy + "=" + r.d.UUID}
	imageLabels, err := r.imageLabels(ctx, image)
	if len(cfg.Domains) > 0 {
		// before anything is touched: the proxy would read what the image says, too
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not read the labels of image %s: %w", image, err)
		}
		if err := refuseProxyLabels(image, imageLabels); err != nil {
			return err
		}
		routes, err := r.routeLabels(cfg.Domains, cfg.Port)
		if err != nil {
			return err
		}
		labels = append(labels, routes...)
	}
	old, err := r.ex.Output(ctx, fmt.Sprintf("docker ps -aq --filter label=%s=%s", docker.LabelResource, r.r.UUID))
	if err != nil {
		return err
	}
	oldIDs := strings.Fields(old)
	running, err := r.ex.Output(ctx, fmt.Sprintf("docker ps -q --filter label=%s=%s", docker.LabelResource, r.r.UUID))
	if err != nil {
		return err
	}
	// containers the user stopped hold no port and write to no volume: only running ones matter,
	// and only those are started again if the new container fails
	runningIDs := strings.Fields(running)
	stopFirst := cfg.StopFirst() && len(runningIDs) > 0
	// The containers that answer to the live name now. Others may be running too — left behind by a
	// deployment that was cut off before its container had proven itself, or started before the live
	// name existed: those never get the name, and are removed with the rest at the end.
	var live []string
	for _, id := range runningIDs {
		if out, err := r.ex.Output(ctx, docker.OnNetwork(docker.IngressNetwork, q(id))); err == nil && out == "yes" {
			live = append(live, id)
		}
	}
	portChanged := false
	if !stopFirst && len(live) > 0 && len(cfg.Domains) > 0 {
		// Both containers answer to the live name while they run side by side, and each brings routes
		// for its own port: requests would be sent to a port the other one does not listen on.
		if old := routedPort(ctx, r.ex, live); old != 0 && old != cfg.Port {
			stopFirst, portChanged = true, true
		}
	}
	// Side by side: the new container stays off the live name until it has proven itself. When
	// nothing answers to the name, there is nobody to protect and it takes the name as it starts.
	sideBySide := len(live) > 0 && !stopFirst

	appDir, err := areaDir(r.base, "apps", r.r.UUID)
	if err != nil {
		return err
	}
	envContent, multiline := docker.EnvFile(env)
	envPath := path.Join(appDir, r.d.UUID+".env")
	secretFiles := []string{envPath}
	defer func() { // the container has its environment by then; do not leave copies on disk
		c, cancel := cleanup()
		defer cancel()
		r.ex.Run(c, "rm -f "+strings.Join(quoteAll(secretFiles), " "), nil)
	}()
	if err := r.ex.WriteFile(ctx, envPath, []byte(envContent), 0o600); err != nil {
		return err
	}
	valueFiles := map[string]string{}
	for i, k := range sortedKeys(multiline) {
		p := path.Join(appDir, fmt.Sprintf("%s.value%d", r.d.UUID, i))
		secretFiles = append(secretFiles, p)
		if err := r.ex.WriteFile(ctx, p, []byte(multiline[k]), 0o600); err != nil {
			return err
		}
		valueFiles[k] = p
	}

	vols := make([]string, 0, len(cfg.Volumes))
	for _, v := range cfg.Volumes {
		if !strings.HasPrefix(v, "/") {
			v = name + "-" + v // named volumes are private to the resource
		}
		vols = append(vols, v)
	}
	spec := docker.RunSpec{
		Name: newName, Alias: name, Image: image, EnvFile: envPath, EnvFiles: valueFiles,
		Labels: labels, Ports: cfg.PortMappings, Volumes: vols,
		Memory: cfg.MemoryLimit, CPUs: cfg.CPULimit, Platform: cfg.Platform,
		Init: imageLabels[docker.LabelInit] == "1", HostGateway: true, LogRotation: r.logRotation(ctx),
	}
	if !sideBySide {
		spec.Live = docker.LiveAlias(r.r.UUID)
	}
	r.warnIfNoProxy(ctx, cfg.Domains)

	// From here on containers change. Should GET.host die in the middle, its next start reads from
	// this how to put things right (see Engine.settleInterrupted).
	if err := r.e.Store.SetDeploymentPhase(r.d.ID, store.PhaseRollout); err != nil {
		return fmt.Errorf("could not record the progress of the deployment: %w", err)
	}
	if stopFirst {
		if portChanged {
			r.log.Logf("The port changed: stopping the previous container first (expect a short interruption).")
		} else {
			r.log.Logf("Stopping the previous container first (host ports or volumes cannot be shared; expect a short interruption).")
		}
		if err := r.quiet(ctx, "docker stop -t 30 "+strings.Join(runningIDs, " ")+" >/dev/null", r.log); err != nil {
			// The stop goes on in Docker although its command was cut off here (a cancelled
			// deployment, a lost connection), and a start that arrives while the container is
			// still on its way down does nothing: it would stay down. Let the stop finish first.
			bringBack, cancel := cleanup()
			ids := strings.Join(runningIDs, " ")
			r.ex.Run(bringBack, fmt.Sprintf("docker stop -t 30 %s >/dev/null 2>&1; docker start %s >/dev/null", ids, ids), r.log)
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not stop the previous container: %w", err)
		}
	}
	bringBackOld := func() {
		if stopFirst {
			r.log.Logf("Starting the previous container again.")
			c, cancel := cleanup()
			defer cancel()
			r.ex.Run(c, "docker start "+strings.Join(runningIDs, " ")+" >/dev/null", r.log)
		}
	}
	removeNew := func() {
		c, cancel := cleanup()
		defer cancel()
		r.ex.Run(c, "docker rm -f -v "+q(newName)+" >/dev/null 2>&1", nil)
	}

	r.log.Logf("Starting container %s", newName)
	r.quiet(ctx, "docker rm -f -v "+q(newName)+" >/dev/null 2>&1", nil) // left over from an interrupted attempt
	if err := r.sh(ctx, spec.Command()); err != nil {
		removeNew()
		bringBackOld()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the container could not be started: %w", err)
	}
	if err := r.waitHealthy(ctx, newName, cfg); err != nil {
		if ctx.Err() == nil {
			r.log.Logf("The new container did not become healthy — its last log lines:")
			c, cancel := cleanup()
			r.ex.Run(c, "docker logs --tail 40 "+q(newName)+" 2>&1", r.log)
			cancel()
		}
		removeNew()
		bringBackOld()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	if sideBySide {
		if err := r.quiet(ctx, docker.GoLive(r.r.UUID, newName), r.log); err != nil {
			removeNew()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not connect the new container to the proxy's network: %w", err)
		}
	}
	// The new container answers for the application: the deployment has succeeded, and what follows
	// is tidying up. A start after a crash finishes that instead of undoing the deployment.
	if err := r.e.Store.SetDeploymentPhase(r.d.ID, store.PhaseSwitched); err != nil {
		log.Printf("deployment %s: could not record that the new container took over: %v", r.d.UUID, err)
	}
	if sideBySide {
		r.log.Logf("The new container takes requests now.")
	}

	newID, _ := r.ex.Output(ctx, "docker inspect -f '{{.Id}}' "+q(newName))
	var toRemove []string
	for _, id := range oldIDs {
		if newID == "" || !strings.HasPrefix(newID, id) {
			toRemove = append(toRemove, id)
		}
	}
	if len(toRemove) > 0 {
		r.log.Logf("Removing %d previous container(s)", len(toRemove))
		ids := strings.Join(toRemove, " ")
		// The switch has happened: it is finished even if the deployment is cancelled at this point,
		// or two versions would keep answering. docker stop lets the old container finish what it is
		// working on; -v removes its anonymous volumes, which nothing can reach any more.
		c, cancel := cleanup()
		r.ex.Run(c, fmt.Sprintf("docker stop -t 15 %s >/dev/null 2>&1; docker rm -f -v %s >/dev/null", ids, ids), r.log)
		cancel()
	}
	for _, d := range cfg.Domains {
		r.log.Logf("Live at %s", d)
	}
	return nil
}

// imageLabels returns the labels of an image on the server.
func (r *run) imageLabels(ctx context.Context, image string) (map[string]string, error) {
	out, err := r.ex.Output(ctx, "docker image inspect -f '{{json .Config.Labels}}' "+q(image))
	if err != nil {
		return nil, err
	}
	var labels map[string]string
	if err := json.Unmarshal([]byte(out), &labels); err != nil {
		return nil, fmt.Errorf("unexpected answer %q", out)
	}
	return labels, nil
}

// refuseProxyLabels returns an error if an image that is about to get a domain brings labels for the
// proxy: as part of a routed container they would be obeyed like the ones GET.host writes — for any
// address, on any application of this server (see docker.RouteLabels).
func refuseProxyLabels(image string, labels map[string]string) error {
	found := docker.ProxyLabels(labels)
	if len(found) == 0 {
		return nil
	}
	if len(found) > 4 {
		found = append(found[:4], fmt.Sprintf("and %d more", len(found)-4))
	}
	return fmt.Errorf("image %s brings its own rules for the proxy (labels %s). GET.host does not give a domain to such an image: "+
		"its rules could answer for other addresses on this server. Remove the labels from the image (LABEL lines in its Dockerfile), or remove the domains of this resource",
		image, strings.Join(found, ", "))
}

// routeLabels returns the labels that make the proxy route the given domains to this resource.
func (r *run) routeLabels(domains []string, port int) ([]string, error) {
	key, err := r.e.routeKey()
	if err != nil {
		return nil, err
	}
	r.log.Redact(key) // commands are logged with their labels
	return docker.RouteLabels(key, r.r.UUID, domains, port), nil
}

// routedPort returns the container port the proxy sends requests to for the given containers (0 if
// they carry no routes).
func routedPort(ctx context.Context, ex executor.Executor, ids []string) int {
	for _, id := range ids {
		out, err := ex.Output(ctx, "docker inspect -f '{{json .Config.Labels}}' "+q(id))
		if err != nil {
			continue
		}
		var labels map[string]string
		if json.Unmarshal([]byte(out), &labels) != nil {
			continue
		}
		if p := docker.RoutedPort(labels); p != 0 {
			return p
		}
	}
	return 0
}

const (
	maxStartup    = time.Hour // however much time a health check allows itself
	stablePolls   = 5         // consecutive good polls before a container without health check counts as up
	maxRestarts   = 3
	probeAttempts = 30
)

// pollEvery is how often a starting container is looked at, startupWait how long one may take whose
// own health check does not say (variables for the tests).
var (
	pollEvery   = 2 * time.Second
	startupWait = 5 * time.Minute
)

// containerState is what docker inspect says about a starting container.
type containerState struct {
	Status   string
	Health   string // none | starting | healthy | unhealthy
	Restarts int
	ExitCode int
}

// "docker inspect -f" runs a format against Docker's own type first, and only when that fails
// against the plain JSON — where a container without a health check has no "Health" entry at all,
// and reading it is an error. A format that reads .State.Health must therefore work with the type:
// it cannot name ".Id", for one (the type calls it ID, the JSON Id).
const stateFormat = `{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}|{{.RestartCount}}|{{.State.ExitCode}}`

// inspectState is what parseState reads, as a word for the shell.
const inspectState = `'` + stateFormat + `'`

// composeContainer tells one container of a compose project from the one that had its name before:
// compose gives a container it creates again the same name.
const composeContainer = `{{.Created}}{{.Name}}`

// composeRestartCounts and composeStates are what composeRestarts and waitCompose read.
const (
	composeRestartCounts = `'` + composeContainer + `|{{.RestartCount}}'`
	composeStates        = `'` + composeContainer + `|{{index .Config.Labels "` + docker.ComposeServiceLabel + `"}}|{{.Name}}|` + stateFormat + `'`
)

func parseState(s string) (containerState, bool) {
	p := strings.Split(strings.TrimSpace(s), "|")
	if len(p) != 4 {
		return containerState{}, false
	}
	restarts, _ := strconv.Atoi(p[2])
	code, _ := strconv.Atoi(p[3])
	return containerState{Status: p[0], Health: p[1], Restarts: restarts, ExitCode: code}, true
}

// verdict judges a starting container: done (it is up), failed (with a reason) or still undecided.
func (s containerState) verdict() (up bool, failure string) {
	switch {
	case s.Status == "exited" || s.Status == "dead":
		return false, fmt.Sprintf("the container exited during startup (exit code %d)", s.ExitCode)
	case s.Restarts >= maxRestarts:
		return false, fmt.Sprintf("the container keeps crashing (restarted %d times)", s.Restarts)
	case s.Health == "unhealthy":
		return false, "the container's health check reports unhealthy"
	}
	return s.Status == "running" && (s.Health == "none" || s.Health == "healthy"), ""
}

// waitRunning waits until a container is up: healthy by its own health check, or running without
// restarts for a while when it has none.
func (r *run) waitRunning(ctx context.Context, container string) error {
	budget := r.startupBudget(ctx, q(container))
	deadline := time.Now().Add(budget)
	stable, lastRestarts := 0, 0
	for {
		out, err := r.ex.Output(ctx, "docker inspect -f "+inspectState+" "+q(container))
		if err != nil {
			return err
		}
		st, ok := parseState(out)
		if !ok {
			return fmt.Errorf("unexpected docker inspect output %q", out)
		}
		up, failure := st.verdict()
		if failure != "" {
			return fmt.Errorf("%s", failure)
		}
		if st.Restarts != lastRestarts {
			stable, lastRestarts = 0, st.Restarts
		}
		if up {
			stable++
			if st.Health == "healthy" || stable >= stablePolls {
				return nil
			}
		} else {
			stable = 0
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the container did not become ready within %v", budget)
		}
		if err := sleep(ctx, pollEvery); err != nil {
			return err
		}
	}
}

// startupBudget returns how long the given containers (quoted names or ids) may take to come up:
// startupWait, or longer when one of them has a health check that allows itself more — a start
// period of ten minutes, say. Docker decides about such a container itself, healthy or unhealthy,
// within the time its check describes, so waiting that long does not hang.
func (r *run) startupBudget(ctx context.Context, containers string) time.Duration {
	budget := startupWait
	out, err := r.ex.Output(ctx, "docker inspect -f '{{json .Config.Healthcheck}}' "+containers)
	if err != nil {
		return budget
	}
	for _, line := range strings.Split(out, "\n") {
		if d := healthBudget(line); d > budget {
			budget = d
		}
	}
	return min(budget, maxStartup)
}

// healthBudget returns the time after which Docker has decided about a container with the given
// health check (the JSON of its configuration); 0 without one.
func healthBudget(raw string) time.Duration {
	var hc struct {
		Test                           []string
		Interval, Timeout, StartPeriod time.Duration
		Retries                        int
	}
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &hc) != nil || len(hc.Test) == 0 || hc.Test[0] == "NONE" {
		return 0
	}
	if hc.Interval <= 0 { // what is not set has Docker's defaults
		hc.Interval = 30 * time.Second
	}
	if hc.Timeout <= 0 {
		hc.Timeout = 30 * time.Second
	}
	if hc.Retries <= 0 {
		hc.Retries = 3
	}
	if hc.StartPeriod < 0 {
		hc.StartPeriod = 0
	}
	return hc.StartPeriod + time.Duration(hc.Retries+1)*(hc.Interval+hc.Timeout) + time.Minute
}

func (r *run) waitHealthy(ctx context.Context, container string, cfg *docker.AppConfig) error {
	r.log.Logf("Waiting for the container to become healthy…")
	if err := r.waitRunning(ctx, container); err != nil {
		return err
	}
	if cfg.HealthPath == "" {
		return nil
	}
	target := fmt.Sprintf("http://%s:%d%s", container, cfg.Port, cfg.HealthPath)
	wget := "wget -q -O /dev/null -T 3 " + q(target)
	var probe string
	switch {
	case r.quiet(ctx, "docker exec "+docker.ProxyContainer+" true", nil) == nil:
		probe = "docker exec " + docker.ProxyContainer + " " + wget // the proxy is on the same network
	case r.quiet(ctx, fmt.Sprintf("docker image inspect %[1]s >/dev/null 2>&1 || docker pull -q %[1]s >/dev/null 2>&1", docker.HelperImage), nil) == nil:
		probe = fmt.Sprintf("docker run --rm --network %s %s %s %s", docker.Network, docker.LocalNames, docker.HelperImage, wget)
	default:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.log.Logf("WARNING: skipping the HTTP health check: it needs the proxy to run, or the %s image.", docker.HelperImage)
		return nil
	}
	r.log.Logf("Health check: GET %s on port %d", cfg.HealthPath, cfg.Port)
	for i := 0; i < probeAttempts; i++ {
		if r.quiet(ctx, probe, nil) == nil {
			r.log.Logf("Health check passed.")
			return nil
		}
		if out, err := r.ex.Output(ctx, "docker inspect -f "+inspectState+" "+q(container)); err == nil {
			if st, ok := parseState(out); ok {
				if _, failure := st.verdict(); failure != "" {
					return fmt.Errorf("%s", failure)
				}
			}
		}
		if err := sleep(ctx, 3*time.Second); err != nil {
			return err
		}
	}
	return fmt.Errorf("health check failed: %s did not answer with a success status on port %d", cfg.HealthPath, cfg.Port)
}

// keptHistory is how far back the deployments are read to find the builds to keep.
const keptHistory = 200

// KeptImages names the builds of an application that are kept for rollbacks: those of its newest
// successful deployments, up to keep different ones. deps are its deployments, newest first;
// current is the build of a deployment that is succeeding right now ("" if none).
func KeptImages(deps []store.Deployment, keep int, current string) map[string]bool {
	kept := map[string]bool{}
	if current != "" {
		kept[current] = true
	}
	for _, d := range deps {
		if len(kept) >= keep {
			break
		}
		if d.Status == "success" && d.Image != "" {
			kept[d.Image] = true
		}
	}
	return kept
}

// pruneImages keeps the builds of the newest successful deployments for rollbacks and removes the
// others. It goes by the deployments, not by the age of the images: a build that came out of the
// cache is as old as the first build of that commit, and may still be the newest deployment.
func (r *run) pruneImages(ctx context.Context, cfg *docker.AppConfig, current string) {
	if cfg.Source == "image" {
		return
	}
	deps, err := r.e.Store.Deployments(r.r.ID, keptHistory) // newest first
	if err != nil {
		return // without them nothing is known about what a rollback may need
	}
	keep := KeptImages(deps, cfg.KeepImages, current)
	out, err := r.ex.Output(ctx, "docker images --format '{{.Repository}}:{{.Tag}}' --filter reference="+q(docker.ContainerName(r.r.UUID)))
	if err != nil {
		return
	}
	for _, img := range strings.Fields(out) {
		if strings.HasSuffix(img, ":<none>") || keep[img] {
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
	genDir  string            // where GET.host keeps the files it generates for this project
	dir     string            // project directory (holds the compose file)
	file    string            // compose file name inside dir
	service string            // main service: receives domains and, with inject, the variables
	port    int               // container port of the main service
	domains []string          //
	vars    map[string]string // available as ${VAR} in the compose file
	inject  bool              // also set vars as environment of the main service
	build   bool              // build images of services that have a build section
}

// composeApp deploys an application whose repository brings its own compose file. The checkout is
// kept between deployments, so paths relative to the compose file (./data:/var/lib/app) keep pointing
// at the same directory.
func (r *run) composeApp(ctx context.Context, cfg *docker.AppConfig, vars map[string]string) error {
	commit := r.d.CommitSHA
	if r.d.RollbackOf != "" {
		prev, err := r.e.Store.DeploymentByUUID(r.d.RollbackOf)
		if err != nil || prev.ResourceID != r.r.ID || prev.CommitSHA == "" {
			return fmt.Errorf("deployment %s has no commit to roll back to", r.d.RollbackOf)
		}
		commit = prev.CommitSHA
		r.log.Logf("Rolling back to commit %s", commit)
	}
	appDir, err := areaDir(r.base, "apps", r.r.UUID)
	if err != nil {
		return err
	}
	repo := path.Join(appDir, "repo")
	if _, err := r.checkout(ctx, cfg, repo, commit); err != nil {
		return err
	}
	composeFile := path.Join(repo, strings.Trim(cfg.BaseDir, "/"), cfg.ComposePath)
	if r.quiet(ctx, "test -f "+q(composeFile), nil) != nil {
		return fmt.Errorf("%s not found in the repository (base directory %s)", cfg.ComposePath, cfg.BaseDir)
	}
	return r.composeProject(ctx, composeSpec{
		genDir: appDir, dir: path.Dir(composeFile), file: path.Base(composeFile),
		service: cfg.ComposeService, port: cfg.Port, domains: cfg.Domains, vars: vars, inject: true, build: true,
	})
}

func (r *run) composeProject(ctx context.Context, c composeSpec) error {
	if r.quiet(ctx, "docker compose version >/dev/null 2>&1", nil) != nil {
		return fmt.Errorf("the docker compose plugin is not available on this server")
	}
	project := docker.ContainerName(r.r.UUID)
	interp := map[string]string{}
	for k, v := range c.vars {
		interp[k] = v
	}
	interp["GH_URL"], interp["GH_HOST"] = "http://localhost", "localhost"
	if len(c.domains) > 0 {
		interp["GH_URL"] = strings.TrimRight(c.domains[0], "/")
		if u, err := url.Parse(c.domains[0]); err == nil {
			interp["GH_HOST"] = u.Hostname()
		}
	}
	envPath := path.Join(c.genDir, "compose.env")
	overridePath := path.Join(c.genDir, "compose.override.yml")
	resolved := path.Join(c.genDir, "compose.resolved.json")
	defer func() { // all three hold the variables; the containers have them now
		c, cancel := cleanup()
		defer cancel()
		r.ex.Run(c, "rm -f "+q(envPath)+" "+q(overridePath)+" "+q(resolved), nil)
	}()
	if err := r.ex.WriteFile(ctx, envPath, []byte(docker.ComposeEnvFile(interp)), 0o600); err != nil {
		return err
	}
	files := docker.ComposeFiles{Project: project, Dir: c.dir, File: c.file, EnvFiles: []string{envPath}}
	// compose stops reading the project's own .env once --env-file is given: pass it explicitly, first
	if own := path.Join(c.dir, ".env"); r.quiet(ctx, "test -f "+q(own), nil) == nil {
		files.EnvFiles = []string{own, envPath}
	}

	// Let compose resolve the file: this validates it and tells us which services exist.
	resolve := "(umask 077 && " + files.Command("config --format json") + " > " + q(resolved) + ")"
	if err := r.quiet(ctx, resolve, r.log); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the compose file is not valid (see the message above): %w", err)
	}
	raw, err := r.ex.Output(ctx, "cat "+q(resolved)+"; rm -f "+q(resolved))
	if err != nil {
		return err
	}
	model, err := docker.ParseComposeModel(raw)
	if err != nil {
		return err
	}
	main := c.service
	if main == "" && len(model.Services) == 1 {
		main = model.ServiceNames()[0]
	}
	if main == "" && len(c.domains) > 0 {
		return fmt.Errorf("choose the compose service that should receive the domain (services: %s)", strings.Join(model.ServiceNames(), ", "))
	}
	spec := docker.OverrideSpec{UUID: r.r.UUID, Main: main, LogRotation: r.logRotation(ctx)}
	routed := main != "" && len(c.domains) > 0 && model.RoutableMain(main)
	if main != "" {
		if routed {
			if spec.Labels, err = r.routeLabels(c.domains, c.port); err != nil {
				return err
			}
		}
		if c.inject {
			spec.Env = c.vars
		}
		if len(c.domains) > 0 && !model.RoutableMain(main) {
			r.log.Logf("WARNING: service %s uses network_mode, so it cannot join the networks of GET.host: its domains will not answer.", main)
		}
	}
	override, err := docker.ComposeOverride(model, spec)
	if err != nil {
		return err
	}
	files.Override = overridePath
	if err := r.ex.WriteFile(ctx, files.Override, []byte(override), 0o600); err != nil {
		return err
	}
	if err := r.ensureNetwork(ctx); err != nil {
		return err
	}
	r.warnIfNoProxy(ctx, c.domains)

	r.log.Logf("Pulling images")
	if err := r.sh(ctx, files.Command("pull --ignore-buildable")); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.log.Logf("Could not pull newer images; continuing with what is on the server.")
	}
	if c.build && model.Builds() {
		// Before any container is created: the image of the main service can then be looked at while
		// the containers of the last deployment still run.
		r.log.Logf("Building images")
		if err := r.sh(ctx, files.Command("build")); err != nil {
			return err
		}
	}
	// The service with the domains is the one container of the project whose labels the proxy reads,
	// and with them those of its image (see docker.RouteLabels). Labels for the proxy may come from
	// the compose file and from GET.host; a label that the image sets as well has their value.
	given := map[string]bool{}
	for name := range model.Services[main].Labels {
		given[name] = true
	}
	for _, label := range spec.Labels {
		name, _, _ := strings.Cut(label, "=")
		given[name] = true
	}
	if c.build && !model.Services[main].PullsOverBuild() {
		// The image was built just now from the build section of the compose file: the labels named
		// there are the compose file's as well. (An image that was merely found under the name is not
		// known to have been built that way, and neither is one that compose pulls over the build.)
		for name := range model.Services[main].BuildLabels() {
			given[name] = true
		}
	}
	// An image that is already here is looked at before anything is replaced …
	if routed {
		for _, image := range model.ImageNames(main, project) {
			labels, err := r.imageLabels(ctx, image)
			if err != nil {
				continue // not on the server under this name
			}
			if err := refuseProxyLabels(image, broughtAlong(labels, given)); err != nil {
				return err
			}
			break
		}
	}
	// Containers are created first and started second: in between, the main service joins the
	// networks of GET.host (see docker.AttachMain), so it starts with all its networks in place.
	const create = "create --remove-orphans"
	attach := func() error {
		if main == "" || !model.RoutableMain(main) {
			return nil
		}
		if err := r.quiet(ctx, docker.AttachMain(r.r.UUID, main), r.log); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not connect service %s to the networks of GET.host: %w", main, err)
		}
		return nil
	}
	// An application that ran as a single container until now (its build pack was changed to
	// compose) still has that container, and it still answers for the domains. It is removed once
	// the services are up; if they do not come up, they are stopped and it keeps answering.
	ofApp := fmt.Sprintf("--filter label=%s=%s --filter label=%s", docker.LabelResource, r.r.UUID, docker.LabelDeploy)
	plain, _ := r.ex.Output(ctx, "docker ps -aq "+ofApp)
	previous := strings.Join(strings.Fields(plain), " ")
	var previousRunning []string
	if previous != "" {
		out, _ := r.ex.Output(ctx, "docker ps -q "+ofApp)
		previousRunning = strings.Fields(out)
		r.log.Logf("This application ran as a single container until now: that container is removed once the services are up.")
	}
	// As in rollout: two versions that answer to the live name on different ports cannot run side by side.
	stopFirst := false
	if routed && len(previousRunning) > 0 {
		if old := routedPort(ctx, r.ex, previousRunning); old != 0 && old != c.port {
			stopFirst = true
		}
	}
	fresh := false // the project had no containers before this deployment
	keepPrevious := func() {
		if len(previousRunning) == 0 {
			return // nothing answered before: the project stays as it is, as after any failed start
		}
		cl, cancel := cleanup()
		defer cancel()
		if fresh {
			// Nothing of the project existed before this deployment: what it started goes again, like a
			// single container that failed. Left behind, the services would count as a part of the
			// application that is down — and the next "Start" or "Restart" would start them next to
			// the previous container.
			r.log.Logf("Removing the services again: the application's previous container keeps answering.")
			r.ex.Run(cl, fmt.Sprintf(`ids=$(docker ps -aq --filter label=%s=%s); [ -z "$ids" ] || { docker stop -t 15 $ids >/dev/null 2>&1; docker rm -f -v $ids >/dev/null; }`,
				docker.ComposeProjectLabel, project), r.log)
		} else {
			r.log.Logf("Stopping the services again: the application's previous container keeps answering.")
			r.ex.Run(cl, fmt.Sprintf(`ids=$(docker ps -q --filter label=%s=%s); [ -z "$ids" ] || docker stop -t 15 $ids >/dev/null`,
				docker.ComposeProjectLabel, project), r.log)
		}
		if stopFirst {
			ids := strings.Join(previousRunning, " ")
			r.ex.Run(cl, fmt.Sprintf("docker stop -t 30 %s >/dev/null 2>&1; docker start %s >/dev/null", ids, ids), r.log)
		}
		if ctx.Err() == nil {
			r.log.Logf("If the services need a host port or a volume that container holds, stop the application and deploy again.")
		}
	}
	// Docker counts the restarts of a container for as long as nobody starts it by hand: a service
	// that crashed a few times last month and has run since must not be taken for one that crashes now.
	restartsBefore, listed := r.composeRestarts(ctx, project)
	fresh = listed && len(restartsBefore) == 0
	r.log.Logf("Creating containers")
	err = r.sh(ctx, files.Command(create))
	if err == nil && routed {
		// … and what the containers were really created from (the image may have been built or pulled
		// just now) before they start: the proxy does not look at containers that are not running.
		err = r.mainLabelsAllowed(ctx, main, given)
	}
	if err != nil {
		if routed {
			// Containers of the main service that nobody has looked at, or that were refused, do not
			// stay: the next "Start" would start them, and so would Docker itself when it starts, for
			// a service with a restart policy.
			r.log.Logf("Removing the containers that were created for this deployment: they are not started.")
			cl, cancel := cleanup()
			r.ex.Run(cl, fmt.Sprintf(`ids=$(docker ps -aq --filter label=%s=%s --filter status=created); [ -z "$ids" ] || docker rm -f $ids >/dev/null`,
				docker.ComposeProjectLabel, project), r.log)
			cancel()
		}
		return err
	}
	if err := attach(); err != nil {
		return err
	}
	if stopFirst {
		r.log.Logf("The port changed: stopping the application's previous container first (expect a short interruption).")
		ids := strings.Join(previousRunning, " ")
		if err := r.quiet(ctx, "docker stop -t 30 "+ids+" >/dev/null", r.log); err != nil {
			cl, cancel := cleanup() // see rollout: the stop is allowed to finish before the start
			r.ex.Run(cl, fmt.Sprintf("docker stop -t 30 %s >/dev/null 2>&1; docker start %s >/dev/null", ids, ids), r.log)
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("could not stop the application's previous container: %w", err)
		}
	}
	r.log.Logf("Starting services")
	// --pull never: the images are the ones that were just looked at
	if err := r.sh(ctx, files.Command("up -d --remove-orphans --pull never")); err != nil {
		keepPrevious()
		return err
	}
	if err := attach(); err != nil { // a container that compose replaced while starting the project
		keepPrevious()
		return err
	}
	err = r.waitCompose(ctx, project, restartsBefore)
	r.quiet(ctx, fmt.Sprintf(`docker ps -a --filter label=%s=%s --format 'table {{.Label "%s"}}\t{{.State}}\t{{.Status}}'`,
		docker.ComposeProjectLabel, project, docker.ComposeServiceLabel), r.log)
	if err != nil {
		keepPrevious()
		return err
	}
	r.startWithDocker(ctx, model)
	if previous != "" {
		// The services are up and answer for the domains: the single container has been replaced.
		// As in rollout, this is finished even if the deployment is cancelled right now.
		r.log.Logf("Removing the application's previous container")
		c, cancel := cleanup()
		r.ex.Run(c, fmt.Sprintf("docker stop -t 15 %s >/dev/null 2>&1; docker rm -f -v %s >/dev/null", previous, previous), r.log)
		cancel()
	}
	for _, d := range c.domains {
		r.log.Logf("Live at %s", d)
	}
	return nil
}

// startWithDocker sees to it that the services of a compose project come back when Docker does, as
// after a restart of the machine. Every other container GET.host starts has a restart policy for
// that; compose leaves a service down for which its file names none. The policy goes to what still
// runs now that the project is up: a container that has ended by now is a job, and so is a service
// that another one waits for to complete. Where the compose file says anything about restarts,
// "no" included, it is left at that.
func (r *run) startWithDocker(ctx context.Context, model *docker.ComposeModel) {
	names := model.WithoutRestartPolicy()
	if len(names) == 0 {
		return
	}
	out, err := r.ex.Output(ctx, docker.StartWithDocker(r.r.UUID, names))
	if err != nil {
		if ctx.Err() == nil {
			r.log.Logf("WARNING: could not set a restart policy for %s (%v): what the compose file gives none stays down after a restart of Docker or of the machine.",
				strings.Join(names, ", "), err)
		}
		return
	}
	if set := strings.Fields(out); len(set) > 0 {
		r.log.Logf(`The compose file names no restart policy for %s: set to "unless-stopped", as for every application, so that Docker starts it again after a restart of the machine. Write restart: "no" for a service that is meant to end.`,
			strings.Join(set, ", "))
	}
}

// broughtAlong returns the labels for the proxy that are not among the given ones.
func broughtAlong(labels map[string]string, given map[string]bool) map[string]string {
	found := map[string]string{}
	for _, name := range docker.ProxyLabels(labels) {
		if !given[name] {
			found[name] = labels[name]
		}
	}
	return found
}

// mainLabelsAllowed looks at the containers of a compose project's main service, started or not.
// A container carries the labels of its image and the ones it was created with, and the proxy reads
// them all. Those addressed to the proxy have to be among the given ones — the compose file's own
// and GET.host's. Any other was brought along by the image, which is refused as in refuseProxyLabels.
func (r *run) mainLabelsAllowed(ctx context.Context, main string, given map[string]bool) error {
	out, err := r.ex.Output(ctx, docker.MainContainerLabels(r.r.UUID, main))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not read the labels of the containers of service %s: %w", main, err)
	}
	for _, line := range strings.Split(out, "\n") {
		var labels map[string]string
		if strings.TrimSpace(line) == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &labels); err != nil {
			return fmt.Errorf("could not read the labels of the containers of service %s: unexpected answer %q", main, line)
		}
		if err := refuseProxyLabels("of service "+main, broughtAlong(labels, given)); err != nil {
			return err
		}
	}
	return nil
}

// composeRestarts returns how often Docker has restarted each container of a compose project so far
// (see composeContainer for what they are told apart by), and whether it could ask at all.
func (r *run) composeRestarts(ctx context.Context, project string) (counts map[string]int, listed bool) {
	counts = map[string]int{}
	out, err := r.ex.Output(ctx, fmt.Sprintf(`ids=$(docker ps -aq --filter label=%s=%s); [ -z "$ids" ] || docker inspect -f %s $ids`,
		docker.ComposeProjectLabel, project, composeRestartCounts))
	if err != nil {
		return counts, false
	}
	for _, line := range strings.Split(out, "\n") {
		if id, n, ok := strings.Cut(strings.TrimSpace(line), "|"); ok {
			counts[id], _ = strconv.Atoi(n)
		}
	}
	return counts, true
}

// waitCompose waits until every container of a compose project is up. Containers that finished
// with exit code 0 (migrations, one-off setup jobs) count as done. restartsBefore holds the restart
// counts from before the deployment (see composeRestarts): only restarts since then are crashes now.
func (r *run) waitCompose(ctx context.Context, project string, restartsBefore map[string]int) error {
	r.log.Logf("Waiting for the services to come up…")
	ids := fmt.Sprintf(`ids=$(docker ps -aq --filter label=%s=%s); [ -z "$ids" ] || `, docker.ComposeProjectLabel, project)
	list := ids + "docker inspect -f " + composeStates + " $ids"
	budget := startupWait
	if out, err := r.ex.Output(ctx, ids+`docker inspect -f '{{json .Config.Healthcheck}}' $ids`); err == nil {
		for _, line := range strings.Split(out, "\n") {
			budget = max(budget, healthBudget(line))
		}
		budget = min(budget, maxStartup)
	}
	deadline := time.Now().Add(budget)
	stable := 0
	lastRestarts := -1
	for {
		out, err := r.ex.Output(ctx, list)
		if err != nil {
			return err
		}
		allUp, restarts, lines := true, 0, 0
		var waiting [][2]string // service and container of what is not up yet
		for _, line := range strings.Split(out, "\n") {
			p := strings.SplitN(strings.TrimSpace(line), "|", 4)
			if len(p) != 4 {
				continue
			}
			lines++
			st, ok := parseState(p[3])
			if !ok {
				continue
			}
			// a count below the earlier one was reset: the container was started anew
			if before, known := restartsBefore[p[0]]; known && st.Restarts >= before {
				st.Restarts -= before
			}
			restarts += st.Restarts
			if st.Status == "exited" && st.ExitCode == 0 {
				continue // a job that completed
			}
			up, failure := st.verdict()
			if failure != "" {
				name := strings.TrimPrefix(p[2], "/")
				r.log.Logf("Service %s failed — its last log lines:", p[1])
				c, cancel := cleanup()
				r.ex.Run(c, "docker logs --tail 40 "+q(name)+" 2>&1", r.log)
				cancel()
				return fmt.Errorf("service %s: %s", p[1], failure)
			}
			if !up || st.Health == "starting" {
				allUp = false
				waiting = append(waiting, [2]string{p[1], strings.TrimPrefix(p[2], "/")})
			}
		}
		if lines == 0 {
			return fmt.Errorf("docker compose started no containers")
		}
		if restarts != lastRestarts {
			stable, lastRestarts = 0, restarts
		}
		if allUp {
			stable++
			if stable >= stablePolls {
				return nil
			}
		} else {
			stable = 0
		}
		if time.Now().After(deadline) {
			for i, w := range waiting {
				if i == 5 {
					break // enough to see what is going on
				}
				r.log.Logf("Service %s is not up — its last log lines:", w[0])
				c, cancel := cleanup()
				r.ex.Run(c, "docker logs --tail 20 "+q(w[1])+" 2>&1", r.log)
				cancel()
			}
			return fmt.Errorf("the services did not come up within %v", budget)
		}
		if err := sleep(ctx, pollEvery); err != nil {
			return err
		}
	}
}

func (r *run) service(ctx context.Context) error {
	cfg, err := docker.ParseService(r.r.Config)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if r.d.RollbackOf != "" {
		return fmt.Errorf("services cannot be rolled back: change the compose file and deploy again")
	}
	vars, _, err := r.vars()
	if err != nil {
		return err
	}
	dir, err := areaDir(r.base, "services", r.r.UUID)
	if err != nil {
		return err
	}
	if err := r.ex.WriteFile(ctx, path.Join(dir, "docker-compose.yml"), []byte(cfg.Compose), 0o600); err != nil {
		return err
	}
	port := cfg.Port
	if port == 0 {
		port = 80
	}
	return r.composeProject(ctx, composeSpec{
		genDir: dir, dir: dir, file: "docker-compose.yml", service: cfg.MainService,
		port: port, domains: cfg.Domains, vars: vars,
	})
}

// ---------------- databases ----------------

func (r *run) database(ctx context.Context) error {
	cfg, err := docker.ParseDB(r.r.Config)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if r.d.RollbackOf != "" {
		return fmt.Errorf("databases cannot be rolled back: restore a backup instead")
	}
	r.log.Redact(cfg.Password)
	r.log.Redact(cfg.RootPassword)
	if err := r.ensureNetwork(ctx); err != nil {
		return err
	}
	name := docker.ContainerName(r.r.UUID)
	if r.quiet(ctx, "docker image inspect "+q(cfg.Image)+" >/dev/null 2>&1", nil) != nil {
		r.log.Logf("Pulling image %s", cfg.Image)
		if err := r.sh(ctx, "docker pull "+q(cfg.Image)); err != nil {
			return err
		}
	}
	legacy := false
	if cfg.Engine == "postgresql" {
		out, err := r.ex.Output(ctx, docker.PostgresLegacyLayout(r.r.UUID, cfg.Image))
		if err != nil {
			return fmt.Errorf("could not inspect the data volume: %w", err)
		}
		legacy = strings.Contains(out, "legacy")
	}
	dir, err := areaDir(r.base, "databases", r.r.UUID)
	if err != nil {
		return err
	}
	envContent, _ := docker.EnvFile(docker.DatabaseEnv(cfg, legacy))
	envPath := path.Join(dir, r.d.UUID+".env")
	if err := r.ex.WriteFile(ctx, envPath, []byte(envContent), 0o600); err != nil {
		return err
	}
	defer func() {
		c, cancel := cleanup()
		defer cancel()
		r.ex.Run(c, "rm -f "+q(envPath), nil)
	}()
	cmd, err := docker.DatabaseRun(r.r.UUID, cfg, envPath, r.logRotation(ctx))
	if err != nil {
		return err
	}
	// What an earlier replacement left half-way is settled before anything else (see dbswap.go).
	if err := r.e.settleAside(ctx, r.ex, r.r, r.e.swapVerified(r.r.ID, r.d.ID), func(line string) { r.log.Logf("Before the start: %s.", line) }); err != nil {
		return err
	}
	replacing, err := containerExists(ctx, r.ex, name)
	if err != nil {
		return err // nothing was touched
	}
	// A container that was stopped (by its user, or because it failed) is replaced like a running
	// one, but a deployment that fails leaves it stopped: it puts back what was there.
	wasRunning := false
	if replacing {
		out, err := r.ex.Output(ctx, docker.ContainerRunning(name))
		if err != nil {
			return fmt.Errorf("could not ask Docker about container %s: %s", name, firstLine(out, err))
		}
		wasRunning = strings.TrimSpace(out) != ""
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// From stopping the running container to the moment a container of the database runs again
	// nothing interrupts: neither a cancelled deployment nor a GET.host that is shutting down may
	// leave the database stopped. Should GET.host die in between, its next start puts things right
	// (see Engine.settleDatabase).
	if err := r.e.Store.SetDeploymentPhase(r.d.ID, store.PhaseRollout); err != nil {
		return fmt.Errorf("could not record the progress of the deployment: %w", err)
	}
	// uninterrupted runs one step of the replacement to its end, whatever happens to the deployment.
	uninterrupted := func(c string, out io.Writer) error {
		step, cancel := cleanup()
		defer cancel()
		return r.ex.Run(step, c, out)
	}
	// putBack removes the new container and gives the previous one its name back — running again,
	// if it was running.
	again := "the previous container runs again"
	if !wasRunning {
		again = "the previous container is back in its place (stopped, as it was)"
	}
	putBack := func() error {
		r.log.Logf("Putting the previous container back.")
		if err := uninterrupted(docker.PutBack(r.r.UUID, wasRunning), r.log); err != nil {
			r.log.Logf("WARNING: the previous container could not be put back (%v). It is kept as %s: deploy again, or start the database, to have that done.", err, docker.AsideName(r.r.UUID))
			return err
		}
		return nil
	}
	if replacing {
		if wasRunning {
			r.log.Logf("Stopping the running %s container. It is kept until the new one accepts connections; the data volume stays as it is.", cfg.Engine)
		} else {
			r.log.Logf("Setting the stopped %s container aside. It is kept until the new one accepts connections; the data volume stays as it is.", cfg.Engine)
		}
		// startAgain undoes a stop. The stop may be at work on the server although its command
		// failed here, and a start that arrives before the container is down does nothing: the
		// stop is allowed to finish first.
		startAgain := func() string {
			if !wasRunning {
				return "nothing was changed"
			}
			uninterrupted(fmt.Sprintf("docker stop -t 60 %[1]s >/dev/null 2>&1; docker start %[1]s >/dev/null 2>&1", q(name)), nil)
			return "it was started again"
		}
		if err := uninterrupted("docker stop -t 60 "+q(name)+" >/dev/null", r.log); err != nil {
			return fmt.Errorf("could not stop the running container (%s): %w", startAgain(), err)
		}
		if err := uninterrupted("docker rename "+q(name)+" "+q(docker.AsideName(r.r.UUID)), r.log); err != nil {
			return fmt.Errorf("could not set the previous container aside (%s): %w", startAgain(), err)
		}
		if err := ctx.Err(); err != nil {
			putBack() // cancelled meanwhile: nothing new is started
			return err
		}
	}
	r.log.Logf("Starting %s container", cfg.Engine)
	r.log.Cmd(cmd)
	if err := uninterrupted(cmd, r.log); err != nil {
		if replacing {
			if putBack() == nil {
				return fmt.Errorf("the database container could not be started with these settings, so %s: %w", again, err)
			}
			return fmt.Errorf("the database container could not be started: %w", err)
		}
		uninterrupted("docker rm -f -v "+q(name)+" >/dev/null 2>&1", nil) // created, but it could not start
		return fmt.Errorf("the database container could not be started (fix the settings and deploy again): %w", err)
	}
	r.log.Logf("Waiting for the database to accept connections…")
	if err := r.waitRunning(ctx, name); err != nil {
		if ctx.Err() == nil {
			r.log.Logf("The database did not become ready — its last log lines:")
			uninterrupted("docker logs --tail 40 "+q(name)+" 2>&1", r.log)
		}
		if !replacing {
			return err // the first container of this database: it stays, for its log
		}
		back := putBack()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if back == nil {
			return fmt.Errorf("%w — %s", err, again)
		}
		return err
	}
	// The new container serves the database: the deployment has succeeded, and what follows is
	// tidying up. A start after a crash finishes that instead of undoing the deployment.
	if err := r.e.Store.SetDeploymentPhase(r.d.ID, store.PhaseSwitched); err != nil {
		log.Printf("deployment %s: could not record that the new container took over: %v", r.d.UUID, err)
	}
	if replacing {
		if err := uninterrupted("docker rm -f -v "+q(docker.AsideName(r.r.UUID))+" >/dev/null", r.log); err != nil {
			r.log.Logf("WARNING: the previous container (%s) could not be removed: %v. It is stopped and will be removed with the next deployment.", docker.AsideName(r.r.UUID), err)
		}
	}
	r.log.Logf("Database is ready.")
	return nil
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
