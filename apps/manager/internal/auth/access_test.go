package auth

import (
	"bytes"
	"github.com/pquerna/otp/totp"
	"supabase-manager/apps/manager/internal/secrets"
	"testing"
	"time"
)

func TestFactorRolesAndRecovery(t *testing.T) {
	s, db := newTestService(t)
	ctx := t.Context()
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{1}, 32))
	s.WithCipher(cipher)
	now := s.now()
	s.now = func() time.Time { return now }
	const pass = "correct horse battery staple"
	const initial = "temporary account password"
	const changed = "my own private password"
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	reject := func(e error) {
		t.Helper()
		if e == nil {
			t.Fatal("unexpected access")
		}
	}
	_, e := s.Bootstrap(ctx, "admin", pass)
	must(e)
	login := func(name, pw, code string) (Session, Identity) {
		t.Helper()
		session, e := s.LoginFactor(ctx, name, pw, code)
		must(e)
		u, e := s.Authenticate(ctx, session.Token)
		must(e)
		return session, u
	}
	access := func(u Identity, r AccessRequest) string {
		t.Helper()
		v, e := s.Access(ctx, u, r, "lab")
		must(e)
		return v
	}
	fresh := func(secret string) string {
		now = now.Add(30 * time.Second)
		v, e := totp.GenerateCode(secret, now)
		must(e)
		return v
	}
	old, u := login("admin", pass, "")
	seed := access(u, AccessRequest{Action: "enroll", Password: pass})
	code := fresh(seed)
	rescue := access(u, AccessRequest{Action: "confirm", Password: pass, Code: code})
	_, e = s.Authenticate(ctx, old.Token)
	reject(e)
	_, e = s.Login(ctx, "admin", pass)
	reject(e)
	now = now.Add(6 * time.Second)
	_, e = s.LoginFactor(ctx, "admin", pass, code)
	reject(e)
	_, u = login("admin", pass, fresh(seed))
	if !u.MFA || u.Role != "admin" {
		t.Fatal("missing administrator")
	}
	access(u, AccessRequest{Action: "create", Role: "viewer", Username: "reader", Password: pass, NewPassword: initial, Code: fresh(seed)})
	_, reader := login("reader", initial, "")
	_, e = s.Access(ctx, reader, AccessRequest{Action: "role", Username: "admin", Role: "disabled", Password: initial}, "lab")
	reject(e)
	second := access(reader, AccessRequest{Action: "enroll", Password: initial})
	access(reader, AccessRequest{Action: "confirm", Password: initial, Code: fresh(second), NewPassword: changed})
	_, e = s.LoginFactor(ctx, "reader", initial, fresh(second))
	reject(e)
	view, v := login("reader", changed, fresh(second))
	if v.Role != "viewer" || !v.MFA {
		t.Fatal("incorrect viewer identity")
	}
	access(u, AccessRequest{Action: "role", Username: "reader", Role: "auditor", Password: pass, Code: fresh(seed)})
	_, e = s.Authenticate(ctx, view.Token)
	reject(e)
	_, v = login("reader", changed, fresh(second))
	if v.Role != "auditor" {
		t.Fatal("incorrect role")
	}
	access(u, AccessRequest{Action: "role", Username: "reader", Role: "disabled", Password: pass, Code: fresh(seed)})
	_, e = s.LoginFactor(ctx, "reader", changed, fresh(second))
	reject(e)
	var raw []byte
	must(db.QueryRow("SELECT mfa FROM admins WHERE username='admin'").Scan(&raw))
	if bytes.Contains(raw, []byte(seed)) {
		t.Fatal("plaintext secret")
	}
	_, recovery := login("admin", pass, rescue)
	if recovery.Role != "recovery" || recovery.MFA {
		t.Fatal("recovery granted privileges")
	}
	now = now.Add(6 * time.Second)
	_, e = s.LoginFactor(ctx, "admin", pass, rescue)
	reject(e)
	replacement := access(recovery, AccessRequest{Action: "enroll", Password: pass})
	access(recovery, AccessRequest{Action: "confirm", Password: pass, Code: fresh(replacement)})
	_, u = login("admin", pass, fresh(replacement))
	if u.Role != "admin" || !u.MFA {
		t.Fatal("recovery failed")
	}
}
