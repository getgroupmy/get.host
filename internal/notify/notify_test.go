package notify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getgroupmy/get.host/internal/store"
)

func TestSend(t *testing.T) {
	var got *http.Request
	var body []byte
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer srv.Close()

	// Slack, Discord and anything else that takes JSON
	if err := Send(srv.URL+"/services/T000/secret-token", "deployment_failed", "web: deployment failed", "see the log"); err != nil {
		t.Fatal(err)
	}
	var doc map[string]string
	if err := json.Unmarshal(body, &doc); err != nil || got.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("not JSON: %v %q", err, body)
	}
	if doc["text"] != "*web: deployment failed*\nsee the log" || !strings.HasPrefix(doc["content"], "**web") || doc["event"] != "deployment_failed" || doc["message"] != "see the log" {
		t.Errorf("document: %v", doc)
	}

	// ntfy takes the text as it is and the title as a header
	if err := Send(srv.URL+"/ntfy/my-topic", "backup_failed", "Backup of pg failed", "disk full"); err != nil {
		t.Fatal(err)
	}
	if string(body) != "disk full" || got.Header.Get("Title") != "Backup of pg failed" || got.Header.Get("Tags") != "backup_failed" {
		t.Errorf("ntfy request: %q %v", body, got.Header)
	}

	// an answer that is not a success is an error; so is no answer — and neither repeats the address,
	// which is a credential
	status = 404
	err := Send(srv.URL+"/services/T000/secret-token", "test", "t", "m")
	if err == nil || !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error for a 404: %v", err)
	}
	srv.Close()
	err = Send(srv.URL+"/services/T000/secret-token", "test", "t", "m")
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error for an unreachable receiver: %v", err)
	}
	for _, bad := range []string{"", "hooks.example.com/x", "file:///etc/passwd", "ftp://example.com", "https://"} {
		if ValidURL(bad) == nil {
			t.Errorf("%q was accepted as a webhook URL", bad)
		}
	}
}

func TestEnabled(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	n := &Notifier{Store: st}
	// failures are reported unless switched off, successes only when switched on
	for event, want := range map[string]bool{
		"deployment_failed": true, "deployment_success": false, "backup_failed": true, "backup_success": false,
		"resource_down": true, "server_unreachable": true, "server_ready": true, "test": true,
	} {
		if got := n.Enabled(event); got != want {
			t.Errorf("default for %s: %v, want %v", event, got, want)
		}
	}
	st.SetSetting("notify_server_unreachable", "0")
	st.SetSetting("notify_backup_success", "1")
	if n.Enabled("server_unreachable") || n.Enabled("server_ready") || !n.Enabled("backup_success") {
		t.Error("the switches are not honoured")
	}
}
