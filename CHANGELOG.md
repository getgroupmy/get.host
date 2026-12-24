# Changelog

What changed in each version of GET.host. The newest version comes first.

A new version is published by adding its section here, above the previous one, as
`## [X.Y.Z] - YYYY-MM-DD`. When that reaches `main`, the release workflow builds GET.host for macOS and
Linux and publishes the release on GitHub, with this section as its notes. Installations then find it on
their Changelog page and, where that is switched on, install it themselves.

## [0.3.0] - 2026-12-24

### Added

- Accounts own what they create. A member sees and changes only its own projects (with their
  applications, databases, deployments and backups), deploy keys and activity, and deploys only to this
  machine; administrators see everything, with the owner shown on each project. Servers are managed by
  administrators only. Projects and keys from before belong to the first administrator.
- What a member deploys stays inside its containers: each member's resources are on networks of their
  own, out of reach of other accounts' containers; no ports or folders of the server, no
  `host.docker.internal`, no compose files of their own; repositories from GitHub, GitLab, Bitbucket or
  Codeberg and images from registries on the internet; addresses under the wildcard domain; memory and
  CPUs within limits an administrator sets in Settings, and at most 512 processes.
- Open sign-up, off by default: signed-out visitors see a landing page and can make an account, which
  works once its address is confirmed through a link GET.host emails (any SMTP service). Cloudflare
  Turnstile keeps scripts out, each address may sign up a few times an hour, and each member may have a
  set number of resources. Administrators can suspend an account: signed out, kept out, its apps
  stopped.
- `scripts/member-firewall.sh install` (Linux): firewall rules that keep members' containers off the
  local network, VPNs, cloud metadata and the server itself, applied at every boot and Docker start.
  Members' networks now have host interfaces named `ghm<id>` and `ghmi<id>`.

## [0.2.0] - 2026-12-15

### Added

- Previews of pull requests: a pull request from a branch of an application's repository is deployed at
  an address of its own, deployed again with each commit, and removed when it closes. Pull requests from
  forks are never built.
- Deployments are shown on their commits and pull requests on GitHub, once an administrator stores a
  GitHub token in Settings.

## [0.1.1] - 2026-12-15

### Fixed

- Restarting the proxy from a dashboard that is reached through it (its dashboard domain, a tunnel)
  waits for the proxy to come back. Before, it showed the error page of whatever stood in between.
  Stopping it that way first warns that the page goes away, and says where to start it again.
- An error page from a proxy, tunnel or Cloudflare between the browser and GET.host is no longer shown
  as the error text.
- A server without nixpacks shows it as not installed, not as failed: it is optional.

## [0.1.0] - 2026-12-14

The first release.

### Added

- Deploy applications from Git (Dockerfile, Nixpacks, Node, static sites, docker-compose) or from images,
  without a gap: a new version takes requests only once it answers.
- Rollbacks to the builds of the last versions, and push-to-deploy from GitHub, GitLab or any CI.
- Databases (PostgreSQL, MySQL, MariaDB, MongoDB, Redis, Valkey) with scheduled backups, downloads and
  restores.
- One-click services, or your own compose file.
- Traefik proxy with Let's Encrypt, path routing and generated addresses that need no DNS setup.
- This Mac plus any number of Linux servers over SSH, with pinned host keys.
- Notifications to Slack, Discord, ntfy or any JSON webhook, a REST API with tokens, several users.
- Installers for macOS (launchd) and Linux (systemd), and `scripts/smoke-test.py` to check an
  installation end to end.
- This changelog in the dashboard, and updates: GET.host finds new releases, installs one when you click
  **Update to …**, or installs it by itself at an hour you choose.
