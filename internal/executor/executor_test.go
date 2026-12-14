package executor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestQuote(t *testing.T) {
	l := &Local{}
	for _, s := range []string{"plain", "with space", `it's "quoted" $HOME \n`, "", "a\nb", "`id` $(id)"} {
		out, err := l.Output(context.Background(), "printf %s "+Quote(s))
		if err != nil || out != strings.TrimSpace(s) {
			t.Errorf("Quote(%q) came back as %q (%v)", s, out, err)
		}
	}
}

func TestLocalOutputError(t *testing.T) {
	l := &Local{}
	out, err := l.Output(context.Background(), "echo one; echo two >&2; exit 3")
	if err == nil || out != "one\ntwo" || !strings.Contains(err.Error(), "two") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestLocalWriteFile(t *testing.T) {
	l := &Local{}
	p := filepath.Join(t.TempDir(), "a", "b", "secret.env")
	for _, content := range []string{"first", "second"} {
		if err := l.WriteFile(context.Background(), p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(p)
		st, _ := os.Stat(p)
		if string(got) != content || st.Mode().Perm() != 0o600 {
			t.Fatalf("content %q mode %v", got, st.Mode())
		}
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".gethost-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func processRunning(marker string) bool {
	return exec.Command("pgrep", "-f", marker).Run() == nil
}

// Cancelling a command must stop the processes it started, not only the shell.
func testCancelKillsChildren(t *testing.T, ex Executor, script string, limit time.Duration) {
	t.Helper()
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("pgrep not available")
	}
	marker := fmt.Sprintf("300.%d%d", os.Getpid(), time.Now().UnixNano()%100000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var out syncBuffer
	go func() { done <- ex.Run(ctx, strings.ReplaceAll(script, "MARK", marker), &out) }()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "started") {
		if time.Now().After(deadline) {
			t.Fatalf("command did not start: %q", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !processRunning("sleep " + marker) {
		t.Fatal("child process not found")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(limit):
		t.Fatalf("Run did not return within %v of cancelling", limit)
	}
	for processRunning("sleep " + marker) {
		if time.Since(start) > limit {
			t.Fatal("child process survived the cancellation")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLocalCancelKillsChildren(t *testing.T) {
	testCancelKillsChildren(t, &Local{}, "echo started; sleep MARK | sleep MARK; echo finished", 4*time.Second)
}

func TestLocalCancelKillsStubbornChildren(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the kill grace period")
	}
	// children inherit the ignored SIGTERM, so only the SIGKILL sweep stops them
	testCancelKillsChildren(t, &Local{}, `trap "" TERM; echo started; sleep MARK | sleep MARK; echo finished`, killGrace+5*time.Second)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ---------------- SSH against an in-process server ----------------

type testServer struct {
	addr    string
	hostKey ssh.Signer
	ln      net.Listener
}

func newKey(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, pem.EncodeToMemory(block)
}

// startServer runs a minimal SSH server that executes "exec" requests with the local bash,
// forwards signals to the command's process group (as OpenSSH does) and reports the exit status.
func startServer(t *testing.T, hostKey ssh.Signer, allowed ssh.PublicKey, addr string) *testServer {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), allowed.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(hostKey)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go serveConn(nc, cfg)
		}
	}()
	return &testServer{addr: ln.Addr().String(), hostKey: hostKey, ln: ln}
}

func serveConn(nc net.Conn, cfg *ssh.ServerConfig) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			nch.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		ch, creqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go serveSession(ch, creqs)
	}
}

func serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	var cmd *exec.Cmd
	exited := make(chan struct{})
	for {
		select {
		case <-exited:
			return
		case req, ok := <-reqs:
			if !ok {
				if cmd != nil && cmd.Process != nil {
					syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				return
			}
			switch req.Type {
			case "exec":
				var payload struct{ Command string }
				ssh.Unmarshal(req.Payload, &payload)
				cmd = exec.Command("/bin/bash", "-c", payload.Command)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
				stdin, _ := cmd.StdinPipe()
				if err := cmd.Start(); err != nil {
					req.Reply(false, nil)
					return
				}
				req.Reply(true, nil)
				go func() { io.Copy(stdin, ch); stdin.Close() }()
				go func(c *exec.Cmd) {
					code := 0
					if err := c.Wait(); err != nil {
						code = 1
						var ee *exec.ExitError
						if errors.As(err, &ee) && ee.ExitCode() >= 0 {
							code = ee.ExitCode()
						}
					}
					ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
					close(exited)
				}(cmd)
			case "signal":
				var payload struct{ Name string }
				ssh.Unmarshal(req.Payload, &payload)
				if cmd != nil && cmd.Process != nil {
					sig := syscall.SIGTERM
					if payload.Name == "KILL" {
						sig = syscall.SIGKILL
					}
					syscall.Kill(-cmd.Process.Pid, sig)
				}
				if req.WantReply {
					req.Reply(true, nil)
				}
			default:
				if req.WantReply {
					req.Reply(false, nil)
				}
			}
		}
	}
}

func sshTo(t *testing.T, srv *testServer, key []byte, pin string, onKey func(string) string) *SSH {
	t.Helper()
	host, port, _ := net.SplitHostPort(srv.addr)
	var p int
	fmt.Sscanf(port, "%d", &p)
	s := SSHFor(SSHConfig{Host: host, Port: p, User: "deploy", PrivateKey: key, HostKey: pin, OnHostKey: onKey})
	t.Cleanup(s.Close)
	return s
}

func TestSSHRunWriteAndPin(t *testing.T) {
	hostKey, _ := newKey(t)
	clientSigner, clientKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")

	var seen []string
	s := sshTo(t, srv, clientKey, "", func(k string) string { seen = append(seen, k); return k })
	ctx := context.Background()

	// stdout and stderr are separate streams over SSH: both arrive, in no guaranteed order
	out, err := s.Output(ctx, `echo "hello $((1+1))"; echo err >&2`)
	if err != nil || !strings.Contains(out, "hello 2") || !strings.Contains(out, "err") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	want := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey())))
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("host key was not reported exactly once: %v", seen)
	}
	if _, err := s.Output(ctx, "exit 7"); err == nil {
		t.Fatal("a failing command must return an error")
	}
	if got := s.OS(ctx); got != "linux" && got != "darwin" {
		t.Fatalf("unexpected OS %q", got)
	}
	home, _ := os.UserHomeDir()
	if got := s.BaseDir(); got != filepath.Join(home, ".gethost") {
		t.Fatalf("non-root users keep their files in ~/.gethost, got %q", got)
	}

	p := filepath.Join(t.TempDir(), "sub", "file with 'quote'.env")
	content := "A=1\nB=it's \"x\" $HOME\n"
	if err := s.WriteFile(ctx, p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	if string(got) != content || st.Mode().Perm() != 0o600 {
		t.Fatalf("content %q mode %v", got, st.Mode())
	}

	// again: the file is replaced, and nothing temporary stays behind
	if err := s.WriteFile(ctx, p, []byte("second\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(p)
	st, _ = os.Stat(p)
	if string(got) != "second\n" || st.Mode().Perm() != 0o644 {
		t.Fatalf("content %q mode %v", got, st.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".gethost-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}

	// many commands at once share the connection without exceeding the session limit
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := s.Output(ctx, fmt.Sprintf("echo n%d", i))
			if err != nil || out != fmt.Sprintf("n%d", i) {
				errs <- fmt.Errorf("%d: %q %v", i, out, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Somebody who can create files next to the target (a repository, in its checkout) must not be able
// to say where the content is written: the temporary name is not one that can be prepared.
func TestSSHWriteFileDoesNotWriteThroughAPreparedLink(t *testing.T) {
	hostKey, _ := newKey(t)
	clientSigner, clientKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")
	s := sshTo(t, srv, clientKey, "", func(k string) string { return k })

	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "work", "Dockerfile")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	// the name an earlier version wrote to first
	if err := os.Symlink(victim, p+".gethost-tmp"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := s.WriteFile(context.Background(), p, []byte("FROM scratch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("the file behind the link was written to: %q", got)
	}
	if got, _ := os.ReadFile(p); string(got) != "FROM scratch\n" {
		t.Fatalf("content %q", got)
	}
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the target is not a plain file: %v %v", fi, err)
	}
}

// The temporary file is created, never opened: one that already exists is left alone.
func TestSSHWriteFileCommandRefusesAnExistingTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	// the redirection used by SSH.WriteFile, aimed at a name that is taken
	l := &Local{}
	for _, taken := range []string{victim, link} {
		out, err := l.Output(context.Background(), "(umask 077 && set -C && echo overwritten > "+Quote(taken)+")")
		if err == nil {
			t.Errorf("%s was written to: %s", taken, out)
		}
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched" {
		t.Fatalf("content %q", got)
	}
}

func TestSSHRejectsChangedHostKey(t *testing.T) {
	hostKey, _ := newKey(t)
	otherKey, _ := newKey(t)
	clientSigner, clientKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")

	pinnedOther := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherKey.PublicKey())))
	s := sshTo(t, srv, clientKey, pinnedOther, func(string) string { t.Error("a pinned key must not be replaced"); return "" })
	_, err := s.Output(context.Background(), "echo hi")
	var hk *HostKeyError
	if err == nil || !(errors.As(err, &hk) || strings.Contains(err.Error(), "host key")) {
		t.Fatalf("want a host key error, got %v", err)
	}

	// the right pin works
	pinned := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey.PublicKey())))
	s2 := sshTo(t, srv, clientKey, pinned, nil)
	if out, err := s2.Output(context.Background(), "echo hi"); err != nil || out != "hi" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestSSHRejectsWrongClientKey(t *testing.T) {
	hostKey, _ := newKey(t)
	clientSigner, _ := newKey(t)
	_, strangerKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")
	s := sshTo(t, srv, strangerKey, "", nil)
	start := time.Now()
	if _, err := s.Output(context.Background(), "echo hi"); err == nil {
		t.Fatal("authentication must fail")
	}
	// the failure is remembered briefly instead of dialling again for every caller
	if _, err := s.Output(context.Background(), "echo hi"); err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("second attempt: %v after %v", err, time.Since(start))
	}
}

