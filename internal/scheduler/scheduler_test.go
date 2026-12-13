package scheduler

import (
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

func TestBackupInterval(t *testing.T) {
	for schedule, want := range map[string]time.Duration{
		"hourly": time.Hour, "daily": 24 * time.Hour, "weekly": 7 * 24 * time.Hour, "off": 0, "": 0, "yearly": 0,
	} {
		if got := backupInterval(schedule); got != want {
			t.Errorf("backupInterval(%q) = %v, want %v", schedule, got, want)
		}
	}
}

func TestBackupDue(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	// history is newest first; each entry is a status and how long ago the backup was made
	type past struct {
		status string
		ago    time.Duration
	}
	day := 24 * time.Hour
	cases := []struct {
		name    string
		every   time.Duration
		history []past
		want    bool
	}{
		{"schedule off", 0, nil, false},
		{"never backed up", day, nil, true},
		{"backed up an hour ago", day, []past{{"success", time.Hour}}, false},
		{"backed up a day ago", day, []past{{"success", day}}, true},
		{"one is running", day, []past{{"running", 3 * day}, {"success", 4 * day}}, false},
		{"failed half an hour ago", day, []past{{"failed", 30 * time.Minute}, {"success", day}}, false},
		{"failed an hour ago: try again", day, []past{{"failed", time.Hour}, {"success", day + time.Hour}}, true},
		{"failed three times: one more early try", day, []past{{"failed", time.Hour}, {"failed", 2 * time.Hour}, {"failed", 3 * time.Hour}, {"success", 2 * day}}, true},
		{"failed four times: back to the normal rhythm", day, []past{{"failed", time.Hour}, {"failed", 2 * time.Hour}, {"failed", 3 * time.Hour}, {"failed", 4 * time.Hour}}, false},
		{"failed four times, a day ago", day, []past{{"failed", day}, {"failed", day + time.Hour}, {"failed", day + 2*time.Hour}, {"failed", day + 3*time.Hour}}, true},
		{"an old failure before a success does not count", day, []past{{"success", 2 * time.Hour}, {"failed", 3 * time.Hour}}, false},
		{"hourly, failed 20 minutes ago", time.Hour, []past{{"failed", 20 * time.Minute}}, false},
		{"hourly, failed an hour ago", time.Hour, []past{{"failed", time.Hour}}, true},
	}
	for _, c := range cases {
		var history []store.Backup
		for _, p := range c.history {
			history = append(history, store.Backup{Status: p.status, CreatedAt: now.Add(-p.ago)})
		}
		if got := backupDue(history, c.every, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
