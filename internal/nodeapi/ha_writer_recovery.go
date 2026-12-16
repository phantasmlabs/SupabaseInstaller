package nodeapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
)

func (p *writerPin) archiveName() string {
	return fmt.Sprintf("grant-%d.json", p.cfg.Previous.Revision)
}

// Keep the first verified signature for this source term even after the
// mutable renewal file has been replaced. Never use it for a live permit.
func (p *writerPin) archived(fd int) (hapgprimary.WriterGrant, error) {
	var g hapgprimary.WriterGrant
	raw, e := haagentfs.ReadFile(fd, p.archiveName(), 16<<10)
	w := p.cfg.Switch.DCS.Workspace
	if e != nil || json.Unmarshal(raw, &g, json.RejectUnknownMembers(true)) != nil || g.IssuedAt.After(time.Now()) ||
		g.Verify(p.cfg.GrantKey, g.IssuedAt) != nil || g.Manifest != w.ManifestSHA256 || g.Generation != w.Generation ||
		g.Strict != (w.Replication == "strict_sync") || g.Proof.Previous != p.cfg.Previous || g.Proof.Current.Seat != w.Seat || !p.cfg.acceptsPromotion(p.replacement, g.Proof) {
		return g, hapgprimary.ErrWriterIngress
	}
	return g, nil
}

func (p *writerPin) archive(fd int, g hapgprimary.WriterGrant) error {
	raw, err := haagentfs.ReadFile(fd, p.archiveName(), 16<<10)
	if err != nil {
		return err
	}
	if raw == nil {
		raw, err = json.Marshal(g)
		if err != nil {
			return err
		}
		return haagentfs.PublishFile(fd, fd, p.archiveName(), raw)
	}
	old, err := p.archived(fd)
	if err != nil || old.Proof != g.Proof {
		return hapgprimary.ErrWriterIngress
	}
	return nil
}

// PrepareWriterConfirmation is local to the running Agent. It neither
// publishes the proposal nor changes any listener or grant.
func PrepareWriterConfirmation(ctx context.Context, dir, root, id string, generation int64) ([]byte, error) {
	src := writerSource{dir, root, id, generation}
	return src.confirmation(ctx, func(ctx context.Context, p *writerPin, term hapgprimary.LeaderTerm) error {
		q := p.cfg.Switch
		q.Action, q.Leader, q.Target = "inspect", p.cfg.Previous.Seat, p.cfg.Previous.Seat
		r, _, e := takeoverReplicaOwnership(root, q)
		if e != nil {
			return e
		}
		if !sameReplacement(r.Replacement, p.replacement) {
			return hapgprimary.ErrWriterIngress
		}
		full := checkedStandby(r, q, hadcs.Runner{Image: os.Getenv("NODE_HA_ETCD_IMAGE")}.Apply)
		return full(ctx, func() error { return r.CheckRecoveredWriter(ctx, p.cfg.Switch, p.cfg.Database, term) })
	})
}

func (src writerSource) confirmation(ctx context.Context, verify func(context.Context, *writerPin, hapgprimary.LeaderTerm) error) ([]byte, error) {
	bad := hapgprimary.ErrWriterIngress
	raw, e := readWriterConfig(src.dir)
	defer clear(raw)
	if e != nil {
		return nil, bad
	}
	p, e := src.parse(raw)
	if e != nil || p.cfg.GrantKey == nil {
		return nil, bad
	}
	parent, e := haagentfs.OpenRoot(src.dir)
	if e != nil {
		return nil, bad
	}
	defer unix.Close(parent)
	fd, e := haagentfs.PrivateDir(parent, writerHistory, false)
	if e != nil {
		return nil, bad
	}
	defer unix.Close(fd)
	h := writerHistoryLock{parent: parent, fd: fd, pin: p}
	g, e := p.archived(fd)
	if e != nil || !h.valid() || !h.matchesSuccessor(p, g.Proof, false) {
		return nil, bad
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if verify(ctx, p, g.Proof.Current) != nil || ctx.Err() != nil || !h.valid() || !h.matchesSuccessor(p, g.Proof, false) {
		return nil, bad
	}
	current, e := readWriterConfig(src.dir)
	defer clear(current)
	archived, e2 := p.archived(fd)
	if e != nil || e2 != nil || !bytes.Equal(current, raw) || !bytes.Equal(archived.Signature, g.Signature) {
		return nil, bad
	}
	c := p.cfg
	c.Previous, c.Handoff = g.Proof.Current, &g.Proof
	if p.replacement != nil && len(c.GrantHistory) != 0 {
		c.HistoryKey = c.GrantKey
	} else {
		c.GrantHistory = nil
	}
	c.GrantKey, c.GrantPort, c.GrantClientSHA256 = nil, 0, ""
	var id [16]byte
	rand.Read(id[:])
	c.Switch.ID, c.Switch.Epoch = hex.EncodeToString(id[:]), time.Now().UnixNano()
	b, e := json.Marshal(c)
	if e != nil || len(b) > 16<<10 {
		return nil, bad
	}
	next, e := src.parse(b)
	if e != nil || !sameReplacement(next.replacement, p.replacement) || !h.canAdvance(next, p) {
		return nil, bad
	}
	return b, nil
}

func sameReplacement(a, b *hapgprimary.TargetReceipt) bool {
	return a == b || a != nil && b != nil && *a == *b
}
