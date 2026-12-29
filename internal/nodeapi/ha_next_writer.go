package nodeapi

import (
	"bytes"
	"encoding/json/v2"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hapgprimary"
)

// nextWriterConfig prepares a surviving standby's next enrollment. The running
// Agent holds the exclusive history lock, so take a read-only snapshot and
// check it again before returning. Startup repeats canAdvance under the lock.
// An archived grant proves continuity only and never becomes a live permit.
func nextWriterConfig(dir, root, id string, generation int64, g hapgprimary.WriterGrant, op string, epoch int64) (WriterIngressConfig, []byte, error) {
	var zero WriterIngressConfig
	bad := hapgprimary.ErrWriterIngress
	src := writerSource{dir, root, id, generation}
	raw, err := readWriterConfig(dir)
	defer clear(raw)
	if err != nil {
		return zero, nil, bad
	}
	old, err := src.parse(raw)
	if err != nil || old.cfg.GrantKey == nil || g.Proof.Previous != old.cfg.Previous || g.Proof.Current.Seat == old.cfg.Switch.DCS.Workspace.Seat {
		return zero, nil, bad
	}
	parent, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return zero, nil, bad
	}
	defer unix.Close(parent)
	fd, err := haagentfs.PrivateDir(parent, writerHistory, false)
	if err != nil {
		return zero, nil, bad
	}
	defer unix.Close(fd)
	h := writerHistoryLock{parent: parent, fd: fd, pin: old}
	if !h.valid() {
		return zero, nil, bad
	}

	cfg := old.cfg
	cfg.Switch.ID, cfg.Switch.Epoch = op, epoch
	cfg.Previous = g.Proof.Current
	cfg.GrantHistory = nil
	if old.replacement != nil {
		cfg.GrantHistory = append(cfg.GrantHistory, old.cfg.GrantHistory...)
	}
	cfg.GrantHistory = append(cfg.GrantHistory, g)
	proposal, err := json.Marshal(cfg)
	if err != nil || len(proposal) > 16<<10 {
		return zero, nil, bad
	}
	// parse authenticates every historical grant with the original local
	// public key and, on replacements, validates the entire receipt chain.
	next, err := src.parse(proposal)
	if err != nil || !sameReplacement(next.replacement, old.replacement) {
		return zero, nil, bad
	}
	current, err := readWriterConfig(dir)
	defer clear(current)
	if err != nil || !bytes.Equal(current, raw) || !h.valid() || !h.canAdvance(next, old) {
		return zero, nil, bad
	}
	return next.cfg, proposal, nil
}
