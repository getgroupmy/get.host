package api

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/getgroupmy/get.host/internal/mail"
	"golang.org/x/crypto/bcrypt"
)

// mailbox catches what GET.host emails.
type mailbox struct {
	mu   sync.Mutex
	sent []mail.Message
	fail error
}

func (m *mailbox) send(_ context.Context, _ mail.Config, msg mail.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	m.sent = append(m.sent, msg)
	return nil
}

func (m *mailbox) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

var reVerifyLink = regexp.MustCompile(`(\S+)/#/verify/([0-9a-f]+)`)

// last returns the address and token of the newest confirmation link sent to an address.
func (m *mailbox) last(t *testing.T, to string) (base, token string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.sent) - 1; i >= 0; i-- {
		if m.sent[i].To == to {
			if l := reVerifyLink.FindStringSubmatch(m.sent[i].Body); l != nil {
				return l[1], l[2]
			}
		}
	}
	t.Fatalf("no confirmation link was sent to %s", to)
	return "", ""
}

// openSignup sets up what sign-up needs and opens it.
func openSignup(t *testing.T, h *harness) (*client, *mailbox) {
	t.Helper()
	box := &mailbox{}
	h.api.SendMail = box.send
	admin := h.signedIn(true)
	admin.do("PUT", "/api/settings", map[string]string{
		"smtp_host": "smtp.example.com", "smtp_port": "587", "smtp_user": "resend", "smtp_password": "mail-secret",
		"smtp_from": "GET.host <noreply@example.com>", "instance_domain": "https://deploy.example.com",
		"wildcard_domain": "apps.example.com", SettingSignup: "open",
	}).want(200)
	return admin, box
}

func signup(c *client, email string, extra ...string) reply {
	body := map[string]string{"email": email, "password": "a-fine-password"}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i]] = extra[i+1]
	}
	return c.do("POST", "/api/auth/signup", body)
}

func TestSignupIsClosedUntilOpened(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	if st := h.client().do("GET", "/api/auth/state", nil).want(200).object(); st["signup_open"] != false {
		t.Errorf("a fresh instance says sign-up is open: %v", st)
	}
	signup(h.client(), "ana@example.org").want(403)

	// it cannot be opened without what it needs, and says what that is
	r := admin.do("PUT", "/api/settings", map[string]string{SettingSignup: "open"})
	for _, want := range []string{"mail server", "dashboard domain", "wildcard domain"} {
		if r.Code != 400 || !strings.Contains(r.errorText(), want) {
			t.Errorf("opening sign-up without %s: %d %s", want, r.Code, r.Body)
		}
	}
	h.signedIn(false).do("PUT", "/api/settings", map[string]string{SettingSignup: "open"}).want(403)
}

func TestSignupConfirmAndSignIn(t *testing.T) {
	h := newHarness(t)
	admin, box := openSignup(t, h)
	st := h.client().do("GET", "/api/auth/state", nil).want(200).object()
	if st["signup_open"] != true {
		t.Fatalf("sign-up is not open: %v", st)
	}

	// someone signs up — through a name a stranger chose: the link still points at the dashboard's domain
	visitor := h.client()
	r := signup(visitor, "Ana@Example.org", "Host", "evil.example")
	if r.Code != 200 || !strings.Contains(r.object()["message"].(string), "Check your email") {
		t.Fatalf("sign-up: %d %s", r.Code, r.Body)
	}
	base, token := box.last(t, "ana@example.org")
	if base != "https://deploy.example.com" {
		t.Errorf("the link points at %q, want the dashboard's own domain", base)
	}

	// not confirmed: no way in, and a new link is sent
	sent := box.count()
	login := visitor.do("POST", "/api/auth/login", map[string]string{"email": "ana@example.org", "password": "a-fine-password"})
	if login.Code != 403 || !strings.Contains(login.errorText(), "confirm your email") || box.count() != sent+1 {
		t.Errorf("signing in unconfirmed: %d %s (%d emails, had %d)", login.Code, login.Body, box.count(), sent)
	}
	if visitor.do("POST", "/api/auth/verify", map[string]string{"token": token}).Code != 400 {
		t.Error("the link sent before the newest one still works")
	}
	_, token = box.last(t, "ana@example.org")

	// the link signs in, once
	session := visitor.do("POST", "/api/auth/verify", map[string]string{"token": token}).want(200).object()
	if session["session_key"] == "" || session["is_admin"] != false || session["verified"] != true {
		t.Errorf("confirming: %v", session)
	}
	visitor.key = session["session_key"].(string)
	visitor.do("POST", "/api/projects", map[string]string{"name": "anas"}).want(201)
	h.client().do("POST", "/api/auth/verify", map[string]string{"token": token}).want(400)
	h.client().do("POST", "/api/auth/login", map[string]string{"email": "ana@example.org", "password": "a-fine-password"}).want(200)

	// signing up with an address that has an account tells nothing, and makes nothing
	users := len(admin.do("GET", "/api/users", nil).want(200).list())
	signup(h.client(), "ana@example.org").want(200)
	if n := len(admin.do("GET", "/api/users", nil).want(200).list()); n != users {
		t.Errorf("a second account for the same address: %d accounts, had %d", n, users)
	}
}

