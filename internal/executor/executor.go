// Package executor runs shell commands on a server: either the machine GET.host
// itself runs on (e.g. a Mac mini with OrbStack/Docker Desktop) or a remote host over SSH.
//
// Only macOS and Linux are supported (commands run through /bin/bash).
package executor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

type Executor interface {
	// Run executes a shell command. Combined stdout/stderr is streamed to out (may be nil).
	// When ctx ends, the command and everything it started are terminated.
	Run(ctx context.Context, cmd string, out io.Writer) error
	// Output runs a command and returns its trimmed combined output.
	Output(ctx context.Context, cmd string) (string, error)
	// WriteFile atomically writes content to path on the target, creating parent directories.
	WriteFile(ctx context.Context, path string, content []byte, mode os.FileMode) error
	// OS returns "darwin" or "linux" for the target.
	OS(ctx context.Context) string
	// BaseDir is where GET.host keeps builds, compose projects and backups on the target.
	BaseDir() string
}

// Quote single-quotes a string for POSIX shells.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// killGrace is how long a cancelled command gets to exit after SIGTERM before it is killed.
const killGrace = 5 * time.Second

// ---------------- local ----------------

type Local struct{ Base string }

// localPath makes sure Homebrew, OrbStack, Docker Desktop and Colima binaries are found even when
// GET.host is started by launchd with a minimal PATH.
func localPath() string {
	home, _ := os.UserHomeDir()
	extra := []string{
		"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin",
		filepath.Join(home, ".orbstack", "bin"),
		"/Applications/Docker.app/Contents/Resources/bin",
		filepath.Join(home, ".nixpacks", "bin"),
		"/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}
	return os.Getenv("PATH") + ":" + strings.Join(extra, ":")
}

func (l *Local) Run(ctx context.Context, c string, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", c)
	cmd.Env = append(os.Environ(), "PATH="+localPath(), "DOCKER_CLI_HINTS=false")
	cmd.Stdout, cmd.Stderr = out, out
	// Run in a process group of its own, so cancelling also stops what bash started
	// (docker build, git, docker compose …) and not just bash.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = killGrace
	err := cmd.Run()
	if ctx.Err() != nil {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // whatever ignored SIGTERM
		}
		return ctx.Err()
	}
	return err
}

func (l *Local) Output(ctx context.Context, c string) (string, error) {
	var buf bytes.Buffer
	err := l.Run(ctx, c, &buf)
	return result(buf.String(), err)
}

func (l *Local) WriteFile(_ context.Context, path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".gethost-*") // created 0600: never readable by others, even briefly
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(content)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func (l *Local) OS(context.Context) string { return runtime.GOOS }
func (l *Local) BaseDir() string           { return l.Base }

// ---------------- SSH ----------------

const (
	sshDialTimeout      = 15 * time.Second
	sshHandshakeTimeout = 20 * time.Second
	sshKeepaliveEvery   = 20 * time.Second
	sshKeepaliveTimeout = 15 * time.Second
	sshRetryAfter       = 5 * time.Second // a failed connect is not retried more often than this
	sshMaxSessions      = 8               // sshd allows 10 sessions per connection by default
)

// remotePrefix puts the usual install locations of docker and nixpacks on PATH: a non-interactive SSH
// session on macOS only gets /usr/bin:/bin:/usr/sbin:/sbin.
const remotePrefix = `export PATH="$PATH:/usr/local/bin:/opt/homebrew/bin:$HOME/.orbstack/bin:/Applications/Docker.app/Contents/Resources/bin:$HOME/.nixpacks/bin"; `

// SSHConfig describes how to reach a server.
type SSHConfig struct {
	ID         int64 // server id; connections are pooled per server (0 = not pooled)
	Host       string
	Port       int
	User       string
	PrivateKey []byte
	// HostKey is the pinned host key in authorized_keys format. Empty means: trust the key the
	// server presents on first connect and report it through OnHostKey.
	HostKey string
	// OnHostKey is called the first time a host key is seen. It stores the key and returns the
	// key that is in force (the stored one, if another connection got there first).
	OnHostKey func(key string) string
}

type SSH struct {
	cfg    SSHConfig
	sem    chan struct{}
	pinned atomic.Value // string

	mu        sync.Mutex
	client    *ssh.Client
	lastErr   error
	lastErrAt time.Time

	infoMu sync.Mutex
	osName string
	home   string
}

var (
	poolMu sync.Mutex
	pool   = map[int64]*SSH{}
)

// SSHFor returns the executor for a server. Executors are pooled per server id, so repeated calls
// share one connection; a changed address, user or key replaces the pooled connection.
func SSHFor(cfg SSHConfig) *SSH {
	poolMu.Lock()
	defer poolMu.Unlock()
	if old, ok := pool[cfg.ID]; ok && cfg.ID != 0 {
		if old.matches(cfg) {
			return old
		}
		go old.Close()
	}
	s := &SSH{cfg: cfg, sem: make(chan struct{}, sshMaxSessions)}
	s.pinned.Store(strings.TrimSpace(cfg.HostKey))
	if cfg.ID != 0 {
		pool[cfg.ID] = s
	}
	return s
}

