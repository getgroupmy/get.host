package api

import (
	"bytes"
	"fmt"
	"log"
	"net/http/cookiejar"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A browser sends the session cookie to everything that answers under the dashboard's host name: to
// the dashboard when a form on another website posts there, and to an application that was
// published under the same name on another port. Neither holds the key of the session, and the
// cookie counts for nothing without it — for reading as little as for changing.
func TestASessionIsItsCookieAndItsKey(t *testing.T) {
	h := newHarness(t)
	h.user("me@example.com", "correct horse", true)
	login := map[string]string{"email": "me@example.com", "password": "correct horse"}
	mine := h.client()
	in := mine.do("POST", "/api/auth/login", login).want(200).object()
	key, _ := in["session_key"].(string)
	if len(key) != 64 || key != mine.key || in["email"] != "me@example.com" || in["is_admin"] != true {
		t.Fatalf("signing in returned %v", in)
	}
	mine.do("GET", "/api/projects", nil).want(200)
	other := h.client()
	other.do("POST", "/api/auth/login", login).want(200)
	if other.key == key || len(other.key) != 64 {
		t.Fatalf("two sessions have the keys %q and %q", key, other.key)
	}

	// whoever was handed the cookie may send any header it likes
	thief := h.client().cookiesOf(mine)
	guesses := map[string]string{
		"no header":                  "",
		"the header before a key":    "1",
		"a made-up key":              strings.Repeat("0", 64),
		"a key cut short":            key[:63],
		"a key with more behind it":  key + "0",
		"the key in capital letters": strings.ToUpper(key),
		"the key of another session": other.key,
	}
	for what, guess := range guesses {
		thief.csrf, thief.key = guess != "", guess
		for _, req := range [][2]string{
			{"GET", "/api/projects"}, {"GET", "/api/me"}, {"GET", "/api/settings"}, {"POST", "/api/projects"},
			{"POST", "/api/tokens"}, {"PUT", "/api/settings"}, {"GET", "/api/backups/none/download"},
		} {
			r := thief.do(req[0], req[1], map[string]string{"name": "taken"})
			if r.Code != 401 {
				t.Errorf("%s: %s %s answered %d %s", what, req[0], req[1], r.Code, r.Body)
			}
		}
		if state := thief.do("GET", "/api/auth/state", nil).want(200).object(); state["user"] != nil || state["instance_name"] != nil {
			t.Errorf("%s: told who is signed in: %v", what, state)
		}
	}
	// the answer says what is missing, for whoever scripted against the cookie alone
	thief.csrf, thief.key = false, ""
	if r := thief.do("GET", "/api/projects", nil); !strings.Contains(r.errorText(), "API token") {
		t.Errorf("a cookie without its key is turned away with: %s", r.Body)
	}
	if r := h.client().do("GET", "/api/projects", nil); r.Code != 401 || strings.Contains(r.errorText(), "cookie") {
		t.Errorf("a request with nothing at all is turned away with: %d %s", r.Code, r.Body)
	}
	if list := mine.do("GET", "/api/projects", nil).want(200).list(); len(list) != 1 {
		t.Errorf("something was created without the key: %v", list)
	}

	// signing out takes the key, too: the cookie alone ends nothing
	thief.csrf, thief.key = true, "1"
	thief.do("POST", "/api/auth/logout", nil).want(200)
	mine.do("GET", "/api/projects", nil).want(200)

	// A site under the same domain can hand the browser a second cookie of the same name, which
	// then travels in front of the real one. The session is the cookie that the key was made for.
	mine.do("GET", "/api/projects", nil, "Cookie", sessionCookie+"=planted-by-a-neighbour").want(200)
	if me := mine.do("GET", "/api/me", nil, "Cookie", sessionCookie+"="+strings.Repeat("a", 64)).want(200).object(); me["email"] != "me@example.com" {
		t.Errorf("with a planted cookie in front: %v", me)
	}

	// with its key the session ends: cookie and key are worth nothing afterwards, wherever a copy
	// of them was kept
	kept := h.client().cookiesOf(mine)
	kept.key = key
	kept.do("GET", "/api/projects", nil).want(200)
	mine.do("POST", "/api/auth/logout", nil).want(200)
	if mine.key != "" {
		t.Error("the browser kept the key after signing out")
	}
	kept.do("GET", "/api/projects", nil).want(401)
	if state := kept.do("GET", "/api/auth/state", nil).want(200).object(); state["user"] != nil {
		t.Errorf("after signing out: %v", state)
	}
	other.do("GET", "/api/projects", nil).want(200) // the second session is not touched by any of this
}

// The key is made with a secret of the server: the same after a restart, and another one on every
// installation.
func TestSessionKeysComeFromTheServersSecret(t *testing.T) {
	a := &Server{SessionKey: []byte("one secret")}
	b := &Server{SessionKey: []byte("one secret")}
	c := &Server{SessionKey: []byte("another secret")}
	const token = "0123456789abcdef"
	if a.sessionKey(token) != b.sessionKey(token) {
		t.Error("the same secret makes different keys: browsers would have to sign in again after every restart")
	}
	if a.sessionKey(token) == c.sessionKey(token) {
		t.Error("the key does not depend on the secret")
	}
	if a.sessionKey(token) == a.sessionKey(token+"0") {
		t.Error("the key does not depend on the session")
	}
	// without a configured secret one is made up — never an empty one, which anybody could use
	d, e := &Server{}, &Server{}
	if d.sessionKey(token) != d.sessionKey(token) {
		t.Error("the made-up secret changes between requests")
	}
	if d.sessionKey(token) == e.sessionKey(token) || len(d.sessionSecret()) < 32 {
		t.Error("servers without a configured secret share one")
	}
	if key := a.sessionKey(token); len(key) != 64 || strings.Contains(key, token) {
		t.Errorf("key: %q", key)
	}
}

// The browser fetches a download by itself, with the cookie and nothing else. The dashboard asks
// for a ticket first: a link that opens one backup for a minute.
func TestBackupDownloadTickets(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	db := c.database("postgresql")["uuid"].(string)
	const dump = "-- what the database held --\n"
	var missing atomic.Bool
	var reads atomic.Int32
	h.ex.answer(func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "wc -c"):
			return fmt.Sprintln(len(dump)), nil
		case strings.HasPrefix(cmd, "[ -f ") && missing.Load():
			return "GETHOST_FILE_MISSING\n", nil
		case strings.HasPrefix(cmd, "cat "):
			reads.Add(1)
			return dump, nil
		}
		return "", nil
	})
	downloads := func() (n int) {
		for _, a := range c.do("GET", "/api/audit", nil).want(200).list() {
			if a["action"] == "download backup" {
				n++
			}
		}
		return n
	}
	backup := func() string {
		t.Helper()
		id := c.do("POST", "/api/resources/"+db+"/backups", nil).want(202).object()["uuid"].(string)
		until(t, "the backup to finish", func() bool {
			for _, b := range c.do("GET", "/api/resources/"+db+"/backups", nil).want(200).list() {
				if b["uuid"] == id {
					return b["status"] == "success"
				}
			}
			return false
		})
		return id
	}
	first, second := backup(), backup()
	ticket := func(who *client, id string) string {
		t.Helper()
		link, _ := who.do("POST", "/api/backups/"+id+"/download-ticket", nil).want(201).object()["url"].(string)
		if !strings.HasPrefix(link, "/api/backups/"+id+"/download?ticket=") || len(link) < len("/api/backups/"+id+"/download?ticket=")+40 {
			t.Fatalf("ticket: %q", link)
		}
		return link
	}

	// what the browser sends when it follows a link: the cookie, no header
	browser := h.client().cookiesOf(c)
	browser.csrf = false
	browser.do("GET", "/api/backups/"+first+"/download", nil).want(401)
	browser.do("POST", "/api/backups/"+first+"/download-ticket", nil).want(401) // a ticket is asked for like everything else
	h.client().do("POST", "/api/backups/"+first+"/download-ticket", nil).want(401)

	link := ticket(c, first)
	got := browser.do("GET", link, nil).want(200)
	if string(got.Body) != dump || !strings.Contains(got.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("download with a ticket: %q %v", got.Body, got.Header)
	}
	// Within its minute the link works again. One download is not always one request: some browsers
	// ask a second time once the user has agreed to it, and download managers fetch the file themselves …
	if again := browser.do("GET", link, nil).want(200); string(again.Body) != dump {
		t.Errorf("the second request of a download: %q", again.Body)
	}
	// … after a look at it, for which no file is read and which is no download
	readBefore, downloadsBefore := reads.Load(), downloads()
	head := browser.do("HEAD", link, nil).want(200)
	if len(head.Body) != 0 || head.Header.Get("Content-Length") != strconv.Itoa(len(dump)) || !strings.Contains(head.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("a look at the download: %q %v", head.Body, head.Header)
	}
	if reads.Load() != readBefore || downloads() != downloadsBefore {
		t.Errorf("a look at the download read the file (%d times) or was recorded as a download (%d times)", reads.Load()-readBefore, downloads()-downloadsBefore)
	}
	browser.do("GET", link, nil).want(200)
	// the ticket is all it takes: no cookie either
	nobody := h.client()
	nobody.csrf = false
	nobody.do("GET", ticket(c, first), nil).want(200)

	// it opens the backup it was made for, and no other
	link = ticket(c, first)
	elsewhere := strings.Replace(link, first, second, 1)
	nobody.do("GET", elsewhere, nil).want(403)
	nobody.do("HEAD", elsewhere, nil).want(403)
	nobody.do("GET", link, nil).want(200)
	nobody.do("GET", "/api/backups/"+first+"/download?ticket="+strings.Repeat("0", 48), nil).want(403)
	nobody.do("GET", "/api/backups/"+first+"/download?ticket=", nil).want(401) // no ticket at all
	// a link is followed, nothing else
	if r := nobody.do("POST", link, nil); r.Code < 400 {
		t.Errorf("a ticket was taken for something else than a download: %d %s", r.Code, r.Body)
	}

	// it is good for a minute
	ticketTTL = -time.Second
	link = ticket(c, first)
	ticketTTL = time.Minute
	if r := nobody.do("GET", link, nil); r.Code != 403 || !strings.Contains(r.errorText(), "older than a minute") {
		t.Errorf("a link that ran out: %d %s", r.Code, r.Body)
	}
	nobody.do("HEAD", link, nil).want(403)

	// a member gets no ticket for a backup of somebody else's database
	h.signedIn(false).do("POST", "/api/backups/"+second+"/download-ticket", nil).want(404)

	// it is whose it was: the download is recorded under that name, and an account that has been
	// removed meanwhile downloads nothing
	member := h.signedIn(true)
	link = ticket(member, second)
	memberEmail, _ := member.do("GET", "/api/me", nil).want(200).object()["email"].(string)
	nobody.do("GET", link, nil).want(200)
	recorded := false
	for _, a := range c.do("GET", "/api/audit", nil).want(200).list() {
		recorded = recorded || a["action"] == "download backup" && a["user_email"] == memberEmail
	}
	if !recorded || memberEmail == "" {
		t.Errorf("the download with the ticket of %q is not in the activity log", memberEmail)
	}
	link = ticket(member, second)
	for _, u := range c.do("GET", "/api/users", nil).want(200).list() {
		if u["email"] == memberEmail {
			c.do("DELETE", fmt.Sprintf("/api/users/%.0f", u["id"]), nil).want(200)
		}
	}
	nobody.do("GET", link, nil).want(403)

	// without a file there is no ticket: the dashboard says so, not a page of the browser
	missing.Store(true)
	c.do("POST", "/api/backups/"+first+"/download-ticket", nil).want(404)
	c.do("POST", "/api/backups/no-such-backup/download-ticket", nil).want(404)
	missing.Store(false)

	// scripts need none of this: a token downloads directly
	tok, _ := c.do("POST", "/api/tokens", map[string]string{"name": "backup-fetcher"}).want(201).object()["token"].(string)
	script := h.client()
	script.csrf, script.token = false, tok
	if got := script.do("GET", "/api/backups/"+first+"/download", nil).want(200); string(got.Body) != dump {
		t.Errorf("download with a token: %q", got.Body)
	}
}

