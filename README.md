# GET.host

**Your own Heroku/Vercel on a Mac mini.** GET.host is a self-hosted platform that builds and deploys
apps from Git, runs Docker images, databases with scheduled backups and one-click services. It puts them
behind automatic HTTPS, and it can also manage remote Linux servers over SSH.

It is a single Go binary with an embedded dashboard and a SQLite database. It is built to run natively on
**Apple silicon (Mac mini M4 / M4 Pro)** next to OrbStack, Docker Desktop or Colima, and also runs on any
Linux box.

```
┌──────────── Mac mini (macOS, launchd) ────────────┐        ┌──── Linux VPS ────┐
│ gethost  :8000  ── docker CLI ──► OrbStack VM     │  SSH   │  Docker           │
│  ├ SQLite (~/.gethost/gethost.db)  ├ gethost-proxy│ ─────► │  ├ gethost-proxy  │
│  ├ deploy queue + scheduler        │  (Traefik)   │        │  └ your apps      │
│  └ dashboard / REST API / webhooks └ your apps    │        └───────────────────┘
└───────────────────────────────────────────────────┘
```

## Features

- **Applications from Git**: Dockerfile, Nixpacks, auto-generated Node builds or static sites (nginx, with an
  optional build step). Also docker-compose repositories. Public repos, private repos with deploy keys, or
  token URLs.
- **Applications from images**: any registry image, with `linux/arm64` / `linux/amd64` platform selection.
- **Zero-downtime deploys**: the new container must be running (and pass an optional HTTP health check)
  before traffic moves over. A failed deploy leaves the old version serving.
- **Rollbacks**: redeploy any of the last *N* built images with one click.
- **Push-to-deploy**: GitHub webhooks (HMAC-verified), GitLab webhooks (token) or a generic deploy URL for
  any CI. Branch filtering is built in.
- **Databases**: PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey. Credentials are generated for you,
  with internal and public connection URLs, hourly/daily/weekly backups, retention, download and one-click
  restore.
- **One-click services**: Open WebUI (talks to Ollama on the Mac), n8n, Uptime Kuma, Gitea, Ghost,
  WordPress, Umami, Grafana, MinIO, NocoDB, Vaultwarden. All use multi-arch images and generate their own
  secrets.
- **Domains & HTTPS**: Traefik reverse proxy with Let's Encrypt, path routing, and generated domains
  (`*.localhost`, `sslip.io`, or your wildcard domain).
- **Environment variables**: per resource, with build-time flags, secret masking in logs and `.env` paste.
- **Projects → environments** (production, staging, …) to organise resources.
- **Servers**: this machine plus any number of SSH servers. Includes validation, Docker install for Linux,
  container metrics and image cleanup.
- **Operations**: live deployment logs, container logs, start/stop/restart, status monitoring and an audit
  log.
- **Notifications**: Slack, Discord, ntfy or any JSON webhook, for failed deploys, failed backups, stopped
  apps and unreachable servers.
- **REST API** with bearer tokens. Multiple users, with admins.

## Install on a Mac mini (M4 / M4 Pro)

1. **Install a Docker runtime.** OrbStack is recommended on Apple silicon (fast, low memory):
   ```bash
   brew install --cask orbstack
   ```
   Open it once so it starts the engine and enable *Start at login*. Docker Desktop and Colima work too.
2. **Install GET.host** from a checkout of this repo. The installer builds the binary and registers a
   launchd agent:
   ```bash
   git clone https://github.com/getgroupmy/get.host.git && cd get.host
   ```
   ```bash
   ./scripts/install-macos.sh
   ```
3. **Open http://localhost:8000** and create the admin account.
4. **Servers → this Mac → Start proxy.** Traefik now listens on ports 80/443.
5. **Projects → New project → + New resource** and deploy something. With no domain configured, apps get a
   URL like `http://myapp-x1y2.localhost`, which works in any browser on the Mac.

### Always-on checklist

| Setting | How |
|---|---|
| Never sleep, restart after power loss | `sudo pmset -a sleep 0 disksleep 0 autorestart 1 womp 1` |
| Start after reboot | System Settings → Users & Groups → *Automatically log in*. The launchd agent and OrbStack start with your session. |
| Reach apps from other devices | Servers → this Mac → Edit → set the address to the Mac's LAN IP (e.g. `192.168.1.20`). New apps then get `http://app-x1y2.192.168.1.20.sslip.io`. |
| Public domains with HTTPS | Forward ports 80 and 443 on your router to the Mac, or use a tunnel (e.g. Cloudflare Tunnel to `http://localhost:80`). Point DNS at your public IP, then set `https://` domains on your apps. |
| Wildcard domains | Point `*.apps.example.com` at the Mac and set *Settings → Wildcard domain*. |
| Dashboard on a domain | *Settings → Dashboard domain* (e.g. `https://deploy.example.com`), then restart the proxy. |
| Local LLMs | `brew install ollama && ollama serve`, then deploy the **Open WebUI** service. It reaches Ollama at `host.docker.internal:11434`. |

