package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// RouteLabels returns the labels that make the proxy send requests for the given domains to a
// resource: its routes (TraefikLabels) and the instance's route key.
//
// The proxy takes its routes from container labels, and a container also has the labels of its
// image. Whoever writes an image — or a Dockerfile in a repository — could so add routes of their
// own: for the address of another application, or of the dashboard. That is why the proxy looks
// only at containers that carry the key (a value that exists once per installation and is shown
// nowhere), and why GET.host gives the key only to containers whose image brings no proxy labels
// (ProxyLabels).
func RouteLabels(key, uuid string, domains []string, port int) []string {
	routes := TraefikLabels(uuid, domains, port)
	if len(routes) == 0 {
		return nil
	}
	return append([]string{LabelRoute + "=" + key}, routes...)
}

// ProxyLabels returns the names of the labels in a set that are addressed to the proxy, sorted.
// The proxy does not mind how they are capitalised.
func ProxyLabels(labels map[string]string) []string {
	var found []string
	for k := range labels {
		if l := strings.ToLower(k); l == "traefik" || strings.HasPrefix(l, "traefik.") {
			found = append(found, k)
		}
	}
	sort.Strings(found)
	return found
}

// TraefikLabels builds the routing labels for a resource exposed on the given domains; port is the
// container port.
//
// Requests are sent to the resource's live name (LiveAlias), not to the address of one container:
// Docker's own name service knows at every moment which containers answer to it, so replacing a
// container never leaves the proxy with a stale address.
//
// Every router, service and middleware is named after the resource and a fingerprint of what the
// labels define. The proxy drops a name that two running containers define differently — with
// everything that uses it. During a deployment the old and the new container run side by side: with
// unchanged settings they define the same names identically, with changed settings different names.
func TraefikLabels(uuid string, domains []string, port int) []string {
	if len(domains) == 0 {
		return nil
	}
	sum := sha256.Sum256([]byte(strings.Join(routing("", uuid, domains, port), "\n")))
	return routing(ContainerName(uuid)+"-"+hex.EncodeToString(sum[:4]), uuid, domains, port)
}

func routing(name, uuid string, domains []string, port int) []string {
	gzip, retry := name+"-gzip", name+"-retry"
	labels := []string{
		"traefik.enable=true",
		// never buffer server-sent events
		"traefik.http.middlewares." + gzip + ".compress.excludedcontenttypes=text/event-stream",
		// a container that is being replaced may refuse a connection: try again
		"traefik.http.middlewares." + retry + ".retry.attempts=3",
		"traefik.http.middlewares." + retry + ".retry.initialinterval=100ms",
		fmt.Sprintf("traefik.http.services.%s.loadbalancer.server.url=http://%s:%d", name, LiveAlias(uuid), port),
	}
	redirects := map[string]bool{}
	for i, d := range domains {
		u, err := url.Parse(d)
		if err != nil || u.Hostname() == "" {
			continue
		}
		rule := fmt.Sprintf("Host(`%s`)", u.Hostname())
		path := strings.TrimRight(u.Path, "/")
		mws := []string{retry, gzip}
		if path != "" {
			rule += fmt.Sprintf(" && PathPrefix(`%s`)", path)
			strip := fmt.Sprintf("%s-strip-%d", name, i)
			labels = append(labels, fmt.Sprintf("traefik.http.middlewares.%s.stripprefix.prefixes=%s", strip, path))
			mws = append(mws, strip)
		}
		r := fmt.Sprintf("%s-%d", name, i)
		if u.Scheme == "https" {
			// Traefik redirects to port 443 unless told otherwise: a domain that names its port keeps it
			redirect := name + "-redirect"
			if p := u.Port(); p != "" && p != "443" {
				redirect += "-" + p
			}
			if !redirects[redirect] {
				redirects[redirect] = true
				labels = append(labels,
					"traefik.http.middlewares."+redirect+".redirectscheme.scheme=https",
					"traefik.http.middlewares."+redirect+".redirectscheme.permanent=true")
				if p := u.Port(); p != "" && p != "443" {
					labels = append(labels, "traefik.http.middlewares."+redirect+".redirectscheme.port="+p)
				}
			}
			labels = append(labels,
				fmt.Sprintf("traefik.http.routers.%s-http.rule=%s", r, rule),
				fmt.Sprintf("traefik.http.routers.%s-http.entrypoints=http", r),
				fmt.Sprintf("traefik.http.routers.%s-http.middlewares=%s", r, redirect),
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

// RoutedPort returns the container port that the routing labels of a container send requests to,
// or 0 if it has none. It also reads the labels of containers started before the live name existed.
func RoutedPort(labels map[string]string) int {
	for k, v := range labels {
		if !strings.HasPrefix(k, "traefik.http.services.") {
			continue
		}
		switch {
		case strings.HasSuffix(k, ".loadbalancer.server.port"):
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		case strings.HasSuffix(k, ".loadbalancer.server.url"):
			if u, err := url.Parse(v); err == nil {
				if n, err := strconv.Atoi(u.Port()); err == nil {
					return n
				}
			}
		}
	}
	return 0
}