func TestSignupGuards(t *testing.T) {
	h := newHarness(t)
	admin, box := openSignup(t, h)

	// Turnstile, once its keys are set
	var asked []string
	h.api.VerifyHuman = func(_ context.Context, secret, token, _ string) (bool, error) {
		asked = append(asked, secret+"/"+token)
		return token == "a-person", nil
	}
	admin.do("PUT", "/api/settings", map[string]string{"turnstile_site_key": "site-key", "turnstile_secret": "turnstile-secret"}).want(200)
	if st := h.client().do("GET", "/api/auth/state", nil).object(); st["turnstile_site_key"] != "site-key" {
		t.Errorf("the page is not given the site key: %v", st)
	}
	signup(h.client(), "bot@example.org").want(400)
	signup(h.client(), "bot@example.org", "turnstile", "a-script").want(400)
	signup(h.client(), "person@example.org", "turnstile", "a-person").want(200)
	if len(asked) != 2 || asked[0] != "turnstile-secret/a-script" {
		t.Errorf("Turnstile was asked: %v (an empty token is refused without asking)", asked)
	}

	// a few sign-ups an hour from one address
	h.api.VerifyHuman = func(context.Context, string, string, string) (bool, error) { return true, nil }
	for i := 0; i < signupMaxPerClient-1; i++ { // the person above counted
		signup(h.client(), fmt.Sprintf("many%d@example.org", i), "turnstile", "x").want(200)
	}
	signup(h.client(), "one-more@example.org", "turnstile", "x").want(429)

	// a confirmation that cannot be sent leaves no account behind
	h.api.signups = rateLimiter{}
	box.fail = fmt.Errorf("mail server down")
	signup(h.client(), "unlucky@example.org", "turnstile", "x").want(502)
	box.fail = nil
	signup(h.client(), "unlucky@example.org", "turnstile", "x").want(200)
	box.last(t, "unlucky@example.org")
}

func TestSecretSettingsAreWriteOnly(t *testing.T) {
	h := newHarness(t)
	admin, _ := openSignup(t, h)
	shown := admin.do("GET", "/api/settings", nil).want(200).object()
	if shown["smtp_password"] != secretMask || shown["smtp_user"] != "resend" {
		t.Errorf("an administrator is shown: %v", shown)
	}
	// the page sends every setting back with each save: the mask keeps the password
	shown[SettingMaxResources] = "7"
	out := map[string]string{}
	for k, v := range shown {
		if k != "lan_ip" {
			out[k] = fmt.Sprint(v)
		}
	}
	admin.do("PUT", "/api/settings", out).want(200)
	if got := h.st.Setting("smtp_password", ""); got != "mail-secret" {
		t.Errorf("saving the page changed the password to %q", got)
	}
	for k, v := range h.signedIn(false).do("GET", "/api/settings", nil).want(200).object() {
		if memberHidden[k] && v != "" {
			t.Errorf("a member is shown %s: %v", k, v)
		}
	}
}

// A suspended account is signed out and kept out, by password and by API token, and its resources
// stop; let in again, it signs in as before.
func TestSuspendedAccounts(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	member := h.signedIn(false)
	tok := member.do("POST", "/api/tokens", map[string]string{"name": "ci"}).want(201).object()["token"].(string)
	script := h.client()
	script.csrf, script.token = false, tok
	script.do("GET", "/api/projects", nil).want(200)
	email := member.do("GET", "/api/me", nil).want(200).object()["email"].(string)
	h.st.UpdatePassword(h.userID(email), mustHash(t, "member-password"))
	var id float64
	for _, u := range admin.do("GET", "/api/users", nil).want(200).list() {
		if u["email"] == email {
			id = u["id"].(float64)
		}
	}
	path := fmt.Sprintf("/api/users/%.0f/suspended", id)
	member.do("PUT", path, map[string]bool{"suspended": true}).want(403)
	admin.do("PUT", path, map[string]bool{"suspended": true}).want(200)
	member.do("GET", "/api/projects", nil).want(401)
	script.do("GET", "/api/projects", nil).want(401)
	if r := h.client().do("POST", "/api/auth/login", map[string]string{"email": email, "password": "member-password"}); r.Code != 403 || !strings.Contains(r.errorText(), "suspended") {
		t.Errorf("a suspended account signs in: %d %s", r.Code, r.Body)
	}
	admin.do("PUT", path, map[string]bool{"suspended": false}).want(200)
	h.client().do("POST", "/api/auth/login", map[string]string{"email": email, "password": "member-password"}).want(200)
	script.do("GET", "/api/projects", nil).want(200)

	// administrators are not suspended
	adminID := h.userID(admin.do("GET", "/api/me", nil).object()["email"].(string))
	h.signedIn(true).do("PUT", fmt.Sprintf("/api/users/%d/suspended", adminID), map[string]bool{"suspended": true}).want(400)
}

// A member has at most as many resources as an administrator allows; previews do not count.
func TestMembersQuota(t *testing.T) {
	h := newHarness(t)
	admin := h.signedIn(true)
	admin.do("PUT", "/api/settings", map[string]string{SettingMaxResources: "2"}).want(200)
	member := h.signedIn(false)
	env := member.do("POST", "/api/projects", map[string]string{"name": "mine"}).want(201).object()["environments"].([]any)[0].(map[string]any)["uuid"].(string)
	db := func() reply {
		return member.do("POST", "/api/environments/"+env+"/resources", map[string]any{"kind": "database", "config": map[string]any{"engine": "redis"}})
	}
	db().want(201)
	db().want(201)
	if r := db(); r.Code != 400 || !strings.Contains(r.errorText(), "can have 2") {
		t.Errorf("a third resource: %d %s", r.Code, r.Body)
	}
	// administrators have no such limit
	for i := 0; i < 3; i++ {
		admin.database("redis")
	}
}

func (h *harness) userID(email string) int64 {
	h.t.Helper()
	u, err := h.st.UserByEmail(email)
	if err != nil {
		h.t.Fatal(err)
	}
	return u.ID
}

func mustHash(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(hash)
}
