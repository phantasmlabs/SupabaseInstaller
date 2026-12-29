package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/nodeidentity"
)

// WriterGrant is a short-lived renewal, never a permanent replacement for
// local checks of database identity, SQL readiness and the live leader lease.
type WriterGrant struct {
	Proof               HandoffEvidence
	Manifest            string
	Generation          int64
	Strict              bool
	IssuedAt, ExpiresAt time.Time
	Signature           []byte
}

func (g WriterGrant) message() ([]byte, error) {
	h := g.Proof
	if !nodeidentity.ValidFingerprint(g.Manifest) || g.Generation < 1 || g.Generation > 1<<53-1 || !dcsScope.MatchString(h.Previous.Scope) || h.Previous.Seat == h.Current.Seat || !h.OldWriterIsolated || h.Current.ValidateHandoff(h.Previous, &h, g.Strict) != nil || h.ReplayLSN > h.FlushLSN || g.IssuedAt.IsZero() || !g.IssuedAt.Before(g.ExpiresAt) || g.ExpiresAt.Sub(g.IssuedAt) > leaderLifetime {
		return nil, ErrWriterIngress
	}
	g.Signature = nil
	g.IssuedAt = g.IssuedAt.UTC()
	g.ExpiresAt = g.ExpiresAt.UTC()
	data, err := json.Marshal(g)
	if err != nil {
		return nil, ErrWriterIngress
	}
	return append([]byte("supabase-manager/writer-grant/v1\x00"), data...), nil
}

func (g *WriterGrant) Sign(key ed25519.PrivateKey) error {
	g.Signature = nil
	msg, err := g.message()
	if err != nil || len(key) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(key.Seed()).Equal(key) {
		return ErrWriterIngress
	}
	g.Signature = ed25519.Sign(key, msg)
	return nil
}

func (g WriterGrant) Verify(pub ed25519.PublicKey, now time.Time) error {
	msg, err := g.message()
	if err != nil || len(pub) != ed25519.PublicKeySize || now.Before(g.IssuedAt) || !now.Before(g.ExpiresAt) || !ed25519.Verify(pub, msg, g.Signature) {
		return ErrWriterIngress
	}
	return nil
}

// WriterGrantIssuer uses a separate signing key. Deliver must transport the
// signed value intact and must not accept a destination from a client.
type WriterGrantIssuer struct {
	Key     ed25519.PrivateKey                       `json:"-"`
	Deliver func(context.Context, WriterGrant) error `json:"-"`
}

func (i WriterGrantIssuer) valid(witness ed25519.PublicKey) bool {
	return i.Deliver != nil && len(i.Key) == ed25519.PrivateKeySize && ed25519.NewKeyFromSeed(i.Key.Seed()).Equal(i.Key) && !i.Key.Public().(ed25519.PublicKey).Equal(witness)
}

func (i WriterGrantIssuer) renew(ctx context.Context, q contracts.HASwitchRequest, h HandoffEvidence, started time.Time) error {
	w := q.DCS.Workspace
	now := time.Now()
	until := started.Add(leaderLifetime)
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		until = d
	}
	if q.DCS.Trust.ExpiresAt.Before(until) {
		until = q.DCS.Trust.ExpiresAt
	}
	if i.Deliver == nil || ctx.Err() != nil || started.After(now) || !q.ValidAt(now) || q.Action != "ready" || q.Leader != w.Seat || w.Seat != h.Current.Seat || w.Scope != h.Current.Scope || q.SystemID != h.Current.SystemID {
		return ErrWriterIngress
	}
	g := WriterGrant{Proof: h, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: w.Replication == "strict_sync", IssuedAt: now.UTC(), ExpiresAt: until.UTC()}
	if g.Sign(i.Key) != nil || i.Deliver(ctx, g) != nil || ctx.Err() != nil || !time.Now().Before(until) {
		return ErrWriterIngress
	}
	return nil
}

// WriterGrantDirectory delivers only to an independently configured private
// Agent directory. Rename within the pinned directory never follows a symlink.
func WriterGrantDirectory(dir string, pub ed25519.PublicKey) func(context.Context, WriterGrant) error {
	pub = append(ed25519.PublicKey(nil), pub...)
	return func(ctx context.Context, g WriterGrant) error {
		if ctx.Err() != nil || g.Verify(pub, time.Now()) != nil {
			return ErrWriterIngress
		}
		fd, e := haagentfs.OpenRoot(dir)
		if e != nil {
			return ErrWriterIngress
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
			return ErrWriterIngress
		}
		raw, e := json.Marshal(g)
		tmp := ".grant-" + rand.Text()
		if e != nil || haagentfs.WriteNew(fd, tmp, raw) != nil {
			return ErrWriterIngress
		}
		defer unix.Unlinkat(fd, tmp, 0)
		if ctx.Err() != nil || !time.Now().Before(g.ExpiresAt) || unix.Renameat(fd, tmp, fd, "writer-grant.json") != nil || unix.Fsync(fd) != nil {
			return ErrWriterIngress
		}
		return nil
	}
}
