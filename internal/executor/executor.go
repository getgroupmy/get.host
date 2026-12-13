// Package executor runs shell commands on a server: either the machine GET.host
// itself runs on (e.g. a Mac mini with OrbStack/Docker Desktop) or a remote Linux host over SSH.
package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

type Executor interface {
	// Run executes a shell command. Combined stdout/stderr is streamed to out (may be nil).
	Run(ctx context.Context, cmd string, out io.Writer) error
	// Output runs a command and returns its trimmed combined output.
	Output(ctx context.Context, cmd string) (string, error)
	// WriteFile writes content to path on the target, creating parent directories.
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

func (l *Local) cmd(ctx context.Context, c string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", c)
	cmd.Env = append(os.Environ(), "PATH="+localPath())
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (l *Local) Run(ctx context.Context, c string, out io.Writer) error {
	cmd := l.cmd(ctx, c)
	if out == nil {
		out = io.Discard
	}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func (l *Local) Output(ctx context.Context, c string) (string, error) {
	var buf bytes.Buffer
	err := l.Run(ctx, c, &buf)
	s := strings.TrimSpace(buf.String())
	if err != nil {
		return s, fmt.Errorf("%w: %s", err, lastLines(s, 5))
	}
	return s, nil
}

func (l *Local) WriteFile(_ context.Context, path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, content, mode)
}

func (l *Local) OS(context.Context) string { return runtime.GOOS }
func (l *Local) BaseDir() string           { return l.Base }

// ---------------- SSH ----------------

type SSH struct {
	Host       string
	Port       int
	User       string
	PrivateKey []byte

	mu     sync.Mutex
	client *ssh.Client
	osName string
}

var (
	sshPoolMu sync.Mutex
	sshPool   = map[string]*SSH{}
)

// SSHFor returns a pooled SSH executor so repeated calls reuse one connection.
func SSHFor(host string, port int, user string, key []byte) *SSH {
	id := fmt.Sprintf("%s@%s:%d/%x", user, host, port, len(key))
	sshPoolMu.Lock()
	defer sshPoolMu.Unlock()
	if s, ok := sshPool[id]; ok && bytes.Equal(s.PrivateKey, key) {
		return s
	}
	s := &SSH{Host: host, Port: port, User: user, PrivateKey: key}
	sshPool[id] = s
	return s
}

func (s *SSH) connect() (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		if _, _, err := s.client.SendRequest("keepalive@get.host", true, nil); err == nil {
			return s.client, nil
		}
		s.client.Close()
		s.client = nil
	}
	signer, err := ssh.ParsePrivateKey(s.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	cfg := &ssh.ClientConfig{
		User:            s.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // TOFU pinning is a planned improvement
		Timeout:         15 * time.Second,
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	c, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", addr, err)
	}
	s.client = c
	return c, nil
}

func (s *SSH) Run(ctx context.Context, c string, out io.Writer) error {
	return s.run(ctx, c, nil, out)
}

func (s *SSH) run(ctx context.Context, c string, stdin io.Reader, out io.Writer) error {
	client, err := s.connect()
	if err != nil {
		return err
	}
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	if out == nil {
		out = io.Discard
	}
	sess.Stdout, sess.Stderr, sess.Stdin = out, out, stdin
	done := make(chan error, 1)
	go func() { done <- sess.Run("bash -c " + Quote(c)) }()
	select {
	case <-ctx.Done():
		sess.Signal(ssh.SIGKILL)
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func (s *SSH) Output(ctx context.Context, c string) (string, error) {
	var buf bytes.Buffer
	err := s.Run(ctx, c, &buf)
	o := strings.TrimSpace(buf.String())
	if err != nil {
		return o, fmt.Errorf("%w: %s", err, lastLines(o, 5))
	}
	return o, nil
}

func (s *SSH) WriteFile(ctx context.Context, path string, content []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	cmd := fmt.Sprintf("mkdir -p %s && cat > %s && chmod %o %s", Quote(dir), Quote(path), mode, Quote(path))
	var buf bytes.Buffer
	if err := s.run(ctx, cmd, bytes.NewReader(content), &buf); err != nil {
		return fmt.Errorf("write %s: %w: %s", path, err, buf.String())
	}
	return nil
}

func (s *SSH) OS(ctx context.Context) string {
	if s.osName != "" {
		return s.osName
	}
	o, err := s.Output(ctx, "uname -s")
	if err != nil {
		return "linux"
	}
	s.osName = strings.ToLower(o)
	return s.osName
}

func (s *SSH) BaseDir() string { return "/var/lib/gethost" }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
