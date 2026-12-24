package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ---------- Users & auth ----------

type User struct {
	ID           int64     `json:"id"`
	Email        string    `json:"email"`
	PasswordHash string    `json:"-"`
	IsAdmin      bool      `json:"is_admin"`
	CreatedAt    time.Time `json:"created_at"`
	// Verified: the account's email address is confirmed (always, for accounts an administrator made).
	Verified bool `json:"verified"`
	// Suspended: an administrator has shut the account out.
	Suspended bool `json:"suspended"`
}

const userCols = `id,email,password_hash,is_admin,created_at,verified,suspended`

func scanUserRow(sc interface{ Scan(...any) error }, u *User) error {
	return sc.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.IsAdmin, &u.CreatedAt, &u.Verified, &u.Suspended)
}

func (s *Store) CountUsers() int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n
}

func (s *Store) CreateUser(email, hash string, admin bool) (*User, error) {
	res, err := s.DB.Exec(`INSERT INTO users(email,password_hash,is_admin,created_at) VALUES(?,?,?,?)`, email, hash, admin, now())
	if err != nil {
		if isUnique(err) {
			return nil, errors.New("a user with that email already exists")
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(id)
}

func (s *Store) scanUser(row *sql.Row) (*User, error) {
	u := &User{}
	if err := scanUserRow(row, u); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return u, nil
}

func (s *Store) UserByID(id int64) (*User, error) {
	return s.scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`, id))
}

func (s *Store) UserByEmail(email string) (*User, error) {
	return s.scanUser(s.DB.QueryRow(`SELECT `+userCols+` FROM users WHERE email=?`, email))
}

func (s *Store) Users() ([]User, error) {
	rows, err := s.DB.Query(`SELECT ` + userCols + ` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := scanUserRow(rows, &u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateSignedUpUser makes the account of someone who signed up: a member, not yet confirmed.
func (s *Store) CreateSignedUpUser(email, hash string) (*User, error) {
	res, err := s.DB.Exec(`INSERT INTO users(email,password_hash,is_admin,created_at,verified) VALUES(?,?,0,?,0)`, email, hash, now())
	if err != nil {
		if isUnique(err) {
			return nil, errors.New("a user with that email already exists")
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(id)
}

func (s *Store) SetVerified(id int64) error {
	_, err := s.DB.Exec(`UPDATE users SET verified=1 WHERE id=?`, id)
	return err
}

// SetSuspended shuts an account out, or lets it in again. Shutting it out ends its sessions.
func (s *Store) SetSuspended(id int64, suspended bool) error {
	if _, err := s.DB.Exec(`UPDATE users SET suspended=? WHERE id=?`, suspended, id); err != nil {
		return err
	}
	if suspended {
		_, err := s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, id)
		return err
	}
	return nil
}

// CreateEmailToken stores a one-time token for a link sent to an account's address. Only its hash
// is kept; tokens of the same purpose sent before stop working.
func (s *Store) CreateEmailToken(userID int64, purpose, tokenHash string, ttl time.Duration) error {
	if _, err := s.DB.Exec(`DELETE FROM email_tokens WHERE user_id=? AND purpose=?`, userID, purpose); err != nil {
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO email_tokens(token_hash,user_id,purpose,expires_at) VALUES(?,?,?,?)`, tokenHash, userID, purpose, now().Add(ttl))
	return err
}

// UseEmailToken returns the account a token was sent to, once: the token is gone afterwards.
func (s *Store) UseEmailToken(purpose, tokenHash string) (int64, error) {
	var uid int64
	var exp time.Time
	err := s.DB.QueryRow(`SELECT user_id, expires_at FROM email_tokens WHERE token_hash=? AND purpose=?`, tokenHash, purpose).Scan(&uid, &exp)
	if err != nil {
		return 0, ErrNotFound
	}
	s.DB.Exec(`DELETE FROM email_tokens WHERE token_hash=?`, tokenHash)
	if now().After(exp) {
		return 0, ErrNotFound
	}
	return uid, nil
}

func (s *Store) DeleteUser(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

func (s *Store) UpdatePassword(id int64, hash string) error {
	_, err := s.DB.Exec(`UPDATE users SET password_hash=? WHERE id=?`, hash, id)
	return err
}

func (s *Store) CreateSession(tokenHash string, userID int64, ttl time.Duration) error {
	_, err := s.DB.Exec(`INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)`, tokenHash, userID, now().Add(ttl))
	return err
}

func (s *Store) SessionUser(tokenHash string) (*User, error) {
	var uid int64
	var exp time.Time
	if err := s.DB.QueryRow(`SELECT user_id, expires_at FROM sessions WHERE token_hash=?`, tokenHash).Scan(&uid, &exp); err != nil {
		return nil, ErrNotFound
	}
	if now().After(exp) {
		s.DeleteSession(tokenHash)
		return nil, ErrNotFound
	}
	return s.UserByID(uid)
}

func (s *Store) DeleteSession(tokenHash string) {
	s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, tokenHash)
}

// DeleteUserSessions signs a user out everywhere, except for the session named by keepHash (may be empty).
func (s *Store) DeleteUserSessions(userID int64, keepHash string) {
	s.DB.Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, userID, keepHash)
}

type APIToken struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func (s *Store) CreateAPIToken(userID int64, name, hash string) error {
	_, err := s.DB.Exec(`INSERT INTO api_tokens(user_id,name,token_hash,created_at) VALUES(?,?,?,?)`, userID, name, hash, now())
	return err
}

func (s *Store) APITokenUser(hash string) (*User, error) {
	var uid int64
	if err := s.DB.QueryRow(`SELECT user_id FROM api_tokens WHERE token_hash=?`, hash).Scan(&uid); err != nil {
		return nil, ErrNotFound
	}
	s.DB.Exec(`UPDATE api_tokens SET last_used_at=? WHERE token_hash=?`, now(), hash)
	return s.UserByID(uid)
}

func (s *Store) APITokens(userID int64) ([]APIToken, error) {
	rows, err := s.DB.Query(`SELECT id,name,created_at,last_used_at FROM api_tokens WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIToken{}
	for rows.Next() {
		var t APIToken
		var last sql.NullTime
		if err := rows.Scan(&t.ID, &t.Name, &t.CreatedAt, &last); err != nil {
			return nil, err
		}
		if last.Valid {
			t.LastUsedAt = &last.Time
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteAPIToken removes one of a user's tokens, or returns ErrNotFound if the user has no such token.
func (s *Store) DeleteAPIToken(userID, id int64) error {
	res, err := s.DB.Exec(`DELETE FROM api_tokens WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- Keys ----------

type Key struct {
	ID         int64     `json:"id"`
	UUID       string    `json:"uuid"`
	OwnerID    int64     `json:"owner_id"` // the account it belongs to (0: administrators only)
	Name       string    `json:"name"`
	PrivateKey string    `json:"-"`
	PublicKey  string    `json:"public_key"`
	CreatedAt  time.Time `json:"created_at"`
}

func (s *Store) CreateKey(ownerID int64, name, priv, pub string) (*Key, error) {
	u := NewUUID()
	if _, err := s.DB.Exec(`INSERT INTO keys(uuid,owner_id,name,private_key,public_key,created_at) VALUES(?,?,?,?,?,?)`, u, ownerID, name, priv, pub, now()); err != nil {
		return nil, err
	}
	return s.KeyByUUID(u)
}

const keyCols = `id,uuid,owner_id,name,private_key,public_key,created_at`

func scanKey(sc interface{ Scan(...any) error }) (*Key, error) {
	k := &Key{}
	if err := sc.Scan(&k.ID, &k.UUID, &k.OwnerID, &k.Name, &k.PrivateKey, &k.PublicKey, &k.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return k, nil
}

func (s *Store) KeyByUUID(u string) (*Key, error) {
	return scanKey(s.DB.QueryRow(`SELECT `+keyCols+` FROM keys WHERE uuid=?`, u))
}

func (s *Store) KeyByID(id int64) (*Key, error) {
	return scanKey(s.DB.QueryRow(`SELECT `+keyCols+` FROM keys WHERE id=?`, id))
}

func (s *Store) Keys() ([]Key, error) {
	rows, err := s.DB.Query(`SELECT ` + keyCols + ` FROM keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Key{}
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

func (s *Store) DeleteKey(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM keys WHERE id=?`, id)
	return err
}

// ---------- Servers ----------

type Server struct {
	ID            int64      `json:"id"`
	UUID          string     `json:"uuid"`
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	Host          string     `json:"host"`
	Port          int        `json:"port"`
	User          string     `json:"user"`
	KeyID         *int64     `json:"key_id"`
	IsLocal       bool       `json:"is_local"`
	Status        string     `json:"status"`
	ProxyStatus   string     `json:"proxy_status"`
	DockerVersion string     `json:"docker_version"`
	LastCheckedAt *time.Time `json:"last_checked_at"`
	CreatedAt     time.Time  `json:"created_at"`
	// HostKey is the server's SSH public key, pinned the first time GET.host connects.
	HostKey string `json:"host_key"`
}

const serverCols = `id,uuid,name,description,host,port,user,key_id,is_local,status,proxy_status,docker_version,last_checked_at,created_at,host_key`

func scanServer(sc interface{ Scan(...any) error }) (*Server, error) {
	sv := &Server{}
	var key sql.NullInt64
	var last sql.NullTime
	if err := sc.Scan(&sv.ID, &sv.UUID, &sv.Name, &sv.Description, &sv.Host, &sv.Port, &sv.User, &key, &sv.IsLocal,
		&sv.Status, &sv.ProxyStatus, &sv.DockerVersion, &last, &sv.CreatedAt, &sv.HostKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if key.Valid {
		sv.KeyID = &key.Int64
	}
	if last.Valid {
		sv.LastCheckedAt = &last.Time
	}
	return sv, nil
}

func (s *Store) CreateServer(sv *Server) (*Server, error) {
	sv.UUID = NewUUID()
	if sv.Port == 0 {
		sv.Port = 22
	}
	if sv.User == "" {
		sv.User = "root"
	}
	_, err := s.DB.Exec(`INSERT INTO servers(uuid,name,description,host,port,user,key_id,is_local,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		sv.UUID, sv.Name, sv.Description, sv.Host, sv.Port, sv.User, sv.KeyID, sv.IsLocal, now())
	if err != nil {
		return nil, err
	}
	return s.ServerByUUID(sv.UUID)
}

func (s *Store) UpdateServer(sv *Server) error {
	_, err := s.DB.Exec(`UPDATE servers SET name=?,description=?,host=?,port=?,user=?,key_id=? WHERE id=?`,
		sv.Name, sv.Description, sv.Host, sv.Port, sv.User, sv.KeyID, sv.ID)
	return err
}

func (s *Store) SetServerStatus(id int64, status, dockerVersion string) {
	s.DB.Exec(`UPDATE servers SET status=?, docker_version=?, last_checked_at=? WHERE id=?`, status, dockerVersion, now(), id)
}

// SetServerState records the outcome of a periodic check (the Docker version stays as it is).
func (s *Store) SetServerState(id int64, status string) {
	s.DB.Exec(`UPDATE servers SET status=?, last_checked_at=? WHERE id=?`, status, now(), id)
}

func (s *Store) SetProxyStatus(id int64, status string) {
	s.DB.Exec(`UPDATE servers SET proxy_status=? WHERE id=?`, status, id)
}

// SetServerHostKey pins (or, with an empty key, forgets) the SSH host key of a server.
func (s *Store) SetServerHostKey(id int64, key string) error {
	_, err := s.DB.Exec(`UPDATE servers SET host_key=? WHERE id=?`, key, id)
	return err
}

// PinServerHostKey stores the key only if none is pinned yet and reports the key now in force.
func (s *Store) PinServerHostKey(id int64, key string) (string, error) {
	if _, err := s.DB.Exec(`UPDATE servers SET host_key=? WHERE id=? AND host_key=''`, key, id); err != nil {
		return "", err
	}
	var cur string
	err := s.DB.QueryRow(`SELECT host_key FROM servers WHERE id=?`, id).Scan(&cur)
	return cur, err
}

func (s *Store) ServerByUUID(u string) (*Server, error) {
	return scanServer(s.DB.QueryRow(`SELECT `+serverCols+` FROM servers WHERE uuid=?`, u))
}

func (s *Store) ServerByID(id int64) (*Server, error) {
	return scanServer(s.DB.QueryRow(`SELECT `+serverCols+` FROM servers WHERE id=?`, id))
}

func (s *Store) Servers() ([]Server, error) {
	rows, err := s.DB.Query(`SELECT ` + serverCols + ` FROM servers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Server{}
	for rows.Next() {
		sv, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sv)
	}
	return out, rows.Err()
}

func (s *Store) DeleteServer(id int64) error {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM resources WHERE server_id=?`, id).Scan(&n)
	if n > 0 {
		return errors.New("server still has resources; delete them first")
	}
	_, err := s.DB.Exec(`DELETE FROM servers WHERE id=?`, id)
	return err
}

// ---------- Projects & environments ----------

type Project struct {
	ID           int64         `json:"id"`
	UUID         string        `json:"uuid"`
	OwnerID      int64         `json:"owner_id"` // the account it belongs to (0: administrators only)
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	CreatedAt    time.Time     `json:"created_at"`
	Environments []Environment `json:"environments,omitempty"`
}

type Environment struct {
	ID        int64     `json:"id"`
	UUID      string    `json:"uuid"`
	ProjectID int64     `json:"project_id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateProject(ownerID int64, name, desc string) (*Project, error) {
	u := NewUUID()
	res, err := s.DB.Exec(`INSERT INTO projects(uuid,owner_id,name,description,created_at) VALUES(?,?,?,?,?)`, u, ownerID, name, desc, now())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if _, err := s.CreateEnvironment(id, "production"); err != nil {
		return nil, err
	}
	return s.ProjectByUUID(u)
}

func (s *Store) UpdateProject(p *Project) error {
	_, err := s.DB.Exec(`UPDATE projects SET name=?, description=? WHERE id=?`, p.Name, p.Description, p.ID)
	return err
}

func (s *Store) ProjectByUUID(u string) (*Project, error) {
	p := &Project{}
	if err := s.DB.QueryRow(`SELECT id,uuid,owner_id,name,description,created_at FROM projects WHERE uuid=?`, u).
		Scan(&p.ID, &p.UUID, &p.OwnerID, &p.Name, &p.Description, &p.CreatedAt); err != nil {
		return nil, ErrNotFound
	}
	envs, err := s.Environments(p.ID)
	p.Environments = envs
	return p, err
}

func (s *Store) ProjectByID(id int64) (*Project, error) {
	var u string
	if err := s.DB.QueryRow(`SELECT uuid FROM projects WHERE id=?`, id).Scan(&u); err != nil {
		return nil, ErrNotFound
	}
	return s.ProjectByUUID(u)
}

func (s *Store) Projects() ([]Project, error) {
	rows, err := s.DB.Query(`SELECT uuid FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var u string
		rows.Scan(&u)
		ids = append(ids, u)
	}
	rows.Close()
	out := []Project{}
	for _, u := range ids {
		p, err := s.ProjectByUUID(u)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, nil
}

// EnvironmentOwner returns the account that the project of an environment belongs to.
func (s *Store) EnvironmentOwner(envID int64) (int64, error) {
	var owner int64
	err := s.DB.QueryRow(`SELECT p.owner_id FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id=?`, envID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return owner, err
}

// Owned counts the projects and deploy keys that belong to an account.
func (s *Store) Owned(userID int64) (projects, keys int, err error) {
	if err = s.DB.QueryRow(`SELECT COUNT(*) FROM projects WHERE owner_id=?`, userID).Scan(&projects); err != nil {
		return
	}
	err = s.DB.QueryRow(`SELECT COUNT(*) FROM keys WHERE owner_id=?`, userID).Scan(&keys)
	return
}

func (s *Store) DeleteProject(id int64) error {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM resources r JOIN environments e ON r.environment_id=e.id WHERE e.project_id=?`, id).Scan(&n)
	if n > 0 {
		return errors.New("project still has resources; delete them first")
	}
	_, err := s.DB.Exec(`DELETE FROM projects WHERE id=?`, id)
	return err
}

func (s *Store) CreateEnvironment(projectID int64, name string) (*Environment, error) {
	u := NewUUID()
	if _, err := s.DB.Exec(`INSERT INTO environments(uuid,project_id,name,created_at) VALUES(?,?,?,?)`, u, projectID, name, now()); err != nil {
		if isUnique(err) {
			return nil, errors.New("an environment with that name already exists")
		}
		return nil, err
	}
	return s.EnvironmentByUUID(u)
}

func (s *Store) EnvironmentByUUID(u string) (*Environment, error) {
	e := &Environment{}
	if err := s.DB.QueryRow(`SELECT id,uuid,project_id,name,created_at FROM environments WHERE uuid=?`, u).
		Scan(&e.ID, &e.UUID, &e.ProjectID, &e.Name, &e.CreatedAt); err != nil {
		return nil, ErrNotFound
	}
	return e, nil
}

func (s *Store) EnvironmentByID(id int64) (*Environment, error) {
	e := &Environment{}
	if err := s.DB.QueryRow(`SELECT id,uuid,project_id,name,created_at FROM environments WHERE id=?`, id).
		Scan(&e.ID, &e.UUID, &e.ProjectID, &e.Name, &e.CreatedAt); err != nil {
		return nil, ErrNotFound
	}
	return e, nil
}

func (s *Store) Environments(projectID int64) ([]Environment, error) {
	rows, err := s.DB.Query(`SELECT id,uuid,project_id,name,created_at FROM environments WHERE project_id=? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Environment{}
	for rows.Next() {
		var e Environment
		if err := rows.Scan(&e.ID, &e.UUID, &e.ProjectID, &e.Name, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) DeleteEnvironment(id int64) error {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM resources WHERE environment_id=?`, id).Scan(&n)
	if n > 0 {
		return errors.New("environment still has resources; delete them first")
	}
	s.DB.QueryRow(`SELECT COUNT(*) FROM environments WHERE project_id=(SELECT project_id FROM environments WHERE id=?)`, id).Scan(&n)
	if n <= 1 {
		return errors.New("a project needs at least one environment; delete the project instead")
	}
	_, err := s.DB.Exec(`DELETE FROM environments WHERE id=?`, id)
	return err
}

// ---------- Resources ----------

const (
	KindApp      = "application"
	KindDatabase = "database"
	KindService  = "service"
)

type Resource struct {
	ID            int64           `json:"id"`
	UUID          string          `json:"uuid"`
	EnvironmentID int64           `json:"environment_id"`
	ServerID      int64           `json:"server_id"`
	Kind          string          `json:"kind"`
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	Config        json.RawMessage `json:"config"`
	Status        string          `json:"status"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	// A preview of a pull request names the application it previews and the pull request.
	ParentID int64 `json:"parent_id"`
	PRNumber int   `json:"pr_number"`
}

const resourceCols = `id,uuid,environment_id,server_id,kind,name,description,config,status,created_at,updated_at,parent_id,pr_number`

func scanResource(sc interface{ Scan(...any) error }) (*Resource, error) {
	r := &Resource{}
	var cfg string
	if err := sc.Scan(&r.ID, &r.UUID, &r.EnvironmentID, &r.ServerID, &r.Kind, &r.Name, &r.Description, &cfg, &r.Status, &r.CreatedAt, &r.UpdatedAt, &r.ParentID, &r.PRNumber); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.Config = json.RawMessage(cfg)
	return r, nil
}

func (s *Store) CreateResource(r *Resource) (*Resource, error) {
	if r.UUID == "" {
		r.UUID = NewUUID()
	}
	if len(r.Config) == 0 {
		r.Config = json.RawMessage(`{}`)
	}
	t := now()
	_, err := s.DB.Exec(`INSERT INTO resources(uuid,environment_id,server_id,kind,name,description,config,status,created_at,updated_at,parent_id,pr_number) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.UUID, r.EnvironmentID, r.ServerID, r.Kind, r.Name, r.Description, string(r.Config), "stopped", t, t, r.ParentID, r.PRNumber)
	if err != nil {
		return nil, err
	}
	return s.ResourceByUUID(r.UUID)
}

func (s *Store) UpdateResource(r *Resource) error {
	_, err := s.DB.Exec(`UPDATE resources SET name=?, description=?, config=?, updated_at=? WHERE id=?`,
		r.Name, r.Description, string(r.Config), now(), r.ID)
	return err
}

func (s *Store) SetResourceStatus(id int64, status string) {
	s.DB.Exec(`UPDATE resources SET status=? WHERE id=?`, status, id)
}

// ResetDeployingResources clears the "deploying" status left behind when GET.host stopped mid-deployment.
// CompareAndSetResourceStatus changes the status only if it still is what the caller last saw,
// and reports whether it did. Background status sync uses it so that it never overwrites what a
// deployment or an action stored in the meantime.
func (s *Store) CompareAndSetResourceStatus(id int64, from, to string) bool {
	res, err := s.DB.Exec(`UPDATE resources SET status=? WHERE id=? AND status=?`, to, id, from)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (s *Store) ResetDeployingResources() {
	s.DB.Exec(`UPDATE resources SET status='unknown' WHERE status='deploying'`)
}

func (s *Store) ResourceByUUID(u string) (*Resource, error) {
	return scanResource(s.DB.QueryRow(`SELECT `+resourceCols+` FROM resources WHERE uuid=?`, u))
}

func (s *Store) ResourceByID(id int64) (*Resource, error) {
	return scanResource(s.DB.QueryRow(`SELECT `+resourceCols+` FROM resources WHERE id=?`, id))
}

func (s *Store) queryResources(q string, args ...any) ([]Resource, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Resource{}
	for rows.Next() {
		r, err := scanResource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *Store) ResourcesByEnvironment(envID int64) ([]Resource, error) {
	return s.queryResources(`SELECT `+resourceCols+` FROM resources WHERE environment_id=? ORDER BY name`, envID)
}

func (s *Store) ResourcesByServer(serverID int64) ([]Resource, error) {
	return s.queryResources(`SELECT `+resourceCols+` FROM resources WHERE server_id=? ORDER BY name`, serverID)
}

func (s *Store) AllResources() ([]Resource, error) {
	return s.queryResources(`SELECT ` + resourceCols + ` FROM resources ORDER BY name`)
}

// Previews lists the previews of pull requests of an application, by pull request number.
func (s *Store) Previews(parentID int64) ([]Resource, error) {
	return s.queryResources(`SELECT `+resourceCols+` FROM resources WHERE parent_id=? ORDER BY pr_number`, parentID)
}

// PreviewOf finds the preview of one pull request of an application.
func (s *Store) PreviewOf(parentID int64, pr int) (*Resource, error) {
	return scanResource(s.DB.QueryRow(`SELECT `+resourceCols+` FROM resources WHERE parent_id=? AND pr_number=?`, parentID, pr))
}

func (s *Store) DeleteResource(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM resources WHERE id=?`, id)
	return err
}

// ---------- Environment variables ----------

type EnvVar struct {
	ID       int64  `json:"id"`
	Key      string `json:"key"`
	Value    string `json:"value"`
	IsBuild  bool   `json:"is_build"`
	IsSecret bool   `json:"is_secret"`
}

func (s *Store) EnvVars(resourceID int64) ([]EnvVar, error) {
	rows, err := s.DB.Query(`SELECT id,key,value,is_build,is_secret FROM env_vars WHERE resource_id=? ORDER BY key`, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EnvVar{}
	for rows.Next() {
		var e EnvVar
		if err := rows.Scan(&e.ID, &e.Key, &e.Value, &e.IsBuild, &e.IsSecret); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) UpsertEnvVar(resourceID int64, e EnvVar) error {
	_, err := s.DB.Exec(`INSERT INTO env_vars(resource_id,key,value,is_build,is_secret) VALUES(?,?,?,?,?)
		ON CONFLICT(resource_id,key) DO UPDATE SET value=excluded.value, is_build=excluded.is_build, is_secret=excluded.is_secret`,
		resourceID, e.Key, e.Value, e.IsBuild, e.IsSecret)
	return err
}

// ReplaceEnvVars atomically replaces the full set of variables for a resource.
func (s *Store) ReplaceEnvVars(resourceID int64, vars []EnvVar) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM env_vars WHERE resource_id=?`, resourceID); err != nil {
		tx.Rollback()
		return err
	}
	for _, e := range vars {
		if _, err := tx.Exec(`INSERT INTO env_vars(resource_id,key,value,is_build,is_secret) VALUES(?,?,?,?,?)`,
			resourceID, e.Key, e.Value, e.IsBuild, e.IsSecret); err != nil {
			tx.Rollback()
			if isUnique(err) {
				return errors.New("duplicate variable key: " + e.Key)
			}
			return err
		}
	}
	return tx.Commit()
}

// ---------- Deployments ----------

type Deployment struct {
	ID            int64      `json:"id"`
	UUID          string     `json:"uuid"`
	ResourceID    int64      `json:"resource_id"`
	Status        string     `json:"status"` // queued | running | success | failed | cancelled
	Trigger       string     `json:"trigger"`
	CommitSHA     string     `json:"commit_sha"`
	CommitMessage string     `json:"commit_message"`
	Image         string     `json:"image"`
	RollbackOf    string     `json:"rollback_of"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	// Phase says how far the rollout of an application got: "" (containers not touched yet),
	// PhaseRollout or PhaseSwitched. It matters only if GET.host dies during the deployment: its
	// next start reads from it whether to undo the deployment or to finish it.
	Phase string `json:"-"`
}

const (
	PhaseRollout  = "rollout"  // the previous container may have been stopped, the new one started
	PhaseSwitched = "switched" // the new container answers for the application; only tidying up is left
)

const deployCols = `id,uuid,resource_id,status,trigger,commit_sha,commit_message,image,rollback_of,created_at,started_at,finished_at,phase`

func scanDeployment(sc interface{ Scan(...any) error }) (*Deployment, error) {
	d := &Deployment{}
	var st, fin sql.NullTime
	if err := sc.Scan(&d.ID, &d.UUID, &d.ResourceID, &d.Status, &d.Trigger, &d.CommitSHA, &d.CommitMessage, &d.Image, &d.RollbackOf, &d.CreatedAt, &st, &fin, &d.Phase); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if st.Valid {
		d.StartedAt = &st.Time
	}
	if fin.Valid {
		d.FinishedAt = &fin.Time
	}
	return d, nil
}

func (s *Store) queryDeployments(q string, args ...any) ([]Deployment, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Deployment{}
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func (s *Store) CreateDeployment(resourceID int64, trigger, commit, rollbackOf string) (*Deployment, error) {
	u := NewUUID()
	if _, err := s.DB.Exec(`INSERT INTO deployments(uuid,resource_id,status,trigger,commit_sha,rollback_of,created_at) VALUES(?,?,?,?,?,?,?)`,
		u, resourceID, "queued", trigger, commit, rollbackOf, now()); err != nil {
		return nil, err
	}
	return s.DeploymentByUUID(u)
}

func (s *Store) DeploymentByUUID(u string) (*Deployment, error) {
	return scanDeployment(s.DB.QueryRow(`SELECT `+deployCols+` FROM deployments WHERE uuid=?`, u))
}

func (s *Store) DeploymentByID(id int64) (*Deployment, error) {
	return scanDeployment(s.DB.QueryRow(`SELECT `+deployCols+` FROM deployments WHERE id=?`, id))
}

func (s *Store) Deployments(resourceID int64, limit int) ([]Deployment, error) {
	return s.queryDeployments(`SELECT `+deployCols+` FROM deployments WHERE resource_id=? ORDER BY id DESC LIMIT ?`, resourceID, limit)
}

func (s *Store) RecentDeployments(limit int) ([]Deployment, error) {
	return s.queryDeployments(`SELECT `+deployCols+` FROM deployments ORDER BY id DESC LIMIT ?`, limit)
}

func (s *Store) DeploymentsByStatus(status string) ([]Deployment, error) {
	return s.queryDeployments(`SELECT `+deployCols+` FROM deployments WHERE status=? ORDER BY id`, status)
}

// ActiveDeployments returns the queued and running deployments of a resource, oldest first.
func (s *Store) ActiveDeployments(resourceID int64) ([]Deployment, error) {
	return s.queryDeployments(`SELECT `+deployCols+` FROM deployments WHERE resource_id=? AND status IN ('queued','running') ORDER BY id`, resourceID)
}

// StartDeployment moves a queued deployment to running. It reports false when the deployment
// is no longer queued (cancelled or superseded in the meantime), in which case it must not run.
func (s *Store) StartDeployment(id int64) bool {
	res, err := s.DB.Exec(`UPDATE deployments SET status='running', started_at=? WHERE id=? AND status='queued'`, now(), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// CancelQueuedDeployment cancels a deployment that has not started yet. It reports false when
// the deployment already left the queue.
func (s *Store) CancelQueuedDeployment(id int64, note string) bool {
	res, err := s.DB.Exec(`UPDATE deployments SET status='cancelled', finished_at=? WHERE id=? AND status='queued'`, now(), id)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false
	}
	if note != "" {
		s.AppendDeploymentLog(id, note)
	}
	return true
}

// SupersedeQueued cancels every queued deployment of a resource that is older than keepID:
// only the newest request is worth building.
func (s *Store) SupersedeQueued(resourceID, keepID int64) {
	ids := []int64{}
	rows, err := s.DB.Query(`SELECT id FROM deployments WHERE resource_id=? AND status='queued' AND id<?`, resourceID, keepID)
	if err != nil {
		return
	}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.CancelQueuedDeployment(id, "[gethost] superseded by a newer deployment request\n")
	}
}

func (s *Store) FinishDeployment(id int64, status string) {
	s.DB.Exec(`UPDATE deployments SET status=?, finished_at=? WHERE id=?`, status, now(), id)
}

func (s *Store) SetDeploymentCommit(id int64, sha, msg string) {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	s.DB.Exec(`UPDATE deployments SET commit_sha=?, commit_message=? WHERE id=?`, sha, msg, id)
}

func (s *Store) SetDeploymentImage(id int64, image string) {
	s.DB.Exec(`UPDATE deployments SET image=? WHERE id=?`, image, id)
}

// SetDeploymentPhase records how far a rollout got (see Deployment.Phase).
func (s *Store) SetDeploymentPhase(id int64, phase string) error {
	_, err := s.DB.Exec(`UPDATE deployments SET phase=? WHERE id=?`, phase, id)
	return err
}

// AppendDeploymentLog stores one chunk of log output.
func (s *Store) AppendDeploymentLog(id int64, text string) {
	if text == "" {
		return
	}
	s.DB.Exec(`INSERT INTO deployment_logs(deployment_id, chunk) VALUES(?,?)`, id, text)
}

// DeploymentLogs returns the log text stored after the given cursor, and the new cursor.
// Pass 0 to read from the beginning.
func (s *Store) DeploymentLogs(id, after int64) (string, int64, error) {
	rows, err := s.DB.Query(`SELECT id, chunk FROM deployment_logs WHERE deployment_id=? AND id>? ORDER BY id`, id, after)
	if err != nil {
		return "", after, err
	}
	defer rows.Close()
	var b []byte
	cursor := after
	for rows.Next() {
		var chunk string
		if err := rows.Scan(&cursor, &chunk); err != nil {
			return "", after, err
		}
		b = append(b, chunk...)
	}
	return string(b), cursor, rows.Err()
}

// PruneDeployments deletes all but the newest `keep` finished deployments of a resource
// (their log chunks go with them).
func (s *Store) PruneDeployments(resourceID int64, keep int) {
	s.DB.Exec(`DELETE FROM deployments WHERE resource_id=? AND status NOT IN ('queued','running') AND id NOT IN
		(SELECT id FROM deployments WHERE resource_id=? ORDER BY id DESC LIMIT ?)`, resourceID, resourceID, keep)
}

// ---------- Backups ----------

type Backup struct {
	ID         int64     `json:"id"`
	UUID       string    `json:"uuid"`
	ResourceID int64     `json:"resource_id"`
	Filename   string    `json:"filename"`
	Size       int64     `json:"size"`
	Status     string    `json:"status"`
	Message    string    `json:"message"`
	CreatedAt  time.Time `json:"created_at"`
}

func (s *Store) CreateBackup(resourceID int64, filename string) (*Backup, error) {
	u := NewUUID()
	res, err := s.DB.Exec(`INSERT INTO backups(uuid,resource_id,filename,status,created_at) VALUES(?,?,?,?,?)`, u, resourceID, filename, "running", now())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Backup{ID: id, UUID: u, ResourceID: resourceID, Filename: filename, Status: "running", CreatedAt: now()}, nil
}

func (s *Store) FinishBackup(id int64, status, msg string, size int64) {
	if len(msg) > 2000 {
		msg = msg[len(msg)-2000:]
	}
	s.DB.Exec(`UPDATE backups SET status=?, message=?, size=? WHERE id=?`, status, msg, size, id)
}

func (s *Store) Backups(resourceID int64) ([]Backup, error) {
	rows, err := s.DB.Query(`SELECT id,uuid,resource_id,filename,size,status,message,created_at FROM backups WHERE resource_id=? ORDER BY id DESC`, resourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Backup{}
	for rows.Next() {
		var b Backup
		if err := rows.Scan(&b.ID, &b.UUID, &b.ResourceID, &b.Filename, &b.Size, &b.Status, &b.Message, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) BackupByUUID(u string) (*Backup, error) {
	var b Backup
	if err := s.DB.QueryRow(`SELECT id,uuid,resource_id,filename,size,status,message,created_at FROM backups WHERE uuid=?`, u).
		Scan(&b.ID, &b.UUID, &b.ResourceID, &b.Filename, &b.Size, &b.Status, &b.Message, &b.CreatedAt); err != nil {
		return nil, ErrNotFound
	}
	return &b, nil
}

func (s *Store) DeleteBackup(id int64) error {
	_, err := s.DB.Exec(`DELETE FROM backups WHERE id=?`, id)
	return err
}

// LastBackup returns the most recent backup attempt of a resource (any status), or ErrNotFound.
func (s *Store) LastBackup(resourceID int64) (*Backup, error) {
	var b Backup
	err := s.DB.QueryRow(`SELECT id,uuid,resource_id,filename,size,status,message,created_at FROM backups WHERE resource_id=? ORDER BY id DESC LIMIT 1`, resourceID).
		Scan(&b.ID, &b.UUID, &b.ResourceID, &b.Filename, &b.Size, &b.Status, &b.Message, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// FailRunningBackups marks backups that were still running when GET.host stopped as failed.
func (s *Store) FailRunningBackups() {
	s.DB.Exec(`UPDATE backups SET status='failed', message='interrupted by a GET.host restart' WHERE status='running'`)
}
