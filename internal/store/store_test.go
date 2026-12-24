package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	return s
}

func seed(t *testing.T, s *Store) *Resource {
	t.Helper()
	sv, err := s.CreateServer(&Server{Name: "local", Host: "localhost", IsLocal: true})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProject(0, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateResource(&Resource{EnvironmentID: p.Environments[0].ID, ServerID: sv.ID, Kind: KindApp, Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNewUUID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		u := NewUUID()
		if len(u) != 16 || strings.ToLower(u) != u || seen[u] {
			t.Fatalf("bad uuid %q", u)
		}
		seen[u] = true
	}
}

func TestDeploymentLogCursor(t *testing.T) {
	s := open(t)
	r := seed(t, s)
	d, err := s.CreateDeployment(r.ID, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	s.AppendDeploymentLog(d.ID, "héllo — wörld\n")
	s.AppendDeploymentLog(d.ID, "second\n")
	text, cur, err := s.DeploymentLogs(d.ID, 0)
	if err != nil || text != "héllo — wörld\nsecond\n" || cur == 0 {
		t.Fatalf("got %q cursor %d err %v", text, cur, err)
	}
	if text, cur2, _ := s.DeploymentLogs(d.ID, cur); text != "" || cur2 != cur {
		t.Fatalf("expected nothing new, got %q (%d)", text, cur2)
	}
	s.AppendDeploymentLog(d.ID, "third\n")
	if text, _, _ := s.DeploymentLogs(d.ID, cur); text != "third\n" {
		t.Fatalf("got %q", text)
	}
}

func TestDeploymentStateTransitions(t *testing.T) {
	s := open(t)
	r := seed(t, s)
	a, _ := s.CreateDeployment(r.ID, "manual", "", "")
	b, _ := s.CreateDeployment(r.ID, "manual", "", "")
	c, _ := s.CreateDeployment(r.ID, "manual", "", "")

	if !s.StartDeployment(a.ID) {
		t.Fatal("first start must succeed")
	}
	if s.StartDeployment(a.ID) {
		t.Fatal("a running deployment must not start twice")
	}
	if s.CancelQueuedDeployment(a.ID, "x") {
		t.Fatal("a running deployment is not cancelled through the queue")
	}
	s.SupersedeQueued(r.ID, c.ID)
	if got, _ := s.DeploymentByID(b.ID); got.Status != "cancelled" {
		t.Fatalf("b should be superseded, is %s", got.Status)
	}
	if got, _ := s.DeploymentByID(c.ID); got.Status != "queued" {
		t.Fatalf("c should still be queued, is %s", got.Status)
	}
	if s.StartDeployment(b.ID) {
		t.Fatal("a cancelled deployment must not start")
	}
	active, _ := s.ActiveDeployments(r.ID)
	if len(active) != 2 {
		t.Fatalf("want 2 active deployments, got %d", len(active))
	}
	if text, _, _ := s.DeploymentLogs(b.ID, 0); !strings.Contains(text, "superseded") {
		t.Fatalf("superseded deployment should say so, log: %q", text)
	}
}

func TestPruneDeployments(t *testing.T) {
	s := open(t)
	r := seed(t, s)
	var last *Deployment
	for i := 0; i < 8; i++ {
		d, _ := s.CreateDeployment(r.ID, "manual", "", "")
		s.AppendDeploymentLog(d.ID, "log\n")
		if i < 7 {
			s.StartDeployment(d.ID)
			s.FinishDeployment(d.ID, "success")
		}
		last = d
	}
	s.PruneDeployments(r.ID, 3)
	list, _ := s.Deployments(r.ID, 100)
	if len(list) != 3 {
		t.Fatalf("want 3 deployments left, got %d", len(list))
	}
	if list[0].ID != last.ID || list[0].Status != "queued" {
		t.Fatalf("the newest (queued) deployment must survive: %+v", list[0])
	}
	var chunks int
	s.DB.QueryRow(`SELECT COUNT(*) FROM deployment_logs`).Scan(&chunks)
	if chunks != 3 {
		t.Fatalf("log chunks of pruned deployments must be deleted, %d left", chunks)
	}
}

// The scheduler asks for the last backup every minute; this used to fail to scan and made
// scheduled backups run every minute.
func TestLastBackup(t *testing.T) {
	s := open(t)
	r := seed(t, s)
	if _, err := s.LastBackup(r.ID); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	b1, _ := s.CreateBackup(r.ID, "one.sql.gz")
	s.FinishBackup(b1.ID, "success", "", 10)
	b2, _ := s.CreateBackup(r.ID, "two.sql.gz")
	last, err := s.LastBackup(r.ID)
	if err != nil || last.ID != b2.ID || last.Status != "running" {
		t.Fatalf("got %+v err %v", last, err)
	}
	if time.Since(last.CreatedAt) > time.Minute || last.CreatedAt.IsZero() {
		t.Fatalf("bad timestamp %v", last.CreatedAt)
	}
	s.FailRunningBackups()
	last, _ = s.LastBackup(r.ID)
	if last.Status != "failed" {
		t.Fatalf("running backups must be marked failed after a restart, got %s", last.Status)
	}
}

func TestEnvironmentAndHostKeyRules(t *testing.T) {
	s := open(t)
	r := seed(t, s)
	env, _ := s.EnvironmentByID(r.EnvironmentID)
	if err := s.DeleteEnvironment(env.ID); err == nil {
		t.Fatal("an environment with resources must not be deleted")
	}
	p, _ := s.CreateProject(0, "empty", "")
	if err := s.DeleteEnvironment(p.Environments[0].ID); err == nil {
		t.Fatal("the last environment of a project must not be deleted")
	}
	e2, _ := s.CreateEnvironment(p.ID, "staging")
	if err := s.DeleteEnvironment(e2.ID); err != nil {
		t.Fatal(err)
	}

	sv, _ := s.ServerByID(r.ServerID)
	if got, _ := s.PinServerHostKey(sv.ID, "ssh-ed25519 AAAA1"); got != "ssh-ed25519 AAAA1" {
		t.Fatalf("first key must be pinned, got %q", got)
	}
	if got, _ := s.PinServerHostKey(sv.ID, "ssh-ed25519 AAAA2"); got != "ssh-ed25519 AAAA1" {
		t.Fatalf("a pinned key must not be replaced silently, got %q", got)
	}
}

// Databases created by the first release kept logs in deployments.logs; the migration must move them.
func TestMigrationFromFirstSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	const firstRelease = 14 // number of statements in the first released schema
	if _, err := db.Exec(`CREATE TABLE schema_version (v INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < firstRelease; i++ {
		if _, err := db.Exec(migrations[i]); err != nil {
			t.Fatalf("statement %d: %v", i+1, err)
		}
		db.Exec(`INSERT INTO schema_version (v) VALUES (?)`, i+1)
	}
	now := time.Now().UTC()
	db.Exec(`INSERT INTO servers(uuid,name,host,is_local,created_at) VALUES('s1','local','localhost',1,?)`, now)
	db.Exec(`INSERT INTO projects(uuid,name,created_at) VALUES('p1','demo',?)`, now)
	db.Exec(`INSERT INTO environments(uuid,project_id,name,created_at) VALUES('e1',1,'production',?)`, now)
	db.Exec(`INSERT INTO resources(uuid,environment_id,server_id,kind,name,created_at,updated_at) VALUES('r1',1,1,'application','web',?,?)`, now, now)
	if _, err := db.Exec(`INSERT INTO deployments(uuid,resource_id,status,trigger,logs,created_at) VALUES('d1',1,'success','manual',?,?)`, "old log — line\n", now); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("migrating an existing database failed: %v", err)
	}
	defer s.DB.Close()
	d, err := s.DeploymentByUUID("d1")
	if err != nil {
		t.Fatal(err)
	}
	if text, _, _ := s.DeploymentLogs(d.ID, 0); text != "old log — line\n" {
		t.Fatalf("old logs were not migrated: %q", text)
	}
	sv, err := s.ServerByUUID("s1")
	if err != nil || sv.HostKey != "" {
		t.Fatalf("server after migration: %+v %v", sv, err)
	}
}

func TestIsFailure(t *testing.T) {
	s := open(t)
	if _, err := s.CreateUser("a@example.com", "x", false); err != nil {
		t.Fatal(err)
	}
	_, twice := s.CreateUser("a@example.com", "x", false)
	if twice == nil {
		t.Fatal("the same email was stored twice")
	}
	if IsFailure(twice) {
		t.Errorf("a violated rule of the data counts as a database failure: %v", twice)
	}
	_, broken := s.DB.Exec(`INSERT INTO no_such_table VALUES (1)`)
	if broken == nil || !IsFailure(broken) {
		t.Errorf("a failing statement does not count as a database failure: %v", broken)
	}
	for _, err := range []error{nil, ErrNotFound, errors.New("the name is required")} {
		if IsFailure(err) {
			t.Errorf("%v counts as a database failure", err)
		}
	}
	if !IsFailure(fmt.Errorf("saving: %w", sql.ErrConnDone)) {
		t.Error("a closed connection does not count as a database failure")
	}
	if err := s.DeleteAPIToken(1, 12345); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing a token that is not there: %v, want ErrNotFound", err)
	}
}

// Projects and deploy keys from before accounts owned them go to the first administrator, not to
// whichever account came first.
func TestOwnersOfWhatExistedBefore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	member, _ := s.CreateUser("member@example.com", "x", false)
	admin, _ := s.CreateUser("admin@example.com", "x", true)
	s.CreateUser("second-admin@example.com", "x", true)
	p, err := s.CreateProject(0, "old", "")
	if err != nil {
		t.Fatal(err)
	}
	k, err := s.CreateKey(0, "old-key", "priv", "pub")
	if err != nil {
		t.Fatal(err)
	}
	// back to the database of a version without owners (and what came after them)
	before := -1
	for i, m := range migrations {
		if strings.Contains(m, "projects ADD COLUMN owner_id") {
			before = i
		}
	}
	for _, q := range []string{
		`ALTER TABLE projects DROP COLUMN owner_id`,
		`ALTER TABLE keys DROP COLUMN owner_id`,
		`ALTER TABLE users DROP COLUMN verified`,
		`ALTER TABLE users DROP COLUMN suspended`,
		`DROP TABLE email_tokens`,
		fmt.Sprintf(`DELETE FROM schema_version WHERE v > %d`, before),
	} {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.DB.Close()

	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if got, _ := s.ProjectByID(p.ID); got == nil || got.OwnerID != admin.ID {
		t.Errorf("the old project belongs to %+v, want the first administrator %d (not the member %d)", got, admin.ID, member.ID)
	}
	if got, _ := s.KeyByID(k.ID); got == nil || got.OwnerID != admin.ID {
		t.Errorf("the old key belongs to %+v, want %d", got, admin.ID)
	}
	if n, keys, _ := s.Owned(admin.ID); n != 1 || keys != 1 {
		t.Errorf("the administrator owns %d projects and %d keys", n, keys)
	}
}

// Someone who signs up is a member whose address is not confirmed yet; the link sent to confirm it
// works once, and not after it runs out. Sign-ups never confirmed go after a week.
func TestSignedUpAccountsAndEmailTokens(t *testing.T) {
	s := open(t)
	u, err := s.CreateSignedUpUser("new@example.com", "hash")
	if err != nil || u.IsAdmin || u.Verified || u.Suspended {
		t.Fatalf("a signed-up account: %+v %v", u, err)
	}
	if _, err := s.CreateSignedUpUser("new@example.com", "hash"); err == nil {
		t.Error("the same address signed up twice")
	}
	if err := s.CreateEmailToken(u.ID, "verify", "old", time.Hour); err != nil {
		t.Fatal(err)
	}
	s.CreateEmailToken(u.ID, "verify", "new", time.Hour)
	if _, err := s.UseEmailToken("verify", "old"); err == nil {
		t.Error("a token sent before the newest one still works")
	}
	if _, err := s.UseEmailToken("reset", "new"); err == nil {
		t.Error("a token works for another purpose")
	}
	if id, err := s.UseEmailToken("verify", "new"); err != nil || id != u.ID {
		t.Errorf("the token: %d %v", id, err)
	}
	if _, err := s.UseEmailToken("verify", "new"); err == nil {
		t.Error("a token works twice")
	}
	s.CreateEmailToken(u.ID, "verify", "expired", -time.Second)
	if _, err := s.UseEmailToken("verify", "expired"); err == nil {
		t.Error("an expired token works")
	}
	s.SetVerified(u.ID)
	if got, _ := s.UserByID(u.ID); !got.Verified {
		t.Error("not confirmed")
	}

	// suspending ends the account's sessions
	s.CreateSession("sess", u.ID, time.Hour)
	s.SetSuspended(u.ID, true)
	if got, _ := s.UserByID(u.ID); !got.Suspended {
		t.Error("not suspended")
	}
	if _, err := s.SessionUser("sess"); err == nil {
		t.Error("a suspended account's session still works")
	}

	// a week later, unconfirmed sign-ups that own nothing are gone
	stale, _ := s.CreateSignedUpUser("stale@example.com", "hash")
	owner, _ := s.CreateSignedUpUser("owner@example.com", "hash")
	s.CreateProject(owner.ID, "p", "")
	s.DB.Exec(`UPDATE users SET created_at=? WHERE id IN (?,?)`, time.Now().Add(-8*24*time.Hour), stale.ID, owner.ID)
	s.Prune()
	if _, err := s.UserByID(stale.ID); err == nil {
		t.Error("a stale sign-up was kept")
	}
	if _, err := s.UserByID(owner.ID); err != nil {
		t.Error("an account that owns a project was removed")
	}
	if _, err := s.UserByID(u.ID); err != nil {
		t.Error("a confirmed account was removed")
	}
}
