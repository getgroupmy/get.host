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
- **Deploys without a gap**: a new version starts next to the running one and receives no request until it
  is up (and passes the optional HTTP health check). Then it takes over and the old one is stopped. A
  version that never becomes healthy is removed without anyone having seen it. The cases with a short
  interruption are listed under [How a deploy replaces a running app](#how-a-deploy-replaces-a-running-app).
- **Rollbacks**: put an earlier build back with one click. The builds of an application's last three
  versions are kept (a setting); an older version is built again from its commit.
- **Push-to-deploy**: GitHub webhooks (HMAC-verified), GitLab webhooks (token) or a generic deploy URL for
  any CI. Branch filtering is built in.
- **Pull request previews and commit statuses**: a pull request from a branch of the repository is deployed
  at an address of its own and removed when it closes; with a GitHub token, every deployment shows on its
  commit and pull request. See [GitHub: previews and commit statuses](#github-previews-and-commit-statuses).
- **Databases**: PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey. Credentials are generated for you,
  with internal and public connection URLs, hourly/daily/weekly backups, retention, download and one-click
  restore.
- **One-click services**: Open WebUI (talks to Ollama on the Mac), n8n, Uptime Kuma, Gitea, Ghost,
  WordPress, Umami, Grafana, RustFS (S3 storage), NocoDB, Vaultwarden. All use multi-arch images and
  generate their own secrets. Or paste your own compose file.
- **Domains & HTTPS**: Traefik reverse proxy with Let's Encrypt, path routing, and generated addresses that
  work without any DNS setup.
- **Environment variables**: per resource, multi-line values, secret masking in logs and `.env` paste.
  Every variable reaches the running container; one marked *Build* is passed to the build as well.
- **Projects → environments** (production, staging, …) to organise resources.
- **Servers**: this machine plus any number of SSH servers (their host keys are pinned on first connect).
  Includes validation, Docker install for Linux, container metrics and image cleanup.
- **Operations**: live deployment logs, container logs, start/stop/restart, status monitoring and an audit
  log.
- **Notifications**: Slack, Discord, ntfy or any JSON webhook, for failed deploys, failed backups, stopped
  apps and unreachable servers.
- **Accounts**: administrators see and manage everything; members see only their own projects, deploy keys
  and activity, deploy only to this machine, and what they deploy stays in its containers (see
  [Members](#members)).
- **REST API** with bearer tokens.

## Install on a Mac mini (M4 / M4 Pro)

1. **Install a Docker runtime.** OrbStack is recommended on Apple silicon (fast, low memory):
   ```bash
   brew install --cask orbstack
   ```
   Open it once so it starts the engine and enable *Start at login*. Docker Desktop works too, and so does
   Colima with two extra steps (see [Colima](#colima)).
2. **Install GET.host** from a checkout of this repo. The installer builds the binary (it installs Go with
   Homebrew when Go is missing) and registers a launchd agent:
   ```bash
   git clone https://github.com/getgroupmy/get.host.git && cd get.host
   ```
   ```bash
   ./scripts/install-macos.sh
   ```
   If the macOS firewall asks whether `gethost` may accept incoming connections, allow it. The same goes
   for the question whether `gethost` may find devices on your local network: it needs that to reach other
   machines there, such as a server you add over SSH.
3. **Open http://localhost:8000** and create the admin account.
4. **Servers → this Mac → Start proxy.** Traefik now listens on ports 80/443.
5. **Projects → New project → + New resource** and deploy something. With no domain configured, a new app
   gets an address that contains this Mac's address on your network, like
   `http://myapp-x1y2.192.168.1.20.sslip.io`. It works from every device on the network without any DNS
   setup.

   Some routers refuse to resolve such names (DNS rebinding protection), and they need an internet
   connection. GET.host checks this, and otherwise gives the app `http://myapp-x1y2.localhost`, which opens
   only in a browser on the Mac itself (and not in Safari before macOS 26). A wildcard domain of your own
   (see below) avoids both.

### Colima

Homebrew puts Docker's `compose` and `buildx` plugins where Docker does not look for them. Link them once:

```bash
brew install colima docker docker-compose docker-buildx
```
```bash
mkdir -p ~/.docker/cli-plugins
```
```bash
ln -sfn "$(brew --prefix)/bin/docker-compose" ~/.docker/cli-plugins/docker-compose
```
```bash
ln -sfn "$(brew --prefix)/bin/docker-buildx" ~/.docker/cli-plugins/docker-buildx
```
```bash
colima start --vm-type vz --cpu 4 --memory 8
```

Colima shares only your home folder with its containers. GET.host keeps its files in `~/.gethost`, so that
works as installed. A data directory anywhere else (an external disk, say) has to be listed under `mounts`
in Colima's configuration first; **Start proxy** notices when the folder does not arrive and says so.

### Always-on checklist

| Setting | How |
|---|---|
| Never sleep, restart after power loss | `sudo pmset -a sleep 0 disksleep 0 autorestart 1 womp 1` |
| Start after reboot | System Settings → Users & Groups → *Automatically log in*. The launchd agent and OrbStack start with your session: until someone logs in, nothing runs. macOS offers automatic login only while **FileVault** is off, and a new Mac often has it on (*Privacy & Security → FileVault*). Turning it off leaves the disk unencrypted, so decide which matters more for this Mac; with FileVault on, log in once after every restart. The installer says which of the two this Mac does. |
| A fixed address | Give the Mac a fixed address in your router (DHCP reservation). Generated app addresses contain it. |
| Public domains with HTTPS | Forward ports 80 and 443 on your router to the Mac and point DNS at your public IP. Then give apps `https://` domains: certificates come from Let's Encrypt. |
| Behind a tunnel | A tunnel that provides HTTPS itself (e.g. Cloudflare Tunnel) points at `http://localhost:80`. Write the app's domain with `http://` in GET.host: the tunnel adds the HTTPS, and an `https://` domain would redirect in a loop. The app is told that requests arrive over plain HTTP, which a few apps object to. |
| Wildcard domains | Point `*.apps.example.com` at the Mac and set *Settings → Wildcard domain*. New apps get `name.apps.example.com`. |
| Dashboard on a domain | *Settings → Dashboard domain* (e.g. `https://deploy.example.com`), then restart the proxy. `http://localhost:8000` keeps working whatever is set there. The proxy reaches the dashboard at `host.docker.internal`; the [check of an installation](#checking-an-installation) says whether a container gets there. |
| Local LLMs | `brew install ollama && ollama serve`, then deploy the **Open WebUI** service. It reaches Ollama at `host.docker.internal:11434`. |

The M4 Pro builds native **arm64** images. If you deploy those images to an x86 server, set the app's
*Platform* to `linux/amd64` (built under emulation, so slower) or build on that server instead.

To keep the data somewhere else, run the installer as `GETHOST_HOME=/path/to/folder ./scripts/install-macos.sh`.
The folder's name may contain spaces, but none of `: " \ % $ & < >`, and Docker has to be able to share it
with containers (Docker Desktop: *Settings → Resources → File sharing*).

Uninstall with `./scripts/uninstall-macos.sh`. Your data in `~/.gethost` and your containers are left alone.

## Install on Linux

```bash
sudo ./scripts/install-linux.sh
```

This installs Docker if it's missing, then sets up a systemd service with data in `/var/lib/gethost`. Go
1.26 or newer has to be installed (https://go.dev/dl/). You can also run `docker compose up -d` with the
included `docker-compose.yml`, which needs no Go on the server.

Services and compose apps need the Docker Compose plugin, version 2.20 (mid-2023) or newer, and builds
work best with the Buildx plugin. **Validate** on a server's page shows both.

## Upgrading

GET.host updates itself from its [releases on GitHub](https://github.com/getgroupmy/get.host/releases).
The **Changelog** page in the dashboard shows what changed in each version, the installed one marked, and
what the newest release brings. A dot next to Changelog says that one is available. On that page an
administrator chooses how updates come:

- **Tell me about new versions** (the default). GET.host asks GitHub every six hours and sends a
  notification once per new version (Settings → Notifications → *GET.host update*). **Update to …**
  installs it.
- **Install new versions automatically**, at an hour of your choice, local time. GET.host waits for an
  hour in which no deployment, backup or other job runs, and reports the update as a notification.
- **Do not look for updates.** GET.host then never contacts GitHub.

An update downloads the release's binary for this system and checks it against the release's `SHA256SUMS`.
It also checks that the binary starts and names the release's version. GET.host then puts it in place of
its own and restarts. Apps, databases and the proxy keep running; the dashboard is gone for a few seconds
and loads again by itself. The version before stays next to the binary as `gethost.previous`. To go back,
stop GET.host, move `gethost.previous` over `gethost`, start GET.host again and set updates to
*Tell me about new versions*. GET.host sends GitHub nothing about the machine: it asks for the newest
release and downloads it, like a browser would.

GET.host updates itself only where it can restart itself: under the launchd agent or the systemd service
that the installers set up, from a directory it can write to. The page says why it cannot update
otherwise. In a container, pull the new image instead. Builds that are no release (made from a checkout
with `make` or by an installer between two releases) are never updated automatically, but **Update to …**
works for them.

From a checkout, pull and run the installer again (`./scripts/install-macos.sh`, or
`sudo ./scripts/install-linux.sh`). It builds that checkout, replaces the binary and restarts GET.host;
deployments that are running at that moment are cancelled, apps keep running. The installer refuses to
replace a release newer than the checkout, so an old checkout does not take back an update
(`GETHOST_ALLOW_DOWNGRADE=1` goes back on purpose). After some upgrades the dashboard asks you to sign
in again; reload a dashboard page that was open during the upgrade if it keeps asking.

GET.host does not change a proxy that is running. When a version starts the proxy differently, restart it
once from the server's page (**Start proxy**); apps on that server are unreachable for a few seconds.

## Checking an installation

`scripts/smoke-test.py` tries a running GET.host end to end, on the machine it runs on. It starts the proxy
if it is not running (a running one is left as it is), deploys an application from an image (and redeploys
it while requests keep coming), builds one from a git repository it makes itself (with a rollback, and a
link that leads out of the repository, which has to be refused), backs up and restores a PostgreSQL
database and deploys a compose service. It checks that each answers at its address and removes everything
again, and stops the proxy again if it was the one to start it; all of it lives in a project of its own,
`gethost-smoke-test`. It needs Python 3.9 or newer (the
Xcode command line tools bring one along) and takes a few minutes, most of them for pulling images.

```bash
GETHOST_EMAIL=you@example.com GETHOST_PASSWORD='your password' python3 scripts/smoke-test.py
```

An API token works as well (`GETHOST_TOKEN=gh_…`), and `--url` names a dashboard that is not at
`http://127.0.0.1:8000`. On Linux GET.host runs as root, and git lets a user read only repositories of its
own, so run the script as root there:

```bash
sudo --preserve-env=GETHOST_EMAIL,GETHOST_PASSWORD python3 scripts/smoke-test.py
```

With `--restart-docker` and the command that restarts your Docker, the script also restarts Docker once
everything runs and checks that all of it comes back by itself, as it has to after a restart of the machine.
That interrupts every container on the machine for a moment:

```bash
GETHOST_EMAIL=you@example.com GETHOST_PASSWORD='your password' python3 scripts/smoke-test.py --restart-docker 'colima stop && colima start'
```

The CI runs this script after every change: on Linux with systemd, and on a Mac with Colima.

## Adding a remote server

1. Go to **Keys → Add key**, leave the private key empty to generate an ed25519 key, then copy the public
   key.
2. On the server, append the public key to `~/.ssh/authorized_keys` (root, or a user in the `docker`
   group).
3. Go to **Servers → Add server**, then use **Install Docker** (Ubuntu/Debian), **Validate** and **Start
   proxy**.

Builds run on the server that hosts the app; GET.host itself only sends commands over SSH. The server's
host key is remembered on the first connection. If it changes later, GET.host refuses to connect until you
choose **Forget host key** on the server's page.

## How a deploy replaces a running app

1. The image is built or pulled. Nothing that runs is touched before that has worked.
2. The new container starts next to the running one. The proxy keeps sending every request to the old one.
3. GET.host waits until the new container is up: until its Docker health check reports healthy, or, if the
   image has none, until it has run for about ten seconds without crashing. Where the running version
   answers at its domain, the new one then has to accept connections on its port, so a version that takes
   a minute to start listening takes over when it does. If you set a *health check path*, that has to
   answer with a success status instead.
4. The new container takes over, and the old one is stopped (`docker stop`, 15 seconds) and removed.

If step 3 fails, the new container is removed, the deployment fails with the container's last log lines,
and the running version was never disturbed. A new version that listens on another port than the one in
its settings, or on `localhost` only, fails here and says so, where it would otherwise take over and
answer `Bad Gateway`. GET.host waits five minutes for the port, and as long for a health check path to
answer. An app that needs longer to start says so with a `HEALTHCHECK` in its image: GET.host then waits
for as long as that check allows itself (its start period and retries, up to an hour).

Where nothing answered before (at an app's first deployment, or for an app that serves no requests at
all, such as a worker or a bot), a closed port takes nothing away and is no failure: GET.host waits one
minute for it and then says in the deployment log what to check. A container that Docker starts again
in that minute (it gave up after half a minute, say) is watched for the full five minutes instead, and
one that keeps giving up fails the deployment. The dashboard gives every app an address. One that serves
no requests does not need it: remove its domains in the app's settings, and its deployments no longer
wait for a port.

What to know:

- **Let your app exit on the stop signal.** While the old container shuts down, both versions answer. An
  app that finishes its requests and exits on `SIGTERM` makes that unnoticeable. An app that ignores the
  signal keeps answering next to the new version for 15 seconds and is then killed; requests it is working
  on at that moment fail.
- A request that reaches the old container in the instant it closes can be lost, because the proxy does not
  send a request twice. In load tests with 400 requests per second, between none and two requests per deploy
  were answered with a 502 for that reason.
- A request can also wait two seconds for its answer, if it arrives in the few hundredths of a second in
  which Docker takes the old container off the network: Docker still gives out the address of a container
  that is gone by then, and the proxy tries that one for two seconds before it turns to the new container.
  Under load this shows only for apps that close the connection after every answer; with the others the
  proxy uses a connection it already has.
- **All this is about requests that come through the proxy.** A container that calls the app by its
  internal name `gh-<uuid>` reaches both versions while they run side by side, the new one from the moment
  it starts. For an app that is called that way and must not answer before it is ready, choose *Always stop
  the old version first*.
- **Some deploys stop the old version first**, with a short interruption: apps with volumes or host port
  mappings (two copies must not share them), deploys that change the app's port, and apps set to *Always
  stop the old version first*. If the new version then fails, the old container is started again.
- **If GET.host stops during a deploy**, the deploy is cancelled and its container removed. If GET.host is
  killed or the machine loses power, the next start puts things right: a new container that had not taken
  over yet is removed (and the previous one started again if it had been stopped); one that had already
  taken over stays, and the deployment counts as finished.

Compose projects and services are updated by `docker compose up`, which replaces changed containers in
place: expect a short interruption for those, and know that a deployment that fails after that does not
bring the replaced containers back. Such a deployment has worked once every container has run for about
ten seconds without restarting. If the project has a domain, the service you named for it is then asked
for its port by the rule for apps: where the running version answered at the domain before the deployment
(whichever service that was), GET.host waits five minutes for the service and fails the deployment if it
does not answer; otherwise it waits one minute and says in the log what to check (a service that you named
only to give it the variables, such as a worker, need not listen at all). The main service of a one-click
service is made to answer, and has to from its first deployment on, as long as its compose file and main
service are the ones it came with. A service that exits because another one is not ready yet (an
application that starts before its database, for one) is started again by Docker if it has a restart
policy, and is given two minutes for that; only one that still restarts after them fails the deployment.
Without a restart policy it stays down while the project comes up, and the deployment fails with its exit
code; the service named for the domain is given one as soon as the project is up (see below), so it is
also started again while its port is asked. A health check on the database and `depends_on` with
`condition: service_healthy` spare you both, and the one-click services have them.

**After a restart of the machine**, or of Docker, everything that was running starts again by itself:
applications, databases, the proxy and compose services have a restart policy for that (`unless-stopped`).
Compose would leave a service down whose file names none, so such a service is given the same policy once
its project is up: the service named for the domain right away, as it serves the requests, and the others
once its port has been asked (in a project without a domain, right away as well), or when the deployment
is cancelled. What a compose file does say is kept, `restart: "no"` included. A service that has ended by
then, or that another one waits for with `service_completed_successfully`, is a job and is left as it is.
Write `restart: "no"` for a job that takes longer: one that still runs at that point would be started
again each time it ends. The log of the deployment names the services that were given the policy.

## Concepts

| Concept | What it is |
|---|---|
| Account | An administrator, or a member. A member sees and changes only the projects and deploy keys it owns, and deploys only to this machine; servers, settings, accounts and updates are for administrators. An account that still owns projects or keys cannot be deleted. |
| Server | A Docker host: this machine (`local`) or SSH. Every resource runs on one server. |
| Project / Environment | Folders for resources, owned by the account that created them (shown to administrators). Each project starts with `production`. |
| Application | Git repo or image → container `gh-<uuid>-<deploy>`. Other containers reach it at `gh-<uuid>:<port>`. |
| Database | Container `gh-<uuid>` with volume `gh-<uuid>-data`. Other containers reach it at `gh-<uuid>:<port>`. |
| Service | A compose project named `gh-<uuid>`, built from a template or your own compose file. |
| Deployment | A queued job with a live log. Deployments for the same resource run one at a time. |

**Networking.** Applications, databases and the main service of every compose project share the Docker
network `gethost`, where each is known by its internal name `gh-<uuid>` (shown on the resource's page).
That is how an app reaches its database. A compose project also keeps a network of its own: its services
find each other by their service names as usual, and those names are not visible to other projects. A
second network, `gethost-ingress`, is where the proxy finds the container that currently answers for each
resource; you never need to use it.

Service templates can use the placeholders `${GH_URL}`, `${GH_HOST}`, `${GH_PASSWORD_<NAME>}`,
`${GH_USER_<NAME>}` and `${GH_SECRET_<NAME>}`. The generated values are stored as the service's variables.

## Members

An account that is not an administrator is a member. What a member deploys is held to these rules, so
that it stays inside its containers:

| | A member's resources |
|---|---|
| Networks | Their own pair, `gethost-m<id>` and `gethost-ingress-m<id>`: a member's apps reach that member's databases by name, and no other account's containers or administrators' (the proxy joins each member's ingress network). |
| The host | No ports on the server, no folders of the server (named volumes only), no `host.docker.internal`. |
| Compose | No compose files of their own; one-click services as they come. |
| Code and images | Repositories from GitHub, GitLab, Bitbucket or Codeberg; images from registries on the internet, not from an address, `localhost` or a local network name. |
| Addresses | One name under the wildcard domain (`my-app.apps.example.com`), not starting with `pr-` (the previews' names). An address another account has is "already taken", without saying whose. |
| Limits | Memory and CPUs per container at most what *Settings → Members* says (512m and 1 CPU unless changed), which is also what a container gets when nothing is asked for; at most 512 processes. |

**Your network.** Docker lets every container open connections to anything the server can reach: your
local network, a VPN such as Tailscale, the server itself, the metadata service of a cloud server. On
Linux, keep members' containers out of all that with the firewall rules GET.host comes with — once, as
root, after installing:

```bash
sudo scripts/member-firewall.sh install
```

It applies the rules now, after every boot and whenever Docker starts (`status` shows them, `remove` takes
them away). Members' containers can then answer requests and reach the internet, and nothing private:
no address in 10/8, 172.16/12, 192.168/16, 100.64/10 or 169.254/16, nor the server's own addresses.
Administrators' containers are not affected. GET.host names the host interfaces of members' networks
`ghm<id>` and `ghmi<id>`, which is how the rules recognise them. On macOS Docker runs inside a virtual
machine that such rules do not reach: open sign-up on a Linux server instead.

Still open: builds of members' code run with the network of the server, and one-click services have no
memory limit.

### Sign-up

With *Settings → Members and sign-up → Sign-up: Open*, anyone can make an account, like on a hosting
service: signed-out visitors see a landing page with **Get started** instead of the sign-in form. It is
off by default, and opening it needs three settings first:

- **A mail server** (*Email*): any SMTP service — Resend (`smtp.resend.com`, port 465, user `resend`, an
  API key as the password), Postmark, Amazon SES, Mailgun. GET.host sends one email: the link that
  confirms a new account's address. The connection is encrypted (465, or 587 with STARTTLS).
- **A dashboard domain**: the links in the emails always point at it, never at the name a request came
  in under, which a stranger could choose.
- **A wildcard domain**: members' apps get their addresses under it.

Then:

- A new account is a member. It signs in once its address is confirmed; signing in before that sends a
  new link. Accounts never confirmed are removed after a week.
- **Cloudflare Turnstile** (optional, recommended): with a site key and secret key from
  dash.cloudflare.com → Turnstile, the sign-up form asks Cloudflare whether a person is filling it in.
- Each address may sign up five times an hour; each member may have as many apps, databases and services
  as *Resources per member* says (5 unless changed; previews do not count).
- In *Settings → Users*, **Suspend** signs an account out, keeps it out (API tokens included) and stops
  its apps; **Let in again** undoes it.
- Signing up with an address that has an account answers the same as a new one, so the form tells nobody
  who has an account.

Open sign-up runs strangers' code on your server. Do it on a Linux server with the firewall rules above,
that has nothing else on its network — not on a machine at home or in an office (see
[Security notes](#security-notes)).

## Domains and addresses

- Write a domain as `app.example.com` or `https://app.example.com` for HTTPS with a Let's Encrypt
  certificate, or as `http://…` for plain HTTP. A path (`example.com/api`) is routed to the app and removed
  from the request. Plain HTTP requests to an HTTPS domain are redirected.
- Certificates need ports 80 and 443 of the proxy to be reachable from the internet.
- If you move the proxy to other ports (*Settings → Proxy HTTP/HTTPS port*, then restart the proxy),
  `http://` addresses carry the HTTP port (`http://app.example.com:8080`). `https://` addresses do not get
  a port: they are expected to arrive through a router or tunnel that forwards port 443. Write the port
  into the domain if it is opened directly.
- The dashboard itself can sit behind another reverse proxy or tunnel. Set `GETHOST_TRUSTED_PROXIES` to
  that proxy's addresses (comma-separated addresses or networks, e.g. `127.0.0.1,10.0.0.0/8`), so that
  sign-in protection sees the real client addresses instead of the proxy's.

## GitHub: previews and commit statuses

**Commit statuses.** In *Settings → GitHub*, an administrator stores a fine-grained personal access token
for the repositories you deploy, with the permission *Commit statuses: Read and write*. GitHub checks the
token when it is saved; it is never shown again. From then on each deployment of an application from a
GitHub repository is shown on its commit, and on its pull request: *pending* once the commit is checked
out, then a tick or a cross. The link leads to the application when it went live, else to the
deployment's log in the dashboard (set a dashboard domain for a link that works outside your network).
Rollbacks are not reported again. A status that GitHub refuses is noted in the deployment's log.

**Previews.** Tick *Preview deployments for pull requests* in an application's configuration, and let
its GitHub webhook send *Pull requests* as well as *Pushes* (Webhooks tab). Then:

- Opening a pull request deploys a preview: a copy of the application built from the pull request's
  branch, named `<app>-pr-<n>`, at an address of its own. Each new commit on the branch deploys it again,
  and closing (or merging) the pull request removes it with its data.
- **Pull requests from forks are never built.** A Dockerfile runs commands while it is built, so on a
  public repository anyone could otherwise run programs on your server. Only branches of the repository
  itself are previewed, so only people who can push to it can start one.
- A preview gets the application's configuration and variables, **secrets included**, as they are at
  each push. Volumes and host ports are left out, so a preview never writes the application's files or
  takes its ports. Use variables that point previews at test services where that matters.
- The address is `pr-<n>-<app>.<wildcard domain>`, one level under the wildcard domain, so a wildcard
  certificate (such as Cloudflare's for `*.example.com`) covers it; `*.<wildcard domain>` has to lead to
  the proxy. Without a wildcard domain, an application on a generated sslip.io or `.localhost` address gets
  a name next to it. Otherwise previews cannot be switched on.
- At most 10 previews per application; compose projects and images have none.
- Behind Cloudflare Access or another sign-in in front of GET.host, let `/webhooks/*` through, or GitHub
  cannot deliver its events.

## Databases and backups

- Backups are compressed dumps, stored below the data directory of the server that runs the database and
  readable only by the account GET.host runs as. Schedule them per database (hourly, daily or weekly) and
  choose how many to keep. A PostgreSQL backup is a `pg_dump` archive (custom format) inside gzip:
  `gunzip -c file.dump.gz | pg_restore -d …` loads it anywhere else, and `… | pg_restore -f -` prints it as
  SQL. The other files are what `mysqldump`, `mongodump --archive` and Redis' `SAVE` write.
- A restore reads the backup file to its end first: a damaged file is refused before the database is
  touched. What it does to data that is newer than the backup depends on the engine.
  - **PostgreSQL** is emptied and loaded in one transaction. Afterwards it holds what the backup held and
    nothing else, and a restore that cannot finish — an error half-way, GET.host or the connection to the
    server going away — changes nothing.
  - **MySQL and MariaDB** drop the database and create it again from the backup. **MongoDB** puts back
    every collection of the backup and leaves collections created after it. These three cannot take back
    half a restore: one that was interrupted has to be run again.
  - **Redis and Valkey** replace all keys; the database is stopped and started for it.
- Two things are beyond a restore from the dashboard: extensions that come with a restore procedure of
  their own (TimescaleDB), and PostgreSQL databases with many thousands of large objects, which need a
  higher `max_locks_per_transaction` to be loaded in one transaction (the error says so).
- Moving to a newer major version of a database usually needs a dump and a restore, not just a new image.
- Deploying a database again starts a new container on the same data volume. The previous container is
  stopped and kept until the new one accepts connections, so the database is away for a few seconds. If
  the new one does not come up — a port that is taken, an image that cannot read the data — the previous
  container is put back and started again, and the deployment fails with the reason. The same happens when
  the deployment is cancelled, GET.host is stopped or the machine crashes in that moment.
- MySQL passwords cannot contain `'` or `\` (the MySQL image cannot set such a password).

## Good to know

- **Rolling back** puts a build back exactly as it was built. The deployment list offers *Roll back* for
  the builds that are still on the server (the last three versions, see *Images kept for rollback* in the
  application's settings) and *Build again* for older ones: that builds the same commit anew, with today's
  base images and variables. Applications that run a registry image go back to the exact image they ran
  (by its digest), compose apps to the commit.
- **Push-to-deploy builds the newest commit.** A webhook starts a deployment of whatever the branch points
  to when the deployment runs, not of the commit the event names: events that arrive late or twice never
  put an older commit back. Of several pushes that arrive while a deployment runs, only the last is built.
- **Git on the server.** Repositories are fetched by the server's own git, with the token or deploy key
  you gave GET.host and nothing else: the credential helpers of the machine (on a Mac, the keychain) are
  not asked, and no window asks for a password. On a Mac, git comes with Apple's command line tools
  (`xcode-select --install`) or with Homebrew.
- **Git LFS.** Files kept in Git LFS arrive with their content when git-lfs is set up on the server
  (macOS: `brew install git-lfs`, then `git lfs install` once). Without it, git checks out small pointer
  files in their place; the deployment log warns when that happens.
- **Forgot the password?** On the machine that runs GET.host:
  ```bash
  ~/.gethost/bin/gethost reset-password you@example.com 'new-password'
  ```
  (On Linux: `sudo gethost reset-password -data /var/lib/gethost you@example.com 'new-password'`.)
- **Logs** of GET.host itself: `~/.gethost/logs/gethost.log` on macOS, `journalctl -u gethost` on Linux.
- **One GET.host per data directory.** A second one started on the same directory exits with a message.
- **The data directory is private** (mode 700): it holds the database, deploy keys, checkouts of private
  repositories and backups.
- **Backing up GET.host itself.** What GET.host knows is in its data directory (`~/.gethost` on a Mac,
  `/var/lib/gethost` on Linux): its database with the projects, settings, variables and keys, and the
  backups it made of your databases (those of a database on a remote server lie on that server). Back the
  folder up like any other; Time Machine includes it. A copy made by hand is best taken while GET.host is
  stopped, so that its database is caught in one piece. Put back in place before the installer runs, the
  folder brings back every project and setting, and you sign in as before. Docker on a new machine is
  empty, though: start the proxy on the server's page, deploy the applications again, and deploy each
  database and restore it from its backup.
- **Volumes are not in that folder.** The files your applications and services keep (uploads, the
  repositories of Gitea, the objects in RustFS) and the live data of the databases are held by Docker, on
  a Mac inside Docker's virtual machine. GET.host backs up databases and nothing else. Copy a volume that
  matters yourself: `docker volume ls` names them, and
  `docker run --rm -v NAME:/v:ro -v "$PWD":/out busybox tar czf /out/NAME.tgz -C /v .` writes one into
  the current folder.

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

Scripts use tokens. The dashboard's own session is a cookie plus a key that only the page holds, so the
cookie alone opens nothing. To download a backup with a token: `GET /api/backups/{uuid}/download`.

Main routes:

- `GET/POST /api/projects`, `POST /api/environments/{uuid}/resources`
- `GET/PUT/DELETE /api/resources/{uuid}`
- `POST /api/resources/{uuid}/deploy|start|stop|restart`
- `GET/PUT /api/resources/{uuid}/env`, `GET /api/resources/{uuid}/logs`
- `GET /api/resources/{uuid}/deployments` (each with `can_roll_back`), `POST /api/deployments/{uuid}/rollback|cancel`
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
`make mac` cross-compiles a darwin/arm64 binary into `bin/`. Building needs Go 1.26 or newer; an older Go
(1.21 or newer) downloads the right one by itself.

Layout: `cmd/gethost` (entrypoint), `internal/store` (SQLite), `internal/executor` (local shell / SSH),
`internal/docker` (command and label builders), `internal/deploy` (queue, build packs, rollouts, backups),
`internal/scheduler`, `internal/notify`, `internal/update` (self-update), `internal/changelog`,
`internal/api` (REST, auth, webhooks), `web/` (dashboard,
embedded).

### Releases

A release is made by writing it down. Changes go into `CHANGELOG.md` under `## [Unreleased]` as they are
made. To release them, rename that heading to the new version and date (`## [0.2.0] - 2027-01-20`, newest
first) and push to `main`. `.github/workflows/release.yml` sees a version whose tag does not exist yet. It
runs the tests, builds GET.host for macOS and Linux on Apple silicon/arm64 and amd64 and writes
`SHA256SUMS`. It then publishes the release `v0.2.0` with the changelog's section as its notes, and
installations find it from there. `go test ./internal/changelog/` checks the file's format, and the
dashboard shows the released sections only.

## Security notes

- Members see and change only their own projects, deploy only to the machine GET.host runs on, and what
  they deploy is kept inside its containers and away from other accounts' (see [Members](#members)).
  Administrators manage servers, accounts and settings, and their own resources may use host ports,
  host folders and compose files, which give root-level access to the server. A member's containers can
  connect to your local network unless the firewall rules are installed (Linux only, see
  [Members](#members)); without them, give accounts only to people you trust.
- Passwords use bcrypt. Sessions and API tokens are stored hashed. A session is a cookie plus a key that
  only the dashboard page holds and sends in a header: a request that brings the cookie alone — from another
  site, or from an application that is served under the same host name — is refused. Signing in and the
  first-run setup need a custom header as well. Failed sign-ins are limited per address and per browser, so
  strangers guessing passwords cannot lock you out.
- No application can be given the host name the dashboard is served on, and the dashboard cannot be moved
  to the host name of an application. The proxy sends everything under the dashboard's name to the
  dashboard, before any other route.
- Every address of the dashboard is signed in to by itself: `https://paas.example.com` through the proxy
  and `http://paas.example.com:8000` directly are two sessions that do not disturb each other.
- Backups are downloaded through a link that works for one minute.
- Pull requests from forks are never built or deployed. Previews receive the application's variables,
  secrets included. The GitHub token is stored on the server and only ever sent to GitHub; the dashboard
  shows whose it is, never the token.
- Secrets are masked in deployment logs. Env files are written with mode 0600 and deleted right after the
  container has been created.
- SSH host keys are pinned on first connect (trust on first use). A server that presents another key later
  is refused.
- The proxy asks only Docker where the containers it serves are, never the DNS servers of your network.
  It takes its rules only from containers GET.host marked for it. An image that brings proxy rules of its
  own (labels) is not given a domain. A compose file is your configuration: it may carry such labels, and
  it can do whatever Docker allows (host paths, host ports).
- GET.host runs `docker` as the account it is installed under. Use it on machines and networks you trust.

## Credits

The architecture was inspired by studying [Coolify](https://github.com/coollabsio/coolify) (Apache-2.0):
servers → projects → environments → resources, Traefik label routing and SSH-driven Docker. GET.host is an
independent implementation in Go and does not reuse Coolify code.

## License

Copyright 2026 The GET.host authors. Licensed under the [Apache License, Version 2.0](LICENSE): you may
use, change and distribute GET.host, also commercially, as long as you keep the license and the notices in
[NOTICE](NOTICE) and say what you changed.
