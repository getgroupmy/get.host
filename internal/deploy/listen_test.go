package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getgroupmy/get.host/internal/docker"
	"github.com/getgroupmy/get.host/internal/store"
	"github.com/getgroupmy/get.host/internal/templates"
)

// A container that runs is not yet one that answers. Found with n8n on a real server: it ran for
// twenty seconds, gave up because it could not open its port, was started again by Docker — and each
// deployment succeeded, with "Bad Gateway" at its address.

// fromProxy and fromHelper are how the engine puts a question to a container (see asker): from the
// proxy's own container or, without a proxy, from the helper image.
func fromProxy(question string) string {
	return "docker exec gethost-proxy sh -c " + q(question+" >/dev/null 2>&1 && echo yes || echo no")
}

func fromHelper(question string) string {
	return "docker run --rm --network gethost " + docker.LocalNames + " busybox:1.36 sh -c " + q(question+" >/dev/null 2>&1 && echo yes || echo no")
}

// forPort is the question whether a container accepts connections on a port.
func forPort(container string, port int) string {
	return fmt.Sprintf("nc -z -w 3 %s %d", q(container), port)
}

var portSelfTest = fromProxy("nc -z -w 3 127.0.0.1 8082")

const (
	no = "no\n" // what a question prints that was put and not answered
	// in every question for the port of an application's new container (they are named gh-<uuid>-<deployment>)
	asksNew = `nc -z -w 3 '\''gh-`
	gone    = "exit status 1: Error response from daemon: No such container: gethost-proxy"
)

// quick makes the engine look often and give up soon, for the length of a test.
func quick(t *testing.T, wait time.Duration) {
	t.Helper()
	every, was := pollEvery, startupWait
	pollEvery, startupWait = time.Millisecond, wait
	t.Cleanup(func() { pollEvery, startupWait = every, was })
}

// soon sets how long a port is waited for where nothing answered before.
func soon(t *testing.T, wait time.Duration) {
	t.Helper()
	was := answerWait
	answerWait = wait
	t.Cleanup(func() { answerWait = was })
}

// replaced is an application with a domain that is deployed while a version of it answers: the
// container "old1", which accepts connections on its port unless a test says otherwise.
func replaced(t *testing.T, cfg docker.AppConfig) (*fixture, *store.Resource) {
	t.Helper()
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", live: "old1"}
	if cfg.Port == 0 {
		cfg.Port = 80
	}
	r := f.app(cfg, dock)
	dock.labels = liveLabels(r.UUID, cfg.Port)
	return f, r
}

// closed answers every question for the port of a new container with no.
func closed(cmd string) (string, bool, error) {
	if strings.Contains(cmd, asksNew) {
		return no, true, nil
	}
	return "", false, nil
}

