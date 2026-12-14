package update

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/getgroupmy/get.host/internal/store"
)

// The settings this file reads and writes.
const (
	// SettingMode: "off" (GitHub is never asked), "notify" (look for releases and say so) or "auto"
	// (also install them at SettingHour).
	SettingMode = "updates"
	// SettingHour: the hour of the day, local time, at which "auto" installs (0-23).
	SettingHour = "update_hour"
	// settingSeen: the newest release a notification has been sent for.
	settingSeen = "update_seen"
	// settingPending: the version an installation was put in place for, until the next start says
	// whether it runs.
	settingPending = "update_pending"
	// settingFailed: the newest release a failed automatic installation was reported for.
	settingFailed = "update_failed"
)

const (
	DefaultMode = "notify"
	DefaultHour = 4
)

// How often the background loop looks at the time, and asks GitHub.
var (
	tickEvery  = 10 * time.Minute
	checkEvery = 6 * time.Hour
	retryAfter = time.Hour
	firstTick  = time.Minute
)

// Auto runs the background part: it looks for releases while the settings allow it, tells about a new
// one once, installs it at the chosen hour where that is switched on, and reports after a restart
// whether an installed version came up.
type Auto struct {
	Updater *Updater
	Store   *store.Store
	// Idle reports whether a restart would interrupt nothing (see deploy.Engine.Idle).
	Idle func() bool
	// Restart stops GET.host, for its service to start the new binary.
	Restart func()
	// Notify sends a notification (see notify.Notifier).
	Notify func(event, title, message string)
	// Now stands in for time.Now in tests.
	Now func() time.Time

	lastCheck                time.Time // when this loop last asked GitHub (by Now)
	failedVersion, failedDay string    // an automatic installation that failed: not tried again that day
}

// Mode returns the update setting and the hour for automatic installs.
func Mode(st *store.Store) (string, int) {
	mode := st.Setting(SettingMode, DefaultMode)
	if mode != "off" && mode != "auto" {
		mode = DefaultMode
	}
	hour, err := strconv.Atoi(st.Setting(SettingHour, strconv.Itoa(DefaultHour)))
	if err != nil || hour < 0 || hour > 23 {
		hour = DefaultHour
	}
	return mode, hour
}

func (a *Auto) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Started reports on an installation the previous run made: the version that runs now is the one put
// in place, or it is not.
func (a *Auto) Started() {
	pending := a.Store.Setting(settingPending, "")
	if pending == "" {
		return
	}
	a.Store.SetSetting(settingPending, "")
	if rel, _ := ReleaseOf(a.Updater.Current); rel == pending {
		log.Printf("updated to GET.host %s", pending)
		a.Store.Audit("GET.host", "updated", pending)
		a.Notify("update", "GET.host was updated", "GET.host "+pending+" is running.")
		return
	}
	log.Printf("GET.host %s was installed, but %s started", pending, a.Updater.Current)
	a.Notify("update", "GET.host update did not start",
		fmt.Sprintf("GET.host %s was put in place, but %s started. The binary that ran before is kept as gethost.previous next to it.", pending, a.Updater.Current))
}

// Installed records a version that was put in place, for the next start to report on.
func (a *Auto) Installed(version string) {
	a.Store.SetSetting(settingPending, version)
}

// Run blocks until ctx ends.
func (a *Auto) Run(ctx context.Context) {
	a.Started()
	timer := time.NewTimer(firstTick)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		a.tick(ctx)
		timer.Reset(tickEvery)
	}
}

// tick is one round: ask GitHub when it is time to, tell about a new release, install it when due.
func (a *Auto) tick(ctx context.Context) {
	mode, hour := Mode(a.Store)
	if mode == "off" {
		return
	}
	u := a.Updater
	if a.lastCheck.IsZero() || a.now().Sub(a.lastCheck) >= checkEvery {
		a.lastCheck = a.now()
		if err := u.Check(ctx); err != nil {
			log.Printf("update check: %v", err)
			// GitHub or the network may be down for a while: try again in an hour, not in six
			a.lastCheck = a.lastCheck.Add(retryAfter - checkEvery)
			return
		}
	}
	s := u.Status()
	if !s.Available || s.Latest == nil {
		return
	}
	if a.Store.Setting(settingSeen, "") != s.Latest.Version {
		a.Store.SetSetting(settingSeen, s.Latest.Version)
		msg := fmt.Sprintf("GET.host %s is available (this is %s). See the Changelog page of the dashboard.", s.Latest.Version, s.Current)
		if mode == "auto" && s.ReleaseBuild && s.Reason == "" {
			msg = fmt.Sprintf("GET.host %s is available (this is %s); it will be installed at %02d:00.", s.Latest.Version, s.Current, hour)
		}
		a.Notify("update", "GET.host update available", msg)
	}
	// Only a release build installs by itself: a build from other sources may be ahead of the release.
	now := a.now()
	if mode != "auto" || !s.ReleaseBuild || s.Reason != "" || now.Hour() != hour || !a.Idle() {
		return
	}
	today := now.Format("2006-01-02")
	if a.failedVersion == s.Latest.Version && a.failedDay == today {
		return
	}
	version, err := u.Install(ctx)
	if err != nil {
		log.Printf("automatic update to %s: %v", s.Latest.Version, err)
		a.failedVersion, a.failedDay = s.Latest.Version, today
		if a.Store.Setting(settingFailed, "") != s.Latest.Version {
			a.Store.SetSetting(settingFailed, s.Latest.Version)
			a.Notify("update", "GET.host update failed", fmt.Sprintf("GET.host %s could not be installed: %v. It is tried again at %02d:00 tomorrow.", s.Latest.Version, err, hour))
		}
		return
	}
	log.Printf("GET.host %s is in place: restarting", version)
	a.Installed(version)
	a.Restart()
}