// Links that are open do not pile up.
func TestOpenTicketsAreBounded(t *testing.T) {
	var box ticketBox
	var one string
	for i := 0; i < maxTickets; i++ {
		if one = box.issue("backup", 7); one == "" {
			t.Fatalf("ticket %d was refused", i+1)
		}
	}
	if box.issue("backup", 7) != "" {
		t.Fatalf("more than %d tickets are open", maxTickets)
	}
	for i := 0; i < 2; i++ { // within its minute, as often as it is asked for
		if whose, valid := box.holder(one, "backup"); !valid || whose != 7 {
			t.Fatalf("an open ticket does not work (request %d): %d %v", i+1, whose, valid)
		}
	}
	if _, valid := box.holder(one, "another-backup"); valid {
		t.Fatal("a ticket opens another backup than its own")
	}
	if _, valid := box.holder(one+"0", "backup"); valid {
		t.Fatal("a ticket that nobody was given works")
	}
	// those that ran out work no longer, and make room
	for k, tk := range box.waiting {
		tk.expires = time.Now().Add(-time.Second)
		box.waiting[k] = tk
	}
	if _, valid := box.holder(one, "backup"); valid {
		t.Fatal("a ticket works after its minute")
	}
	if box.issue("backup", 7) == "" || len(box.waiting) != 1 {
		t.Fatalf("tickets that ran out still take up room: %d open", len(box.waiting))
	}
}

