package api

import (
	"testing"

	"github.com/getgroupmy/get.host/internal/templates"
)

func TestRepoName(t *testing.T) {
	cases := map[[2]string]string{
		{"https://github.com/acme/web-app.git", ""}: "web-app",
		{"git@github.com:acme/api.git", ""}:         "api",
		{"", "nginx:alpine"}:                        "nginx",
		{"", "ghcr.io/acme/worker:1.2@sha256:abc"}:  "worker",
		{"", "localhost:5000/tool"}:                 "tool",
	}
	for in, want := range cases {
		if got := repoName(in[0], in[1]); got != want {
			t.Errorf("repoName(%q,%q)=%q want %q", in[0], in[1], got, want)
		}
	}
}

func TestTemplateSecrets(t *testing.T) {
	for _, tp := range templates.All {
		s := templates.GenerateSecrets(tp.Compose)
		for k, v := range s {
			if v == "" {
				t.Errorf("%s: empty secret %s", tp.ID, k)
			}
		}
		if tp.MainService == "" || tp.Port == 0 {
			t.Errorf("%s: missing main service or port", tp.ID)
		}
	}
}
