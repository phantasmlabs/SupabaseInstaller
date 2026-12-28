package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"supabase-manager/apps/manager/internal/secrets"
)

type Member struct {
	Username string         `json:"username"`
	Role     string         `json:"role"`
	MFA      bool           `json:"mfa"`
	Revision int64          `json:"revision"`
	Grants   []ProjectGrant `json:"grants"`
}

func (s *Service) WithCipher(c *secrets.Cipher) *Service { s.cipher = c; return s }

func (s *Service) Members(ctx context.Context, user Identity) ([]Member, error) {
	if user.Role != "admin" {
		return nil, ErrUnauthenticated
	}
	rows, e := s.store.DB().QueryContext(ctx, `SELECT a.username,a.role,a.mfa IS NOT NULL,a.access_revision,
 coalesce(g.project,''),coalesce(g.kind,''),coalesce(g.role,'') FROM admins a
 LEFT JOIN manager_project_access g ON g.admin_id=a.id ORDER BY a.username,g.project`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var members []Member
	for rows.Next() {
		var m Member
		var g ProjectGrant
		if e = rows.Scan(&m.Username, &m.Role, &m.MFA, &m.Revision, &g.ID, &g.Kind, &g.Role); e != nil {
			return nil, e
		}
		if len(members) == 0 || members[len(members)-1].Username != m.Username {
			m.Grants = []ProjectGrant{}
			members = append(members, m)
		}
		if g.ID != "" && user.MFA {
			last := &members[len(members)-1]
			last.Grants = append(last.Grants, g)
		}
	}
	return members, rows.Err()
}

func step(secret, code string, now time.Time) int64 {
	if len(code) != 6 {
		return -1
	}
	for _, delta := range []time.Duration{0, -30 * time.Second, 30 * time.Second} {
		t := now.Add(delta)
		ok, e := totp.ValidateCustom(code, secret, t, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if ok && e == nil {
			return t.Unix() / 30
		}
	}
	return -1
}

func (s *Service) open(id string, data []byte) (string, error) {
	var box secrets.Envelope
	if json.Unmarshal(data, &box) != nil {
		return "", ErrInvalidCredentials
	}
	raw, e := s.cipher.Decrypt(id, "manager-totp", box)
	return string(raw), e
}

// Reserve an attempt before verifying any factor. A successful time step is
// consumed in SQLite, so two Manager requests cannot redeem the same code.
func (s *Service) factor(ctx context.Context, id, code string, pending bool) ([]byte, error) {
	var active, proposed, rescue []byte
	var until int64
	now := s.now()
	db := s.store.DB()
	e := db.QueryRowContext(ctx, "SELECT mfa,pending_mfa,pending_until,rescue FROM admins WHERE id=? AND role!='disabled'", id).Scan(&active, &proposed, &until, &rescue)
	if e != nil {
		return nil, ErrInvalidCredentials
	}
	if pending {
		if (active != nil && rescue != nil) || until <= now.Unix() || proposed == nil {
			return nil, ErrInvalidCredentials
		}
		active = proposed
	} else if active == nil {
		if code != "" {
			return nil, ErrInvalidCredentials
		}
		return nil, nil
	}
	r, e := db.ExecContext(ctx, "UPDATE admins SET next_try=? WHERE id=? AND next_try<=?", now.Unix()+5, id, now.Unix())
	if !one(r, e) {
		return nil, ErrInvalidCredentials
	}
	secret, e := s.open(id, active)
	if e != nil {
		return nil, ErrInvalidCredentials
	}
	tick := step(secret, code, now)
	if tick >= 0 {
		r, e = db.ExecContext(ctx, "UPDATE admins SET last_step=?,next_try=0 WHERE id=? AND last_step<? AND (mfa=? OR ((mfa IS NULL OR rescue IS NULL) AND pending_mfa=?))", tick, id, tick, active, active)
	} else if !pending && len(rescue) == 32 {
		hash := sha256.Sum256([]byte(code))
		if subtle.ConstantTimeCompare(hash[:], rescue) != 1 {
			return nil, ErrInvalidCredentials
		}
		r, e = db.ExecContext(ctx, "UPDATE admins SET rescue=NULL WHERE id=? AND mfa=? AND rescue=?", id, active, rescue)
	} else {
		return nil, ErrInvalidCredentials
	}
	if !one(r, e) {
		return nil, ErrInvalidCredentials
	}
	return active, nil
}
func one(result sql.Result, e error) bool {
	if e != nil {
		return false
	}
	n, e := result.RowsAffected()
	return e == nil && n == 1
}

type AccessRequest struct {
	Project     string `json:"project"`
	ProjectKind string `json:"-"`
	Revision    *int64 `json:"revision"`
	Action      string `json:"action"`
	Password    string `json:"password"`
	Username    string `json:"username"`
	Role        string `json:"role"`
	NewPassword string `json:"newPassword"`
	Code        string `json:"code"`
}

func (s *Service) Access(ctx context.Context, u Identity, in AccessRequest, project string) (string, error) {
	if u.MustChangePassword || s.VerifyPassword(ctx, u, in.Password) != nil {
		return "", ErrInvalidCredentials
	}
	now := s.now()
	var answer, hash, newID string
	var box, backup []byte
	var err error
	switch in.Action {
	case "enroll":
		if u.MFA {
			return "", ErrInvalidCredentials
		}
		key, e := totp.Generate(totp.GenerateOpts{Issuer: "Supabase Manager", AccountName: u.Username, SecretSize: 20})
		if e != nil {
			return "", e
		}
		answer = key.Secret()
		encrypted, e := s.cipher.Encrypt(u.AdminID, "manager-totp", []byte(answer))
		if e != nil {
			return "", e
		}
		box, err = json.Marshal(encrypted)
	case "confirm":
		if u.MFA {
			return "", ErrInvalidCredentials
		}
		if u.Role == "viewer" || u.Role == "auditor" {
			if len(in.NewPassword) < 12 || len(in.NewPassword) > 1024 || in.NewPassword == in.Password {
				return "", ErrInvalidCredentials
			}
			hash, err = s.hasher.Hash(in.NewPassword)
			if err != nil {
				return "", err
			}
		}
		box, err = s.factor(ctx, u.AdminID, in.Code, true)
		if err == nil {
			answer, err = s.randomToken(24)
			digest := sha256.Sum256([]byte(answer))
			backup = digest[:]
		}
	case "create", "role", "grant":
		if u.Role != "admin" || !u.MFA || u.Recovery || len(in.Code) != 6 || !usernamePattern.MatchString(in.Username) || in.Username == u.Username ||
			in.Action != "create" && (in.Revision == nil || *in.Revision < 0) || in.Action == "grant" && in.Project == "" ||
			!(in.Role == "auditor" || in.Role == "viewer" || in.Action == "role" && in.Role == "disabled" || in.Action == "grant" && in.Role == "none") {
			return "", ErrUnauthenticated
		}
		if _, err = s.factor(ctx, u.AdminID, in.Code, false); err != nil {
			return "", err
		}
		if in.Action == "create" {
			if len(in.NewPassword) < 12 || len(in.NewPassword) > 1024 {
				return "", ErrInvalidCredentials
			}
			hash, err = s.hasher.Hash(in.NewPassword)
			if err == nil {
				newID, err = s.randomID(16)
			}
		}
	default:
		return "", ErrUnauthenticated
	}
	if err != nil {
		return "", err
	}
	event, err := s.randomID(16)
	if err != nil {
		return "", err
	}
	err = s.store.InTx(ctx, func(tx *sql.Tx) error {
		var r sql.Result
		var e error
		subject := u.Username
		stamp := now.UTC().Format(time.RFC3339Nano)
		switch in.Action {
		case "enroll":
			r, e = tx.ExecContext(ctx, "UPDATE admins SET pending_mfa=?,pending_until=? WHERE id=? AND (mfa IS NULL OR (? AND rescue IS NULL)) AND role!='disabled'", box, now.Unix()+600, u.AdminID, u.Recovery)
		case "confirm":
			r, e = tx.ExecContext(ctx, "UPDATE admins SET mfa=?,pending_mfa=NULL,rescue=?,password_hash=coalesce(nullif(?,''),password_hash) WHERE id=? AND (mfa IS NULL OR (? AND rescue IS NULL)) AND pending_mfa=? AND role!='disabled'", box, backup, hash, u.AdminID, u.Recovery, box)
		case "create":
			subject = in.Username
			r, e = tx.ExecContext(ctx, "INSERT INTO admins(id,username,password_hash,role,created_at,updated_at) VALUES (?,?,?,?,?,?)", newID, subject, hash, in.Role, stamp, stamp)
		case "role":
			subject = in.Username
			r, e = tx.ExecContext(ctx, "UPDATE admins SET role=?,updated_at=?,access_revision=access_revision+1 WHERE username=? AND role IN ('viewer','auditor') AND role!=? AND access_revision=?", in.Role, stamp, subject, in.Role, *in.Revision)
		case "grant":
			subject = in.Username
			r, e = tx.ExecContext(ctx, "UPDATE admins SET updated_at=?,access_revision=access_revision+1 WHERE username=? AND role IN ('viewer','auditor') AND access_revision=?", stamp, subject, *in.Revision)
		}
		if !one(r, e) {
			return ErrInvalidCredentials
		}
		if in.Action == "grant" || in.Action == "create" && in.Project != "" {
			if e = applyGrant(ctx, tx, subject, in.Project, in.ProjectKind, in.Role); e != nil {
				return e
			}
			project = in.Project
		}
		if in.Action == "role" && in.Role != "auditor" {
			q := "UPDATE manager_project_access SET role='viewer' WHERE admin_id=(SELECT id FROM admins WHERE username=?)"
			if in.Role == "disabled" {
				q = "DELETE FROM manager_project_access WHERE admin_id=(SELECT id FROM admins WHERE username=?)"
			}
			if _, e = tx.ExecContext(ctx, q, subject); e != nil {
				return e
			}
		}
		if in.Action == "confirm" || in.Action == "role" || in.Action == "grant" {
			if _, e = tx.ExecContext(ctx, "DELETE FROM sessions WHERE admin_id=(SELECT id FROM admins WHERE username=?)", subject); e != nil {
				return e
			}
		}
		detail := subject
		if in.Action == "role" || in.Action == "create" || in.Action == "grant" {
			detail += " " + in.Role
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO cluster_audit VALUES(?,?,?,?,?,?,?,?)", event, project, u.AdminID, "access."+in.Action, now.Unix(), now.Unix(), "succeeded", detail)
		return e
	})
	if err != nil {
		return "", err
	}
	return answer, nil
}

// VerifyAdminFactor consumes a fresh TOTP. Recovery sessions cannot administer delivery.
func (s *Service) VerifyAdminFactor(ctx context.Context, u Identity, password, code string) error {
	if u.Role != "admin" || !u.MFA || u.Recovery || u.MustChangePassword || len(code) != 6 || s.VerifyPassword(ctx, u, password) != nil {
		return ErrUnauthenticated
	}
	active, err := s.factor(ctx, u.AdminID, code, false)
	if err != nil || len(active) == 0 {
		return ErrUnauthenticated
	}
	return nil
}
