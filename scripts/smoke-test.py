#!/usr/bin/env python3
"""End-to-end check of a GET.host installation.

Signs in to a running GET.host and tries what it is for: the proxy, an application from an image
(with a redeploy under requests), an application built from a git repository (with a rollback, and a
link that leads out of the repository), a PostgreSQL database with a backup and a restore, and a
compose service. Everything it creates lives in a project named "gethost-smoke-test" and is removed
again at the end.

With --restart-docker it also restarts Docker once everything runs, with the command it is given, and
checks that all of it comes back by itself, as it has to after a restart of the machine.

    GETHOST_EMAIL=you@example.com GETHOST_PASSWORD=... python3 scripts/smoke-test.py
    GETHOST_TOKEN=gh_... python3 scripts/smoke-test.py --url http://192.168.1.20:8000

Needs Python 3.9 or newer and nothing else. The parts that build from git and look into the database
use the git and docker commands of the machine the script runs on: run it on the machine GET.host
runs on, or those parts are skipped.
"""
import argparse
import http.cookiejar
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

PROJECT = "gethost-smoke-test"
IMAGE = "traefik/whoami"  # a few megabytes, built for arm64 and amd64; --image names another copy of it

failures = []
notes = []


def say(text=""):
    print(text, flush=True)


def check(name, cond, detail=""):
    say(("  ok    " if cond else "  FAIL  ") + name + ((" - " + str(detail)[:3000]) if detail and not cond else ""))
    if not cond:
        failures.append(name)
    return bool(cond)


def note(text):
    say("  note  " + text)
    notes.append(text)


class API:
    """The dashboard's API, with a token or as a signed-in browser would use it."""

    def __init__(self, base, token):
        self.base = base.rstrip("/")
        self.token = token
        self.key = ""
        # straight to the dashboard: a web proxy set for this shell is not for an address on your own network
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                                                  urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))

    def call(self, method, path, body=None, raw=False, timeout=900):
        headers = {}
        if self.token:
            headers["Authorization"] = "Bearer " + self.token
        else:
            headers["X-GetHost"] = self.key or "1"
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.base + path, data=data, method=method, headers=headers)
        try:
            with self.opener.open(req, timeout=timeout) as res:
                status, text = res.status, res.read()
        except urllib.error.HTTPError as e:
            status, text = e.code, e.read()
        if raw:
            return status, text
        try:
            return status, json.loads(text)
        except ValueError:
            return status, text.decode(errors="replace")

    def ok(self, method, path, body=None, **kw):
        status, out = self.call(method, path, body, **kw)
        if status not in (200, 201, 202):
            raise Stop("%s %s answered %s: %s" % (method, path, status, out))
        return out


class Stop(Exception):
    """Something the rest of the run depends on did not work."""


def run(cmd, cwd=None, timeout=300):
    p = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    return p.returncode, (p.stdout + p.stderr).strip()


def tail(text, n=30):
    return "\n".join(str(text).strip().split("\n")[-n:])


