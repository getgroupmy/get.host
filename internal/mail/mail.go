// Package mail sends the few emails GET.host writes itself (confirming an address), over SMTP.
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// Config is an SMTP account: Resend, Postmark, SES, Mailgun, a mail provider's own server …
type Config struct {
	Host     string
	Port     int // 465: TLS from the start; anything else (587, 25): STARTTLS
	User     string
	Password string
	From     string // the sender, "GET.host <noreply@example.com>" or an address alone
}

// Configured reports whether there is enough to send at all.
func (c Config) Configured() bool { return c.Host != "" && c.From != "" }

// Message is a plain-text email.
type Message struct {
	To, Subject, Body string
}

// build writes the message as sent: headers, then the body, with CRLF line ends.
func build(from string, m Message, now time.Time) ([]byte, error) {
	for _, v := range []string{from, m.To, m.Subject} {
		if strings.ContainsAny(v, "\r\n") {
			return nil, errors.New("a line break in a mail header")
		}
	}
	sender, err := mail.ParseAddress(from)
	if err != nil {
		return nil, fmt.Errorf("the sender %q is not an address", from)
	}
	if _, err := mail.ParseAddress(m.To); err != nil {
		return nil, fmt.Errorf("the recipient %q is not an address", m.To)
	}
	id := make([]byte, 12)
	rand.Read(id)
	domain := sender.Address[strings.LastIndex(sender.Address, "@")+1:]
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", sender.String())
	fmt.Fprintf(&b, "To: %s\r\n", m.To)
	fmt.Fprintf(&b, "Subject: %s\r\n", mimeWord(m.Subject))
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s@%s>\r\n", hex.EncodeToString(id), domain)
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	// (a line that starts with a dot is escaped by net/smtp's writer)
	for _, line := range strings.Split(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\n") {
		b.WriteString(line + "\r\n")
	}
	return []byte(b.String()), nil
}

// mimeWord encodes a header value that is not plain ASCII.
func mimeWord(s string) string {
	for _, r := range s {
		if r > 126 {
			return "=?utf-8?q?" + qEncode(s) + "?="
		}
	}
	return s
}

func qEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		switch {
		case c == ' ':
			b.WriteByte('_')
		case c >= '0' && c <= '9', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "=%02X", c)
		}
	}
	return b.String()
}

// thisMachine reports whether host is this machine, the one place a mail server may be spoken to
// without encryption.
func thisMachine(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// Send delivers a message through the SMTP server of c. The connection is encrypted (TLS from the
// start on port 465, STARTTLS elsewhere) unless the server is this machine.
func Send(ctx context.Context, c Config, m Message) error {
	if !c.Configured() {
		return errors.New("no mail server is set up")
	}
	msg, err := build(c.From, m, time.Now())
	if err != nil {
		return err
	}
	sender, _ := mail.ParseAddress(c.From)
	to, _ := mail.ParseAddress(m.To)
	port := c.Port
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(port))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("could not reach the mail server %s: %w", addr, err)
	}
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	tlsConfig := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if port == 465 {
		conn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("the mail server %s: %w", addr, err)
	}
	defer client.Close()
	local := thisMachine(c.Host)
	if port != 465 {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsConfig); err != nil {
				return fmt.Errorf("the mail server %s: %w", addr, err)
			}
		} else if !local {
			return fmt.Errorf("the mail server %s offers no encryption (STARTTLS): use port 465 or 587", addr)
		}
	}
	if c.User != "" {
		if err := client.Auth(smtp.PlainAuth("", c.User, c.Password, c.Host)); err != nil {
			return fmt.Errorf("the mail server refused the user name or password: %w", err)
		}
	}
	if err := client.Mail(sender.Address); err != nil {
		return fmt.Errorf("the mail server refused the sender %s: %w", sender.Address, err)
	}
	if err := client.Rcpt(to.Address); err != nil {
		return fmt.Errorf("the mail server refused the recipient: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("the mail server did not take the message: %w", err)
	}
	return client.Quit()
}
