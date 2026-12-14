// Package templates holds GET.host's one-click service templates.
//
// Templates are docker compose files. Placeholders resolved by GET.host:
//
//	${GH_URL}             first domain of the service, e.g. https://kuma.example.com
//	${GH_HOST}            hostname of that domain
//	${GH_PASSWORD_<NAME>} random 24-char password, generated once and stored as a variable
//	${GH_USER_<NAME>}     random username
//	${GH_SECRET_<NAME>}   random 64-char hex secret
//
// All images are multi-arch so they run natively on Apple silicon (arm64) and x86 servers.
//
// A tag names a line that its project still publishes. Tags and whole repositories go quiet (Gitea
// 1.22, Ghost 5, grafana-oss) or disappear (MinIO): the tags are worth a look at each release.
//
// A database has a health check, over the network as its application reaches it (the socket answers
// already while the image still sets the database up), and the application waits for it: one that
// starts first gives up, and is started again until the database is there.
package templates

import (
	"crypto/rand"
	"regexp"
	"sort"

	"github.com/getgroupmy/get.host/internal/store"
)

type Template struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	MainService string `json:"main_service"`
	Port        int    `json:"port"`
	Compose     string `json:"compose"`
}

var placeholder = regexp.MustCompile(`\$\{(GH_(PASSWORD|USER|SECRET)_[A-Z0-9_]+)\}`)

// GenerateSecrets returns values for every generated placeholder used in compose.
func GenerateSecrets(compose string) map[string]string {
	out := map[string]string{}
	for _, m := range placeholder.FindAllStringSubmatch(compose, -1) {
		if _, ok := out[m[1]]; ok {
			continue
		}
		switch m[2] {
		case "PASSWORD":
			out[m[1]] = RandomString(24)
		case "USER":
			out[m[1]] = "u" + RandomString(10)
		case "SECRET":
			out[m[1]] = store.RandomHex(32)
		}
	}
	return out
}

