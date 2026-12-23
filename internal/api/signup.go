package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/mail"
	"github.com/getgroupmy/get.host/internal/store"
)

// Sign-up.
//
// With sign-up open (Settings → Sign-up), anyone can make an account: a member (see member.go and
// access.go). The account works once its address is confirmed by the link GET.host emails, which
// always points at the dashboard's own domain — never at the name a request came in under, which a
// stranger could choose. Cloudflare Turnstile, when its keys are set, keeps scripts from signing up
// by the thousand, and each address may try a few times an hour. Accounts never confirmed are
// removed after a week (store.Prune). An administrator can suspend an account: it is signed out and
// its resources are stopped.

const (
	SettingSignup        = "signup_mode" // "off" or "open"
	SettingMaxResources  = "member_max_resources"
	defaultMaxResources  = "5"
	purposeVerify        = "verify"
	verifyTTL            = 48 * time.Hour
	signupWindow         = time.Hour
	signupMaxPerClient   = 5
	secretMask           = "********"
	turnstileOrigin      = "https://challenges.cloudflare.com"
	turnstileVerifyURL   = turnstileOrigin + "/turnstile/v0/siteverify"
	maxTurnstileResponse = 2048
)

// secretSettings are shown to administrators as secretMask, and saved unchanged when sent back so.
var secretSettings = map[string]bool{"smtp_password": true, "turnstile_secret": true}

// memberHidden are left out of what members are shown of the settings.
var memberHidden = map[string]bool{
	"notify_webhook_url": true, "smtp_host": true, "smtp_port": true, "smtp_user": true, "smtp_password": true,
	"smtp_from": true, "turnstile_secret": true,
}

func (s *Server) signupOpen() bool { return s.Store.Setting(SettingSignup, "off") == "open" }

func (s *Server) mailConfig() mail.Config {
	port, _ := strconv.Atoi(s.Store.Setting("smtp_port", "587"))
	return mail.Config{
		Host: s.Store.Setting("smtp_host", ""), Port: port,
		User: s.Store.Setting("smtp_user", ""), Password: s.Store.Setting("smtp_password", ""),
		From: s.Store.Setting("smtp_from", ""),
	}
}

func (s *Server) sendMail(ctx context.Context, m mail.Message) error {
	if s.SendMail != nil {
		return s.SendMail(ctx, s.mailConfig(), m)
	}
	return mail.Send(ctx, s.mailConfig(), m)
}

// dashboardURL is the address of the dashboard on its own domain, or "" where it has none.
func (s *Server) dashboardURL() string {
	inst := docker.NormalizeDomain(s.Store.Setting("instance_domain", ""))
	u, err := url.Parse(inst)
	if inst == "" || err != nil || u.Hostname() == "" {
		return ""
	}
	return publicAddress(u.Scheme, u.Host, s.proxyHTTPPort())
}

// signupProblem says what keeps sign-up from being opened, or "".
func (s *Server) signupProblem(settings func(string) string) string {
	var missing []string
	if settings("smtp_host") == "" || settings("smtp_from") == "" {
		missing = append(missing, "a mail server (to confirm addresses)")
	}
	if settings("instance_domain") == "" {
		missing = append(missing, "a dashboard domain (the links in the emails point at it)")
	}
	if settings("wildcard_domain") == "" {
		missing = append(missing, "a wildcard domain (for members' addresses)")
	}
	if len(missing) == 0 {
		return ""
	}
	return "sign-up needs " + strings.Join(missing, ", ") + " first"
}

