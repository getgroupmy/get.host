package changelog

import (
	"strings"
	"testing"

	gethost "github.com/getgroupmy/get.host"
)

// The changelog that ships is one the release workflow and the dashboard can read.
func TestTheShippedChangelogReads(t *testing.T) {
	entries, err := Parse(gethost.Changelog)
	if err != nil {
		t.Fatal(err)
	}
	released := Released(entries)
	if len(released) == 0 {
		t.Fatal("no released version")
	}
	for _, e := range released {
		if e.Notes == "" {
			t.Errorf("version %s says nothing about what changed", e.Version)
		}
	}
}

func TestParse(t *testing.T) {
	text := "# Changelog\n\nIntro, with `## [X.Y.Z]` quoted.\n\n## [Unreleased]\n\n- soon\n\n" +
		"## [0.10.0] - 2026-12-20\n### Fixed\n- a\n\n## [0.9.1] - 2026-11-01\n\n- b\r\n"
	entries, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Version: Unreleased, Notes: "- soon"},
		{Version: "0.10.0", Date: "2026-12-20", Notes: "### Fixed\n- a"},
		{Version: "0.9.1", Date: "2026-11-01", Notes: "- b"},
	}
	if len(entries) != len(want) {
		t.Fatalf("got %+v", entries)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entry %d: got %+v, want %+v", i, entries[i], want[i])
		}
	}
	if r := Released(entries); len(r) != 2 || r[0].Version != "0.10.0" {
		t.Errorf("released: %+v", r)
	}
}

func TestParseRefusesWhatWouldBeMisread(t *testing.T) {
	for name, text := range map[string]string{
		"no brackets":          "## 1.0.0 - 2026-01-01\n- a\n",
		"not X.Y.Z":            "## [1.0] - 2026-01-01\n- a\n",
		"v prefix":             "## [v1.0.0] - 2026-01-01\n- a\n",
		"no date":              "## [1.0.0]\n- a\n",
		"impossible date":      "## [1.0.0] - 2026-13-40\n- a\n",
		"older first":          "## [1.0.0] - 2026-01-01\n- a\n## [1.1.0] - 2026-02-01\n- b\n",
		"same twice":           "## [1.0.0] - 2026-01-01\n- a\n## [1.0.0] - 2026-01-01\n- b\n",
		"unreleased after one": "## [1.0.0] - 2026-01-01\n- a\n## [Unreleased]\n- b\n",
		"unreleased with date": "## [Unreleased] - 2026-01-01\n- a\n",
	} {
		if _, err := Parse(text); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), "line ") {
			t.Errorf("%s: the error does not say where: %v", name, err)
		}
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.1.0", 0}, {"0.1.0", "0.2.0", -1}, {"0.10.0", "0.9.9", 1}, {"1.0.0", "0.99.99", 1}, {"0.1.2", "0.1.10", -1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
