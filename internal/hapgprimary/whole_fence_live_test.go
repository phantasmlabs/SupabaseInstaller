//go:build integration

package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"
)

// The independent Docker observer signs the demotion and WAL sample. The
// PowerWitness holds a different key and answers nonce-bound mTLS challenges.
// Only the provider is lab-specific: a signed isolated-node observation stands
// in for a physical power and volume lock. The sampled WAL boundary is not an
// offline disk measurement and cannot establish a production RPO.
type wholeFenceConfig struct {
	Previous            LeaderTerm
	Address             netip.AddrPort
	ClientCA, Cert, Key []byte
	Pin                 [32]byte
	Expires             time.Time
	Witness             ed25519.PublicKey
}

type wholePower struct {
	target PowerTarget
	key    ed25519.PublicKey
	path   string
}

func (p wholePower) read(ctx context.Context, target PowerTarget) (OfflineFlush, error) {
	if ctx.Err() != nil || target != p.target || len(p.key) != ed25519.PublicKeySize {
		return OfflineFlush{}, ErrOldWriter
	}
	raw, err := os.ReadFile(p.path)
	var in wholeInput
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &in) != nil {
		return OfflineFlush{}, ErrOldWriter
	}
	control := wholeControl{Previous: target.Previous, Witness: p.key}
	lsn, err := control.witnessed(in)
	if err != nil && !ed25519.Verify(p.key, in.Payload, in.Signature) {
		_, _ = os.Stderr.WriteString("invalid witness signature rejected\n")
		return OfflineFlush{}, ErrOldWriter
	}
	var positions struct{ Replay uint64 }
	if err != nil || json.Unmarshal(in.Payload, &positions) != nil || positions.Replay != lsn || ctx.Err() != nil {
		return OfflineFlush{}, ErrOldWriter
	}
	digest := sha256.Sum256(in.Payload)
	return OfflineFlush{Target: target, HoldID: hex.EncodeToString(digest[:]), Timeline: target.Previous.Timeline, LSN: lsn}, nil
}

func (p wholePower) Inspect(ctx context.Context, target PowerTarget) (PowerState, error) {
	wal, err := p.read(ctx, target)
	if err != nil {
		return PowerState{}, err
	}
	return PowerState{Target: target, HoldID: wal.HoldID, Off: true, RestartBlocked: true, VolumeFenced: true}, nil
}

func (p wholePower) ReadFinalWAL(ctx context.Context, target PowerTarget, hold string) (OfflineFlush, error) {
	wal, err := p.read(ctx, target)
	if err != nil || wal.HoldID != hold {
		return OfflineFlush{}, ErrOldWriter
	}
	return wal, nil
}

func TestWholeFence(t *testing.T) {
	if os.Getenv("SBI_WHOLE_FENCE") != "1" {
		t.Skip("private whole-node lab only")
	}
	var cfg wholeFenceConfig
	vacancyMust(t, json.NewDecoder(os.Stdin).Decode(&cfg))
	if len(cfg.Witness) != ed25519.PublicKeySize || cfg.Previous.Seat != "A" {
		t.Fatal("invalid witness binding")
	}
	const dir = "/opt/lab/tls/"
	ca, err := os.ReadFile(dir + "server-ca.crt")
	vacancyMust(t, err)
	client, err := tls.LoadX509KeyPair(dir+"client.crt", dir+"client.key")
	vacancyMust(t, err)
	observer := EtcdVacancyObserver{Previous: cfg.Previous, StrictSync: true, Member: "dcs-b", Roots: x509.NewCertPool(), Client: client}
	identity, err := tls.X509KeyPair(cfg.Cert, cfg.Key)
	vacancyMust(t, err)
	peer := RemoteFencePeer{Previous: cfg.Previous, Address: cfg.Address, Roots: x509.NewCertPool(), Identity: identity, PeerSHA256: cfg.Pin, ExpiresAt: cfg.Expires}
	if !observer.Roots.AppendCertsFromPEM(ca) || !peer.Roots.AppendCertsFromPEM(cfg.ClientCA) {
		t.Fatal("invalid CA")
	}
	_, err = peer.tlsConfig(true)
	vacancyMust(t, err)
	target := PowerTarget{Previous: cfg.Previous, Host: cfg.Previous.Scope + "-pg-a", Volume: cfg.Previous.Scope + "-old-data"}
	pub, key, err := ed25519.GenerateKey(nil)
	vacancyMust(t, err)
	provider := wholePower{target: target, key: cfg.Witness, path: "/tmp/whole-fence.json"}
	own := func(ctx context.Context, fn func() error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fn()
	}
	witness, err := NewPowerWitness(observer, target, provider, key, own)
	clear(key)
	vacancyMust(t, err)
	l, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(cfg.Address))
	vacancyMust(t, err)
	defer l.Close()
	const ready = "/tmp/whole-fence.pub"
	vacancyMust(t, os.WriteFile(ready+".tmp", []byte(base64.StdEncoding.EncodeToString(pub)), 0600))
	vacancyMust(t, os.Rename(ready+".tmp", ready))
	vacancyMust(t, witness.Serve(t.Context(), l, peer))
}

func TestWholePowerRequiresMatchingReceipt(t *testing.T) {
	pub, key, e := ed25519.GenerateKey(nil)
	vacancyMust(t, e)
	prev := LeaderTerm{Scope: "test", Revision: 4, Lease: 5, Timeline: 2, Seat: "A"}
	target := PowerTarget{Previous: prev, Host: "host-a", Volume: "volume-a"}
	p := wholePower{target: target, key: pub, path: t.TempDir() + "/receipt"}
	ctx := t.Context()
	if _, e := p.Inspect(ctx, target); e == nil {
		t.Fatal("missing signature accepted")
	}
	write := func(flush, replay uint64, tamper bool) {
		payload := wholeJSON(t, map[string]any{"scope": prev.Scope, "revision": prev.Revision, "lease": prev.Lease, "candidate": "B", "isolated": true, "flush": flush, "replay": replay})
		sig := ed25519.Sign(key, payload)
		if tamper {
			sig[0] ^= 1
		}
		vacancyMust(t, os.WriteFile(p.path, wholeJSON(t, map[string][]byte{"payload": payload, "signature": sig}), 0600))
	}
	write(42, 42, false)
	state, e := p.Inspect(ctx, target)
	vacancyMust(t, e)
	if wal, e := p.ReadFinalWAL(ctx, target, state.HoldID); e != nil || wal.LSN != 42 || wal.Timeline != 2 {
		t.Fatal("incorrect witnessed WAL")
	}
	write(43, 43, false)
	if _, e := p.ReadFinalWAL(ctx, target, state.HoldID); e == nil {
		t.Fatal("changed hold accepted")
	}
	write(42, 43, false)
	if _, e := p.Inspect(ctx, target); e == nil {
		t.Fatal("replay beyond witnessed flush accepted")
	}
	write(42, 42, true)
	if _, e := p.Inspect(ctx, target); e == nil {
		t.Fatal("tampered signature accepted")
	}
}
