package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestPostgresCheckpointRestart(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "cert.db")
	open := func() *Store {
		db, e := Open(file)
		if e != nil {
			t.Fatal(e)
		}
		return db
	}
	db := open()
	defer func() { db.Close() }()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	server, report, cur := readyTrust(t, db)
	must(db.BeginHATrust(ctx, server, report, cur))
	cur = moveTrust(t, db, cur, "installed", "verified")
	a := contracts.HATrustRotation{CurrentID: cur.ID, Next: cur}
	a.Next.ID = strings.Repeat("a", 32)
	a.Next.CreatedAt = time.Now().UTC()
	a.Next = trustTransition(a.Next, "installing", "pending")
	a.Next.ExpiresAt = cur.ExpiresAt.Add(time.Hour)
	must(db.BeginHATrustRotation(ctx, a))
	b := a
	b.Next = trustTransition(a.Next, "installed", "verified")
	must(db.UpdateHATrustRotation(ctx, a, b))
	_, err := db.ClaimPostgresReload(ctx, b, PostgresCheckpoint{}, 1)
	requireHAConflict(t, err)
	pair := b
	pair.Digests = [3]string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)}
	must(db.UpdateHATrustRotation(ctx, b, pair))
	removing := pair
	removing.Next = trustTransition(pair.Next, "removing", "")
	get := func() PostgresCheckpoint { p, err := db.PostgresCheckpoint(ctx, pair.Next.ID); must(err); return p }
	claim := func(d int) PostgresCheckpoint {
		p, err := db.ClaimPostgresReload(ctx, pair, get(), d)
		must(err)
		return p
	}
	initial := claim(1)
	requireHAConflict(t, db.UpdateHATrustRotation(ctx, pair, removing))
	must(db.Close())
	db = open()
	if get() != initial {
		t.Fatal("lost pending RPC")
	}
	_, err = db.ClaimPostgresReload(ctx, pair, get(), 1)
	requireHAConflict(t, err)
	// Simulate lease expiry after the previous Manager crashed.
	_, err = db.db.ExecContext(ctx, "UPDATE ha_postgres_rotations SET lease_until_ns=1")
	must(err)
	_, err = db.ClaimPostgresReload(ctx, pair, get(), -1)
	requireHAConflict(t, err)
	retry := claim(1)
	requireHAConflict(t, db.FinishPostgresReload(ctx, pair.Next.ID, initial, true))
	must(db.FinishPostgresReload(ctx, pair.Next.ID, retry, true))
	requireHAConflict(t, db.FinishPostgresReload(ctx, pair.Next.ID, retry, true))
	requireHAConflict(t, db.UpdateHATrustRotation(ctx, pair, removing))
	forward := claim(1)
	must(db.FinishPostgresReload(ctx, pair.Next.ID, forward, false))
	if p := get(); p.Verified != 1 || p.Pending != 1 || p.LeaseUntilNS != 0 {
		t.Fatal(p)
	}
	_, err = db.ClaimPostgresReload(ctx, pair, get(), -1)
	requireHAConflict(t, err)
	must(db.FinishPostgresReload(ctx, pair.Next.ID, claim(1), true))
	for range 2 {
		must(db.FinishPostgresReload(ctx, pair.Next.ID, claim(-1), true))
	}
	if p := get(); p.Verified != 0 || p.Pending != 0 {
		t.Fatal(p)
	}
	_, err = db.ClaimPostgresReload(ctx, pair, PostgresCheckpoint{}, 1)
	requireHAConflict(t, err)
	removing.Next = trustTransition(pair.Next, "removing", "")
	must(db.UpdateHATrustRotation(ctx, pair, removing))
	_, err = db.ClaimPostgresReload(ctx, pair, get(), 1)
	requireHAConflict(t, err)
}