// A browser keeps cookies per host name, whatever the scheme and the port, and the key of a session
// stays with one address. Opened at two addresses under one name, the dashboard holds two sessions:
// each has a cookie of its own, so that signing in at one does not end the other — and so that the
// address without HTTPS can sign in at all while the one with HTTPS is signed in (a browser lets a
// page that was loaded without HTTPS not replace a cookie that was set with it).
func TestEveryAddressOfTheDashboardHasItsOwnSession(t *testing.T) {
	h := newHarness(t)
	h.user("me@example.com", "correct horse", true)
	login := map[string]string{"email": "me@example.com", "password": "correct horse"}
	type address struct {
		what, host, cookie string
		https              bool
		key, token         string
	}
	at := []*address{
		{what: "directly", host: "mac-mini.local:8000", cookie: "gethost_session_8000"},
		{what: "through the proxy", host: "mac-mini.local", cookie: "gethost_session"},
		{what: "through the proxy with HTTPS", host: "mac-mini.local", https: true, cookie: "gethost_session_tls"},
		{what: "through the proxy with HTTPS on a port of its own", host: "mac-mini.local:8443", https: true, cookie: "gethost_session_8443_tls"},
	}
	// one browser: every cookie it holds for the name goes out with every request
	browser := h.client()
	request := func(a *address, method, path string, body any) reply {
		t.Helper()
		headers := []string{"Host", a.host}
		if a.https {
			headers = append(headers, "X-Forwarded-Proto", "https")
		}
		for _, other := range at {
			if other.token != "" {
				headers = append(headers, "Cookie", other.cookie+"="+other.token)
			}
		}
		browser.http.Jar, _ = cookiejar.New(nil) // the cookies are kept here, by name
		return browser.do(method, path, body, headers...)
	}
	setCookie := func(r reply, name string) (value string, secure, found bool) {
		for _, line := range r.Header.Values("Set-Cookie") {
			if strings.HasPrefix(line, name+"=") {
				value, _, _ = strings.Cut(strings.TrimPrefix(line, name+"="), ";")
				return value, strings.Contains(line, "; Secure"), true
			}
		}
		return "", false, false
	}
	for _, a := range at {
		r := request(a, "POST", "/api/auth/login", login).want(200)
		token, secure, found := setCookie(r, a.cookie)
		if !found || len(token) != 64 || secure != a.https || len(r.Header.Values("Set-Cookie")) > 2 {
			t.Fatalf("%s: signing in set %q", a.what, r.Header.Values("Set-Cookie"))
		}
		a.token, a.key = token, browser.key
	}
	// every one of them is signed in, each with its own key
	seen := map[string]string{}
	for _, a := range at {
		if other, twice := seen[a.key]; twice || len(a.key) != 64 {
			t.Errorf("%s has the key %q, like %q", a.what, a.key, other)
		}
		seen[a.key] = a.what
		browser.key = a.key
		if me := request(a, "GET", "/api/me", nil).want(200).object(); me["email"] != "me@example.com" {
			t.Errorf("%s: %v", a.what, me)
		}
	}
	// a key is the key of one address: with it, the cookies of the others open nothing
	browser.key = at[0].key
	at[0].token, at[1].token = at[1].token, at[0].token
	request(at[0], "GET", "/api/me", nil).want(200) // the session is the cookie that fits the key, under whatever name it travels
	at[0].token, at[1].token = at[1].token, at[0].token
	kept := at[0].token
	at[0].token = ""
	request(at[0], "GET", "/api/me", nil).want(401)
	at[0].token = kept

	// signing out at one address ends its session and takes its cookie; the others go on
	browser.key = at[2].key
	out := request(at[2], "POST", "/api/auth/logout", nil).want(200)
	if value, _, found := setCookie(out, at[2].cookie); !found || value != "" || len(out.Header.Values("Set-Cookie")) != 1 {
		t.Errorf("signing out set %q", out.Header.Values("Set-Cookie"))
	}
	browser.key = at[2].key
	request(at[2], "GET", "/api/me", nil).want(401)
	for _, a := range []*address{at[0], at[1], at[3]} {
		browser.key = a.key
		request(a, "GET", "/api/me", nil).want(200)
	}
}

