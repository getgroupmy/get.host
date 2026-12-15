// GET.host — a self-hostable platform for deploying apps, databases and services with Docker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/getgroupmy/get.host/internal/api"
	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/github"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/scheduler"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/update"
	"github.com/getgroupmy/get.host/web"
)

var version = "dev"

func defaultDataDir() string {
	if d := os.Getenv("GETHOST_DATA"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "/var/lib/gethost"
	}
	return filepath.Join(home, ".gethost")
}

func defaultAddr() string {
	if a := os.Getenv("GETHOST_ADDR"); a != "" {
		return a
	}
	return ":8000"
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Println("gethost", version)
			return
		case "reset-password":
			resetPassword(os.Args[2:])
			return
		case "serve":
			os.Args = append(os.Args[:1], os.Args[2:]...)
		}
	}
	dataDir := flag.String("data", defaultDataDir(), "data directory (database, builds, backups)")
	addr := flag.String("addr", defaultAddr(), "HTTP listen address")
	workers := flag.Int("workers", 2, "parallel deployments")
	flag.Parse()
	if flag.NArg() > 0 {
		log.Fatalf("unknown command %q (commands: serve, reset-password, version)", flag.Arg(0))
	}
	if abs, err := filepath.Abs(*dataDir); err == nil {
		*dataDir = abs
	}
	// before anything is created there: a name that Docker or ssh would misread
	if err := docker.UsableDir(*dataDir); err != nil {
		log.Fatal(err)
	}
	if *workers < 1 {
		*workers = 1
	}
	trusted, err := api.ParseTrustedProxies(os.Getenv("GETHOST_TRUSTED_PROXIES"))
	if err != nil {
		log.Fatalf("GETHOST_TRUSTED_PROXIES: %v", err)
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	// the directory may have been made by hand or by an installer: database dumps, deploy keys and
	// checkouts of private repositories live in it
	if err := os.Chmod(*dataDir, 0o700); err != nil {
		log.Printf("could not make %s private (chmod 700): %v", *dataDir, err)
	}
	// Two instances on one data directory would each declare the other's deployments interrupted.
	unlock, err := lockDataDir(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	defer unlock()

	// Take the port before touching anything: if it is in use, nothing has been started yet.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("cannot listen on %s: %v", *addr, err)
	}
	port := 8000
	if tcp, isTCP := ln.Addr().(*net.TCPAddr); isTCP {
		port = tcp.Port
	}

	st, err := store.Open(filepath.Join(*dataDir, "gethost.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer st.DB.Close()
	if err := bootstrap(st); err != nil {
		log.Fatal(err)
	}
	// what the proxy shows GET.host to be believed about client addresses (see docker.ProxyHeader)
	proxySecret, err := secret(st, "proxy_secret")
	if err != nil {
		log.Fatal(err)
	}
	// signs the cookie that marks a browser as one that signed in before
	deviceSecret, err := secret(st, "device_secret")
	if err != nil {
		log.Fatal(err)
	}
	// makes the key that a browser session needs next to its cookie
	sessionSecret, err := secret(st, "session_secret")
	if err != nil {
		log.Fatal(err)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// restart stops GET.host like a signal does; its service (launchd, systemd) starts it again
	ctx, restart := context.WithCancel(sigCtx)
	defer restart()

	n := &notify.Notifier{Store: st}
	eng := deploy.New(st, *dataDir, n)
	// deployments of GitHub repositories are reported as commit statuses (with a token in the
	// settings); GETHOST_GITHUB_API points elsewhere than GitHub's API
	githubAPI := os.Getenv("GETHOST_GITHUB_API")
	eng.Reporter = &github.Reporter{Store: st, API: githubAPI}
	eng.Start(ctx, *workers)
	if err := eng.WriteInstanceRoute(st.Setting("instance_domain", ""), port); err != nil {
		log.Printf("could not write the dashboard route for the proxy: %v", err)
	}
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		(&scheduler.Scheduler{Store: st, Engine: eng, Notifier: n}).Run(ctx)
	}()

	// new releases: GETHOST_UPDATE_REPO and GETHOST_UPDATE_API point elsewhere than GitHub's
	// getgroupmy/get.host (a fork, a test)
	updates := &update.Auto{
		Updater: &update.Updater{Current: version, Repo: os.Getenv("GETHOST_UPDATE_REPO"), API: os.Getenv("GETHOST_UPDATE_API")},
		Store:   st, Idle: eng.Idle, Notify: n.Notify,
		Restart: func() { log.Printf("restarting to run the update"); restart() },
	}
	go updates.Run(ctx)

	dashboard := &api.Server{
		Store: st, Engine: eng, Web: web.Files, Port: port, Version: version, Updates: updates, GitHubAPI: githubAPI,
		ProxySecret: proxySecret, DeviceKey: []byte(deviceSecret), SessionKey: []byte(sessionSecret), TrustedProxies: trusted,
	}
	dashboard.LogSharedDashboardName()
	srv := &http.Server{
		Handler:           dashboard.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No ReadTimeout or WriteTimeout: logs, backups and installs stream for as long as they take.
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		log.Printf("shutting down…")
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			srv.Close() // requests that are still streaming
		}
	}()
	log.Printf("GET.host %s listening on %s (data: %s)", version, ln.Addr(), *dataDir)
	if st.CountUsers() == 0 {
		log.Printf("First run: open http://localhost:%d to create the admin account", port)
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
	// give deployments and backups a moment to wind down and record how they ended
	if !eng.Wait(30 * time.Second) {
		log.Printf("some jobs did not stop in time")
	}
	select {
	case <-schedulerDone:
	case <-time.After(10 * time.Second):
	}
}

// lockDataDir makes sure only one GET.host works on a data directory.
func lockDataDir(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, "gethost.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another GET.host is already running with the data directory %s", dir)
	}
	return func() { f.Close() }, nil
}