// A wait of minutes does not leave the log silent: it says that it goes on, and for how long it may.
// A wait that is over within the first minute says nothing of the kind, and neither does one whose
// time is up.
func TestALongWaitForAnAnswerSaysThatItGoesOn(t *testing.T) {
	const still = "Still no answer after "
	// The new container takes `takes` for each of its answers, and says no before the opensAt-th
	// (0: always). The time an answer takes is what this test goes by: it cannot be shortened by a
	// machine that is slow, only made longer.
	deploy := func(wait, say, takes time.Duration, opensAt int32) (*fixture, *store.Deployment) {
		t.Helper()
		quick(t, wait)
		was := sayEvery
		sayEvery = say
		t.Cleanup(func() { sayEvery = was })
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		var asked atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			if !strings.Contains(cmd, asksNew) {
				return "", false, nil
			}
			time.Sleep(takes)
			if opensAt == 0 || asked.Add(1) < opensAt {
				return no, true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d
	}

	// every answer takes longer than the pause between two such lines: one line after each of the
	// three times it says no, before the port opens at the fourth ask
	f, d := deploy(time.Minute, 20*time.Millisecond, 25*time.Millisecond, 4)
	f.waitStatus(d, "success")
	logs := f.logs(d)
	if n := strings.Count(logs, still); n != 3 || !strings.Contains(logs, "; waiting for up to 1m0s.") {
		t.Errorf("said %d times that the wait goes on, want 3 times, with the time it may take:\n%s", n, logs)
	}

	// the time is up when the first answer comes: nothing goes on any more
	f, d = deploy(50*time.Millisecond, 10*time.Millisecond, 100*time.Millisecond, 0)
	f.waitStatus(d, "failed")
	if logs := f.logs(d); strings.Contains(logs, still) || !strings.Contains(logs, "nothing accepts connections on port 3000 after 50ms.") {
		t.Errorf("a wait that is over says that it goes on:\n%s", logs)
	}

	// opens at the third ask, long before the first such line is due
	f, d = deploy(time.Minute, time.Minute, 0, 3)
	f.waitStatus(d, "success")
	if logs := f.logs(d); strings.Contains(logs, still) || !strings.Contains(logs, "Port 3000 accepts connections.") {
		t.Errorf("a wait of milliseconds says that it goes on:\n%s", logs)
	}
}

func TestRolloutWaitsForThePortBeforeTheNewContainerTakesRequests(t *testing.T) {
	quick(t, time.Minute)
	web := docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}

	// the port is open by the time the container counts as running: one question, not a word
	f, r := replaced(t, web)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	tried, old, started := f.ex.step(portSelfTest), f.ex.exact(fromProxy(forPort("old1", 3000))), f.ex.step("--name '"+name+"'")
	asked, goLive := f.ex.exact(fromProxy(forPort(name, 3000))), f.ex.step("docker network connect --alias 'gh-"+r.UUID+"-live' gethost-ingress '"+name+"'")
	if !(tried >= 0 && tried < old && old < started && started < asked && asked < goLive) {
		t.Fatalf("the tool is tried (%d), the running version is asked for its port (%d), the new one is started (%d) and asked (%d), then it takes requests (%d)\n%s",
			tried, old, started, asked, goLive, strings.Join(f.ex.cmds, "\n"))
	}
	if logs := f.logs(d); strings.Contains(logs, "accept connections") || strings.Contains(logs, "accepts connections") {
		t.Errorf("a port that was open at once is mentioned:\n%s", logs)
	}

	// it opens at the fourth look: the old container answers until then, and is removed after
	f, r = replaced(t, web)
	var looks atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, asksNew) && looks.Add(1) < 4 {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name = "gh-" + r.UUID + "-" + d.UUID[:8]
	if n := looks.Load(); n != 4 {
		t.Errorf("asked %d times, want 4", n)
	}
	open := f.ex.lastStep(fromProxy(forPort(name, 3000)))
	goLive, remove := f.ex.step("gethost-ingress '"+name+"'"), f.ex.step("docker stop -t 15 old1")
	if !(open >= 0 && open < goLive && goLive < remove) {
		t.Errorf("the port answers (%d), the new container takes requests (%d), the old one goes (%d)\n%s", open, goLive, remove, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "Waiting for port 3000 to accept connections…", "Port 3000 accepts connections.")
}

func TestRolloutKeepsTheOldVersionWhenTheNewOneNeverOpensItsPort(t *testing.T) {
	quick(t, 30*time.Millisecond)
	f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
	f.answer(closed)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	f.hasLog(d, "nothing accepts connections on port 3000 after 30ms. The application has to listen on that port, and on all interfaces (0.0.0.0) rather than on localhost alone",
		"The new container did not become healthy — its last log lines:")
	if f.ex.ran("gethost-ingress '" + name + "'") {
		t.Error("a container whose port never opened was put behind the live name")
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old1") {
		t.Errorf("the container that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.lastStep("docker rm -f -v '"+name+"' >/dev/null 2>&1") < f.ex.step(fromProxy(forPort(name, 3000))) {
		t.Error("the container that does not answer stays")
	}
}

// The port is a condition only where something is lost without it: where the version in place
// answers. An application that serves no requests has an address all the same — the dashboard gives
// every application one — and must not fail for that, at its first deployment or at any later one.
func TestWhereNothingAnsweredBeforeAClosedPortIsNoFailure(t *testing.T) {
	quick(t, time.Minute)
	soon(t, 30*time.Millisecond)
	web := docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}
	const (
		warning = `WARNING: nothing accepts connections on port 3000 after 30ms, so requests to this application's address get "Bad Gateway" until something does.`
		wayOut  = "An application that serves no requests (a worker, a bot) needs no address: remove its domains in the settings"
	)
	removedAfter := func(f *fixture, name string) bool {
		return f.ex.lastStep("docker rm -f -v '"+name+"' >/dev/null 2>&1") > f.ex.step(fromProxy(forPort(name, 3000)))
	}

	// the first deployment
	f := newFixture(t)
	r := f.app(web, &appDocker{})
	f.answer(closed)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	f.hasLog(d, "Waiting for port 3000 to accept connections…", warning, wayOut, "Live at https://web.example.com")
	if f.ex.exact(fromProxy(forPort(name, 3000))) < 0 || removedAfter(f, name) {
		t.Errorf("the container is asked, and stays although it does not answer\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// … which is over when the port opens, without a warning (a minute to do that in: no machine is
	// too slow for three questions)
	soon(t, time.Minute)
	f = newFixture(t)
	r = f.app(web, &appDocker{})
	var asked atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, asksNew) && asked.Add(1) < 3 {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	if logs := f.logs(d); strings.Contains(logs, "WARNING: nothing accepts") || !strings.Contains(logs, "Port 3000 accepts connections.") {
		t.Errorf("a port that opened is warned about, or not reported:\n%s", logs)
	}
	soon(t, 30*time.Millisecond)

	// a later deployment: the version in place does not answer either (asked twice, to be sure)
	f, r = replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, `nc -z -w 3 '\''`) { // the old container and the new one
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name = "gh-" + r.UUID + "-" + d.UUID[:8]
	f.hasLog(d, warning, wayOut)
	f.ex.mu.Lock()
	twice := 0
	for _, c := range f.ex.cmds {
		if c == fromProxy(forPort("old1", 3000)) {
			twice++
		}
	}
	f.ex.mu.Unlock()
	goLive, remove := f.ex.step("gethost-ingress '"+name+"'"), f.ex.step("docker stop -t 15 old1")
	if twice != 2 || goLive < 0 || remove < goLive {
		t.Errorf("the old container is asked twice (%d times), then the new one takes its place (%d) and it goes (%d)\n%s", twice, goLive, remove, strings.Join(f.ex.cmds, "\n"))
	}

	// a container that gives up again and again is a failure all the same
	f = newFixture(t)
	r = f.app(web, &appDocker{})
	var looks atomic.Int32
	asked.Store(0)
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.Contains(cmd, asksNew):
			asked.Add(1)
			return no, true, nil
		case strings.Contains(cmd, "{{.State.Status}}|") && asked.Load() > 0:
			return fmt.Sprintf("running|healthy|%d|0\n", looks.Add(1)), true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "the container keeps crashing (restarted 3 times)")
}

// One that gives up after half a minute and is started again by Docker does so again and again, at a
// pace that the minute for a port where nothing answered before does not show: once a container has
// been started again while its port is waited for, it is watched for as long as one that has to answer.
// One that settles is welcome; one that keeps giving up fails.
func TestAContainerStartedAgainWhileItsPortIsWaitedForIsWatchedLonger(t *testing.T) {
	quick(t, time.Minute)
	soon(t, 30*time.Millisecond)
	const longer = "The container was started again meanwhile: waiting for up to 1m0s, to see whether it settles."
	// Every answer takes 20ms, so the second look comes after the 30ms. restartsAt says how often the
	// container has been started again by each look, opensAt at which question its port opens (0: never).
	deploy := func(restartsAt func(look int32) int, opensAt int32) (*fixture, *store.Deployment) {
		t.Helper()
		f := newFixture(t)
		r := f.app(docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}, &appDocker{})
		var asked, looks atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch {
			case strings.Contains(cmd, asksNew):
				time.Sleep(20 * time.Millisecond)
				if n := asked.Add(1); opensAt == 0 || n < opensAt {
					return no, true, nil
				}
				return "", false, nil
			case strings.Contains(cmd, "{{.State.Status}}|") && asked.Load() > 0:
				return fmt.Sprintf("running|none|%d|0\n", restartsAt(looks.Add(1))), true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d
	}

	// started again once, and its port opens at the fourth question
	f, d := deploy(func(int32) int { return 1 }, 4)
	f.waitStatus(d, "success")
	f.hasLog(d, longer, "Port 3000 accepts connections.")
	if strings.Contains(f.logs(d), "WARNING: nothing accepts") {
		t.Errorf("a port that opened is warned about:\n%s", f.logs(d))
	}

	// started again at every other look: the third time is a crash, long after the 30ms
	f, d = deploy(func(look int32) int { return int(look+1) / 2 }, 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, longer, "the container keeps crashing (restarted 3 times)")
	if n := strings.Count(f.logs(d), "The container was started again meanwhile"); n != 1 {
		t.Errorf("said %d times that the wait is longer now, want once:\n%s", n, f.logs(d))
	}

	// started again once, and its port never opens: told about after the longer time
	quick(t, 150*time.Millisecond)
	f, d = deploy(func(int32) int { return 1 }, 0)
	f.waitStatus(d, "success")
	f.hasLog(d, "The container was started again meanwhile: waiting for up to 150ms", "WARNING: nothing accepts connections on port 3000 after 150ms,")
}

// A look at the container that fails for a moment does not end a wait of minutes: the server may have
// been out of reach (an SSH connection that is made anew, a Docker that is busy). Three in a row do,
// once they have failed for lostFor (see TestAServerOutOfReachForAMomentDoesNotEndTheWait).
func TestALookThatFailsForAMomentDoesNotEndTheWait(t *testing.T) {
	quick(t, time.Minute)
	was := lostFor
	lostFor = 0 // three in a row end the wait here, however soon
	t.Cleanup(func() { lostFor = was })
	const lost = "exit status 255: Connection reset by peer"
	// fails says which looks at the new container fail; opensAt is as above
	deploy := func(fails func(look int32) bool, opensAt int32) (*fixture, *store.Deployment, *atomic.Int32) {
		t.Helper()
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		var asked, looks atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch {
			case strings.Contains(cmd, asksNew):
				if n := asked.Add(1); opensAt == 0 || n < opensAt {
					return no, true, nil
				}
				return "", false, nil
			case strings.Contains(cmd, "{{.State.Status}}|") && asked.Load() > 0 && fails(looks.Add(1)):
				return "", true, errors.New(lost)
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d, &asked
	}

	// two looks fail, then the port opens
	f, d, _ := deploy(func(look int32) bool { return look <= 2 }, 4)
	f.waitStatus(d, "success")
	f.hasLog(d, "Port 3000 accepts connections.")

	// two fail, one does not, two fail again: never three in a row
	f, d, _ = deploy(func(look int32) bool { return look != 3 }, 6)
	f.waitStatus(d, "success")

	// The very first look, when the wait begins, is no more than the others: the look after which the
	// container counts as running works, and fail says how each look after that goes ("": it works).
	// The port opens at the third question.
	from := func(fail func(look int32) string) (*fixture, *store.Deployment, *atomic.Int32) {
		t.Helper()
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		var states, questions atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch {
			case strings.Contains(cmd, asksNew):
				if questions.Add(1) < 3 {
					return no, true, nil
				}
				return "", false, nil
			case strings.Contains(cmd, "{{.State.Status}}|"):
				if n := states.Add(1); n > 1 && fail(n-1) != "" {
					return "", true, errors.New(fail(n - 1))
				}
				return "running|healthy|0|0\n", true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d, &questions
	}
	// it fails, the next ones work
	f, d, _ = from(func(look int32) string {
		if look == 1 {
			return lost
		}
		return ""
	})
	f.waitStatus(d, "success")
	f.hasLog(d, "Port 3000 accepts connections.")
	// it fails, and the next two: three in a row
	f, d, questions := from(func(int32) string { return lost })
	f.waitStatus(d, "failed")
	f.hasLog(d, lost)
	if n := questions.Load(); n != 2 {
		t.Errorf("asked %d times, want twice: the first look is one of the three", n)
	}
	// the container is gone by then: not asked at all
	f, d, questions = from(func(int32) string { return "exit status 1: Error: No such object: gh-web" })
	f.waitStatus(d, "failed")
	if n := questions.Load(); n != 0 {
		t.Errorf("a container that is gone was asked %d times", n)
	}

	// three in a row: that is said, and not held against the port
	f, d, asked := deploy(func(int32) bool { return true }, 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, lost)
	if logs := f.logs(d); strings.Contains(logs, "nothing accepts connections") || asked.Load() != 3 {
		t.Errorf("asked %d times, want 3, or the port is blamed:\n%s", asked.Load(), logs)
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old1") {
		t.Errorf("the container that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// While the server is out of reach, every command fails, a question as well as a look at the container —
// and the SSH executor gives the failure to connect back for some seconds without trying again, so that
// looks a few seconds apart all see the same one. The wait goes on until the looks have failed for
// lostFor, and says why there is no question.
func TestAServerOutOfReachForAMomentDoesNotEndTheWait(t *testing.T) {
	quick(t, time.Minute)
	was := lostFor
	lostFor = 300 * time.Millisecond
	t.Cleanup(func() { lostFor = was })
	const refused = "ssh 10.0.0.5:22: connect: connection refused"
	// out is how long the server is out of reach from the moment the new container has been asked twice
	// (0: from then on); its port opens at the fifth question
	deploy := func(out time.Duration) (*fixture, *store.Deployment, *atomic.Int64) {
		t.Helper()
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		pollEvery = 10 * time.Millisecond // quick puts it back
		var questions atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			if strings.Contains(cmd, asksNew) && questions.Add(1) < 5 {
				return no, true, nil
			}
			return "", false, nil
		})
		var began atomic.Int64 // when the server went out of reach (UnixNano)
		f.ex.mu.Lock()
		inner := f.ex.handle
		f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
			if questions.Load() >= 2 {
				began.CompareAndSwap(0, time.Now().UnixNano())
				if out == 0 || time.Since(time.Unix(0, began.Load())) < out {
					return "", errors.New(refused)
				}
			}
			return inner(ctx, cmd)
		}
		f.ex.mu.Unlock()
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d, &began
	}

	// out of reach for longer than three looks take: they are not the end of the wait
	f, d, _ := deploy(100 * time.Millisecond)
	f.waitStatus(d, "success")
	f.hasLog(d, "Docker on the server cannot be reached at the moment ("+refused+"): trying again.", "Port 3000 accepts connections.")
	if logs := f.logs(d); strings.Contains(logs, "The question cannot be put") || strings.Contains(logs, "not checked") {
		t.Errorf("the proxy or the port is blamed for a server out of reach:\n%s", logs)
	}

	// out of reach for good: the wait ends once the looks have failed for lostFor, not before
	f, d, began := deploy(0)
	f.waitStatus(d, "failed")
	if took := time.Since(time.Unix(0, began.Load())); took < lostFor {
		t.Errorf("the wait ended %v after the server went out of reach, before lostFor (%v)", took, lostFor)
	}
	f.hasLog(d, refused)
	if logs := f.logs(d); strings.Contains(logs, "nothing accepts connections") {
		t.Errorf("the port is blamed for a server out of reach:\n%s", logs)
	}
}

// outage makes every command fail with err for lasts from the moment begin is called.
func outage(f *fixture, err string, lasts time.Duration) (begin func()) {
	var since atomic.Int64
	f.ex.mu.Lock()
	inner := f.ex.handle
	f.ex.handle = func(ctx context.Context, cmd string) (string, error) {
		if s := since.Load(); s != 0 && time.Since(time.Unix(0, s)) < lasts {
			return "", errors.New(err)
		}
		return inner(ctx, cmd)
	}
	f.ex.mu.Unlock()
	return func() { since.CompareAndSwap(0, time.Now().UnixNano()) }
}

// A wait whose time is over while the server is out of reach ends with that reason: the port is not
// blamed for it, nor the proxy — and a second container whose time is over before it could be asked
// does not pass unasked. (Found by the fifth review: the tolerance for a server out of reach for a
// moment had made the end of a wait look like a closed port, or like nowhere to ask from.)
func TestTheTimeOverWhileTheServerIsOutOfReachIsNoClosedPort(t *testing.T) {
	const refused = "ssh 10.0.0.5:22: connect: connection refused"
	t.Run("an application that replaces one that answers", func(t *testing.T) {
		quick(t, 300*time.Millisecond)
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		pollEvery = 10 * time.Millisecond
		var begin func()
		var questions atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			if strings.Contains(cmd, asksNew) {
				if questions.Add(1) == 3 {
					begin() // out of reach from now on, for longer than the time left and shorter than lostFor
				}
				return no, true, nil
			}
			return "", false, nil
		})
		begin = outage(f, refused, time.Hour)
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "failed")
		f.hasLog(d, refused)
		if logs := f.logs(d); strings.Contains(logs, "nothing accepts connections") {
			t.Errorf("the port is blamed for a server out of reach:\n%s", logs)
		}
	})
	t.Run("the second container of a service that has to answer", func(t *testing.T) {
		quick(t, time.Minute)
		soon(t, time.Minute)
		f := newFixture(t)
		const compose = "services: {}"
		cfg := docker.ServiceConfig{Template: "ghost", FromTemplate: docker.TemplateDigest(compose, "web"), Compose: compose,
			MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}}
		w := &composeWorld{model: twoServices, image: "null", listed: "web|False|running|gh-x-web-1\nweb|False|running|gh-x-web-2\ndb|False|running|gh-x-db-1\n"}
		r := f.composeService(cfg, w)
		quick(t, 600*time.Millisecond) // the time the service has
		pollEvery = 10 * time.Millisecond
		var begin func()
		var second atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch cmd {
			case fromProxy(forPort("gh-x-web-1", 8080)):
				time.Sleep(500 * time.Millisecond) // the first one answers late in the time they share
				begin()                            // and then the server is out of reach for a moment
			case fromProxy(forPort("gh-x-web-2", 8080)):
				second.Add(1)
			}
			return "", false, nil
		})
		begin = outage(f, refused, 400*time.Millisecond)
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "failed")
		f.hasLog(d, refused)
		if logs := f.logs(d); strings.Contains(logs, "not checked whether port") {
			t.Errorf("the proxy is blamed for a server out of reach:\n%s", logs)
		}
	})
}

