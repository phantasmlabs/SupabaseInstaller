package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"strings"
	"testing"
)

type powerStub struct {
	state  PowerState
	wal    OfflineFlush
	change bool
}

func newPowerStub(t PowerTarget, n uint64) *powerStub {
	return &powerStub{state: PowerState{Target: t, Off: true, RestartBlocked: true, VolumeFenced: true, HoldID: "hold-1"}, wal: OfflineFlush{Target: t, HoldID: "hold-1", Timeline: t.Previous.Timeline, LSN: n}}
}
func (p *powerStub) Inspect(context.Context, PowerTarget) (PowerState, error) { return p.state, nil }
func (p *powerStub) ReadFinalWAL(context.Context, PowerTarget, string) (OfflineFlush, error) {
	if p.change {
		p.state.HoldID = "hold-2"
	}
	return p.wal, nil
}
func TestPowerWitness(t *testing.T) {
	prev := gateTerm()
	prev.Scope = "sbi-ha-" + strings.Repeat("a", 32)
	target := PowerTarget{Previous: prev, Host: "host-a", Volume: "volume-a"}
	dcs := EtcdVacancyObserver{Previous: prev, Member: "dcs-b", Roots: x509.NewCertPool(), Client: tls.Certificate{Certificate: [][]byte{{1}}}}
	pub, key, _ := ed25519.GenerateKey(nil)
	q := IsolationChallenge{Previous: prev, Candidate: "B", DeletedAt: prev.Revision + 1, Nonce: [32]byte{1}}
	for _, mode := range []string{"valid", "powered", "restart", "volume", "foreign", "stale WAL", "timeline", "changed hold", "lost ownership", "maintenance", "changed WAL", "reappeared"} {
		t.Run(mode, func(t *testing.T) {
			hw := newPowerStub(target, 123)
			w, e := NewPowerWitness(dcs, target, hw, key, func(_ context.Context, f func() error) error {
				err := f()
				if mode == "lost ownership" {
					return ErrOldWriter
				}
				return err
			})
			if e != nil {
				t.Fatal(e)
			}
			read := func(ops []dcsOp) (int64, []dcsRead, error) {
				rows := make([]dcsRead, len(ops))
				if ops[0].Range.Revision == 0 {
					rows[1] = dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte(prev.SystemID)}}}
					rows[2] = dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte("{}")}}}
					if mode == "maintenance" {
						rows[3].Count = 1
					}
				} else {
					rows[0] = dcsRead{Count: 1, KVs: []dcsKV{{Created: prev.Revision, Lease: prev.Lease, Value: []byte("pg-a")}}}
				}
				return q.DeletedAt, rows, nil
			}
			issue := func(want bool) {
				t.Helper()
				challenge := q
				challenge.Nonce[0]++
				n, s, e := w.challenge(t.Context(), challenge, read)
				if want {
					if e != nil || n != 123 || !ed25519.Verify(pub, challenge.SigningBytes(n), s) {
						t.Fatal(e, n)
					}
				} else if e == nil || s != nil || n != 0 {
					t.Fatal("unsafe power evidence accepted")
				}
			}
			switch mode {
			case "powered":
				hw.state.Off = false
			case "restart":
				hw.state.RestartBlocked = false
			case "volume":
				hw.state.VolumeFenced = false
			case "foreign":
				hw.state.Target.Host = "other"
			case "stale WAL":
				hw.wal.HoldID = "old"
			case "timeline":
				hw.wal.Timeline++
			case "changed hold":
				hw.change = true
			case "changed WAL":
				issue(true)
				hw.wal.LSN++
			case "reappeared":
				issue(true)
				hw.state.Off = false
				issue(false)
				hw.state.Off = true
			}
			issue(mode == "valid")
		})
	}
}