class Run:
    def __init__(self, args):
        self.args = args
        self.api = API(args.url, os.environ.get("GETHOST_TOKEN", ""))
        self.proxy_host = urllib.parse.urlparse(args.url).hostname or "127.0.0.1"
        self.local = args.local or self.proxy_host in ("localhost", "127.0.0.1", "::1")
        self.http_port = 80
        self.env = ""
        self.project = ""
        self.created = []
        self.started_proxy = False
        self.proxy_running = False
        self.image = args.image
        self.server = None
        self.docker = shutil.which("docker") if self.local else None
        self.workdir = ""
        self.up = []  # (name, uuid, address, what its answer contains) of what answers at an address
        self.db = ""  # the database, once it holds the table

    # ---------------- helpers ----------------

    def fetch(self, url, path="/", expect=None, tries=40, pause=1.0):
        """Asks the proxy for an address of an application, the way a browser would."""
        hostport = url.split("://", 1)[1].split("/", 1)[0]
        target = "http://%s:%d%s" % (self.proxy_host, self.http_port, path)
        status, body = 0, ""
        for _ in range(tries):
            status, body = self.once(target, hostport)
            if status == 200 and (expect is None or expect in body):
                break
            time.sleep(pause)
        return status, body

    @staticmethod
    def once(target, hostport, timeout=10):
        req = urllib.request.Request(target, headers={"Host": hostport})
        try:
            with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(req, timeout=timeout) as res:
                return res.status, res.read().decode(errors="replace")
        except urllib.error.HTTPError as e:
            return e.code, e.read().decode(errors="replace")
        except Exception as e:  # refused, reset, timed out
            return 0, str(e)

    def wait_deployment(self, uuid, timeout=900):
        cursor, log, t0 = 0, "", time.time()
        while True:
            d = self.api.ok("GET", "/api/deployments/%s?after=%d" % (uuid, cursor))
            log += d["logs"]
            cursor = d["log_cursor"]
            if d["status"] not in ("queued", "running"):
                say("        deployment %s: %s after %.0fs" % (uuid, d["status"], time.time() - t0))
                return d["status"], log
            if time.time() - t0 > timeout:
                return "timeout", log
            time.sleep(1)

    def deploy(self, res_uuid):
        d = self.api.ok("POST", "/api/resources/%s/deploy" % res_uuid, {})
        return (d["uuid"],) + self.wait_deployment(d["uuid"])

    def create(self, body):
        res = self.api.ok("POST", "/api/environments/%s/resources" % self.env, body)
        self.created.append(res["uuid"])
        return res

    def status(self, res_uuid, want, timeout=120):
        t0, s = time.time(), ""
        while time.time() - t0 < timeout:
            s = self.api.ok("GET", "/api/resources/" + res_uuid)["status"]
            if s in want:
                break
            time.sleep(1)
        return s

    def sql(self, db_uuid, statement):
        return run([self.docker, "exec", "gh-" + db_uuid, "sh", "-c", 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "$1"', "sh", statement])

    def containers(self, res_uuid):
        code, out = run([self.docker, "ps", "-a", "--filter", "label=host.get.resource=" + res_uuid, "--format", "{{.Names}}"])
        return out.split()

    # ---------------- the steps ----------------

    def reach(self):
        say("== The dashboard")
        status, body = self.api.call("GET", "/healthz")
        if not check("GET.host answers at " + self.api.base, status == 200 and body == "ok", (status, body)):
            raise Stop("nothing to test")
        state = self.api.ok("GET", "/api/auth/state")
        say("        version " + str(state.get("version")))
        if self.api.token:
            me = self.api.call("GET", "/api/me")
            check("the token is accepted", me[0] == 200, me)
            return
        email, password = os.environ.get("GETHOST_EMAIL", ""), os.environ.get("GETHOST_PASSWORD", "")
        if not email or not password:
            raise Stop("set GETHOST_TOKEN, or GETHOST_EMAIL and GETHOST_PASSWORD")
        if state.get("needs_setup"):
            if not self.args.setup:
                raise Stop("this GET.host has no administrator yet: create one in the dashboard, or pass --setup")
            out = self.api.ok("POST", "/api/auth/setup", {"email": email, "password": password})
        else:
            status, out = self.api.call("POST", "/api/auth/login", {"email": email, "password": password})
            if status != 200:
                raise Stop("could not sign in: %s" % (out,))
        self.api.key = out.get("session_key", "")
        me = self.api.call("GET", "/api/me")
        check("signed in", me[0] == 200, me)

    def check_server(self):
        say("== This machine")
        self.server = [s for s in self.api.ok("GET", "/api/servers") if s["is_local"]][0]
        c = self.api.ok("POST", "/api/servers/%s/validate" % self.server["uuid"])
        say("        " + json.dumps(c))
        check("the machine can be reached", c.get("reachable"), c)
        check("git works", c.get("git"), c)
        self.proxy_running = bool(c.get("proxy_running"))
        if self.args.no_docker:
            check("without Docker, the check says so", not c.get("docker_version") and "Docker" in c.get("error", ""), c)
            return False
        if not check("Docker answers", bool(c.get("docker_version")), c.get("error")):
            raise Stop("GET.host cannot use Docker")
        check("docker compose is there", bool(c.get("compose_version")), c)
        if not c.get("buildx_version"):
            note("the buildx plugin is missing: images are built with Docker's old builder")
        return True

    def proxy(self):
        say("== The proxy")
        if self.args.proxy_https_port and not self.proxy_running:
            # something else listens on 443 (GitHub's runners do since image 20261214): the proxy
            # takes another HTTPS port; the checks use HTTP
            self.api.ok("PUT", "/api/settings", {"proxy_https_port": str(self.args.proxy_https_port)})
            note("the proxy's HTTPS port is %d" % self.args.proxy_https_port)
        settings = self.api.ok("GET", "/api/settings")
        self.http_port = int(settings.get("proxy_http_port") or 80)
        if self.proxy_running:
            say("        it runs already and is left as it is (starting it again would interrupt your applications)")
        else:
            status, out = self.api.call("POST", "/api/servers/%s/proxy/start" % self.server["uuid"])
            if not check("the proxy starts (port %d)" % self.http_port, status == 200, out):
                raise Stop("no proxy")
            self.started_proxy = True
        status, body = 0, ""
        for _ in range(30):
            status, body = self.once("http://%s:%d/" % (self.proxy_host, self.http_port), "nobody-%d.invalid" % os.getpid())
            if status == 404:
                break
            time.sleep(1)
        if not check("it answers on port %d, with 404 for a name nobody has" % self.http_port, status == 404, (status, body)):
            raise Stop("the proxy cannot be reached on port %d" % self.http_port)
        self.way_back(settings.get("instance_domain") or "")

    def way_back(self, dashboard_domain):
        """From a container to this machine: the proxy goes this way for a dashboard domain, and an
        application for what runs on the machine itself (a local Ollama, say). On a Mac that is the
        way out of Docker's virtual machine."""
        port = urllib.parse.urlparse(self.args.url).port
        if not self.docker or not port or self.proxy_host not in ("localhost", "127.0.0.1", "::1"):
            return
        name = "a container reaches this machine (host.docker.internal:%d)" % port
        code, out = 1, ""
        for _ in range(3):
            code, out = run([self.docker, "exec", "gethost-proxy", "wget", "-q", "-T", "5", "-O", "-",
                             "http://host.docker.internal:%d/healthz" % port], timeout=30)
            if code == 0 and out == "ok":
                break
            time.sleep(1)
        if code == 0 and out == "ok":
            check(name, True)
        elif dashboard_domain:
            check(name, False, "the dashboard's address %s goes this way: %s" % (dashboard_domain, tail(out, 3)))
        else:
            note("no container reaches this machine at host.docker.internal:%d (%s): a dashboard domain would not "
                 "answer, nor could an application call something that runs on this machine. A firewall on the "
                 "machine can be the reason" % (port, tail(out, 2) or "no answer"))

    def image_app(self):
        say("== An application from an image")
        app = self.create({"kind": "application", "name": "hello", "generate_domain": True, "deploy": True,
                           "config": {"source": "image", "image": self.image, "port": 80}})
        url = app["urls"][0]
        say("        address: " + url)
        first = self.api.ok("GET", "/api/resources/%s/deployments" % app["uuid"])[0]
        status, log = self.wait_deployment(first["uuid"])
        if not check("it deploys", status == "success", tail(log)):
            return
        status, body = self.fetch(url, expect="Hostname:")
        check("it answers at its address", status == 200 and "Hostname:" in body, (status, body[:400]))
        check("it is told who asked (X-Forwarded-For)", "X-Forwarded-For:" in body, body[:600])

        # a new version, while requests keep coming
        hostport = url.split("://", 1)[1].split("/", 1)[0]
        target = "http://%s:%d/" % (self.proxy_host, self.http_port)
        seen, stop = [], threading.Event()

        def ask():
            while not stop.is_set():
                seen.append(self.once(target, hostport, timeout=5)[0])
                time.sleep(0.02)

        t = threading.Thread(target=ask)
        t.start()
        time.sleep(1)
        _, status, log = self.deploy(app["uuid"])
        time.sleep(1)
        stop.set()
        t.join()
        check("a redeploy succeeds", status == "success", tail(log))
        bad = [s for s in seen if s != 200]
        say("        %d requests during the redeploy, %d not answered with 200 %s" % (len(seen), len(bad), sorted(set(bad)) if bad else ""))
        # the instant in which the old container closes can cost a request or two
        check("requests were answered all through the redeploy", len(seen) > 20 and len(bad) <= 2, "%d of %d failed: %s" % (len(bad), len(seen), sorted(set(bad))))
        if bad:
            note("%d of %d requests failed during the redeploy" % (len(bad), len(seen)))

        status, logs = self.api.call("GET", "/api/resources/%s/logs" % app["uuid"], raw=True)
        check("its logs can be read", status == 200 and len(logs) > 0 and b"could not read the logs" not in logs, (status, logs[:300]))

        self.api.ok("POST", "/api/resources/%s/stop" % app["uuid"])
        check("it can be stopped", self.status(app["uuid"], ("stopped", "exited")) in ("stopped", "exited"), self.api.ok("GET", "/api/resources/" + app["uuid"])["status"])
        self.api.ok("POST", "/api/resources/%s/start" % app["uuid"])
        check("and started again", self.status(app["uuid"], ("running",)) == "running")
        status, body = self.fetch(url, expect="Hostname:")
        if check("it answers again", status == 200, (status, body[:300])):
            self.up.append(("hello", app["uuid"], url, "Hostname:"))

    def git_app(self):
        say("== An application built from a git repository")
        if not self.local or not shutil.which("git"):
            note("skipped: needs git on the machine GET.host runs on, and the script running there")
            return
        repo = os.path.join(self.workdir, "site")
        os.makedirs(os.path.join(repo, "docker"))
        git = ["git", "-c", "user.name=smoke", "-c", "user.email=smoke@example.invalid", "-c", "commit.gpgsign=false"]

        def commit(message):
            for cmd in (git + ["add", "-A"], git + ["commit", "-q", "-m", message]):
                code, out = run(cmd, cwd=repo)
                if code != 0:
                    raise Stop("git: " + out)

        def page(text):
            with open(os.path.join(repo, "index.html"), "w") as f:
                f.write("<!doctype html><title>smoke</title><p>%s</p>\n" % text)

        with open(os.path.join(repo, "docker", "Dockerfile.prod"), "w") as f:
            f.write("FROM nginx:alpine\nCOPY index.html /usr/share/nginx/html/index.html\n")
        os.symlink("docker/Dockerfile.prod", os.path.join(repo, "Dockerfile"))  # a link that stays inside
        page("first version")
        for cmd in (["git", "init", "-q"], ["git", "symbolic-ref", "HEAD", "refs/heads/main"]):
            code, out = run(cmd, cwd=repo)
            if code != 0:
                raise Stop("git: " + out)
        commit("first version")

        app = self.create({"kind": "application", "name": "site", "generate_domain": True,
                           "config": {"source": "git", "git_url": "file://" + repo, "branch": "main",
                                      "build_pack": "dockerfile", "port": 80}})
        url = app["urls"][0]
        say("        address: " + url)
        first, status, log = self.deploy(app["uuid"])
        if status != "success" and "dubious ownership" in log:
            note("skipped: GET.host runs as another user than this script, and git lets a user read only "
                 "repositories of its own (on Linux, run the script as root: see the README)")
            return
        if not check("it is cloned, built and deployed (Dockerfile reached through a link inside the repository)", status == "success", tail(log, 40)):
            return
        status, body = self.fetch(url, expect="first version")
        check("the first version answers", status == 200 and "first version" in body, (status, body[:300]))

        page("second version")
        commit("second version")
        _, status, log = self.deploy(app["uuid"])
        check("a new commit deploys", status == "success", tail(log, 40))
        status, body = self.fetch(url, expect="second version")
        check("the second version answers", status == 200 and "second version" in body, (status, body[:300]))

        back = self.api.ok("POST", "/api/deployments/%s/rollback" % first)
        status, log = self.wait_deployment(back["uuid"])
        check("rolling back to the first deployment succeeds", status == "success", tail(log, 40))
        status, body = self.fetch(url, expect="first version")
        check("the first version answers again", status == 200 and "first version" in body, (status, body[:300]))

        # a Dockerfile that is a link to a file outside of the repository must not be read
        os.remove(os.path.join(repo, "Dockerfile"))
        os.symlink("/etc/hosts", os.path.join(repo, "Dockerfile"))
        commit("a link that leads out")
        _, status, log = self.deploy(app["uuid"])
        check("a Dockerfile that links out of the repository is refused", status == "failed" and "leads out of the repository" in log, tail(log, 15))
        status, body = self.fetch(url, expect="first version", tries=5)
        if check("and what was running keeps answering", status == 200 and "first version" in body, (status, body[:300])):
            self.up.append(("site", app["uuid"], url, "first version"))

    def database(self):
        say("== A PostgreSQL database")
        db = self.create({"kind": "database", "name": "data", "deploy": True,
                          "config": {"engine": "postgresql", "backup_schedule": "off"}})
        uuid = db["uuid"]
        first = self.api.ok("GET", "/api/resources/%s/deployments" % uuid)[0]
        status, log = self.wait_deployment(first["uuid"])
        if not check("it deploys and accepts connections", status == "success", tail(log)):
            return

        def sql(statement):
            return self.sql(uuid, statement)

        if self.docker:
            code, out = sql("create table smoke (v text); insert into smoke values ('before the backup');")
            check("a table can be written", code == 0, out)
        else:
            note("the script does not run next to Docker: what is in the database is not looked at")

        b = self.api.ok("POST", "/api/resources/%s/backups" % uuid)
        t0 = time.time()
        while time.time() - t0 < 300:
            b = [x for x in self.api.ok("GET", "/api/resources/%s/backups" % uuid) if x["uuid"] == b["uuid"]][0]
            if b["status"] != "running":
                break
            time.sleep(1)
        if not check("a backup is made", b["status"] == "success" and b.get("size", 0) > 0, b):
            return
        say("        %s, %d bytes" % (b["filename"], b["size"]))
        if self.api.token:
            status, raw = self.api.call("GET", "/api/backups/%s/download" % b["uuid"], raw=True)
        else:
            link = self.api.ok("POST", "/api/backups/%s/download-ticket" % b["uuid"])["url"]
            status, raw = self.api.call("GET", link, raw=True)
        check("it can be downloaded, whole", status == 200 and len(raw) == b["size"] and raw[:2] == b"\x1f\x8b", (status, len(raw), b["size"]))

        if self.docker:
            code, out = sql("update smoke set v = 'after the backup';")
            check("the table is changed after the backup", code == 0, out)
        status, out = self.api.call("POST", "/api/backups/%s/restore" % b["uuid"])
        check("the backup is restored", status == 200, out)
        check("the database runs again", self.status(uuid, ("running",)) == "running")
        if self.docker:
            out = ""
            for _ in range(30):
                code, out = sql("select v from smoke;")
                if code == 0:
                    break
                time.sleep(1)
            if check("the restore brought back what was there at the backup", out == "before the backup", out):
                self.db = uuid

    def service(self):
        say("== A compose service")
        compose = ("services:\n"
                   "  web:\n"
                   "    image: " + self.image + "\n"
                   "    environment:\n"
                   "      - WHOAMI_NAME=${GREETING}\n")
        svc = self.create({"kind": "service", "name": "stack", "generate_domain": True,
                           "config": {"compose": compose, "main_service": "web", "port": 80}})
        url = svc["urls"][0]
        say("        address: " + url)
        self.api.ok("PUT", "/api/resources/%s/env" % svc["uuid"], [{"key": "GREETING", "value": "hello from compose"}])
        _, status, log = self.deploy(svc["uuid"])
        if not check("it deploys", status == "success", tail(log, 40)):
            return
        status, body = self.fetch(url, expect="Name: hello from compose")
        if check("it answers at its address, with the variable it was given", status == 200 and "Name: hello from compose" in body, (status, body[:400])):
            self.up.append(("stack", svc["uuid"], url, "Name: hello from compose"))

    def why_down(self, uuid):
        """Prints what Docker says about the containers of a resource that did not come back."""
        code, ids = run([self.docker, "ps", "-aq", "--filter", "label=host.get.resource=" + uuid])
        if code != 0 or not ids:
            say("        Docker has no container of it" + ("" if code == 0 else ": " + ids))
            return
        for cid in ids.split():
            fmt = ("{{.Name}} {{.Config.Image}} status={{.State.Status}} exit={{.State.ExitCode}} "
                   "error={{json .State.Error}} restarts={{.RestartCount}} policy={{.HostConfig.RestartPolicy.Name}} "
                   "started={{.State.StartedAt}} finished={{.State.FinishedAt}}")
            say("        " + run([self.docker, "inspect", "--format", fmt, cid])[1])
            say("        networks: " + run([self.docker, "inspect", "--format", "{{json .NetworkSettings.Networks}}", cid])[1][:400])
            say("        its log:\n" + tail(run([self.docker, "logs", "--tail", "20", cid])[1], 20))

    def docker_restart(self):
        cmd = self.args.restart_docker
        if not cmd:
            return
        say("== Docker restarts, as it does when the machine is restarted")
        if not self.docker:
            note("skipped: the script does not run next to the Docker GET.host uses")
            return
        if not self.up:
            note("skipped: nothing is running that could come back")
            return
        # the file GET.host leaves in the proxy's folder to see whether Docker hands the folder on
        sees = [self.docker, "exec", "gethost-proxy", "sh", "-c", "[ -e /dynamic/.seen-by-docker ] && echo yes || echo no"]
        saw = run(sees)[1]
        say("        $ " + cmd)
        t0 = time.time()
        try:
            p = subprocess.run(cmd, shell=True, capture_output=True, text=True, timeout=1500)
            code, out = p.returncode, p.stdout + p.stderr
        except subprocess.TimeoutExpired:
            code, out = -1, "it had not ended after 25 minutes"
        if not check("the command that restarts Docker succeeds", code == 0, tail(out)):
            return
        say("        that took %.0fs" % (time.time() - t0))
        status, body = self.api.call("GET", "/healthz")
        check("GET.host kept running", status == 200, (status, body))

        c = {}
        for _ in range(90):
            status, c = self.api.call("POST", "/api/servers/%s/validate" % self.server["uuid"])
            if status == 200 and isinstance(c, dict) and c.get("docker_version") and c.get("proxy_running"):
                break
            time.sleep(2)
        c = c if isinstance(c, dict) else {"answer": c}
        check("GET.host reaches Docker again", bool(c.get("docker_version")), c)
        check("the proxy runs again, without having been started", bool(c.get("proxy_running")), c)
        if saw == "yes":
            seen = run(sees)[1]
            check("and still sees the folder GET.host writes its rules to", seen == "yes", seen)
        for name, uuid, url, expect in self.up:
            status, body = self.fetch(url, expect=expect, tries=90, pause=2.0)
            back = check("%s answers at its address again, by itself" % name, status == 200 and expect in body, (status, body[:300]))
            back = check("  and GET.host shows it as running", self.status(uuid, ("running",)) == "running", self.api.ok("GET", "/api/resources/" + uuid)["status"]) and back
            if not back:
                self.why_down(uuid)
        if self.db:
            out = ""
            for _ in range(60):
                code, out = self.sql(self.db, "select v from smoke;")
                if code == 0:
                    break
                time.sleep(2)
            check("the database is back, with what was in it", out == "before the backup", out)
            check("  and GET.host shows it as running", self.status(self.db, ("running",)) == "running", self.api.ok("GET", "/api/resources/" + self.db)["status"])

        name, uuid, url, expect = self.up[0]
        _, status, log = self.deploy(uuid)
        check("a deployment works after the restart", status == "success", tail(log))
        status, body = self.fetch(url, expect=expect)
        check("and what it deployed answers", status == 200 and expect in body, (status, body[:300]))

    def metrics(self):
        say("== Usage")
        status, m = self.api.call("GET", "/api/servers/%s/metrics" % self.server["uuid"])
        if check("the usage of the machine can be read", status == 200, m):
            say("        disk:   " + str(m.get("disk")))
            say("        load:   " + str(m.get("load")))
            say("        docker: " + str(m.get("memory")))
            check("it names disk, load and what Docker may use", all(m.get(k) for k in ("disk", "load", "memory")), m)
            check("it lists the running containers", len(m.get("containers") or []) > 0, m)

    def clean_up(self, leftovers=False):
        if not self.env and not leftovers:
            return
        if not leftovers:
            say("== Cleaning up")
        for p in self.api.ok("GET", "/api/projects"):
            if p["name"] != PROJECT:
                continue
            if leftovers:
                say("== Removing what an earlier run of this script left behind (project %s)" % PROJECT)
            envs = [e["uuid"] for e in p["environments"]]
            mine = [r for r in self.api.ok("GET", "/api/resources") if r.get("environment_uuid") in envs or r["uuid"] in self.created]
            for r in mine:
                status, out = self.api.call("DELETE", "/api/resources/%s?volumes=1" % r["uuid"])
                if not leftovers:
                    check("%s is removed" % r["name"], status == 200, out)
                    if self.docker:
                        left = self.containers(r["uuid"])
                        check("  none of its containers is left", not left, left)
            status, out = self.api.call("DELETE", "/api/projects/" + p["uuid"])
            if not leftovers:
                check("the project is removed", status == 200, out)
        if self.started_proxy and not leftovers:
            status, out = self.api.call("POST", "/api/servers/%s/proxy/stop" % self.server["uuid"])
            check("the proxy, which was not running before, is stopped again", status == 200, out)

    def main(self):
        self.reach()
        if not self.check_server():
            return
        self.clean_up(leftovers=True)  # of a run that was cut off
        self.workdir = tempfile.mkdtemp(prefix="gethost-smoke-")
        p = self.api.ok("POST", "/api/projects", {"name": PROJECT})
        self.project, self.env = p["uuid"], p["environments"][0]["uuid"]
        try:
            self.proxy()
            for step in (self.image_app, self.git_app, self.database, self.service, self.docker_restart, self.metrics):
                try:
                    step()
                except Stop as e:
                    check("this part could be finished", False, e)
        finally:
            if self.args.keep:
                say("== Kept: project %s (remove it in the dashboard)" % PROJECT)
            else:
                self.clean_up()
                shutil.rmtree(self.workdir, ignore_errors=True)


def main():
    ap = argparse.ArgumentParser(description="End-to-end check of a GET.host installation.")
    ap.add_argument("--url", default=os.environ.get("GETHOST_URL", "http://127.0.0.1:8000"), help="where the dashboard answers (default http://127.0.0.1:8000)")
    ap.add_argument("--setup", action="store_true", help="create the administrator if GET.host has none yet")
    ap.add_argument("--no-docker", action="store_true", help="the machine has no Docker: only check that GET.host says so")
    ap.add_argument("--local", action="store_true", help="GET.host runs on this machine although the URL names it differently")
    ap.add_argument("--image", default=IMAGE, help="another copy of the %s image, for example from a registry mirror" % IMAGE)
    ap.add_argument("--keep", action="store_true", help="leave what was created, to look at it")
    ap.add_argument("--restart-docker", metavar="COMMAND", default="",
                    help="also restart Docker with this command once everything runs (it interrupts every container on the "
                         "machine) and check that all of it comes back by itself; for example 'colima stop && colima start'")
    ap.add_argument("--proxy-https-port", type=int, default=0, metavar="PORT",
                    help="start the proxy with this HTTPS port instead of the one in the settings (443 when unset), "
                         "for a machine where something else holds 443")
    args = ap.parse_args()
    r = Run(args)
    try:
        r.main()
    except Stop as e:
        check("the run could go on", False, e)
    say()
    if failures:
        say("FAILED: %d check(s): %s" % (len(failures), "; ".join(failures)))
        sys.exit(1)
    say("All checks passed." + ("" if not notes else " Notes: " + "; ".join(notes)))


if __name__ == "__main__":
    main()