// An installation from before the rule may hold an application under the dashboard's host name.
// Its settings can still be saved — the page sends all of them with every save —, the log says at
// the start what shares the name, and the application leaves the name with its next change.
func TestDashboardNameSharedFromBeforeTheRule(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	app := c.imageApp("blog", "paas.example.com/blog").want(201).object()["uuid"].(string)
	c.imageApp("shop", "shop.example.com").want(201)
	if err := h.st.SetSetting("instance_domain", "https://paas.example.com"); err != nil { // as it was saved then
		t.Fatal(err)
	}
	said := func() string {
		var buf bytes.Buffer
		log.SetOutput(&buf)
		defer log.SetOutput(os.Stderr)
		h.api.LogSharedDashboardName()
		return buf.String()
	}
	if got := said(); !strings.Contains(got, "WARNING: the application “blog” has the address https://paas.example.com/blog, under the host name of the dashboard (paas.example.com)") ||
		strings.Contains(got, "shop") || strings.Count(got, "WARNING") != 1 {
		t.Errorf("the log at the start: %q", got)
	}

	for _, same := range []string{"https://paas.example.com", "paas.example.com", "https://PaaS.Example.com/", "http://paas.example.com"} {
		c.do("PUT", "/api/settings", map[string]string{"instance_domain": same, "instance_name": "Mini"}).want(200)
	}
	if got := c.do("GET", "/api/settings", nil).want(200).object(); got["instance_name"] != "Mini" || got["instance_domain"] != "http://paas.example.com" {
		t.Errorf("settings after saving: %v", got)
	}
	// a name that the dashboard does not have yet is looked at as ever
	if r := c.do("PUT", "/api/settings", map[string]string{"instance_domain": "shop.example.com"}); r.Code != 400 || !strings.Contains(r.errorText(), "nothing else uses") {
		t.Errorf("the dashboard moved to a name that is taken: %d %s", r.Code, r.Body)
	}
	// the application is told what is wrong with its address, and can leave it
	if r := c.do("PUT", "/api/resources/"+app, map[string]any{"config": map[string]any{"port": 8080}}); r.Code != 400 || !strings.Contains(r.errorText(), "dashboard") {
		t.Errorf("a change that keeps the shared name: %d %s", r.Code, r.Body)
	}
	c.do("PUT", "/api/resources/"+app, map[string]any{"config": map[string]any{"port": 8080, "domains": []string{"blog.example.com"}}}).want(200)
	if got := said(); got != "" {
		t.Errorf("the log at the start, with nothing under the dashboard's name: %q", got)
	}
}

