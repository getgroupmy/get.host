// Package notify sends event notifications to a webhook (Slack, Discord, ntfy or any JSON endpoint).
package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

type Notifier struct{ Store *store.Store }

var client = &http.Client{Timeout: 10 * time.Second}

// Enabled reports whether an event type is switched on (all events default to on, except successes).
func (n *Notifier) Enabled(event string) bool {
	if event == "server_ready" {
		event = "server_unreachable" // "it is back" belongs to "it went away"
	}
	def := "1"
	if strings.HasSuffix(event, "_success") {
		def = "0"
	}
	return n.Store.Setting("notify_"+event, def) == "1"
}

func (n *Notifier) Notify(event, title, message string) {
	target := n.Store.Setting("notify_webhook_url", "")
	if target == "" || !n.Enabled(event) {
		return
	}
	go func() {
		if err := Send(target, event, title, message); err != nil {
			log.Printf("notify: %v", err)
		}
	}()
}

// ValidURL checks a notification webhook address.
func ValidURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the webhook URL must start with https:// or http://")
	}
	return nil
}

// isNtfy recognises ntfy topics (ntfy.sh, or "ntfy" in the host or path of a self-hosted one),
// which take the message as plain text.
func isNtfy(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Host+u.Path), "ntfy")
}

// Send delivers one notification and reports an error unless the receiver accepted it.
func Send(target, event, title, message string) error {
	if err := ValidURL(target); err != nil {
		return err
	}
	var req *http.Request
	var err error
	if isNtfy(target) {
		req, err = http.NewRequest("POST", target, strings.NewReader(message))
		if err == nil {
			req.Header.Set("Title", title)
			req.Header.Set("Tags", event)
		}
	} else {
		body, _ := json.Marshal(map[string]string{
			"text":    "*" + title + "*\n" + message,   // Slack
			"content": "**" + title + "**\n" + message, // Discord
			"event":   event, "title": title, "message": message,
		})
		req, err = http.NewRequest("POST", target, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "GET.host")
	resp, err := client.Do(req)
	if err != nil {
		// the URL usually carries a secret token: keep it out of logs and API answers
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("could not reach the webhook: %v", ue.Err)
		}
		return fmt.Errorf("could not reach the webhook")
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the webhook answered %s", resp.Status)
	}
	return nil
}
