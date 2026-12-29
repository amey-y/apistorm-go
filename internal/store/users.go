package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	Viewer = "viewer" // reads
	Editor = "editor" // also sends and changes
	Admin  = "admin"  // also manages users, settings and cleanup
)

type User struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	At       int64  `json:"at"`
	hash     string
}

// Can reports whether the user has at least this role.
func (u *User) Can(role string) bool {
	level := map[string]int{Viewer: 1, Editor: 2, Admin: 3}
	return u != nil && !u.Disabled && level[u.Role] >= level[role]
}

var ErrLogin = errors.New("Wrong user name or password")

func newID() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func NewSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashPassword(p string) (string, error) {
	if len(p) < 8 {
		return "", errors.New("The password must have at least 8 characters")
	}
	if len(p) > 72 {
		return "", errors.New("The password must not be longer than 72 bytes")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
	return string(h), err
}

func checkUser(name, role string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 60 || strings.ContainsAny(name, ":\r\n\t") {
		return "", errors.New("The user name must have 1 to 60 characters and no colon")
	}
	if role != Viewer && role != Editor && role != Admin {
		return "", errors.New("The role must be viewer, editor or admin")
	}
	return name, nil
}

const userCols = "SELECT id, name, role, disabled, at, hash FROM users "

func scanUser(r row) (*User, error) {
	u := &User{}
	err := r.Scan(&u.ID, &u.Name, &u.Role, &u.Disabled, &u.At, &u.hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

func (s *Store) Users() ([]*User, error) {
	rows, err := s.db.Query(userCols + "ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) CreateUser(name, role, password string) (*User, error) {
	name, err := checkUser(name, role)
	if err != nil {
		return nil, err
	}
	h, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	u := &User{ID: newID(), Name: name, Role: role, At: now(), hash: h}
	if _, err = s.db.Exec("INSERT INTO users(id,name,role,hash,at) VALUES(?,?,?,?,?)", u.ID, u.Name, u.Role, h, u.At); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, errors.New("A user with this name exists already")
		}
		return nil, err
	}
	return u, nil
}

// UpdateUser changes role, state and, when given, the password. Existing sessions end when any of them changes.
func (s *Store) UpdateUser(id, role string, disabled bool, password string) (*User, error) {
	var out *User
	hash := ""
	if password != "" {
		var err error
		if hash, err = hashPassword(password); err != nil {
			return nil, err
		}
	}
	err := s.tx(func(tx *sql.Tx) error {
		u, err := scanUser(tx.QueryRow(userCols+"WHERE id=?", id))
		if err != nil {
			return err
		}
		if _, err = checkUser(u.Name, role); err != nil {
			return err
		}
		if err := lastAdmin(tx, u, role != Admin || disabled); err != nil {
			return err
		}
		if hash == "" {
			hash = u.hash
		}
		if _, err = tx.Exec("UPDATE users SET role=?, disabled=?, hash=? WHERE id=?", role, disabled, hash, id); err != nil {
			return err
		}
		if disabled || hash != u.hash {
			if _, err = tx.Exec("DELETE FROM tokens WHERE user_id=? AND (kind='session' OR ?)", id, disabled); err != nil {
				return err
			}
		}
		u.Role, u.Disabled, out = role, disabled, u
		return nil
	})
	return out, err
}

func lastAdmin(tx *sql.Tx, u *User, losing bool) error {
	if u.Role != Admin || u.Disabled || !losing {
		return nil
	}
	var n int
	if err := tx.QueryRow("SELECT COUNT(*) FROM users WHERE role='admin' AND disabled=0 AND id<>?", u.ID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errors.New("This is the only administrator. Make somebody else an administrator first")
	}
	return nil
}

func (s *Store) DeleteUser(id string) error {
	return s.tx(func(tx *sql.Tx) error {
		u, err := scanUser(tx.QueryRow(userCols+"WHERE id=?", id))
		if err != nil {
			return err
		}
		if err := lastAdmin(tx, u, true); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM tokens WHERE user_id=?", id); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM users WHERE id=?", id)
		return err
	})
}

// a valid hash to compare with when the user does not exist, so that both cases take the same time
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("no such user"), bcrypt.DefaultCost)

func (s *Store) CheckPassword(name, password string) (*User, error) {
	u, err := scanUser(s.db.QueryRow(userCols+"WHERE name=?", strings.TrimSpace(name)))
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return nil, ErrLogin
	}
	if bcrypt.CompareHashAndPassword([]byte(u.hash), []byte(password)) != nil || u.Disabled {
		return nil, ErrLogin
	}
	return u, nil
}

// TokenInfo describes an API token or session without revealing it.
type TokenInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	At      int64  `json:"at"`
	Used    int64  `json:"used"`
	Expires int64  `json:"expires"`
}

func tokenHash(t string) []byte { h := sha256.Sum256([]byte(t)); return h[:] }

// NewToken creates a session or an API token. Only its hash is stored.
func (s *Store) NewToken(userID, kind, name string, life time.Duration) (string, error) {
	t := NewSecret()
	if kind == "api" {
		t = "ast_" + t
	}
	exp := int64(0)
	if life > 0 {
		exp = time.Now().Add(life).UnixMilli()
	}
	_, err := s.db.Exec("INSERT INTO tokens(hash,id,user_id,kind,name,at,used,expires) VALUES(?,?,?,?,?,?,?,?)", tokenHash(t), newID(), userID, kind, name, now(), now(), exp)
	return t, err
}

func (s *Store) UserByToken(t, kind string) (*User, error) {
	var userID string
	var used, exp int64
	err := s.db.QueryRow("SELECT user_id, used, expires FROM tokens WHERE hash=? AND kind=?", tokenHash(t), kind).Scan(&userID, &used, &exp)
	if err != nil {
		return nil, ErrLogin
	}
	n := now()
	if exp > 0 && exp < n {
		_, _ = s.db.Exec("DELETE FROM tokens WHERE expires>0 AND expires<?", n)
		return nil, ErrLogin
	}
	if n-used > 60_000 {
		_, _ = s.db.Exec("UPDATE tokens SET used=? WHERE hash=?", n, tokenHash(t))
	}
	u, err := scanUser(s.db.QueryRow(userCols+"WHERE id=?", userID))
	if err != nil || u.Disabled {
		return nil, ErrLogin
	}
	return u, nil
}

func (s *Store) DropToken(t string) {
	_, _ = s.db.Exec("DELETE FROM tokens WHERE hash=?", tokenHash(t))
}

func (s *Store) APITokens(userID string) ([]TokenInfo, error) {
	rows, err := s.db.Query("SELECT id,name,at,used,expires FROM tokens WHERE user_id=? AND kind='api' ORDER BY at", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TokenInfo{}
	for rows.Next() {
		var t TokenInfo
		if err := rows.Scan(&t.ID, &t.Name, &t.At, &t.Used, &t.Expires); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) DeleteAPIToken(userID, id string) error {
	_, err := s.db.Exec("DELETE FROM tokens WHERE user_id=? AND id=? AND kind='api'", userID, id)
	return err
}
