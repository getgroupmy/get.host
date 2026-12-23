package api

import (
	"fmt"
	"strings"
	"testing"
)

// Each member sees and changes only what is theirs; an administrator sees everything. Another
// member's things answer as if they did not exist.
func TestMembersReachOnlyTheirOwnProjects(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	alice, bob := h.signedIn(false), h.signedIn(false)

	// alice's project, environment, application and database
	proj := alice.do("POST", "/api/projects", map[string]string{"name": "shop"}).want(201).object()
	projID := proj["uuid"].(string)
	env := proj["environments"].([]any)[0].(map[string]any)["uuid"].(string)
	app := alice.do("POST", "/api/environments/"+env+"/resources", map[string]any{
		"kind": "application", "name": "web",
		"config": map[string]any{"source": "image", "image": "nginx:alpine", "port": 80},
	}).want(201).object()["uuid"].(string)
	db := alice.do("POST", "/api/environments/"+env+"/resources", map[string]any{
		"kind": "database", "config": map[string]any{"engine": "postgresql"},
	}).want(201).object()["uuid"].(string)
	d, err := h.st.CreateDeployment(h.resource(app).ID, "test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	h.st.FinishDeployment(d.ID, "success")
	dep := d.UUID
	alice.do("GET", "/api/deployments/"+dep, nil).want(200)
	b, err := h.st.CreateBackup(h.resource(db).ID, "dump.sql.gz")
	if err != nil {
		t.Fatal(err)
	}
	h.st.FinishBackup(b.ID, "success", "", 10)
	backup := b.UUID
	if l := alice.do("GET", "/api/resources/"+db+"/backups", nil).want(200).list(); len(l) != 1 {
		t.Fatalf("alice's backups: %v", l)
	}
	key := alice.do("POST", "/api/keys", map[string]string{"name": "alice-key"}).want(201).object()["uuid"].(string)

	// alice sees all of it
	if n := len(alice.do("GET", "/api/projects", nil).want(200).list()); n != 1 {
		t.Errorf("alice sees %d projects, want her one", n)
	}
	if n := len(alice.do("GET", "/api/resources", nil).want(200).list()); n != 2 {
		t.Errorf("alice sees %d resources, want 2", n)
	}

	// bob sees none of it, in lists …
	if l := bob.do("GET", "/api/projects", nil).want(200).list(); len(l) != 0 {
		t.Errorf("bob sees projects: %v", l)
	}
	if l := bob.do("GET", "/api/resources", nil).want(200).list(); len(l) != 0 {
		t.Errorf("bob sees resources: %v", l)
	}
	if l := bob.do("GET", "/api/keys", nil).want(200).list(); len(l) != 0 {
		t.Errorf("bob sees keys: %v", l)
	}
	ov := bob.do("GET", "/api/overview", nil).want(200).object()
	if ov["projects"] != float64(0) || ov["resources"] != float64(0) || len(ov["recent_deployments"].([]any)) != 0 {
		t.Errorf("bob's overview counts alice's things: %v", ov)
	}
	for _, a := range bob.do("GET", "/api/audit", nil).want(200).list() {
		t.Errorf("bob sees somebody else's activity: %v", a)
	}

	// … and by address: every way in answers 404
	for _, req := range []struct{ method, path string }{
		{"GET", "/api/projects/" + projID},
		{"PUT", "/api/projects/" + projID},
		{"DELETE", "/api/projects/" + projID},
		{"POST", "/api/projects/" + projID + "/environments"},
		{"GET", "/api/environments/" + env},
		{"DELETE", "/api/environments/" + env},
		{"POST", "/api/environments/" + env + "/resources"},
		{"GET", "/api/resources/" + app},
		{"PUT", "/api/resources/" + app},
		{"DELETE", "/api/resources/" + app},
		{"POST", "/api/resources/" + app + "/deploy"},
		{"POST", "/api/resources/" + app + "/stop"},
		{"POST", "/api/resources/" + app + "/restart"},
		{"GET", "/api/resources/" + app + "/logs"},
		{"GET", "/api/resources/" + app + "/env"},
		{"PUT", "/api/resources/" + app + "/env"},
		{"GET", "/api/resources/" + app + "/deployments"},
		{"GET", "/api/deployments/" + dep},
		{"POST", "/api/deployments/" + dep + "/cancel"},
		{"POST", "/api/deployments/" + dep + "/rollback"},
		{"GET", "/api/resources/" + db + "/backups"},
		{"POST", "/api/resources/" + db + "/backups"},
		{"POST", "/api/backups/" + backup + "/restore"},
		{"POST", "/api/backups/" + backup + "/download-ticket"},
		{"GET", "/api/backups/" + backup + "/download"},
		{"DELETE", "/api/backups/" + backup},
		{"DELETE", "/api/keys/" + key},
	} {
		var body any
		if req.method == "PUT" || req.method == "POST" {
			body = map[string]any{"name": "taken", "kind": "database", "config": map[string]any{"engine": "redis"}}
		}
		if r := bob.do(req.method, req.path, body); r.Code != 404 {
			t.Errorf("bob: %s %s answered %d %s", req.method, req.path, r.Code, r.Body)
		}
	}

	// nor can bob put alice's deploy key into an application of his
	mine := bob.do("POST", "/api/projects", map[string]string{"name": "bobs"}).want(201).object()
	bobEnv := mine["environments"].([]any)[0].(map[string]any)["uuid"].(string)
	var keyID float64
	for _, k := range admin.do("GET", "/api/keys", nil).want(200).list() {
		if k["uuid"] == key {
			keyID = k["id"].(float64)
		}
	}
	r := bob.do("POST", "/api/environments/"+bobEnv+"/resources", map[string]any{
		"kind": "application", "config": map[string]any{"source": "git", "git_url": "git@github.com:acme/shop.git", "git_key_id": keyID},
	})
	if r.Code != 400 || !strings.Contains(r.errorText(), "deploy key") {
		t.Errorf("bob used alice's deploy key: %d %s", r.Code, r.Body)
	}

	// what alice did stays hers, and bob's project is his
	if n := len(bob.do("GET", "/api/projects", nil).want(200).list()); n != 1 {
		t.Errorf("bob sees %d projects, want his one", n)
	}
	if len(alice.do("GET", "/api/audit", nil).want(200).list()) == 0 {
		t.Error("alice does not see her own activity")
	}

	// the administrator sees everybody's, with whose it is
	owners := map[string]string{}
	for _, p := range admin.do("GET", "/api/projects", nil).want(200).list() {
		owners[p["name"].(string)], _ = p["owner_email"].(string)
	}
	aliceEmail, _ := alice.do("GET", "/api/me", nil).want(200).object()["email"].(string)
	if owners["shop"] != aliceEmail || owners["bobs"] == "" || len(owners) != 3 {
		t.Errorf("the administrator's project list: %v", owners)
	}
	admin.do("GET", "/api/resources/"+app, nil).want(200)
	admin.do("GET", "/api/deployments/"+dep, nil).want(200)

	// an account that still owns something is not deleted, so nothing is left to nobody
	for _, u := range admin.do("GET", "/api/users", nil).want(200).list() {
		if u["email"] == aliceEmail {
			r := admin.do("DELETE", fmt.Sprintf("/api/users/%.0f", u["id"]), nil)
			if r.Code != 409 || !strings.Contains(r.errorText(), "still owns 1 projects and 1 deploy keys") {
				t.Errorf("deleting alice: %d %s", r.Code, r.Body)
			}
		}
	}
}

// Servers are for administrators. A member is told only the name of the machine it may deploy to,
// and cannot put resources anywhere else.
func TestMembersDeployOnlyToThisMachine(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	remote := admin.remoteServer("vps", "203.0.113.7", 22, "root")
	member := h.signedIn(false)

	servers := member.do("GET", "/api/servers", nil).want(200).list()
	if len(servers) != 1 || servers[0]["uuid"] != h.local.UUID {
		t.Fatalf("a member's server list: %v", servers)
	}
	for _, field := range []string{"host", "user", "key_id", "host_key", "port"} {
		if _, shown := servers[0][field]; shown {
			t.Errorf("a member is shown the server's %s", field)
		}
	}
	if ov := member.do("GET", "/api/overview", nil).want(200).object(); len(ov["servers"].([]any)) != 1 {
		t.Errorf("a member's overview lists servers: %v", ov["servers"])
	}
	for _, req := range []struct{ method, path string }{
		{"POST", "/api/servers"},
		{"GET", "/api/servers/" + remote},
		{"PUT", "/api/servers/" + remote},
		{"DELETE", "/api/servers/" + remote},
		{"POST", "/api/servers/" + remote + "/validate"},
		{"POST", "/api/servers/" + remote + "/proxy/start"},
		{"GET", "/api/servers/" + h.local.UUID + "/metrics"},
		{"POST", "/api/servers/" + h.local.UUID + "/cleanup"},
	} {
		member.do(req.method, req.path, map[string]any{}).want(403)
	}

	env := member.do("POST", "/api/projects", map[string]string{"name": "mine"}).want(201).object()["environments"].([]any)[0].(map[string]any)["uuid"].(string)
	create := func(server string) reply {
		return member.do("POST", "/api/environments/"+env+"/resources", map[string]any{
			"kind": "database", "server_uuid": server, "config": map[string]any{"engine": "redis"},
		})
	}
	if r := create(remote); r.Code != 400 {
		t.Errorf("a member put a database on another server: %d %s", r.Code, r.Body)
	}
	create(h.local.UUID).want(201)
	create("").want(201) // no server named: this machine
}

// What a member deploys stays inside its containers: no host ports or folders, no compose files of
// its own, code and images from the internet only, addresses under the wildcard domain, memory and
// CPU within the members' limits. An administrator is not held to any of it.
func TestWhatMembersMayDeploy(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	admin.do("PUT", "/api/settings", map[string]string{"wildcard_domain": "apps.example.com", SettingMemberMemory: "1g", SettingMemberCPU: "2", SettingMaxResources: "100"}).want(200)
	member := h.signedIn(false)
	env := member.do("POST", "/api/projects", map[string]string{"name": "mine"}).want(201).object()["environments"].([]any)[0].(map[string]any)["uuid"].(string)
	create := func(who *client, kind string, cfg map[string]any, extra ...string) reply {
		t.Helper()
		body := map[string]any{"kind": kind, "config": cfg}
		if len(extra) == 2 {
			body[extra[0]] = extra[1]
		}
		target := env
		if who == admin {
			target = h.env
		}
		return who.do("POST", "/api/environments/"+target+"/resources", body)
	}
	image := func(extra map[string]any) map[string]any {
		cfg := map[string]any{"source": "image", "image": "nginx:alpine", "port": 80}
		for k, v := range extra {
			cfg[k] = v
		}
		return cfg
	}
	refused := func(what, kind string, cfg map[string]any, says string) {
		t.Helper()
		r := create(member, kind, cfg)
		if r.Code != 400 || !strings.Contains(r.errorText(), says) {
			t.Errorf("%s: %d %s (want 400 saying %q)", what, r.Code, r.Body, says)
		}
	}
	git := func(url string) map[string]any { return map[string]any{"source": "git", "git_url": url} }

	refused("a port on the server", "application", image(map[string]any{"port_mappings": []string{"8080:80"}}), "ports on the server")
	refused("a folder of the server", "application", image(map[string]any{"volumes": []string{"/var/run/docker.sock:/var/run/docker.sock"}}), "folders of the server")
	refused("a compose project", "application", map[string]any{"source": "git", "git_url": "https://github.com/acme/shop.git", "build_pack": "compose"}, "compose projects")
	for _, url := range []string{"http://github.com/acme/shop.git", "https://192.168.68.1/acme/shop.git", "https://git.example.com/acme/shop.git",
		"https://github.com:8443/acme/shop.git", "file:///etc/passwd", "git@192.168.68.1:acme/shop.git", "/srv/repo"} {
		refused("repository "+url, "application", git(url), "repositories come from")
	}
	for _, img := range []string{"localhost:5000/app", "192.168.68.1:5000/app", "registry.local/app", "nas:5000/app"} {
		refused("image "+img, "application", image(map[string]any{"image": img}), "registries on the internet")
	}
	refused("more memory than members get", "application", image(map[string]any{"memory_limit": "2g"}), "memory limit for your containers is 1g")
	refused("more CPUs than members get", "application", image(map[string]any{"cpu_limit": "4"}), "CPU limit for your containers is 2")
	for _, d := range []string{"https://shop.example.org", "http://a.b.apps.example.com", "https://pr-3-shop.apps.example.com", "https://apps.example.com"} {
		refused("address "+d, "application", image(map[string]any{"domains": []string{d}}), "addresses for your apps")
	}
	refused("a database port on the server", "database", map[string]any{"engine": "postgresql", "public_port": 15432}, "port on the server")
	refused("a compose file of its own", "service", map[string]any{"compose": "services:\n  x:\n    image: alpine\n    privileged: true\n", "main_service": "x"}, "one-click service")

	// what is allowed, with the limits filled in
	for _, url := range []string{"https://github.com/acme/shop.git", "https://token@gitlab.com/acme/shop.git", "git@github.com:acme/shop.git", "ssh://git@codeberg.org/acme/shop.git"} {
		create(member, "application", git(url)).want(201)
	}
	for _, img := range []string{"nginx:alpine", "library/redis:7", "ghcr.io/acme/shop:1", "registry.gitlab.com/acme/shop"} {
		create(member, "application", image(map[string]any{"image": img})).want(201)
	}
	app := create(member, "application", image(map[string]any{"volumes": []string{"data:/data"}, "domains": []string{"https://shop.apps.example.com"}})).want(201).object()
	cfg := app["config"].(map[string]any)
	if cfg["memory_limit"] != "1g" || cfg["cpu_limit"] != "2" {
		t.Errorf("a member's app got the limits %v and %v, want the members' 1g and 2", cfg["memory_limit"], cfg["cpu_limit"])
	}
	smaller := create(member, "application", image(map[string]any{"memory_limit": "256m", "cpu_limit": "0.5"})).want(201).object()["config"].(map[string]any)
	if smaller["memory_limit"] != "256m" || smaller["cpu_limit"] != "0.5" {
		t.Errorf("smaller limits were not kept: %v", smaller)
	}
	db := create(member, "database", map[string]any{"engine": "postgresql"}).want(201).object()
	if db["config"].(map[string]any)["memory_limit"] != "1g" {
		t.Errorf("a member's database got no memory limit: %v", db["config"])
	}
	create(member, "service", map[string]any{}, "template", "uptime-kuma").want(201)

	// the same holds for a change, a template edited included
	appID := app["uuid"].(string)
	for what, change := range map[string]map[string]any{
		"a port":          {"port_mappings": []string{"80:80"}},
		"a host folder":   {"volumes": []string{"/etc:/host-etc"}},
		"another address": {"domains": []string{"https://www.getride.my"}},
		"more memory":     {"memory_limit": "8g"},
	} {
		if r := member.do("PUT", "/api/resources/"+appID, map[string]any{"config": change}); r.Code != 400 {
			t.Errorf("changing an app to %s: %d %s", what, r.Code, r.Body)
		}
	}
	kuma := ""
	for _, r := range member.do("GET", "/api/resources", nil).want(200).list() {
		if r["kind"] == "service" {
			kuma = r["uuid"].(string)
		}
	}
	if r := member.do("PUT", "/api/resources/"+kuma, map[string]any{"config": map[string]any{
		"compose": "services:\n  uptime-kuma:\n    image: louislam/uptime-kuma:2\n    network_mode: host\n",
	}}); r.Code != 400 || !strings.Contains(r.errorText(), "one-click service") {
		t.Errorf("editing a service's compose file: %d %s", r.Code, r.Body)
	}

	// another account's address is taken, without saying by what
	create(admin, "application", image(map[string]any{"domains": []string{"https://secret-project.apps.example.com"}})).want(201)
	r := create(member, "application", image(map[string]any{"domains": []string{"https://secret-project.apps.example.com"}}))
	if r.Code != 400 || !strings.Contains(r.errorText(), "already taken") || strings.Contains(string(r.Body), "application") {
		t.Errorf("a taken address: %d %s", r.Code, r.Body)
	}

	// an administrator may do all of it
	create(admin, "application", image(map[string]any{"port_mappings": []string{"8080:80"}, "volumes": []string{"/srv/data:/data"}, "memory_limit": "8g", "domains": []string{"https://anything.example.org"}})).want(201)
	create(admin, "application", git("https://git.example.com/acme/shop.git")).want(201)
	create(admin, "database", map[string]any{"engine": "redis", "public_port": 16379}).want(201)
}
