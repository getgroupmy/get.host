// GET.host — a self-hostable platform for deploying apps, databases and services with Docker.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/getgroupmy/get.host/internal/api"
	"github.com/getgroupmy/get.host/internal/deploy"
	"github.com/getgroupmy/get.host/internal/notify"
	"github.com/getgroupmy/get.host/internal/scheduler"
	"github.com/getgroupmy/get.host/internal/store"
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
	if abs, err := filepath.Abs(*dataDir); err == nil {
		*dataDir = abs
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	st, err := store.Open(filepath.Join(*dataDir, "gethost.db"))
	if err != nil {
		log.Fatal(err)
	}
	port := 8000
	if i := strings.LastIndex(*addr, ":"); i >= 0 {
		if p, err := strconv.Atoi((*addr)[i+1:]); err == nil {
			port = p
		}
	}

	if err := bootstrap(st); err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	n := &notify.Notifier{Store: st}
	eng := deploy.New(st, *dataDir, n)
	eng.Start(ctx, *workers)
	eng.WriteInstanceRoute(st.Setting("instance_domain", ""), port)
	go (&scheduler.Scheduler{Store: st, Engine: eng, Notifier: n}).Run(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           (&api.Server{Store: st, Engine: eng, Notifier: n, Web: web.Files, Port: port, Version: version}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Printf("GET.host %s listening on %s (data: %s)", version, *addr, *dataDir)
	if st.CountUsers() == 0 {
		log.Printf("First run: open http://localhost:%d to create the admin account", port)
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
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
	st, err := store.Open(filepath.Join(*dataDir, "gethost.db"))
	if err != nil {
		log.Fatal(err)
	}
	u, err := st.UserByEmail(strings.ToLower(fs.Arg(0)))
	if err != nil {
		log.Fatal("user not found")
	}
	if len(fs.Arg(1)) < 8 {
		log.Fatal("password must be at least 8 characters")
	}
	h, _ := bcrypt.GenerateFromPassword([]byte(fs.Arg(1)), bcrypt.DefaultCost)
	st.UpdatePassword(u.ID, string(h))
	fmt.Println("password updated for", u.Email)
}