// To a browser, everything under one host name belongs together, whatever the port and the path: a
// page that an application serves there could use the dashboard as whoever is signed in. So the
// dashboard shares its name with nothing, on any server.
func TestNothingSharesTheDashboardsHostName(t *testing.T) {
	h := newHarness(t)
	c := h.signedIn(true)
	c.do("PUT", "/api/settings", map[string]string{"instance_domain": "Deploy.Example.com"}).want(200)
	remote := c.remoteServer("vps", "203.0.113.7", 22, "root")
	create := func(name, server string, domains ...string) reply {
		body := map[string]any{
			"kind": "application", "name": name,
			"config": map[string]any{"source": "image", "image": "nginx:alpine", "port": 80, "domains": domains},
		}
		if server != "" {
			body["server_uuid"] = server
		}
		return c.do("POST", "/api/environments/"+h.env+"/resources", body)
	}
	for _, d := range []string{
		"deploy.example.com", "deploy.example.com/blog", "http://deploy.example.com/blog", "https://DEPLOY.example.com/a/b",
		"http://deploy.example.com:8080", "https://deploy.example.com:8443/files",
	} {
		for _, server := range []string{"", remote} {
			if r := create("blog", server, "blog.example.com", d); r.Code != 400 || !strings.Contains(r.errorText(), "dashboard") {
				t.Errorf("%s was given to an application (server %q): %d %s", d, server, r.Code, r.Body)
			}
		}
	}
	// a service from a compose file is held to the same
	svc := c.do("POST", "/api/environments/"+h.env+"/resources", map[string]any{
		"kind": "service", "name": "wiki",
		"config": map[string]any{
			"compose": "services:\n  web:\n    image: nginx:alpine\n", "main_service": "web", "port": 80,
			"domains": []string{"deploy.example.com/wiki"},
		},
	})
	if svc.Code != 400 || !strings.Contains(svc.errorText(), "dashboard") {
		t.Errorf("a path of the dashboard's name was given to a service: %d %s", svc.Code, svc.Body)
	}

	// names next to it are free
	app := create("blog", "", "blog.example.com", "www.deploy.example.com", "deploy.example.com.example.org").want(201).object()["uuid"].(string)
	// … and an application cannot move under the dashboard's name later
	change := func(domains ...string) reply {
		return c.do("PUT", "/api/resources/"+app, map[string]any{"config": map[string]any{"domains": domains}})
	}
	if r := change("blog.example.com", "deploy.example.com/blog"); r.Code != 400 || !strings.Contains(r.errorText(), "dashboard") {
		t.Errorf("an application moved under the dashboard's name: %d %s", r.Code, r.Body)
	}
	change("blog.example.com/news", "shop.example.com:8443/x").want(200)

	// the other way round: the dashboard cannot take a name that something answers under, whatever
	// the path, the port or the server
	onRemote := create("api", remote, "api.example.net/v1").want(201).object()["uuid"].(string)
	for _, d := range []string{"blog.example.com", "https://shop.example.com", "api.example.net", "API.example.net"} {
		if r := c.do("PUT", "/api/settings", map[string]string{"instance_domain": d}); r.Code != 400 || !strings.Contains(r.errorText(), "nothing else uses") {
			t.Errorf("the dashboard was given %s, where an application answers: %d %s", d, r.Code, r.Body)
		}
	}
	if got := c.do("GET", "/api/settings", nil).want(200).object()["instance_domain"]; got != "https://deploy.example.com" {
		t.Errorf("the dashboard's domain after the refused changes: %v", got)
	}
	// once the application has left the name, the dashboard can have it
	c.do("DELETE", "/api/resources/"+onRemote, nil).want(200)
	until(t, "the application to be gone", func() bool { return c.do("GET", "/api/resources/"+onRemote, nil).Code == 404 })
	c.do("PUT", "/api/settings", map[string]string{"instance_domain": "api.example.net"}).want(200)
	// … and without a dashboard domain nothing is reserved
	c.do("PUT", "/api/settings", map[string]string{"instance_domain": ""}).want(200)
	create("old-name", "", "deploy.example.com/blog").want(201)
}