// Forget closes and drops the pooled connection of a server (after it was deleted or its
// host key was reset).
func Forget(id int64) {
	poolMu.Lock()
	s := pool[id]
	delete(pool, id)
	poolMu.Unlock()
	if s != nil {
		s.Close()
	}
}

func (s *SSH) matches(c SSHConfig) bool {
	pinned, _ := s.pinned.Load().(string)
	want := strings.TrimSpace(c.HostKey)
	return s.cfg.Host == c.Host && s.cfg.Port == c.Port && s.cfg.User == c.User &&
		bytes.Equal(s.cfg.PrivateKey, c.PrivateKey) &&
		(want == "" || pinned == "" || want == pinned)
}

// Close drops the connection; the next command reconnects.
func (s *SSH) Close() {
	s.mu.Lock()
	c := s.client
	s.client = nil
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

// HostKeyError is returned when a server presents a different host key than the pinned one.
type HostKeyError struct{ Want, Got string }

func (e *HostKeyError) Error() string {
	return fmt.Sprintf("the server's SSH host key changed (expected %s, got %s). If the server was reinstalled, "+
		"use “Forget host key” on the server page; otherwise someone may be intercepting the connection", e.Want, e.Got)
}

func fingerprint(authorizedKey string) string {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return "unknown"
	}
	return ssh.FingerprintSHA256(k)
}

// checkHostKey implements trust-on-first-use pinning. It runs inside connect (s.mu held).
func (s *SSH) checkHostKey(_ string, _ net.Addr, key ssh.PublicKey) error {
	got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	pinned, _ := s.pinned.Load().(string)
	if pinned == "" {
		pinned = got
		if s.cfg.OnHostKey != nil {
			if stored := strings.TrimSpace(s.cfg.OnHostKey(got)); stored != "" {
				pinned = stored
			}
		}
		s.pinned.Store(pinned)
	}
	if pinned != got {
		return &HostKeyError{Want: fingerprint(pinned), Got: ssh.FingerprintSHA256(key)}
	}
	return nil
}

// hostKeyAlgorithms makes the server present the same kind of key that was pinned.
func hostKeyAlgorithms(pinned string) []string {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pinned))
	if err != nil {
		return nil
	}
	if k.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{k.Type()}
}

func (s *SSH) connect(ctx context.Context) (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	if s.lastErr != nil && time.Since(s.lastErrAt) < sshRetryAfter {
		return nil, s.lastErr // do not make every caller wait for the same timeout
	}
	c, err := s.dial(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.lastErr, s.lastErrAt = err, time.Now()
		}
		return nil, err
	}
	s.lastErr = nil
	s.client = c
	go s.keepalive(c)
	return c, nil
}

func (s *SSH) dial(ctx context.Context) (*ssh.Client, error) {
	signer, err := ssh.ParsePrivateKey(s.cfg.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	cfg := &ssh.ClientConfig{
		User:            s.cfg.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: s.checkHostKey,
		Timeout:         sshDialTimeout,
	}
	if pinned, _ := s.pinned.Load().(string); pinned != "" {
		cfg.HostKeyAlgorithms = hostKeyAlgorithms(pinned)
	}
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	d := net.Dialer{Timeout: sshDialTimeout, KeepAlive: 30 * time.Second}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", addr, err)
	}
	// ssh.ClientConfig.Timeout only covers the TCP connect; bound the handshake as well.
	nc.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	cc, chans, reqs, err := ssh.NewClientConn(nc, addr, cfg)
	if err != nil {
		nc.Close()
		var hk *HostKeyError
		if errors.As(err, &hk) {
			return nil, hk
		}
		return nil, fmt.Errorf("ssh %s@%s: %w", s.cfg.User, addr, err)
	}
	nc.SetDeadline(time.Time{})
	return ssh.NewClient(cc, chans, reqs), nil
}

// keepalive notices dead connections (server rebooted, network gone) so that commands fail fast
// and the next one reconnects instead of hanging.
func (s *SSH) keepalive(c *ssh.Client) {
	closed := make(chan struct{})
	go func() { c.Wait(); close(closed) }()
	defer s.drop(c)
	t := time.NewTicker(sshKeepaliveEvery)
	defer t.Stop()
	for {
		select {
		case <-closed:
			return
		case <-t.C:
		}
		res := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			res <- err
		}()
		select {
		case err := <-res:
			if err != nil {
				return
			}
		case <-time.After(sshKeepaliveTimeout):
			return
		case <-closed:
			return
		}
	}
}

func (s *SSH) drop(c *ssh.Client) {
	c.Close()
	s.mu.Lock()
	if s.client == c {
		s.client = nil
	}
	s.mu.Unlock()
}