// The time the server is out of reach counts from the moment the first look that failed began: a look
// that hangs until the connection gives up took that long, and found the server out of reach all along.
func TestTheTimeOutOfReachCountsFromTheStartOfTheFirstFailedLook(t *testing.T) {
	quick(t, time.Minute)
	was := lostFor
	lostFor = 500 * time.Millisecond
	t.Cleanup(func() { lostFor = was })
	const timedOut = "ssh 10.0.0.5:22: i/o timeout"
	const hangs = 200 * time.Millisecond
	f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
	pollEvery = 10 * time.Millisecond // quick puts it back
	var questions atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.Contains(cmd, asksNew):
			questions.Add(1)
			return no, true, nil
		case strings.Contains(cmd, "{{.State.Status}}|") && questions.Load() >= 2:
			time.Sleep(hangs) // until the connection gives up
			return "", true, errors.New(timedOut)
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, timedOut)
	// the looks fail from the second question on: the third of them ends the wait, 3×hangs after the
	// first one began — not the fourth, as it would counted from when the first one ended
	if n := questions.Load(); n != 4 {
		t.Errorf("asked %d times, want 4: the wait ends at the third look that failed (%v each, lostFor %v)", n, hangs, lostFor)
	}
}

// A deployment that is cancelled while the version in place is asked has changed nothing yet, and
// changes nothing: where that version is stopped first, it is neither stopped nor started again.
func TestACancelBeforeTheStopLeavesTheRunningVersionAlone(t *testing.T) {
	quick(t, time.Minute)
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", live: "old1"}
	r := f.app(docker.AppConfig{Port: 8080, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 3000) // the port changes: the old container is to be stopped first
	entered, _ := f.blockOn(fromProxy(forPort("old1", 3000)))
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.reached(entered, fromProxy(forPort("old1", 3000)))
	if !f.e.Cancel(d) {
		t.Fatal("the deployment could not be cancelled")
	}
	f.waitStatus(d, "cancelled")
	if f.ex.ran("docker stop") || f.ex.ran("docker start") || f.ex.ran("--name '") {
		t.Errorf("a cancelled deployment changed containers\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// The version in place is asked before anything changes, and on the port its own routes name: with a
// changed port the old container is stopped before the new one starts, and listens on the old port.
func TestTheVersionInPlaceIsAskedOnItsOwnPort(t *testing.T) {
	quick(t, 30*time.Millisecond)
	soon(t, time.Minute)
	f := newFixture(t)
	dock := &appDocker{old: "old1", running: "old1", live: "old1"}
	r := f.app(docker.AppConfig{Port: 8080, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 3000)
	var first atomic.Bool
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == fromProxy(forPort("old1", 3000)) && first.CompareAndSwap(false, true):
			return no, true, nil // busy for a moment: it is asked again before the answer is no
		case strings.Contains(cmd, asksNew):
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	asked, stopped, back := f.ex.lastStep(fromProxy(forPort("old1", 3000))), f.ex.step("docker stop -t 30 old1"), f.ex.lastStep("docker start old1")
	if !(asked >= 0 && asked < stopped && stopped < back) || f.ex.ran(fromProxy(forPort("old1", 8080))) {
		t.Errorf("the old container is asked on port 3000 (%d) before it is stopped (%d), and started again (%d)\n%s", asked, stopped, back, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "The port changed: stopping the previous container first", "nothing accepts connections on port 8080 after 30ms.", "Starting the previous container again.")
	if f.ex.exact(fromProxy(forPort(name, 8080))) < 0 {
		t.Errorf("the new container is asked on the new port\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// Of several containers that answer to the live name, one that accepts connections is enough: a
// deployment that was cut off after its new container had taken over, and before the old one was
// removed, leaves both. And between the two rounds of questions lies a moment — asked twice in the
// same instant, an application that was busy the first time is busy the second time, too.
func TestEveryContainerInPlaceIsAskedAndAgainAMomentLater(t *testing.T) {
	quick(t, 30*time.Millisecond)
	soon(t, time.Minute)
	const pause = 60 * time.Millisecond
	pollEvery = pause // quick puts it back
	f := newFixture(t)
	dock := &appDocker{old: "old1 old2", running: "old1 old2", live: "old1 old2"}
	r := f.app(docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}, dock)
	dock.labels = liveLabels(r.UUID, 3000)
	var mu sync.Mutex
	var asked []time.Time // when old2 was asked
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == fromProxy(forPort("old1", 3000)):
			return no, true, nil // left behind, and serves nothing
		case cmd == fromProxy(forPort("old2", 3000)):
			mu.Lock()
			asked = append(asked, time.Now())
			first := len(asked) == 1
			mu.Unlock()
			if first {
				return no, true, nil // busy for a moment
			}
		case strings.Contains(cmd, asksNew):
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed") // old2 answers, so the new container has to — and does not
	f.hasLog(d, "nothing accepts connections on port 3000 after 30ms.")
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 || asked[1].Sub(asked[0]) < pause {
		t.Errorf("the second container in place was asked %d times (%v), want twice with %v or more between", len(asked), asked, pause)
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old") {
		t.Errorf("the containers in place were touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// While the port is waited for, the container is watched: one that gives up again and again is not
// waited for until the time is over. Restarts from before the wait are not held against it.
func TestWaitingForThePortSeesTheContainerCrash(t *testing.T) {
	quick(t, time.Minute)
	deploy := func(restartsBefore int, restartsAt func(look int32) int, opensAt int32) (*fixture, *store.Deployment) {
		t.Helper()
		f, r := replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}})
		var asked, looks atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch {
			case strings.Contains(cmd, asksNew):
				if n := asked.Add(1); opensAt == 0 || n < opensAt {
					return no, true, nil
				}
				return "", false, nil
			case strings.Contains(cmd, "{{.State.Status}}|"):
				if asked.Load() == 0 {
					// until the port is asked for: up, with what it restarted while it started
					return fmt.Sprintf("running|healthy|%d|0\n", restartsBefore), true, nil
				}
				return fmt.Sprintf("running|healthy|%d|0\n", restartsAt(looks.Add(1))), true, nil
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		return f, d
	}

	// three restarts while the port is waited for
	f, d := deploy(0, func(look int32) int { return int(look) }, 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, "Waiting for port 3000 to accept connections…", "the container keeps crashing (restarted 3 times)")
	if strings.Contains(f.logs(d), "nothing accepts connections") {
		t.Errorf("waited until the time was over:\n%s", f.logs(d))
	}

	// two from before and two more: no crash, and the port opens
	f, d = deploy(2, func(look int32) int { return min(2+int(look), 4) }, 6)
	f.waitStatus(d, "success")
	f.hasLog(d, "Port 3000 accepts connections.")

	// two from before and three more
	f, d = deploy(2, func(look int32) int { return 2 + int(look) }, 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, "the container keeps crashing (restarted 3 times)")
}

func TestThePortIsAskedForOnlyWhereTheProxySendsRequests(t *testing.T) {
	quick(t, time.Minute)
	const nc = "nc -z"

	// no domain: nothing is routed to the application
	f, r := replaced(t, docker.AppConfig{Port: 3000})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	if f.ex.ran(nc) {
		t.Errorf("an application without a domain is asked for its port\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// a health check path says more than an open port: it is asked instead, of the new container only
	f, r = replaced(t, docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}, HealthPath: "/up"})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	if f.ex.ran(nc) || f.ex.exact(fromProxy("wget -q -O /dev/null -T 3 'http://gh-"+r.UUID+"-"+d.UUID[:8]+":3000/up'")) < 0 {
		t.Errorf("with a health check path, that is what is asked\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// Without a proxy to ask from (it is stopped, or its image has no such tool), the helper image asks;
// without that either, the deployment goes on and says what it did not check.
func TestThePortIsAskedFromTheHelperImageWithoutAProxy(t *testing.T) {
	quick(t, time.Minute)
	web := docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}
	const notChecked = "WARNING: not checked whether port 3000 accepts connections: that needs the proxy to run, or the busybox:1.36 image."

	for what, selfTest := range map[string]func() (string, bool, error){
		"no proxy":                    func() (string, bool, error) { return "", true, errors.New(gone) },
		"a proxy without the tool":    func() (string, bool, error) { return no, true, nil },
		"a proxy that prints its own": func() (string, bool, error) { return "something else\n", true, nil },
	} {
		f, r := replaced(t, web)
		f.answer(func(cmd string) (string, bool, error) {
			if cmd == portSelfTest {
				return selfTest()
			}
			return "", false, nil
		})
		f.start()
		d, _ := f.e.Enqueue(r, "manual", "", "")
		f.waitStatus(d, "success")
		name := "gh-" + r.UUID + "-" + d.UUID[:8]
		if f.ex.exact(fromHelper(forPort(name, 3000))) < 0 || f.ex.ran(fromProxy(forPort(name, 3000))) {
			t.Errorf("%s: asked from the helper image, on the network of the applications\n%s", what, strings.Join(f.ex.cmds, "\n"))
		}
	}

	f, r := replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == portSelfTest || strings.HasPrefix(cmd, "docker image inspect busybox:1.36 ") {
			return "", true, errors.New("exit status 1")
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, notChecked)
	if f.ex.ran(asksNew) {
		t.Errorf("asked without anything to ask from\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// the image is there, but this Docker cannot start a container from it: found out at once
	f, r = replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == portSelfTest || cmd == fromHelper("true") {
			return "", true, errors.New("exit status 125: docker: Error response from daemon: failed to create task for container")
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, notChecked)
	if f.ex.ran(asksNew) {
		t.Errorf("asked from a helper image that cannot run\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// What cannot be asked says nothing about the application. A proxy that is stopped while a port is
// waited for is no closed port: the question goes to the helper image from then on. And a container
// that is gone is not waited for.
func TestAQuestionThatCouldNotBePutIsNoAnswer(t *testing.T) {
	quick(t, time.Minute)
	web := docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}}
	// the proxy answers twice (the port is closed) and is stopped then
	proxyStops := func(helper func(asked int32) (string, bool, error)) func(cmd string) (string, bool, error) {
		var fromProxyAsked, fromHelperAsked atomic.Int32
		return func(cmd string) (string, bool, error) {
			switch {
			case strings.HasPrefix(cmd, "docker exec gethost-proxy ") && strings.Contains(cmd, asksNew):
				if fromProxyAsked.Add(1) <= 2 {
					return no, true, nil
				}
				return "", true, errors.New(gone)
			case cmd == portSelfTest && fromProxyAsked.Load() > 2:
				return "", true, errors.New(gone)
			case strings.HasPrefix(cmd, "docker run --rm --network gethost ") && strings.Contains(cmd, asksNew):
				return helper(fromHelperAsked.Add(1))
			}
			return "", false, nil
		}
	}

	// the helper image asks from then on, and the port opens at its third question
	f, r := replaced(t, web)
	f.answer(proxyStops(func(asked int32) (string, bool, error) {
		if asked < 3 {
			return no, true, nil
		}
		return "", false, nil
	}))
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	f.hasLog(d, "Waiting for port 3000 to accept connections…", "Port 3000 accepts connections.")
	if last, helper := f.ex.lastStep(fromProxy(forPort(name, 3000))), f.ex.exact(fromHelper(forPort(name, 3000))); helper < last {
		t.Errorf("the proxy is asked (last at %d), then the helper image (%d)\n%s", last, helper, strings.Join(f.ex.cmds, "\n"))
	}

	// The helper image cannot be had either. The port was closed while it could be asked, and the
	// version in place answers: what cannot be asked after that changes nothing. A place to ask from
	// is looked for until the time is over, and the version that never answered does not take over.
	// (The second look for the image takes longer than the whole wait: the time is over once it is
	// back, however slow the machine.) The image is pulled once a minute at most.
	const cannot = "The question cannot be put at the moment: neither the proxy nor the busybox:1.36 image can ask. Trying again until the time is over."
	quick(t, time.Second)
	f, r = replaced(t, web)
	stops := proxyStops(nil)
	var looked, pulled atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.HasPrefix(cmd, "docker image inspect busybox:1.36 "):
			if strings.Contains(cmd, "docker pull") {
				pulled.Add(1)
			}
			if looked.Add(1) == 2 {
				time.Sleep(1200 * time.Millisecond)
			}
			return "", true, errors.New("exit status 1")
		}
		return stops(cmd)
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, cannot, "nothing accepts connections on port 3000 after 1s.")
	if logs := f.logs(d); strings.Count(logs, "The question cannot be put") != 1 || strings.Contains(logs, "not checked") || looked.Load() < 2 || pulled.Load() != 1 {
		t.Errorf("looked for a place to ask from %d times, want again and again, and said so once; pulled the image %d times, want once:\n%s",
			looked.Load(), pulled.Load(), logs)
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old1") {
		t.Errorf("the container that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// Nowhere to ask from when the wait begins, a moment after the version in place answered: the proxy
	// is on its way back (it is started again, say). It is looked for, and asked once it is there.
	f, r = replaced(t, web)
	var oldAsked, away atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.HasPrefix(cmd, "docker image inspect busybox:1.36 "):
			return "", true, errors.New("exit status 1")
		case cmd == fromProxy(forPort("old1", 3000)):
			oldAsked.Add(1) // and answers
		case cmd == portSelfTest && oldAsked.Load() > 0 && away.Add(1) <= 2:
			return "", true, errors.New(gone)
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, cannot, "Port 3000 accepts connections.")
	if logs := f.logs(d); strings.Contains(logs, "not checked") {
		t.Errorf("the port was not asked for:\n%s", logs)
	}

	// … and where the proxy comes back meanwhile, the question goes there again: the port is open by then
	quick(t, time.Minute)
	f, r = replaced(t, web)
	var proxyAsked, selfTests atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.HasPrefix(cmd, "docker image inspect busybox:1.36 "):
			return "", true, errors.New("exit status 1")
		case strings.HasPrefix(cmd, "docker exec gethost-proxy ") && strings.Contains(cmd, asksNew):
			switch n := proxyAsked.Add(1); {
			case n <= 2:
				return no, true, nil
			case n == 3:
				return "", true, errors.New(gone) // stopped while it asks
			}
		case cmd == portSelfTest && proxyAsked.Load() >= 3 && selfTests.Add(1) <= 3:
			return "", true, errors.New(gone) // down for three turns
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, cannot, "Port 3000 accepts connections.")
	if logs := f.logs(d); strings.Contains(logs, "not checked") || proxyAsked.Load() != 4 {
		t.Errorf("the proxy was asked %d times, want 4: twice, once while it stopped, once when it was back\n%s", proxyAsked.Load(), logs)
	}

	// The proxy is stopped while it asks, and the time is over when its command comes back: the helper
	// image is asked at once, so that the deployment ends with an answer and not with "not checked".
	quick(t, 50*time.Millisecond)
	f, r = replaced(t, web)
	var cutOff atomic.Bool
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.HasPrefix(cmd, "docker exec gethost-proxy ") && strings.Contains(cmd, asksNew):
			time.Sleep(100 * time.Millisecond) // longer than the whole wait
			cutOff.Store(true)
			return "", true, errors.New(gone)
		case cmd == portSelfTest && cutOff.Load():
			return "", true, errors.New(gone)
		}
		return "", false, nil // the helper image gets a yes
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name = "gh-" + r.UUID + "-" + d.UUID[:8]
	if logs := f.logs(d); !strings.Contains(logs, "Port 3000 accepts connections.") || strings.Contains(logs, "not checked") || f.ex.exact(fromHelper(forPort(name, 3000))) < 0 {
		t.Errorf("the helper image is asked as soon as the proxy cannot be, also when the time is over by then:\n%s\n%s", logs, strings.Join(f.ex.cmds, "\n"))
	}

	// A command that comes back without an error and without an answer has not put the question
	// either. That lasts to the end here: the port was not checked, which is not the same as closed.
	quick(t, 30*time.Millisecond)
	f, r = replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, asksNew) {
			return "the daemon has something else to say\n", true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, "WARNING: not checked whether port 3000 accepts connections: that needs the proxy to run, or the busybox:1.36 image.")
	if logs := f.logs(d); strings.Contains(logs, "nothing accepts connections") {
		t.Errorf("a question that was never put counts as a closed port:\n%s", logs)
	}
	if logs := f.logs(d); strings.Contains(logs, "The question cannot be put") {
		t.Errorf("the proxy could ask, and the log says that it cannot:\n%s", logs)
	}

	// the container is gone: that is said at once, and not held against its port
	quick(t, time.Minute)
	f, r = replaced(t, web)
	var asked atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case strings.Contains(cmd, asksNew):
			asked.Add(1)
			return no, true, nil
		case strings.Contains(cmd, "{{.State.Status}}|") && asked.Load() > 0:
			return "", true, errors.New("exit status 1: Error: No such object: gh-web")
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "No such object: gh-web")
	if logs := f.logs(d); strings.Contains(logs, "nothing accepts connections") || asked.Load() != 1 {
		t.Errorf("a container that is gone was asked %d times, or its port is blamed:\n%s", asked.Load(), logs)
	}
	if f.ex.ran("docker stop") || f.ex.ran("docker rm -f -v old1") {
		t.Errorf("the container that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// The same for a compose project: its containers run, and those of the service that has the address
// are asked, each under its own name.
func TestComposeProjectIsUpOnceItsMainServiceAnswers(t *testing.T) {
	const db1 = "2026-03-01T08:00:00.4Z/gh-x-db-1"
	// the compose file is that of the template the service was made from, if any, unless a test says otherwise
	withCompose := func(compose string) func(*docker.ServiceConfig) {
		return func(cfg *docker.ServiceConfig) { cfg.Compose = compose }
	}
	deploy := func(wait time.Duration, cfg docker.ServiceConfig, w *composeWorld, h func(cmd string) (string, bool, error), change ...func(*docker.ServiceConfig)) (*fixture, *store.Resource, *store.Deployment) {
		t.Helper()
		quick(t, wait)
		f := newFixture(t)
		cfg.Compose, cfg.MainService, cfg.Port = "services: {}", "web", 8080
		if tpl, ok := templates.Get(cfg.Template); ok {
			cfg.Compose, cfg.FromTemplate = tpl.Compose, docker.TemplateDigest(tpl.Compose, tpl.MainService) // as the API makes it
		}
		for _, c := range change {
			c(&cfg)
		}
		if w == nil {
			w = &composeWorld{model: twoServices, image: "null"}
		}
		r := f.composeService(cfg, w)
		quick(t, wait) // composeService sets how often to look, too
		if h != nil {
			f.answer(h)
		}
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, r, d
	}
	routed := docker.ServiceConfig{Domains: []string{"https://stack.example.com"}}
	closedPort := func(container string) func(cmd string) (string, bool, error) {
		return func(cmd string) (string, bool, error) {
			if cmd == fromProxy(forPort(container, 8080)) {
				return no, true, nil
			}
			return "", false, nil
		}
	}

	// asked once the services are up — under its own name, not under the one the application has
	f, r, d := deploy(time.Minute, routed, nil, nil)
	f.waitStatus(d, "success")
	up, asked := f.ex.lastStep(composeStates), f.ex.exact(fromProxy(forPort("gh-x-web-1", 8080)))
	if up < 0 || asked < up || f.ex.ran(`nc -z -w 3 '\''gh-`+r.UUID) {
		t.Errorf("the services are up (%d), then the container of the main one is asked for its port (%d)\n%s", up, asked, strings.Join(f.ex.cmds, "\n"))
	}

	// it never answers, where the version in place did: asked before anything was replaced
	answered := func() *composeWorld {
		return &composeWorld{model: twoServices, image: "null", inPlace: "oldweb1", inPlacePort: 8080}
	}
	f, r, d = deploy(time.Second, routed, answered(), closedPort("gh-x-web-1"))
	f.waitStatus(d, "failed")
	f.hasLog(d, "Service web does not answer — its last log lines:", "service web: nothing accepts connections on port 8080 after 1s.")
	if !f.ex.ran("docker logs --tail 40 'gh-x-web-1' 2>&1") {
		t.Errorf("the log shows what the service printed\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	old, created := f.ex.exact(fromProxy(forPort("oldweb1", 8080))), f.ex.step(" create --remove-orphans")
	if old < 0 || created < old {
		t.Errorf("the version in place is asked (%d) before the containers are created (%d)\n%s", old, created, strings.Join(f.ex.cmds, "\n"))
	}
	// The services run on: they come back with Docker like those of a project that answers. The one that
	// has the address does from the start (see TestComposeMainServiceComesBackWithDockerWhileItsPortIsWaitedFor),
	// the others not before the port has been asked: a job that still runs would be started again each
	// time it ends.
	web, db := f.ex.exact(docker.StartWithDocker(r.UUID, []string{"web"})), f.ex.exact(docker.StartWithDocker(r.UUID, []string{"db"}))
	if first, last := f.ex.exact(fromProxy(forPort("gh-x-web-1", 8080))), f.ex.lastStep(fromProxy(forPort("gh-x-web-1", 8080))); web < 0 || web > first || db < last {
		t.Errorf("the restart policy is set for web (%d) before its port is asked (%d to %d), and for db (%d) after\n%s", web, first, last, db, strings.Join(f.ex.cmds, "\n"))
	}

	// every container of the service is asked; one that was started by hand for a single command is not
	replicas := answered()
	replicas.listed = "web|True|running|gh-x-web-run-1\nweb|False|running|gh-x-web-1\nweb|False|running|gh-x-web-2\ndb|False|running|gh-x-db-1\n"
	f, _, d = deploy(time.Second, routed, replicas, closedPort("gh-x-web-2"))
	f.waitStatus(d, "failed")
	if f.ex.exact(fromProxy(forPort("gh-x-web-1", 8080))) < 0 || !f.ex.ran("docker logs --tail 40 'gh-x-web-2' 2>&1") || f.ex.ran("gh-x-web-run-1") || f.ex.ran(forPort("gh-x-db-1", 8080)) {
		t.Errorf("both containers of the service are asked, and the one that does not answer shows its log\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// They share the time of the service: the second is not given all of it again. The first answers
	// when that time is over, and the second is asked once.
	shared := answered()
	shared.listed = "web|False|running|gh-x-web-1\nweb|False|running|gh-x-web-2\ndb|False|running|gh-x-db-1\n"
	var second atomic.Int32
	f, _, d = deploy(300*time.Millisecond, routed, shared, func(cmd string) (string, bool, error) {
		switch cmd {
		case fromProxy(forPort("gh-x-web-1", 8080)):
			time.Sleep(400 * time.Millisecond)
		case fromProxy(forPort("gh-x-web-2", 8080)):
			second.Add(1)
			return no, true, nil
		}
		return "", false, nil
	})
	f.waitStatus(d, "failed")
	f.hasLog(d, "service web: nothing accepts connections on port 8080 after 300ms.")
	if n := second.Load(); n != 1 {
		t.Errorf("the second container was asked %d times, want once: the time of the service was over when its turn came", n)
	}

	// Where the version in place did not answer either, the service may be one that serves nothing (a
	// worker named for the variables, with the address the dashboard gives): a closed port is told about.
	soon(t, 30*time.Millisecond)
	f, _, d = deploy(time.Minute, routed, answered(), func(cmd string) (string, bool, error) {
		if strings.Contains(cmd, `nc -z -w 3 '\''`) { // the old container and the new one
			return no, true, nil
		}
		return "", false, nil
	})
	f.waitStatus(d, "success")
	f.hasLog(d, `WARNING: nothing accepts connections on port 8080 after 30ms, so requests to this application's address get "Bad Gateway"`)
	if f.ex.lastStep(fromProxy(forPort("oldweb1", 8080))) == f.ex.exact(fromProxy(forPort("oldweb1", 8080))) {
		t.Errorf("the version in place is asked twice before its answer counts as no\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	// … and so it is at the first deployment
	f, _, d = deploy(time.Minute, routed, nil, closedPort("gh-x-web-1"))
	f.waitStatus(d, "success")
	f.hasLog(d, "Waiting for port 8080 to accept connections…", `WARNING: nothing accepts connections on port 8080 after 30ms`)

	// … but not for a one-click service: its main service was made to answer
	nginx, _ := templates.Get("plain-nginx")
	oneClick := routed
	oneClick.Template = nginx.ID
	f, _, d = deploy(time.Second, oneClick, nil, closedPort("gh-x-web-1"))
	f.waitStatus(d, "failed")
	f.hasLog(d, "service web: nothing accepts connections on port 8080 after 1s.")
	// … as it came: its compose file may have been changed into anything since
	f, _, d = deploy(time.Minute, oneClick, nil, closedPort("gh-x-web-1"), withCompose("services:\n  web:\n    image: example/worker:1\n"))
	f.waitStatus(d, "success")
	f.hasLog(d, `WARNING: nothing accepts connections on port 8080 after 30ms`)

	// one that Docker is starting again at this moment is asked like one that runs: it is the service
	restarting := &composeWorld{model: twoServices, image: "null", listed: "web|False|restarting|gh-x-web-1\ndb|False|running|gh-x-db-1\n"}
	f, _, d = deploy(time.Minute, routed, restarting, nil)
	f.waitStatus(d, "success")
	if f.ex.exact(fromProxy(forPort("gh-x-web-1", 8080))) < 0 {
		t.Errorf("a container that is being started again is not asked\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// the service that has the address does not run at all: its container was a job
	job := answered()
	job.states = web1 + "|web|/gh-x-web-1|exited|none|0|0\n" + db1 + "|db|/gh-x-db-1|running|none|0|0\n"
	f, _, d = deploy(time.Minute, routed, job, nil)
	f.waitStatus(d, "failed")
	f.hasLog(d, "service web has no running container, so nothing answers at its address")
	// … where nothing answered before, that is told about
	job = &composeWorld{model: twoServices, image: "null", states: job.states}
	f, _, d = deploy(time.Minute, routed, job, nil)
	f.waitStatus(d, "success")
	f.hasLog(d, `WARNING: service web has no running container, so requests to its address get "Bad Gateway".`)

	// without a domain nothing is sent to it
	f, _, d = deploy(time.Minute, docker.ServiceConfig{}, nil, closedPort("gh-x-web-1"))
	f.waitStatus(d, "success")
	if f.ex.ran("nc -z") {
		t.Errorf("a project without a domain is asked for a port\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// An application that ran as a single container until now keeps that container while the services
// start, and it answers under the names of the application. The services are asked under their own:
// a main service that does not listen must not pass because the container it is to replace does.
func TestComposeServiceIsNotAnsweredForByThePreviousContainer(t *testing.T) {
	quick(t, time.Second)
	f := newFixture(t)
	prev := &appDocker{old: "old1", running: "old1", live: "old1"}
	r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://web.example.com"}}, &composeWorld{model: twoServices}, prev)
	quick(t, time.Second)
	prev.labels = liveLabels(r.UUID, 80)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == fromProxy(forPort("gh-x-web-1", 80)) {
			return no, true, nil
		}
		return "", false, nil // everything else answers, the application's own names included
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "service web: nothing accepts connections on port 80 after 1s.", "Removing the services again: the application's previous container keeps answering")
	if f.ex.ran("docker rm -f -v old1") || f.ex.ran("docker stop -t 15 old1") || f.ex.ran("docker stop -t 30 old1") {
		t.Errorf("the container that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	// the service that has the address was given its restart policy before its port was asked, and none
	// of them is given one after (db): they are removed again
	if f.ex.exact(docker.StartWithDocker(r.UUID, []string{"web"})) < 0 {
		t.Errorf("the service that has the address was not given its restart policy\n%s", strings.Join(f.ex.cmds, "\n"))
	}
	if set, asked := f.ex.lastStep("docker update --restart"), f.ex.exact(fromProxy(forPort("gh-x-web-1", 80))); set > asked {
		t.Errorf("services that are removed again were given a restart policy (%d) after the check (%d)\n%s", set, asked, strings.Join(f.ex.cmds, "\n"))
	}
	if f.ex.exact(removeServices(r)) < 0 {
		t.Errorf("the services that do not answer were left next to it\n%s", strings.Join(f.ex.cmds, "\n"))
	}
}

// An application that brings its own compose file names a service to give it the variables, and the
// dashboard then gives that service an address: it may be a worker. At its first deployment its port is
// waited for a minute, and a closed one is told about.
func TestComposeApplicationWhoseServiceServesNothingIsNoFailure(t *testing.T) {
	quick(t, time.Minute)
	soon(t, 30*time.Millisecond)
	f := newFixture(t)
	r := f.composeGitApp(docker.AppConfig{Port: 80, Domains: []string{"https://worker.example.com"}}, &composeWorld{model: oneService}, &appDocker{})
	quick(t, time.Minute)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == fromProxy(forPort("gh-x-web-1", 80)) {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, "Waiting for port 80 to accept connections…", `WARNING: nothing accepts connections on port 80 after 30ms, so requests to this application's address get "Bad Gateway"`)
}

// A service that waits for another one may restart while its port is waited for, as it may while the
// project starts (see crashGrace): it ran for ten seconds, which made the project count as up, gave up
// on its database and was started again. The only container of a project waits for nobody.
func TestComposePortWaitGivesTheMainServiceTheTimeOfTheProject(t *testing.T) {
	const db1 = "2026-03-01T08:00:00.4Z/gh-x-db-1"
	both := web1 + "|web|/gh-x-web-1|running|none|0|0\n" + db1 + "|db|/gh-x-db-1|running|none|0|0\n"
	deploy := func(grace time.Duration, states string, opensAt int32) (*fixture, *store.Deployment) {
		t.Helper()
		was := crashGrace
		crashGrace = grace
		t.Cleanup(func() { crashGrace = was })
		f := newFixture(t)
		r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
			&composeWorld{model: twoServices, image: "null", states: states})
		quick(t, time.Minute)
		var asked, looks atomic.Int32
		f.answer(func(cmd string) (string, bool, error) {
			switch {
			case cmd == fromProxy(forPort("gh-x-web-1", 8080)):
				if n := asked.Add(1); opensAt == 0 || n < opensAt {
					return no, true, nil
				}
				return "", false, nil
			case strings.HasPrefix(cmd, "docker inspect -f '{{.State.Status}}|") && strings.HasSuffix(cmd, " 'gh-x-web-1'") && asked.Load() > 0:
				// one more restart at every look while the port is waited for
				return fmt.Sprintf("running|none|%d|0\n", looks.Add(1)), true, nil
			}
			return "", false, nil
		})
		f.start()
		d, err := f.e.Enqueue(r, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return f, d
	}
	const crashed = "service web: the container keeps crashing (restarted "

	// next to a database, within the time the project has: seven restarts, then the port opens
	f, d := deploy(time.Hour, both, 8)
	f.waitStatus(d, "success")
	f.hasLog(d, "Waiting for port 8080 to accept connections…", "Port 8080 accepts connections.")

	// that time is over: restarts are a crash
	f, d = deploy(time.Millisecond, both, 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, crashed)

	// alone, it waits for nobody
	f, d = deploy(time.Hour, "", 0)
	f.waitStatus(d, "failed")
	f.hasLog(d, crashed+"3 times)")
}

// What a one-click service brings is made to serve requests; once its compose file or main service has
// been changed, it may be anything. What it came with is what its template was when it was made: a
// later version of GET.host may bring another version of the template.
func TestOnlyAOneClickServiceAsItCameIsKnownToServeRequests(t *testing.T) {
	ghost, _ := templates.Get("ghost")
	came := docker.TemplateDigest(ghost.Compose, ghost.MainService)
	const older = "services:\n  ghost:\n    image: ghost:5\n"
	cameOlder := docker.TemplateDigest(older, "ghost")
	for _, c := range []struct {
		what string
		cfg  docker.ServiceConfig
		want bool
	}{
		{"as it came", docker.ServiceConfig{Template: ghost.ID, FromTemplate: came, Compose: ghost.Compose, MainService: ghost.MainService}, true},
		{"with another port", docker.ServiceConfig{Template: ghost.ID, FromTemplate: came, Compose: ghost.Compose, MainService: ghost.MainService, Port: 8080}, true},
		{"its compose file changed", docker.ServiceConfig{Template: ghost.ID, FromTemplate: came, Compose: ghost.Compose + "  worker:\n    image: example/worker:1\n", MainService: ghost.MainService}, false},
		{"another main service", docker.ServiceConfig{Template: ghost.ID, FromTemplate: came, Compose: ghost.Compose, MainService: "db"}, false},
		{"written by hand", docker.ServiceConfig{Compose: ghost.Compose, MainService: ghost.MainService}, false},
		{"written by hand, with what a template came with", docker.ServiceConfig{FromTemplate: came, Compose: ghost.Compose, MainService: ghost.MainService}, false},
		{"from an older version of the template, as it came", docker.ServiceConfig{Template: ghost.ID, FromTemplate: cameOlder, Compose: older, MainService: "ghost"}, true},
		{"from an older version of the template, changed into the new one", docker.ServiceConfig{Template: ghost.ID, FromTemplate: cameOlder, Compose: ghost.Compose, MainService: ghost.MainService}, false},
		// made before GET.host noted what a service came with: as its template is now
		{"noted nothing, as the template is", docker.ServiceConfig{Template: ghost.ID, Compose: ghost.Compose, MainService: ghost.MainService}, true},
		{"noted nothing, changed", docker.ServiceConfig{Template: ghost.ID, Compose: older, MainService: "ghost"}, false},
		{"noted nothing, another main service", docker.ServiceConfig{Template: ghost.ID, Compose: ghost.Compose, MainService: "db"}, false},
		{"noted nothing, from a template that is gone", docker.ServiceConfig{Template: "minio", Compose: "services: {}", MainService: "minio"}, false},
	} {
		if got := servesRequests(&c.cfg); got != c.want {
			t.Errorf("%s: serves requests %v, want %v", c.what, got, c.want)
		}
	}
}

// The containers of a service share the time it has, and what each does in that time counts from its
// start: a second one that Docker started again while the first was asked is watched longer, as the
// first would have been.
func TestTheRestartsOfASecondContainerCountFromTheStartOfTheService(t *testing.T) {
	quick(t, time.Minute)
	soon(t, 30*time.Millisecond)
	f := newFixture(t)
	w := &composeWorld{model: twoServices, image: "null", listed: "web|False|running|gh-x-web-1\nweb|False|running|gh-x-web-2\ndb|False|running|gh-x-db-1\n"}
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}}, w)
	quick(t, time.Minute)
	var second atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == "docker inspect -f '{{.Name}}|{{.RestartCount}}' 'gh-x-web-1' 'gh-x-web-2'":
			return "/gh-x-web-1|0\n/gh-x-web-2|0\n", true, nil
		case cmd == fromProxy(forPort("gh-x-web-1", 8080)):
			time.Sleep(40 * time.Millisecond) // it answers when the minute of the service (30ms here) is over
		case cmd == fromProxy(forPort("gh-x-web-2", 8080)):
			if second.Add(1) < 3 {
				return no, true, nil
			}
		case strings.HasPrefix(cmd, "docker inspect -f '{{.State.Status}}|") && strings.HasSuffix(cmd, " 'gh-x-web-2'"):
			return "running|none|2|0\n", true, nil // started again twice while the first was asked
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, "The container was started again meanwhile: waiting for up to 1m0s", "Port 8080 accepts connections.")
	if logs := f.logs(d); strings.Contains(logs, "WARNING: nothing accepts") {
		t.Errorf("the restarts of the second container were not counted:\n%s", logs)
	}
}

// … and they count from that start in time as well: three restarts early on, within the time that a
// container has for restarting next to others (see crashGrace), are no crash — though the second
// container is looked at only once that time is over, after the first one has answered.
func TestRestartsOfASecondContainerWithinTheGraceTimeAreNoCrash(t *testing.T) {
	quick(t, time.Minute)
	soon(t, time.Minute)
	was := crashGrace
	crashGrace = 150 * time.Millisecond
	t.Cleanup(func() { crashGrace = was })
	f := newFixture(t)
	w := &composeWorld{model: twoServices, image: "null", listed: "web|False|running|gh-x-web-1\nweb|False|running|gh-x-web-2\ndb|False|running|gh-x-db-1\n"}
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}}, w)
	quick(t, time.Minute)
	var second atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == "docker inspect -f '{{.Name}}|{{.RestartCount}}' 'gh-x-web-1' 'gh-x-web-2'":
			return "/gh-x-web-1|0\n/gh-x-web-2|0\n", true, nil
		case cmd == fromProxy(forPort("gh-x-web-1", 8080)):
			time.Sleep(400 * time.Millisecond) // it answers when the grace time is over
		case cmd == fromProxy(forPort("gh-x-web-2", 8080)):
			if second.Add(1) < 4 {
				return no, true, nil // still starting after its last restart: it opens at the fourth question
			}
		case strings.HasPrefix(cmd, "docker inspect -f '{{.State.Status}}|") && strings.HasSuffix(cmd, " 'gh-x-web-2'"):
			return "running|none|3|0\n", true, nil // started again three times while the first was asked, and not since
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, "Port 8080 accepts connections.")
	if logs := f.logs(d); strings.Contains(logs, "keeps crashing") || second.Load() != 4 {
		t.Errorf("the second container was asked %d times, want 4, or its restarts within the grace time were a crash:\n%s", second.Load(), logs)
	}
}

// A service that gives up on its database while its port is waited for is started again by Docker, if
// it has a restart policy. Where the compose file names none, the service that has the address is given
// one before its port is asked — it is no job, it serves the requests. The others are given theirs once
// the port has been asked: a job that still runs would be started again each time it ends.
func TestComposeMainServiceComesBackWithDockerWhileItsPortIsWaitedFor(t *testing.T) {
	quick(t, time.Minute)
	soon(t, time.Minute)
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: twoServices, image: "null"})
	quick(t, time.Minute)
	var policy atomic.Bool
	var asked atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case cmd == docker.StartWithDocker(r.UUID, []string{"web"}):
			policy.Store(true)
		case cmd == fromProxy(forPort("gh-x-web-1", 8080)):
			if asked.Add(1) < 6 {
				return no, true, nil
			}
		case strings.HasPrefix(cmd, "docker inspect -f '{{.State.Status}}|") && strings.HasSuffix(cmd, " 'gh-x-web-1'") && asked.Load() >= 2:
			// it gave up on its database: Docker starts it again if it has a restart policy by now
			if policy.Load() {
				return "running|none|1|0\n", true, nil
			}
			return "exited|none|0|1\n", true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, `The compose file names no restart policy for web: set to "unless-stopped"`, "Port 8080 accepts connections.",
		`The compose file names no restart policy for db: set to "unless-stopped"`)
	web, db := f.ex.exact(docker.StartWithDocker(r.UUID, []string{"web"})), f.ex.exact(docker.StartWithDocker(r.UUID, []string{"db"}))
	if first, last := f.ex.exact(fromProxy(forPort("gh-x-web-1", 8080))), f.ex.lastStep(fromProxy(forPort("gh-x-web-1", 8080))); web < 0 || web > first || db < last {
		t.Errorf("the restart policy is set for web (%d) before its port is asked (%d to %d), and for db (%d) after\n%s", web, first, last, db, strings.Join(f.ex.cmds, "\n"))
	}
}

// A deployment that is cancelled while the port is waited for leaves the services running, as compose
// started them: they come back with Docker all the same.
func TestComposeServicesOfACancelledDeploymentComeBackWithDocker(t *testing.T) {
	quick(t, time.Minute)
	f := newFixture(t)
	r := f.composeService(docker.ServiceConfig{Compose: "services: {}", MainService: "web", Port: 8080, Domains: []string{"https://stack.example.com"}},
		&composeWorld{model: twoServices, image: "null"})
	quick(t, time.Minute)
	question := fromProxy(forPort("gh-x-web-1", 8080))
	entered, _ := f.blockOn(question)
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.reached(entered, question)
	if !f.e.Cancel(d) {
		t.Fatal("the deployment could not be cancelled")
	}
	f.waitStatus(d, "cancelled")
	f.hasLog(d, `The compose file names no restart policy for web: set to "unless-stopped"`, `The compose file names no restart policy for db: set to "unless-stopped"`)
}

// A health check path is asked for as long as a port is: an application that needs three minutes
// before it answers is as welcome with a path as without one.
func TestHealthCheckPathIsAskedUntilItAnswers(t *testing.T) {
	selfTest := fromProxy("wget -q -O /dev/null -T 3 http://127.0.0.1:8082/ping")
	web := docker.AppConfig{Port: 3000, Domains: []string{"https://web.example.com"}, HealthPath: "/up"}
	asks := func(cmd string) bool { return strings.Contains(cmd, `wget -q -O /dev/null -T 3 '\''http://gh-`) }
	path := func(name string) string { return "wget -q -O /dev/null -T 3 'http://" + name + ":3000/up'" }

	// it answers at the fortieth ask — more often than was asked at all before
	quick(t, time.Minute)
	f, r := replaced(t, web)
	var asked atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		if asks(cmd) && asked.Add(1) < 40 {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ := f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name := "gh-" + r.UUID + "-" + d.UUID[:8]
	tried, first, goLive := f.ex.step(selfTest), f.ex.exact(fromProxy(path(name))), f.ex.step("gethost-ingress '"+name+"'")
	if !(tried >= 0 && tried < first && first < goLive) || asked.Load() != 40 {
		t.Fatalf("the tool is tried (%d), the path is asked for (%d, %d times), then the container takes requests (%d)\n%s",
			tried, first, asked.Load(), goLive, strings.Join(f.ex.cmds, "\n"))
	}
	f.hasLog(d, "Health check: GET /up on port 3000", "Health check passed.")

	// it never answers: the version that does is left alone
	quick(t, 30*time.Millisecond)
	f, r = replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if asks(cmd) {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	name = "gh-" + r.UUID + "-" + d.UUID[:8]
	f.hasLog(d, "health check failed: /up did not answer with a success status on port 3000 within 30ms")
	if f.ex.ran("gethost-ingress '"+name+"'") || f.ex.ran("docker stop") {
		t.Errorf("a version that never answered took over, or the one that answers was touched\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// the same at a first deployment: whoever sets a path wants it answered
	f = newFixture(t)
	r = f.app(web, &appDocker{})
	f.answer(func(cmd string) (string, bool, error) {
		if asks(cmd) {
			return no, true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "health check failed: /up did not answer with a success status on port 3000 within 30ms")

	// it gives up again and again meanwhile: not waited for until the time is over
	quick(t, time.Minute)
	f, r = replaced(t, web)
	var looks atomic.Int32
	asked.Store(0)
	f.answer(func(cmd string) (string, bool, error) {
		switch {
		case asks(cmd):
			asked.Add(1)
			return no, true, nil
		case strings.Contains(cmd, "{{.State.Status}}|") && asked.Load() > 0:
			return fmt.Sprintf("running|healthy|%d|0\n", looks.Add(1)), true, nil
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "failed")
	f.hasLog(d, "Health check: GET /up on port 3000", "the container keeps crashing (restarted 3 times)")

	// no proxy to ask from: the helper image asks, on the network of the applications
	f, r = replaced(t, web)
	f.answer(func(cmd string) (string, bool, error) {
		if cmd == selfTest {
			return "", true, errors.New("exit status 127: OCI runtime exec failed: exec: \"wget\": executable file not found in $PATH")
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	name = "gh-" + r.UUID + "-" + d.UUID[:8]
	if f.ex.exact(fromHelper(path(name))) < 0 || f.ex.ran(fromProxy(path(name))) {
		t.Errorf("a proxy whose image has lost the tool is asked all the same, or the helper image is not\n%s", strings.Join(f.ex.cmds, "\n"))
	}

	// nothing to ask from at all: looked for until the time is over (the proxy may be on its way back),
	// said, and the deployment goes on
	quick(t, 50*time.Millisecond)
	f, r = replaced(t, web)
	var images atomic.Int32
	f.answer(func(cmd string) (string, bool, error) {
		if strings.HasPrefix(cmd, "docker image inspect busybox:1.36 ") {
			images.Add(1)
		}
		if cmd == selfTest || strings.HasPrefix(cmd, "docker image inspect busybox:1.36 ") {
			return "", true, errors.New("exit status 1")
		}
		return "", false, nil
	})
	f.start()
	d, _ = f.e.Enqueue(r, "manual", "", "")
	f.waitStatus(d, "success")
	f.hasLog(d, "The question cannot be put at the moment", "WARNING: skipping the HTTP health check: it needs the proxy to run, or the busybox:1.36 image.")
	if f.ex.ran(`wget -q -O /dev/null -T 3 '\''http://gh-`) || images.Load() < 2 {
		t.Errorf("asked without anything to ask from, or looked for a place once only (%d)\n%s", images.Load(), strings.Join(f.ex.cmds, "\n"))
	}
}
