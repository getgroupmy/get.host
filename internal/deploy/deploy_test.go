package deploy

import "testing"

func TestAggregateStatus(t *testing.T) {
	cases := map[string][]string{
		"stopped":    nil,
		"running":    {"running", "running"},
		"degraded":   {"running", "exited"},
		"exited":     {"exited"},
		"restarting": {"running", "restarting"},
	}
	for want, in := range cases {
		if got := AggregateStatus(in); got != want {
			t.Errorf("%v: got %s want %s", in, got, want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	if got := redactURL("https://user:tok@github.com/a/b.git"); got != "https://%2A%2A%2A@github.com/a/b.git" && got != "https://***@github.com/a/b.git" {
		t.Errorf("token leaked: %s", got)
	}
}