// secret returns a random value that is generated once and then kept in the database.
func secret(st *store.Store, key string) (string, error) {
	if v := st.Setting(key, ""); v != "" {
		return v, nil
	}
	v := store.RandomHex(32)
	if err := st.SetSetting(key, v); err != nil {
		return "", err
	}
	return v, nil
}

// bootstrap registers the machine GET.host runs on as the first server.
func bootstrap(st *store.Store) error {
	servers, err := st.Servers()
	if err != nil {
		return err
	}
	for _, s := range servers {
		if s.IsLocal {
			return nil
		}
	}
	name, _ := os.Hostname()
	name = strings.TrimSuffix(name, ".local")
	if name == "" {
		name = "this machine"
	}
	_, err = st.CreateServer(&store.Server{Name: name, Description: "The machine GET.host runs on", Host: "localhost", IsLocal: true})
	return err
}

func resetPassword(args []string) {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	dataDir := fs.String("data", defaultDataDir(), "data directory")
	fs.Parse(args)
	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: gethost reset-password [-data DIR] <email> <new-password>")
		os.Exit(2)
	}
	email, password := strings.ToLower(strings.TrimSpace(fs.Arg(0))), fs.Arg(1)
	if utf8.RuneCountInString(password) < 8 || len(password) > 72 {
		log.Fatal("the password must be 8 to 72 characters long (accented and non-Latin letters count as two or more)")
	}
	dbPath := filepath.Join(*dataDir, "gethost.db")
	if _, err := os.Stat(dbPath); err != nil {
		log.Fatalf("no GET.host database at %s (use -data to say where it is)", dbPath)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer st.DB.Close()
	u, err := st.UserByEmail(email)
	if err != nil {
		log.Fatalf("there is no user %s", email)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		log.Fatal(err)
	}
	if err := st.UpdatePassword(u.ID, string(h)); err != nil {
		log.Fatal(err)
	}
	st.DeleteUserSessions(u.ID, "") // whoever was signed in with the old password is signed out
	// a running GET.host forgets the failed sign-ins it counted: the new password works at once
	st.SetSetting(store.SettingPasswordReset, time.Now().UTC().Format(time.RFC3339Nano))
	fmt.Println("password updated for", u.Email, "— existing sessions were signed out")
}