func TestSSHCancelKillsChildren(t *testing.T) {
	hostKey, _ := newKey(t)
	clientSigner, clientKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")
	s := sshTo(t, srv, clientKey, "", nil)
	testCancelKillsChildren(t, s, "echo started; sleep MARK | sleep MARK; echo finished", 4*time.Second)
	// the connection is still usable afterwards
	if out, err := s.Output(context.Background(), "echo again"); err != nil || out != "again" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestSSHReconnectsAfterServerRestart(t *testing.T) {
	hostKey, _ := newKey(t)
	clientSigner, clientKey := newKey(t)
	srv := startServer(t, hostKey, clientSigner.PublicKey(), "127.0.0.1:0")
	s := sshTo(t, srv, clientKey, "", nil)
	if _, err := s.Output(context.Background(), "echo one"); err != nil {
		t.Fatal(err)
	}
	// drop the connection behind the executor's back
	s.mu.Lock()
	c := s.client
	s.mu.Unlock()
	c.Close()
	if out, err := s.Output(context.Background(), "echo two"); err != nil || out != "two" {
		t.Fatalf("expected a transparent reconnect, got %q %v", out, err)
	}
}

func TestSSHPoolReplacesChangedServer(t *testing.T) {
	_, key1 := newKey(t)
	_, key2 := newKey(t)
	a := SSHFor(SSHConfig{ID: 9001, Host: "h", Port: 22, User: "root", PrivateKey: key1})
	if b := SSHFor(SSHConfig{ID: 9001, Host: "h", Port: 22, User: "root", PrivateKey: key1}); a != b {
		t.Fatal("same settings must reuse the pooled executor")
	}
	if c := SSHFor(SSHConfig{ID: 9001, Host: "h", Port: 22, User: "root", PrivateKey: key2}); c == a {
		t.Fatal("a different key must replace the pooled executor")
	}
	if d := SSHFor(SSHConfig{ID: 9001, Host: "h2", Port: 22, User: "root", PrivateKey: key2}); d == a {
		t.Fatal("a different host must replace the pooled executor")
	}
	if got := a.BaseDir(); got != "/var/lib/gethost" {
		t.Fatalf("root keeps files in /var/lib/gethost, got %q", got)
	}
	Forget(9001)
	poolMu.Lock()
	_, still := pool[9001]
	poolMu.Unlock()
	if still {
		t.Fatal("Forget must drop the pooled executor")
	}
}
