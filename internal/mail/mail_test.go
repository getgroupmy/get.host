package mail

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestBuild(t *testing.T) {
	msg, err := build("GET.host <noreply@example.com>", Message{To: "ana@example.org", Subject: "Confirm your address", Body: "Hello\nline two"}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	s := string(msg)
	for _, want := range []string{"From: \"GET.host\" <noreply@example.com>\r\n", "To: ana@example.org\r\n", "Subject: Confirm your address\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n", "@example.com>\r\n", "\r\n\r\nHello\r\nline two\r\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("message lacks %q:\n%s", want, s)
		}
	}
	if m, _ := build("noreply@example.com", Message{To: "a@b.c", Subject: "Bestätigen"}, time.Now()); !strings.Contains(string(m), "Subject: =?utf-8?q?Best=C3=A4tigen?=") {
		t.Errorf("a subject that is not ASCII: %s", m)
	}
	for _, bad := range []Message{
		{To: "a@b.c\r\nBcc: everyone@example.com", Subject: "x"},
		{To: "a@b.c", Subject: "x\nBcc: everyone@example.com"},
		{To: "not an address", Subject: "x"},
	} {
		if _, err := build("noreply@example.com", bad, time.Now()); err == nil {
			t.Errorf("built %+v", bad)
		}
	}
}

// fakeSMTP is a mail server on this machine that takes one message, without encryption.
func fakeSMTP(t *testing.T, starttls bool) (port int, got chan string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got = make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r, w := bufio.NewReader(c), c
		say := func(s string) { w.Write([]byte(s + "\r\n")) }
		say("220 fake ESMTP")
		var data strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				if starttls {
					say("250-fake")
					say("250 STARTTLS")
				} else {
					say("250 fake")
				}
			case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
				data.WriteString(strings.TrimSpace(line) + "\n")
				say("250 ok")
			case cmd == "DATA":
				say("354 go on")
				for {
					l, err := r.ReadString('\n')
					if err != nil || l == ".\r\n" {
						break
					}
					data.WriteString(l)
				}
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				got <- data.String()
				return
			default:
				say("502 no")
			}
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, got
}

func TestSend(t *testing.T) {
	port, got := fakeSMTP(t, false)
	err := Send(context.Background(), Config{Host: "127.0.0.1", Port: port, From: "noreply@example.com"},
		Message{To: "ana@example.org", Subject: "Hi", Body: "first\n.dot line"})
	if err != nil {
		t.Fatal(err)
	}
	s := <-got
	for _, want := range []string{"MAIL FROM:<noreply@example.com>", "RCPT TO:<ana@example.org>", "Subject: Hi\r\n", "first\r\n..dot line\r\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("the server got no %q:\n%s", want, s)
		}
	}
}

// Only a mail server on this machine is spoken to without encryption; nothing is sent without one.
func TestEncryptionRule(t *testing.T) {
	for host, local := range map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true,
		"smtp.resend.com": false, "192.168.68.1": false, "localhost.example.com": false} {
		if thisMachine(host) != local {
			t.Errorf("%s counts as this machine: %v", host, !local)
		}
	}
	if err := Send(context.Background(), Config{}, Message{To: "a@b.c"}); err == nil {
		t.Error("sent without a mail server")
	}
}
