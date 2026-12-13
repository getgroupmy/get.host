package docker

import (
	"strings"
	"testing"
)

func TestTraefikLabelsHTTPS(t *testing.T) {
	l := strings.Join(TraefikLabels("gh-abc", []string{"https://app.example.com/api"}, 3000), "\n")
	for _, want := range []string{
		"traefik.http.routers.gh-abc-0.rule=Host(`app.example.com`) && PathPrefix(`/api`)",
		"traefik.http.routers.gh-abc-0.tls.certresolver=letsencrypt",
		"traefik.http.routers.gh-abc-0-http.middlewares=gh-redirect-https",
		"traefik.http.services.gh-abc.loadbalancer.server.port=3000",
		"traefik.http.middlewares.gh-abc-strip-0.stripprefix.prefixes=/api",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("missing label %q in\n%s", want, l)
		}
	}
	if TraefikLabels("x", nil, 80) != nil {
		t.Error("no domains should yield no labels")
	}
}

func TestAppValidate(t *testing.T) {
	ok := &AppConfig{Source: "git", GitURL: "https://github.com/a/b.git", Domains: []string{"https://a.example.com"}}
	ok.Normalize()
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	bad := []AppConfig{
		{Source: "git", GitURL: "--upload-pack=evil"},
		{Source: "git", GitURL: "https://x/y", Branch: "main; rm -rf /"},
		{Source: "git", GitURL: "https://x/y", BaseDir: "../../etc"},
		{Source: "git", GitURL: "https://x/y", Domains: []string{"https://a.com`) || Host(`b.com"}},
		{Source: "git", GitURL: "https://x/y", PortMappings: []string{"80:80 -v /:/host"}},
		{Source: "git", GitURL: "https://x/y", MemoryLimit: "1g; reboot"},
		{Source: "image"},
	}
	for i, c := range bad {
		c.Normalize()
		if c.Validate() == nil {
			t.Errorf("case %d: expected validation error for %+v", i, c)
		}
	}
}

func TestComposeEnvFile(t *testing.T) {
	got := ComposeEnvFile(map[string]string{"A": "plain $x", "B": "it's", "C": "two\nlines"})
	want := "A='plain $x'\nB=\"it's\"\nC=\"two\\nlines\"\n"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestEnvFileMultiline(t *testing.T) {
	content, multi := EnvFile(map[string]string{"A": "1", "KEY": "-----BEGIN\nx\n-----END"})
	if content != "A=1\n" || multi["KEY"] == "" {
		t.Errorf("unexpected split: %q %v", content, multi)
	}
}

func TestDatabaseRunQuotesSecrets(t *testing.T) {
	cmd, err := DatabaseRun("u1", &DatabaseConfig{Engine: "redis", Password: "p'w"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, `--requirepass 'p'\''w'`) {
		t.Errorf("password not shell-quoted: %s", cmd)
	}
}