// session opens a session, reconnecting once if the pooled connection turned out to be dead.
func (s *SSH) session(ctx context.Context) (*ssh.Session, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		c, err := s.connect(ctx)
		if err != nil {
			return nil, err
		}
		type res struct {
			sess *ssh.Session
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			sess, err := c.NewSession()
			ch <- res{sess, err}
		}()
		select {
		case r := <-ch:
			if r.err == nil {
				return r.sess, nil
			}
			lastErr = r.err
			s.drop(c)
		case <-ctx.Done():
			go func() {
				if r := <-ch; r.sess != nil {
					r.sess.Close()
				}
			}()
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("ssh session: %w", lastErr)
}

func (s *SSH) Run(ctx context.Context, c string, out io.Writer) error {
	return s.run(ctx, c, nil, out)
}

func (s *SSH) run(ctx context.Context, c string, stdin io.Reader, out io.Writer) error {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	sess, err := s.session(ctx)
	if err != nil {
		return err
	}
	defer sess.Close()
	if out == nil {
		out = io.Discard
	}
	// stdout and stderr are copied by two goroutines: serialise their writes
	w := &lockedWriter{w: out}
	sess.Stdout, sess.Stderr, sess.Stdin = w, w, stdin
	done := make(chan error, 1)
	go func() { done <- sess.Run("env DOCKER_CLI_HINTS=false bash -c " + Quote(remotePrefix+c)) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	// Cancelled: sshd forwards signals to the command's process group. Ask, insist, then hang up.
	sess.Signal(ssh.SIGTERM)
	if !waitFor(done, killGrace) {
		sess.Signal(ssh.SIGKILL)
		if !waitFor(done, 2*time.Second) {
			sess.Close()
			waitFor(done, 3*time.Second)
		}
	}
	w.stop()
	return ctx.Err()
}

func waitFor(done <-chan error, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// lockedWriter serialises writes; after stop() it swallows them (the caller no longer reads).
type lockedWriter struct {
	mu      sync.Mutex
	w       io.Writer
	stopped bool
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return len(p), nil
	}
	return l.w.Write(p)
}

func (l *lockedWriter) stop() {
	l.mu.Lock()
	l.stopped = true
	l.mu.Unlock()
}

func (s *SSH) Output(ctx context.Context, c string) (string, error) {
	var buf bytes.Buffer
	err := s.Run(ctx, c, &buf)
	return result(buf.String(), err)
}

func (s *SSH) WriteFile(ctx context.Context, p string, content []byte, mode os.FileMode) error {
	// Written to a temporary file that only the owner can read, then moved into place. The temporary
	// name cannot be known beforehand, and a file — or a link to one — that waits under it all the
	// same is not written to (set -C).
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(p), ".gethost-"+hex.EncodeToString(suffix)+".tmp")
	cmd := fmt.Sprintf("mkdir -p %s && { (umask 077 && set -C && cat > %s) && chmod %o %s && mv -f %s %s || { rm -f %s; exit 1; }; }",
		Quote(path.Dir(p)), Quote(tmp), mode.Perm(), Quote(tmp), Quote(tmp), Quote(p), Quote(tmp))
	var buf bytes.Buffer
	if err := s.run(ctx, cmd, bytes.NewReader(content), &buf); err != nil {
		return fmt.Errorf("write %s: %w: %s", p, err, strings.TrimSpace(buf.String()))
	}
	return nil
}

// info asks the server once for its kernel name and the login user's home directory.
func (s *SSH) info(ctx context.Context) (osName, home string) {
	s.infoMu.Lock()
	defer s.infoMu.Unlock()
	if s.osName != "" {
		return s.osName, s.home
	}
	out, err := s.Output(ctx, `uname -s; printf '%s\n' "$HOME"`)
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) < 2 {
		return "linux", "" // not cached: try again next time
	}
	s.osName = strings.ToLower(strings.TrimSpace(lines[0]))
	s.home = strings.TrimSpace(lines[len(lines)-1])
	return s.osName, s.home
}

func (s *SSH) OS(ctx context.Context) string {
	o, _ := s.info(ctx)
	return o
}

// BaseDir is /var/lib/gethost for root and ~/.gethost for any other user (who cannot write to /var/lib).
func (s *SSH) BaseDir() string {
	if s.cfg.User == "root" {
		return "/var/lib/gethost"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, home := s.info(ctx); strings.HasPrefix(home, "/") {
		return path.Join(home, ".gethost")
	}
	return path.Join("/home", s.cfg.User, ".gethost")
}

// result trims command output and attaches its last lines to the error, if any.
func result(out string, err error) (string, error) {
	out = strings.TrimSpace(out)
	if err != nil {
		if tail := lastLines(out, 5); tail != "" {
			return out, fmt.Errorf("%w: %s", err, tail)
		}
		return out, err
	}
	return out, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
