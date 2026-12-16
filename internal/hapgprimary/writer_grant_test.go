package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoteRenewalToWriter(t *testing.T) {
	_, q, _, _, _, h, _ := rewindFixture(t)
	q.Action, q.Leader, q.Target = "ready", "B", "B"
	h.Previous.Seat, h.Current.Seat = "A", "B"
	pub, key, _ := ed25519.GenerateKey(nil)
	witness, signer, _ := ed25519.GenerateKey(nil)
	w := q.DCS.Workspace
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	life, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	l, s, c, _ := remotePair(t, h.Previous)
	server := WriterGrantPeer{TLS: s, Seat: "B", Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, Key: pub}
	client := server
	client.TLS = c
	done := make(chan error, 1)
	go func() { done <- server.Serve(life, l, dir) }()
	fl, fs, fc, _ := remotePair(t, h.Previous)
	fd := make(chan error, 1)
	challenges := 0
	go func() {
		fd <- fs.serve(life, fl, func(_ context.Context, a IsolationChallenge) (uint64, []byte, error) {
			return h.FlushLSN, ed25519.Sign(signer, a.SigningBytes(h.FlushLSN)), nil
		})
	}()
	probe, e := fc.Probe(witness)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(life, 7*time.Second)
	defer cancel()
	var first WriterGrant
	deliveries := 0
	spare, _, secondPeer, _ := remotePair(t, h.Previous)
	spare.Close()
	second := client
	second.Seat = "C"
	second.TLS = secondPeer
	if _, err := NewRemoteWriterIssuer(key, client, client); err == nil {
		t.Fatal("duplicate routes accepted")
	}
	routes, err := NewRemoteWriterIssuer(key, second, client)
	if err != nil {
		t.Fatal(err)
	}
	issuer := WriterGrantIssuer{Key: key, Deliver: func(ctx context.Context, g WriterGrant) error {
		if err := routes.Deliver(ctx, g); err != nil {
			return err
		}
		deliveries++
		if deliveries == 1 {
			first = g
		} else {
			cancel()
		}
		return nil
	}}
	controller := LocalFailover{DCS: EtcdVacancyObserver{Previous: h.Previous}, Witness: witness, WithOwnership: func(_ context.Context, f func() error) error { return f() }, Alert: func(e error) { t.Fatal(e) }}
	observe := func(context.Context) (LeaderObservation, error) {
		challenges++
		return LeaderObservation{term: h.Current, started: time.Now(), strict: true}, nil
	}
	e = controller.renewRemote(ctx, issuer, q, h, h.Previous.Revision+1, probe, observe)
	if e != context.Canceled || deliveries != 2 || challenges != 2 {
		t.Fatal(e, deliveries, challenges)
	}
	data, e := os.ReadFile(filepath.Join(dir, "writer-grant.json"))
	var last WriterGrant
	if e != nil || json.Unmarshal(data, &last) != nil || last.Verify(pub, time.Now()) != nil || last.Proof != h || !last.IssuedAt.After(first.IssuedAt) {
		t.Fatal("missing renewal", e)
	}
	if client.Deliver(life, first) == nil || last.Verify(pub, last.ExpiresAt) == nil || last.Verify(witness, time.Now()) == nil {
		t.Fatal("replay, expiration or wrong issuer accepted")
	}
	last.Generation++
	if last.Verify(pub, time.Now()) == nil {
		t.Fatal("modified generation accepted")
	}
	shutdown()
	<-done
	<-fd
}

func TestRemoteWithholdsUnconfirmedGrant(t *testing.T) {
	_, q, _, _, _, h, _ := rewindFixture(t)
	q.Action, q.Leader, q.Target = "ready", "B", "B"
	h.Previous.Seat, h.Current.Seat = "A", "B"
	_, key, _ := ed25519.GenerateKey(nil)
	witness, signer, _ := ed25519.GenerateKey(nil)
	for _, mode := range []string{"maintenance", "lost fence", "changed lease", "wrong flush", "lost ownership"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			issuer := WriterGrantIssuer{Key: key, Deliver: func(context.Context, WriterGrant) error { t.Fatal("unsafe delivery"); return nil }}
			c := LocalFailover{Witness: witness, DCS: EtcdVacancyObserver{Previous: h.Previous}, WithOwnership: func(_ context.Context, f func() error) error {
				if mode == "maintenance" {
					return ErrLeadershipUnknown
				}
				err := f()
				if mode == "lost ownership" {
					return ErrLeadershipUnknown
				}
				return err
			}, Alert: func(e error) {
				want := map[string]string{"maintenance": "ownership", "lost ownership": "ownership", "lost fence": "isolation_unverified", "wrong flush": "isolation_unverified", "changed lease": "leader_unverified"}
				if FailoverReason(e) != want[mode] {
					t.Fatalf("alert %v want %s", e, want[mode])
				}
				cancel()
			}}
			observe := func(context.Context) (LeaderObservation, error) {
				o := LeaderObservation{term: h.Current, strict: true, started: time.Now()}
				if mode == "changed lease" {
					o.term.Lease++
				}
				return o, nil
			}
			probe := func(_ context.Context, a IsolationChallenge) (uint64, []byte, error) {
				if mode == "lost fence" {
					return 0, nil, ErrOldWriter
				}
				flush := h.FlushLSN
				if mode == "wrong flush" {
					flush++
				}
				return flush, ed25519.Sign(signer, a.SigningBytes(flush)), nil
			}
			e := c.renewRemote(ctx, issuer, q, h, h.Previous.Revision+1, probe, observe)
			if e != context.Canceled && e != ErrReconcilePromotion {
				t.Fatal(e)
			}
		})
	}
}
