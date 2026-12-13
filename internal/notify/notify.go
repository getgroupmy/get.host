// Package notify sends event notifications to a webhook (Slack, Discord, ntfy or any JSON endpoint).
package notify

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

type Notifier struct{ Store *store.Store }

var client = &http.Client{Timeout: 10 * time.Second}

// Enabled reports whether an event type is switched on (all events default to on, except successes).
func (n *Notifier) Enabled(event string) bool {
	def := "1"
	if strings.HasSuffix(event, "_success") {
		def = "0"
	}
	return n.Store.Setting("notify_"+event, def) == "1"
}

func (n *Notifier) Notify(event, title, message string) {
	url := n.Store.Setting("notify_webhook_url", "")
	if url == "" || !n.Enabled(event) {
		return
	}
	go func() {
		if err := Send(url, event, title, message); err != nil {
			log.Printf("notify: %v", err)
		}
	}()
}

func Send(url, event, title, message string) error {
	var req *http.Request
	var err error
	if strings.Contains(url, "ntfy") {
		req, err = http.NewRequest("POST", url, strings.NewReader(message))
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
		req, err = http.NewRequest("POST", url, bytes.NewReader(body))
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
		return err
	}
	resp.Body.Close()
	return nil
}
