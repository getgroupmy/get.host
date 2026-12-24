// Package store persists GET.host state in a single SQLite database.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

// IsFailure reports whether err says that the database itself failed (a full disk, a locked or
// damaged file) — as opposed to a request the data does not allow, such as a name that is taken.
func IsFailure(err error) bool {
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone) {
		return true
	}
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	const constraint = 19 // SQLITE_CONSTRAINT, the primary result code of every violated rule
	return se.Code()&0xff != constraint
}

type Store struct{ DB *sql.DB }

// Open opens (and migrates) the database. The file holds secrets (SSH keys, environment
// variables, database passwords), so it is created readable by the owner only.
func Open(path string) (*Store, error) {
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
		os.Chmod(path, 0o600)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer anyway, and this keeps every query serialised.
	// Never run a second query while iterating over the rows of another one.
	db.SetMaxOpenConns(1)
	s := &Store{DB: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

var migrations = []string{
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY, email TEXT UNIQUE NOT NULL, password_hash TEXT NOT NULL,
		is_admin INTEGER NOT NULL DEFAULT 0, created_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE sessions (token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name TEXT NOT NULL, token_hash TEXT UNIQUE NOT NULL, created_at TIMESTAMP NOT NULL, last_used_at TIMESTAMP)`,
	`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	`CREATE TABLE keys (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
		private_key TEXT NOT NULL, public_key TEXT NOT NULL, created_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE servers (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '',
		host TEXT NOT NULL, port INTEGER NOT NULL DEFAULT 22, user TEXT NOT NULL DEFAULT 'root',
		key_id INTEGER REFERENCES keys(id) ON DELETE SET NULL, is_local INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'unknown', proxy_status TEXT NOT NULL DEFAULT 'stopped',
		docker_version TEXT NOT NULL DEFAULT '', last_checked_at TIMESTAMP, created_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE projects (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL, name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '', created_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE environments (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL,
		project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE, name TEXT NOT NULL,
		created_at TIMESTAMP NOT NULL, UNIQUE(project_id, name))`,
	`CREATE TABLE resources (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL,
		environment_id INTEGER NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
		server_id INTEGER NOT NULL REFERENCES servers(id), kind TEXT NOT NULL, name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '', config TEXT NOT NULL DEFAULT '{}',
		status TEXT NOT NULL DEFAULT 'stopped', created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE env_vars (id INTEGER PRIMARY KEY, resource_id INTEGER NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
		key TEXT NOT NULL, value TEXT NOT NULL, is_build INTEGER NOT NULL DEFAULT 0, is_secret INTEGER NOT NULL DEFAULT 1,
		UNIQUE(resource_id, key))`,
	`CREATE TABLE deployments (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL,
		resource_id INTEGER NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
		status TEXT NOT NULL, trigger TEXT NOT NULL, commit_sha TEXT NOT NULL DEFAULT '', commit_message TEXT NOT NULL DEFAULT '',
		image TEXT NOT NULL DEFAULT '', logs TEXT NOT NULL DEFAULT '', rollback_of TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMP NOT NULL, started_at TIMESTAMP, finished_at TIMESTAMP)`,
	`CREATE INDEX deployments_resource ON deployments(resource_id, id DESC)`,
	`CREATE TABLE backups (id INTEGER PRIMARY KEY, uuid TEXT UNIQUE NOT NULL,
		resource_id INTEGER NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
		filename TEXT NOT NULL, size INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, message TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMP NOT NULL)`,
	`CREATE TABLE audit_log (id INTEGER PRIMARY KEY, user_email TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL, created_at TIMESTAMP NOT NULL)`,
	// Deployment logs live in their own append-only table: the dashboard follows them with a
	// cursor, and listing deployments no longer reads megabytes of log text.
	`CREATE TABLE deployment_logs (id INTEGER PRIMARY KEY AUTOINCREMENT,
		deployment_id INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE, chunk TEXT NOT NULL)`,
	`CREATE INDEX deployment_logs_deployment ON deployment_logs(deployment_id, id)`,
	`INSERT INTO deployment_logs(deployment_id, chunk) SELECT id, logs FROM deployments WHERE logs <> '' ORDER BY id`,
	`ALTER TABLE deployments DROP COLUMN logs`,
	// The SSH host key seen on first connect; later connections must present the same key.
	`ALTER TABLE servers ADD COLUMN host_key TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX backups_resource ON backups(resource_id, id DESC)`,
	// How far the rollout of an application got (see Deployment.Phase).
	`ALTER TABLE deployments ADD COLUMN phase TEXT NOT NULL DEFAULT ''`,
	// A preview deployment of a pull request is an application of its own, kept with the
	// application it previews (parent_id) and the number of its pull request.
	`ALTER TABLE resources ADD COLUMN parent_id INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE resources ADD COLUMN pr_number INTEGER NOT NULL DEFAULT 0`,
	`CREATE UNIQUE INDEX resources_preview ON resources(parent_id, pr_number) WHERE parent_id <> 0`,
	// Projects and deploy keys belong to an account: a member sees and changes only their own,
	// an administrator everything. What existed before belongs to the first administrator.
	`ALTER TABLE projects ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0`,
	`UPDATE projects SET owner_id = COALESCE((SELECT MIN(id) FROM users WHERE is_admin = 1), 0)`,
	`ALTER TABLE keys ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0`,
	`UPDATE keys SET owner_id = COALESCE((SELECT MIN(id) FROM users WHERE is_admin = 1), 0)`,
	// Accounts that signed themselves up confirm their email address first; an administrator can
	// suspend an account. Accounts from before were made by an administrator: confirmed.
	`ALTER TABLE users ADD COLUMN verified INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE users ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0`,
	// one-time links sent by email (confirming an address), stored hashed
	`CREATE TABLE email_tokens (token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		purpose TEXT NOT NULL, expires_at TIMESTAMP NOT NULL)`,
}

func (s *Store) migrate() error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_version (v INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	if err := s.DB.QueryRow(`SELECT COALESCE(MAX(v),0) FROM schema_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.DB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version (v) VALUES (?)`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// NewUUID returns a short, URL-safe, lowercase random identifier (also used in container names).
func NewUUID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 16)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func RandomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func now() time.Time { return time.Now().UTC() }

// ---------- Settings ----------

// SettingPasswordReset holds the time of the last password reset from the command line.
const SettingPasswordReset = "password_reset_at"

func (s *Store) Setting(key, def string) string {
	var v string
	if err := s.DB.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); err != nil {
		return def
	}
	return v
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) Settings() map[string]string {
	out := map[string]string{}
	rows, err := s.DB.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		out[k] = v
	}
	return out
}

// ---------- Audit ----------

func (s *Store) Audit(email, action, target string) {
	s.DB.Exec(`INSERT INTO audit_log(user_email, action, target, created_at) VALUES(?,?,?,?)`, email, action, target, now())
}

// Prune removes expired sessions and keeps the audit log bounded.
func (s *Store) Prune() {
	s.DB.Exec(`DELETE FROM sessions WHERE expires_at < ?`, now())
	s.DB.Exec(`DELETE FROM email_tokens WHERE expires_at < ?`, now())
	// sign-ups never confirmed within a week; they cannot own anything
	s.DB.Exec(`DELETE FROM users WHERE verified = 0 AND created_at < ?
		AND id NOT IN (SELECT owner_id FROM projects) AND id NOT IN (SELECT owner_id FROM keys)`, now().Add(-7*24*time.Hour))
	s.DB.Exec(`DELETE FROM audit_log WHERE id <= (SELECT MAX(id) FROM audit_log) - 5000`)
}

type AuditEntry struct {
	UserEmail string    `json:"user_email"`
	Action    string    `json:"action"`
	Target    string    `json:"target"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) AuditLog(limit int) ([]AuditEntry, error) {
	rows, err := s.DB.Query(`SELECT user_email, action, target, created_at FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var a AuditEntry
		if err := rows.Scan(&a.UserEmail, &a.Action, &a.Target, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE")
}