// human asks Cloudflare Turnstile whether the token the sign-up form got belongs to a person. With
// no Turnstile keys set, everyone counts as one.
func (s *Server) human(ctx context.Context, token, ip string) (bool, error) {
	secret := s.Store.Setting("turnstile_secret", "")
	if secret == "" {
		return true, nil
	}
	if token == "" || len(token) > maxTurnstileResponse {
		return false, nil
	}
	if s.VerifyHuman != nil {
		return s.VerifyHuman(ctx, secret, token, ip)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	form := url.Values{"secret": {secret}, "response": {token}, "remoteip": {ip}}
	req, err := http.NewRequestWithContext(ctx, "POST", turnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	return out.Success, nil
}

// sendVerification emails the link that confirms an account's address.
func (s *Server) sendVerification(ctx context.Context, u *store.User) error {
	base := s.dashboardURL()
	if base == "" {
		return errors.New("the dashboard has no domain of its own to link to")
	}
	tok := store.RandomHex(24)
	if err := s.Store.CreateEmailToken(u.ID, purposeVerify, hashToken(tok), verifyTTL); err != nil {
		return err
	}
	name := s.Store.Setting("instance_name", "")
	if name == "" {
		name = "GET.host"
	}
	body := fmt.Sprintf("Welcome to %s!\n\nConfirm your email address to start deploying:\n\n%s/#/verify/%s\n\n"+
		"The link works once, for %d hours. If you did not sign up, ignore this email: the account is removed after a week.\n",
		name, base, tok, int(verifyTTL.Hours()))
	return s.sendMail(ctx, mail.Message{To: u.Email, Subject: "Confirm your email address for " + name, Body: body})
}

// signupState is what the sign-in page needs to know about sign-up.
func (s *Server) signupState() map[string]any {
	open := s.signupOpen() && s.signupProblem(func(k string) string { return s.Store.Setting(k, "") }) == ""
	out := map[string]any{"signup_open": open}
	if open { // for the landing page and the sign-up form; nothing of it while sign-up is closed
		out["turnstile_site_key"] = s.Store.Setting("turnstile_site_key", "")
		out["apps_domain"] = strings.TrimPrefix(domainHost(s.Store.Setting("wildcard_domain", "")), "*.")
		out["instance_name"] = s.Store.Setting("instance_name", "")
	}
	return out
}

const signupSent = "Check your email: we sent a link to confirm your address."

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	if open, _ := s.signupState()["signup_open"].(bool); !open {
		writeErr(w, 403, "sign-up is closed on this instance")
		return
	}
	var b struct {
		Email     string `json:"email"`
		Password  string `json:"password"`
		Turnstile string `json:"turnstile"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	c := credentials{Email: b.Email, Password: b.Password}
	c.clean()
	ip := s.clientIP(r)
	key := "signup " + ip
	if s.signups.blocked(key) {
		w.Header().Set("Retry-After", strconv.Itoa(int(signupWindow.Seconds())))
		writeErr(w, 429, "too many sign-ups from here, try again in an hour")
		return
	}
	if !validEmail(c.Email) || !validPassword(c.Password) {
		writeErr(w, 400, "enter a valid email; "+passwordRule)
		return
	}
	if ok, err := s.human(r.Context(), b.Turnstile, ip); err != nil {
		log.Printf("signup: Turnstile could not be asked: %v", err)
		writeErr(w, 503, "the check against automated sign-ups is not answering, try again in a minute")
		return
	} else if !ok {
		writeErr(w, 400, "the check against automated sign-ups failed — reload the page and try again")
		return
	}
	s.signups.fail(key) // every attempt counts, successful or not
	// An address that has an account gets the same answer, so sign-up tells nobody who has one.
	if existing, err := s.Store.UserByEmail(c.Email); err == nil {
		if !existing.Verified && !existing.Suspended {
			if err := s.sendVerification(r.Context(), existing); err != nil {
				log.Printf("signup: confirmation email to an existing account: %v", err)
			}
		}
		writeJSON(w, 200, map[string]string{"message": signupSent})
		return
	}
	hash, err := hashPassword(c.Password)
	if err != nil {
		fail(w, err)
		return
	}
	u, err := s.Store.CreateSignedUpUser(c.Email, hash)
	if err != nil {
		writeJSON(w, 200, map[string]string{"message": signupSent}) // created a moment ago by another request
		return
	}
	if err := s.sendVerification(r.Context(), u); err != nil {
		log.Printf("signup: confirmation email: %v", err)
		s.Store.DeleteUser(u.ID) // nobody could ever confirm it: let them try again
		writeErr(w, 502, "the confirmation email could not be sent — try again later")
		return
	}
	s.Store.Audit(u.Email, "sign up", ip)
	writeJSON(w, 200, map[string]string{"message": signupSent})
}

// verify confirms an address with the token from its email, and signs the account in.
func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Token string `json:"token"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	id, err := s.Store.UseEmailToken(purposeVerify, hashToken(strings.TrimSpace(b.Token)))
	var u *store.User
	if err == nil {
		u, err = s.Store.UserByID(id)
	}
	if err != nil || u.Suspended {
		writeErr(w, 400, "this link has expired or was used already — sign in to get a new one")
		return
	}
	if err := s.Store.SetVerified(u.ID); err != nil {
		fail(w, err)
		return
	}
	u.Verified = true
	key, err := s.startSession(w, r, u)
	if err != nil {
		fail(w, err)
		return
	}
	s.markDevice(w, r, u.ID)
	s.Store.Audit(u.Email, "confirm email", s.clientIP(r))
	writeJSON(w, 200, signedIn{User: u, SessionKey: key})
}

// setSuspended shuts an account out (signed out, its resources stopped) or lets it in again.
func (s *Server) setSuspended(w http.ResponseWriter, r *http.Request, u *store.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var b struct {
		Suspended bool `json:"suspended"`
	}
	if err := readJSON(r, &b); err != nil {
		fail(w, err)
		return
	}
	target, err := s.Store.UserByID(id)
	if err != nil {
		fail(w, err)
		return
	}
	if target.IsAdmin {
		writeErr(w, 400, "administrators cannot be suspended")
		return
	}
	if err := s.Store.SetSuspended(id, b.Suspended); err != nil {
		fail(w, err)
		return
	}
	action := "unsuspend user"
	if b.Suspended {
		action = "suspend user"
		stopped := 0
		resources, err := s.ownedResources(target)
		if err != nil {
			fail(w, err)
			return
		}
		for i := range resources {
			if resources[i].Status == "stopped" {
				continue
			}
			if _, err := s.Engine.Action(context.WithoutCancel(r.Context()), &resources[i], "stop"); err != nil {
				log.Printf("suspend %s: stop %s: %v", target.Email, resources[i].Name, err)
				continue
			}
			stopped++
		}
		log.Printf("suspended %s: stopped %d resources", target.Email, stopped)
	}
	s.Store.Audit(u.Email, action, target.Email)
	writeJSON(w, 200, ok)
}

// rateLimiter counts attempts per client within a window: signupMaxPerClient an hour unless set.
type rateLimiter struct {
	mu     sync.Mutex
	window time.Duration
	max    int
	seen   map[string][]time.Time
}

func (l *rateLimiter) limits() (time.Duration, int) {
	if l.window == 0 || l.max == 0 {
		return signupWindow, signupMaxPerClient
	}
	return l.window, l.max
}

func (l *rateLimiter) recent(key string, now time.Time) []time.Time {
	window, _ := l.limits()
	keep := l.seen[key][:0]
	for _, t := range l.seen[key] {
		if now.Sub(t) < window {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.seen, key)
	} else {
		l.seen[key] = keep
	}
	return keep
}

func (l *rateLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		return false
	}
	_, max := l.limits()
	return len(l.recent(key, time.Now())) >= max
}

func (l *rateLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	if len(l.seen) > 20000 { // a flood of clients: forget the ones whose window is over
		for k := range l.seen {
			l.recent(k, now)
		}
	}
	l.seen[key] = append(l.recent(key, now), now)
}

// underQuota reports, for a member, whether one more resource fits in what members may have.
func (s *Server) underQuota(u *store.User) error {
	if u.IsAdmin {
		return nil
	}
	max, _ := strconv.Atoi(s.Store.Setting(SettingMaxResources, defaultMaxResources))
	owned, err := s.ownedResources(u)
	if err != nil {
		return err
	}
	n := 0
	for _, r := range owned {
		if r.ParentID == 0 { // previews come and go with pull requests
			n++
		}
	}
	if n >= max {
		return fmt.Errorf("your account can have %d apps, databases and services — delete one to make room", max)
	}
	return nil
}
