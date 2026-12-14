// Package changelog reads CHANGELOG.md: the versions of GET.host and what changed in each.
package changelog

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Unreleased is the name of the section that collects changes not released yet.
const Unreleased = "Unreleased"

// Entry is one version's section.
type Entry struct {
	Version string `json:"version"`        // "0.2.0", or Unreleased
	Date    string `json:"date,omitempty"` // "2026-12-14"; empty for Unreleased
	Notes   string `json:"notes"`          // Markdown
}

var (
	heading = regexp.MustCompile(`^## \[([^\]]+)\](?: - (\S+))?\s*$`)
	release = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)
)

// Parse reads the sections of a changelog, newest first, and refuses one that the release workflow or
// the dashboard would misread: a heading of another form, a version that is not X.Y.Z, a missing or
// impossible date, or versions that do not go down.
func Parse(text string) ([]Entry, error) {
	var out []Entry
	var notes []string
	flush := func() {
		if len(out) > 0 {
			out[len(out)-1].Notes = strings.TrimSpace(strings.Join(notes, "\n"))
		}
		notes = nil
	}
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if !strings.HasPrefix(line, "## ") {
			if len(out) > 0 {
				notes = append(notes, line)
			}
			continue
		}
		m := heading.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("line %d: a version heading reads ## [X.Y.Z] - YYYY-MM-DD, not %q", i+1, line)
		}
		e := Entry{Version: m[1], Date: m[2]}
		switch {
		case e.Version == Unreleased:
			if len(out) > 0 {
				return nil, fmt.Errorf("line %d: [%s] comes before every version", i+1, Unreleased)
			}
			if e.Date != "" {
				return nil, fmt.Errorf("line %d: [%s] has no date", i+1, Unreleased)
			}
		case !release.MatchString(e.Version):
			return nil, fmt.Errorf("line %d: %q is not a version of the form X.Y.Z", i+1, e.Version)
		default:
			if _, err := time.Parse("2006-01-02", e.Date); err != nil {
				return nil, fmt.Errorf("line %d: version %s needs its date as YYYY-MM-DD", i+1, e.Version)
			}
			for _, prev := range out {
				if prev.Version != Unreleased && Compare(prev.Version, e.Version) <= 0 {
					return nil, fmt.Errorf("line %d: version %s comes after %s, so it has to be older", i+1, e.Version, prev.Version)
				}
			}
		}
		flush()
		out = append(out, e)
	}
	flush()
	return out, nil
}

// Released leaves out the Unreleased section.
func Released(entries []Entry) []Entry {
	var out []Entry
	for _, e := range entries {
		if e.Version != Unreleased {
			out = append(out, e)
		}
	}
	return out
}

// Compare orders two X.Y.Z versions: below zero when a is older than b, zero when they are the same.
// Parts that are not numbers count as zero; Parse lets only proper versions through.
func Compare(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}
