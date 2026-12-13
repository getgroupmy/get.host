package docker

import (
	"fmt"
	"net/url"
	"strings"
)

// TraefikLabels builds the routing labels for a resource exposed on the given domains.
// name is a unique router prefix (normally gh-<uuid>), port the container port.
func TraefikLabels(name string, domains []string, port int) []string {
	if len(domains) == 0 {
		return nil
	}
	labels := []string{
		"traefik.enable=true",
		"traefik.docker.network=" + Network,
		"traefik.http.middlewares.gh-redirect-https.redirectscheme.scheme=https",
		"traefik.http.middlewares.gh-gzip.compress=true",
		// retries let Traefik fail over to the new container while the old one is being replaced
		"traefik.http.middlewares.gh-retry.retry.attempts=3",
		"traefik.http.middlewares.gh-retry.retry.initialinterval=100ms",
		fmt.Sprintf("traefik.http.services.%s.loadbalancer.server.port=%d", name, port),
	}
	for i, d := range domains {
		u, err := url.Parse(d)
		if err != nil {
			continue
		}
		rule := fmt.Sprintf("Host(`%s`)", u.Hostname())
		path := strings.TrimRight(u.Path, "/")
		mws := []string{"gh-retry", "gh-gzip"}
		if path != "" {
			rule += fmt.Sprintf(" && PathPrefix(`%s`)", path)
			strip := fmt.Sprintf("%s-strip-%d", name, i)
			labels = append(labels, fmt.Sprintf("traefik.http.middlewares.%s.stripprefix.prefixes=%s", strip, path))
			mws = append(mws, strip)
		}
		r := fmt.Sprintf("%s-%d", name, i)
		if u.Scheme == "https" {
			labels = append(labels,
				fmt.Sprintf("traefik.http.routers.%s-http.rule=%s", r, rule),
				fmt.Sprintf("traefik.http.routers.%s-http.entrypoints=http", r),
				fmt.Sprintf("traefik.http.routers.%s-http.middlewares=gh-redirect-https", r),
				fmt.Sprintf("traefik.http.routers.%s-http.service=%s", r, name),
				fmt.Sprintf("traefik.http.routers.%s.rule=%s", r, rule),
				fmt.Sprintf("traefik.http.routers.%s.entrypoints=https", r),
				fmt.Sprintf("traefik.http.routers.%s.tls=true", r),
				fmt.Sprintf("traefik.http.routers.%s.tls.certresolver=letsencrypt", r),
				fmt.Sprintf("traefik.http.routers.%s.middlewares=%s", r, strings.Join(mws, ",")),
				fmt.Sprintf("traefik.http.routers.%s.service=%s", r, name),
			)
		} else {
			labels = append(labels,
				fmt.Sprintf("traefik.http.routers.%s.rule=%s", r, rule),
				fmt.Sprintf("traefik.http.routers.%s.entrypoints=http", r),
				fmt.Sprintf("traefik.http.routers.%s.middlewares=%s", r, strings.Join(mws, ",")),
				fmt.Sprintf("traefik.http.routers.%s.service=%s", r, name),
			)
		}
	}
	return labels
}
