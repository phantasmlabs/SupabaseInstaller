package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"net"
	"sync"
)

// PowerTarget is enrolled before lease loss, never supplied by a peer.
// Host and Volume must be immutable provider resource IDs.
type PowerTarget struct {
	Previous     LeaderTerm
	Host, Volume string
}

// PowerState is a live read from an independent management plane. HoldID
// must identify an uninterrupted, persistent lock excluding power-on,
// automatic restart and attachment of the old volume anywhere else.
type PowerState struct {
	Target                            PowerTarget
	HoldID                            string
	Off, RestartBlocked, VolumeFenced bool
}

// OfflineFlush must inspect the immutable, fenced storage and return its
// exact final durable WAL position. An approximate lag, a replica position
// or the last monitoring sample is not sufficient.
type OfflineFlush struct {
	Target   PowerTarget
	HoldID   string
	Timeline uint32
	LSN      uint64
}

type PowerFenceProvider interface {
	Inspect(context.Context, PowerTarget) (PowerState, error)
	ReadFinalWAL(context.Context, PowerTarget, string) (OfflineFlush, error)
}

// PowerWitness runs outside the old host. It observes an existing fence,
// never powers off or restarts equipment. All peers for a term must share
// the same witness so the hold and WAL endpoint cannot change on renewal.
type PowerWitness struct {
	mu       sync.Mutex
	target   PowerTarget
	provider PowerFenceProvider
	history  LocalFence
	hold     string
	expired  bool
	own      WriterPinCheck
}

func NewPowerWitness(dcs EtcdVacancyObserver, t PowerTarget, provider PowerFenceProvider, signer ed25519.PrivateKey, own WriterPinCheck) (*PowerWitness, error) {
	if !dcs.valid() || dcs.Previous != t.Previous || t.Host == "" || t.Volume == "" || provider == nil || own == nil || len(signer) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(signer.Seed()).Equal(signer) {
		return nil, ErrOldWriter
	}
	return &PowerWitness{target: t, provider: provider, own: own, history: LocalFence{dcs: dcs, signer: append(ed25519.PrivateKey(nil), signer...)}}, nil
}

func (p *PowerWitness) Serve(ctx context.Context, l *net.TCPListener, peer RemoteFencePeer) error {
	if p == nil || p.target.Previous != peer.Previous || p.own == nil {
		if l != nil {
			l.Close()
		}
		return ErrOldWriter
	}
	return peer.serve(ctx, l, func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		tr := p.history.dcs.transport()
		defer tr.CloseIdleConnections()
		return p.challenge(ctx, q, func(ops []dcsOp) (int64, []dcsRead, error) { return p.history.dcs.read(ctx, tr, ops) })
	})
}

func (p *PowerWitness) challenge(ctx context.Context, q IsolationChallenge, read func([]dcsOp) (int64, []dcsRead, error)) (uint64, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.expired || (q.Current != (LeaderTerm{}) && p.hold == "") || q.Nonce == [32]byte{} || q.Previous != p.target.Previous || ctx.Err() != nil {
		return 0, nil, ErrOldWriter
	}
	var flush uint64
	err := p.own(ctx, func() error {
		if ctx.Err() != nil || !p.history.fenceHistory(q, read) {
			return ErrOldWriter
		}
		state, e := p.provider.Inspect(ctx, p.target)
		if e != nil {
			return ErrOldWriter
		}
		if !p.accepts(state) {
			return ErrOldWriter
		}
		wal, e := p.provider.ReadFinalWAL(ctx, p.target, state.HoldID)
		if e != nil || wal.Target != p.target || wal.HoldID != state.HoldID || wal.Timeline != p.target.Previous.Timeline || wal.LSN == 0 {
			return ErrOldWriter
		}
		if p.history.flush != 0 && wal.LSN != p.history.flush {
			p.expired = true
			return ErrOldWriter
		}
		after, e := p.provider.Inspect(ctx, p.target)
		if e != nil || !p.accepts(after) || after != state || ctx.Err() != nil || !p.history.fenceHistory(q, read) {
			return ErrOldWriter
		}
		p.hold, p.history.flush = state.HoldID, wal.LSN
		flush = wal.LSN
		return nil
	})
	if err != nil || flush == 0 || ctx.Err() != nil {
		return 0, nil, ErrOldWriter
	}
	return flush, ed25519.Sign(p.history.signer, q.SigningBytes(flush)), nil
}

func (p *PowerWitness) accepts(s PowerState) bool {
	if s.Target != p.target || !s.Off || !s.RestartBlocked || !s.VolumeFenced || s.HoldID == "" || p.hold != "" && s.HoldID != p.hold {
		if p.hold != "" {
			p.expired = true
		}
		return false
	}
	return true
}