The M4 Pro builds native **arm64** images. If you deploy those images to an x86 server, set the app's
*Platform* to `linux/amd64` (built under emulation, so slower) or build on that server instead.

Uninstall with `./scripts/uninstall-macos.sh`. Your data in `~/.gethost` and your containers are left alone.

## Install on Linux

```bash
sudo ./scripts/install-linux.sh
```

This installs Docker if it's missing, then sets up a systemd service with data in `/var/lib/gethost`. You
can also run `docker compose up -d` with the included `docker-compose.yml`.

## Adding a remote server

1. Go to **Keys → Add key**, leave the private key empty to generate an ed25519 key, then copy the public
   key.
2. On the server, append the public key to `~/.ssh/authorized_keys` (root, or a user in the `docker`
   group).
3. Go to **Servers → Add server**, then use **Install Docker** (Ubuntu/Debian), **Validate** and **Start
   proxy**.

Builds run on the server that hosts the app; GET.host itself only sends commands over SSH.

## Concepts

| Concept | What it is |
|---|---|
| Server | A Docker host: this machine (`local`) or SSH. Every resource runs on one server, on a shared Docker network called `gethost`. |
| Project / Environment | Folders for resources. Each project starts with `production`. |
| Application | Git repo or image → container `gh-<uuid>-<deploy>` with network alias `gh-<uuid>`. |
| Database | Container `gh-<uuid>` with volume `gh-<uuid>-data`. Other containers reach it at `gh-<uuid>:<port>`. |
| Service | A compose project named `gh-<uuid>`, built from a template or your own compose file. |
| Deployment | A queued job with a live log. Deployments for the same resource run one at a time. |

Service templates can use the placeholders `${GH_URL}`, `${GH_HOST}`, `${GH_PASSWORD_<NAME>}`,
`${GH_USER_<NAME>}` and `${GH_SECRET_<NAME>}`. The generated values are stored as the service's variables.

## API

Create a token under **Settings → API tokens**:

```bash
curl -H "Authorization: Bearer $TOKEN" http://localhost:8000/api/resources
```
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" http://localhost:8000/api/resources/<uuid>/deploy
```
```bash
curl -H "Authorization: Bearer $TOKEN" http://localhost:8000/api/deployments/<deployment-uuid>
```

Main routes:

- `GET/POST /api/projects`, `POST /api/environments/{uuid}/resources`
- `GET/PUT/DELETE /api/resources/{uuid}`
- `POST /api/resources/{uuid}/deploy|start|stop|restart`
- `GET/PUT /api/resources/{uuid}/env`, `GET /api/resources/{uuid}/logs`
- `GET /api/resources/{uuid}/deployments`, `POST /api/deployments/{uuid}/rollback|cancel`
- `GET/POST /api/resources/{uuid}/backups`, `POST /api/backups/{uuid}/restore`
- `GET/POST /api/servers`, `POST /api/servers/{uuid}/validate|proxy/start|proxy/stop`

## Development

```bash
make test
```
```bash
make run
```
```bash
make mac
```

`make test` runs vet and the unit tests. `make run` builds and starts GET.host with data in `./.dev-data`.
`make mac` cross-compiles a darwin/arm64 binary into `bin/`.

Layout: `cmd/gethost` (entrypoint), `internal/store` (SQLite), `internal/executor` (local shell / SSH),
`internal/docker` (command and label builders), `internal/deploy` (queue, build packs, rollouts, backups),
`internal/scheduler`, `internal/notify`, `internal/api` (REST, auth, webhooks), `web/` (dashboard,
embedded).

## Security notes

- Everyone with a login can deploy to every server. Host port mappings and host-path volumes give root-level
  access to that server, so only invite people you trust. Only admins can manage users and instance
  settings.
- Passwords use bcrypt. Sessions and API tokens are stored hashed. Cookie-authenticated writes require a
  custom header (CSRF protection), and logins are rate-limited.
- Secrets are masked in deployment logs. Env files are written with mode 0600 and deleted right after
  `docker run`.
- SSH host keys are not pinned yet (trust on first use is planned). Use GET.host on networks you trust.

## Credits

The architecture was inspired by studying [Coolify](https://github.com/coollabsio/coolify) (Apache-2.0):
servers → projects → environments → resources, Traefik label routing and SSH-driven Docker. GET.host is an
independent implementation in Go and does not reuse Coolify code.