func RandomString(n int) string {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func Get(id string) (Template, bool) {
	for _, t := range All {
		if t.ID == id {
			return t, true
		}
	}
	return Template{}, false
}

func List() []Template {
	out := append([]Template(nil), All...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var All = []Template{
	{
		ID: "uptime-kuma", Name: "Uptime Kuma", Category: "Monitoring", MainService: "uptime-kuma", Port: 3001,
		Description: "Self-hosted uptime monitoring with status pages and alerts.",
		Compose: `services:
  uptime-kuma:
    image: louislam/uptime-kuma:2
    restart: unless-stopped
    environment:
      # version 2 asks for its database on the first visit unless told: SQLite, in the volume
      - UPTIME_KUMA_DB_TYPE=sqlite
    volumes:
      - kuma-data:/app/data
volumes:
  kuma-data:
`,
	},
	{
		ID: "n8n", Name: "n8n", Category: "Automation", MainService: "n8n", Port: 5678,
		Description: "Workflow automation with 400+ integrations.",
		Compose: `services:
  n8n:
    image: docker.n8n.io/n8nio/n8n:latest
    restart: unless-stopped
    environment:
      - N8N_HOST=${GH_HOST}
      - WEBHOOK_URL=${GH_URL}/
      - N8N_ENCRYPTION_KEY=${GH_SECRET_N8N}
      - N8N_SECURE_COOKIE=false
      # as for Ghost below: "::" is its default, and no address at all on a machine without IPv6
      - N8N_LISTEN_ADDRESS=0.0.0.0
      - DB_TYPE=postgresdb
      - DB_POSTGRESDB_HOST=postgres
      - DB_POSTGRESDB_DATABASE=n8n
      - DB_POSTGRESDB_USER=${GH_USER_POSTGRES}
      - DB_POSTGRESDB_PASSWORD=${GH_PASSWORD_POSTGRES}
    volumes:
      - n8n-data:/home/node/.n8n
    depends_on:
      postgres:
        condition: service_healthy
  postgres:
    image: postgres:17-alpine
    restart: unless-stopped
    environment:
      - POSTGRES_DB=n8n
      - POSTGRES_USER=${GH_USER_POSTGRES}
      - POSTGRES_PASSWORD=${GH_PASSWORD_POSTGRES}
    healthcheck:
      test: ["CMD", "pg_isready", "-q", "-h", "127.0.0.1", "-U", "${GH_USER_POSTGRES}", "-d", "n8n"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - pg-data:/var/lib/postgresql/data
volumes:
  n8n-data:
  pg-data:
`,
	},
	{
		ID: "open-webui", Name: "Open WebUI", Category: "AI", MainService: "open-webui", Port: 8080,
		Description: "Chat UI for local LLMs. Talks to Ollama on the host (great on a Mac mini).",
		Compose: `services:
  open-webui:
    image: ghcr.io/open-webui/open-webui:main
    restart: unless-stopped
    environment:
      - OLLAMA_BASE_URL=http://host.docker.internal:11434
      - WEBUI_SECRET_KEY=${GH_SECRET_WEBUI}
    extra_hosts:
      - host.docker.internal:host-gateway
    volumes:
      - webui-data:/app/backend/data
volumes:
  webui-data:
`,
	},
	{
		ID: "gitea", Name: "Gitea", Category: "Development", MainService: "gitea", Port: 3000,
		Description: "Lightweight self-hosted Git service.",
		Compose: `services:
  gitea:
    image: gitea/gitea:latest
    restart: unless-stopped
    environment:
      - USER_UID=1000
      - USER_GID=1000
      - GITEA__server__ROOT_URL=${GH_URL}/
      - GITEA__database__DB_TYPE=postgres
      - GITEA__database__HOST=postgres:5432
      - GITEA__database__NAME=gitea
      - GITEA__database__USER=${GH_USER_POSTGRES}
      - GITEA__database__PASSWD=${GH_PASSWORD_POSTGRES}
    volumes:
      - gitea-data:/data
    depends_on:
      postgres:
        condition: service_healthy
  postgres:
    image: postgres:17-alpine
    restart: unless-stopped
    environment:
      - POSTGRES_DB=gitea
      - POSTGRES_USER=${GH_USER_POSTGRES}
      - POSTGRES_PASSWORD=${GH_PASSWORD_POSTGRES}
    healthcheck:
      test: ["CMD", "pg_isready", "-q", "-h", "127.0.0.1", "-U", "${GH_USER_POSTGRES}", "-d", "gitea"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - pg-data:/var/lib/postgresql/data
volumes:
  gitea-data:
  pg-data:
`,
	},
	{
		ID: "vaultwarden", Name: "Vaultwarden", Category: "Security", MainService: "vaultwarden", Port: 80,
		Description: "Bitwarden-compatible password manager server. Needs an https domain.",
		Compose: `services:
  vaultwarden:
    image: vaultwarden/server:latest
    restart: unless-stopped
    environment:
      - DOMAIN=${GH_URL}
      - SIGNUPS_ALLOWED=true
      - ADMIN_TOKEN=${GH_SECRET_ADMIN}
    volumes:
      - vw-data:/data
volumes:
  vw-data:
`,
	},
	{
		// In place of MinIO, whose images were taken off Docker Hub in 2026. Port 9001 answers as
		// the S3 endpoint and serves the console; port 9000 is the S3 endpoint alone.
		ID: "rustfs", Name: "RustFS", Category: "Storage", MainService: "rustfs", Port: 9001,
		Description: "S3-compatible object storage. Its address is the S3 endpoint (path-style), with the console at /rustfs/console/. The two generated variables are the access key and the secret key.",
		Compose: `services:
  rustfs:
    image: rustfs/rustfs:latest
    restart: unless-stopped
    environment:
      - RUSTFS_ACCESS_KEY=${GH_USER_RUSTFS}
      - RUSTFS_SECRET_KEY=${GH_PASSWORD_RUSTFS}
    volumes:
      - rustfs-data:/data
volumes:
  rustfs-data:
`,
	},
	{
		ID: "wordpress", Name: "WordPress", Category: "CMS", MainService: "wordpress", Port: 80,
		Description: "WordPress with a MariaDB database.",
		Compose: `services:
  wordpress:
    image: wordpress:latest
    restart: unless-stopped
    environment:
      - WORDPRESS_DB_HOST=mariadb
      - WORDPRESS_DB_USER=${GH_USER_DB}
      - WORDPRESS_DB_PASSWORD=${GH_PASSWORD_DB}
      - WORDPRESS_DB_NAME=wordpress
    volumes:
      - wp-data:/var/www/html
    depends_on:
      mariadb:
        condition: service_healthy
  mariadb:
    image: mariadb:11
    restart: unless-stopped
    environment:
      - MARIADB_DATABASE=wordpress
      - MARIADB_USER=${GH_USER_DB}
      - MARIADB_PASSWORD=${GH_PASSWORD_DB}
      - MARIADB_ROOT_PASSWORD=${GH_PASSWORD_ROOT}
    healthcheck:
      test: ["CMD", "mariadb-admin", "ping", "-h", "127.0.0.1", "--silent"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - db-data:/var/lib/mysql
volumes:
  wp-data:
  db-data:
`,
	},
	{
		ID: "ghost", Name: "Ghost", Category: "CMS", MainService: "ghost", Port: 2368,
		Description: "Publishing platform for blogs and newsletters, with MySQL.",
		Compose: `services:
  ghost:
    image: ghost:6-alpine
    restart: unless-stopped
    environment:
      - url=${GH_URL}
      # The image listens on "::", which fails to start on a machine without IPv6. The proxy and the
      # health check reach it over IPv4.
      - server__host=0.0.0.0
      - database__client=mysql
      - database__connection__host=mysql
      - database__connection__user=root
      - database__connection__password=${GH_PASSWORD_ROOT}
      - database__connection__database=ghost
    volumes:
      - ghost-content:/var/lib/ghost/content
    depends_on:
      mysql:
        condition: service_healthy
  mysql:
    image: mysql:8.4
    restart: unless-stopped
    environment:
      - MYSQL_ROOT_PASSWORD=${GH_PASSWORD_ROOT}
      - MYSQL_DATABASE=ghost
    healthcheck:
      test: ["CMD", "mysqladmin", "ping", "-h", "127.0.0.1", "--silent"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - mysql-data:/var/lib/mysql
volumes:
  ghost-content:
  mysql-data:
`,
	},
	{
		ID: "umami", Name: "Umami", Category: "Analytics", MainService: "umami", Port: 3000,
		Description: "Privacy-friendly web analytics. Default login admin / umami — change it.",
		Compose: `services:
  umami:
    image: ghcr.io/umami-software/umami:postgresql-latest
    restart: unless-stopped
    environment:
      - DATABASE_URL=postgresql://${GH_USER_POSTGRES}:${GH_PASSWORD_POSTGRES}@postgres:5432/umami
      - APP_SECRET=${GH_SECRET_UMAMI}
    depends_on:
      postgres:
        condition: service_healthy
  postgres:
    image: postgres:17-alpine
    restart: unless-stopped
    environment:
      - POSTGRES_DB=umami
      - POSTGRES_USER=${GH_USER_POSTGRES}
      - POSTGRES_PASSWORD=${GH_PASSWORD_POSTGRES}
    healthcheck:
      test: ["CMD", "pg_isready", "-q", "-h", "127.0.0.1", "-U", "${GH_USER_POSTGRES}", "-d", "umami"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - pg-data:/var/lib/postgresql/data
volumes:
  pg-data:
`,
	},
	{
		ID: "grafana", Name: "Grafana", Category: "Monitoring", MainService: "grafana", Port: 3000,
		Description: "Dashboards and observability.",
		Compose: `services:
  grafana:
    image: grafana/grafana:latest
    restart: unless-stopped
    environment:
      - GF_SERVER_ROOT_URL=${GH_URL}
      - GF_SECURITY_ADMIN_USER=admin
      - GF_SECURITY_ADMIN_PASSWORD=${GH_PASSWORD_ADMIN}
    volumes:
      - grafana-data:/var/lib/grafana
volumes:
  grafana-data:
`,
	},
	{
		ID: "nocodb", Name: "NocoDB", Category: "Productivity", MainService: "nocodb", Port: 8080,
		Description: "Spreadsheet-style interface on top of a database.",
		Compose: `services:
  nocodb:
    image: nocodb/nocodb:latest
    restart: unless-stopped
    environment:
      - NC_DB=pg://postgres:5432?u=${GH_USER_POSTGRES}&p=${GH_PASSWORD_POSTGRES}&d=nocodb
      - NC_AUTH_JWT_SECRET=${GH_SECRET_JWT}
      - NC_PUBLIC_URL=${GH_URL}
    volumes:
      - nc-data:/usr/app/data
    depends_on:
      postgres:
        condition: service_healthy
  postgres:
    image: postgres:17-alpine
    restart: unless-stopped
    environment:
      - POSTGRES_DB=nocodb
      - POSTGRES_USER=${GH_USER_POSTGRES}
      - POSTGRES_PASSWORD=${GH_PASSWORD_POSTGRES}
    healthcheck:
      test: ["CMD", "pg_isready", "-q", "-h", "127.0.0.1", "-U", "${GH_USER_POSTGRES}", "-d", "nocodb"]
      interval: 5s
      timeout: 5s
      retries: 30
    volumes:
      - pg-data:/var/lib/postgresql/data
volumes:
  nc-data:
  pg-data:
`,
	},
	{
		ID: "plain-nginx", Name: "Static nginx", Category: "Web", MainService: "web", Port: 80,
		Description: "A bare nginx container — handy for testing domains and TLS.",
		Compose: `services:
  web:
    image: nginx:alpine
    restart: unless-stopped
`,
	},
}
