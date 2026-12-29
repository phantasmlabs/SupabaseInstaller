package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/hapki"
)

func TestRemoteFenceMTLS(t *testing.T) {
	prev := gateTerm()
	prev.Scope = "sbi-ha-" + strings.Repeat("1", 32)
	l, server, client, otherCert := remotePair(t, prev)
	public, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- server.serve(ctx, l, func(_ context.Context, q IsolationChallenge) (uint64, []byte, error) {
			calls.Add(1)
			if q.Nonce == [32]byte{3} {
				q.Nonce[0] = 1
			}
			return 123, ed25519.Sign(priv, q.SigningBytes(123)), nil
		})
	}()
	q := IsolationChallenge{Previous: prev, Candidate: "B", DeletedAt: prev.Revision + 1, Nonce: [32]byte{1}}
	probe, err := client.Probe(public)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []byte{1, 1, 2, 3} {
		q.Nonce[0] = n
		flush, sig, e := probe(ctx, q)
		if n == 3 {
			if e == nil {
				t.Fatal("accepted replayed signature")
			}
		} else if e != nil || flush != 123 || !ed25519.Verify(public, q.SigningBytes(flush), sig) {
			t.Fatal(n, e)
		}
	}
	q.Nonce[0] = 4
	q.Current = prev
	q.Current.Seat = "B"
	q.Current.Timeline++
	q.Current.Lease++
	q.Current.Revision += 2
	if _, _, e := probe(ctx, q); e != nil {
		t.Fatal("renewal", e)
	}
	for _, kind := range []string{"client", "server", "dns", "term", "expired", "public", "nonce", "lease", "candidate"} {
		bad := client
		request := q
		switch kind {
		case "client":
			bad.Identity = otherCert
		case "server":
			bad.PeerSHA256[0] ^= 1
		case "dns":
			bad.ServerName = "dcs-b"
		case "term":
			bad.Previous.Lease++
			request.Previous = bad.Previous
			request.Current.Lease++
		case "expired":
			bad.ExpiresAt = time.Now()
		case "public":
			bad.Address = netip.MustParseAddrPort("192.0.2.1:4000")
		case "nonce":
			request.Nonce = [32]byte{}
		case "lease":
			request.Current.Lease = prev.Lease
		case "candidate":
			request.Candidate = "C"
		}
		test, e := bad.Probe(public)
		if e == nil {
			if kind == "public" {
				t.Fatal("public destination")
			}
			if _, _, e = test(ctx, request); e == nil {
				t.Fatal(kind)
			}
		}
	}
	if calls.Load() != 5 {
		t.Fatal("invalid challenge reached provider", calls.Load())
	}
	// Exercise both independently signed challenges through the election
	// controller. The remote host never receives a request to promote.
	replica := ReplicaProgress{Seat: "B", Source: prev, ReplayTimeline: prev.Timeline, ReplayLSN: 123, Eligible: true, ReadOnlyRecovery: true, Synchronous: true}
	other := replica
	other.Seat = "C"
	other.Synchronous = false
	policy := FailoverPolicy{Previous: prev, Witness: public, Fence: probe, Replication: "strict_sync", Observe: func(context.Context) (Vacancy, error) {
		return Vacancy{Previous: prev, DeletedAt: q.DeletedAt, ReadRevision: q.DeletedAt, ElectionAllowed: true, Replicas: [2]ReplicaProgress{replica, other}}, nil
	}}
	result, e := policy.ExecutePromotion(ctx, PromotionExecutor{ClaimAndPromote: func(context.Context, PromotionClaim) error {
		if calls.Load() != 6 {
			t.Fatal("promoted before remote fence")
		}
		return nil
	}, ObservePromoted: func(context.Context, string) (LeaderObservation, error) {
		return LeaderObservation{term: q.Current, started: time.Now(), strict: true}, nil
	}})
	if e != nil || calls.Load() != 7 || !result.OldWriterIsolated || result.Current != q.Current || result.FlushLSN != 123 {
		t.Fatal(e, result, calls.Load())
	}
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if _, _, e := probe(t.Context(), q); e == nil {
		t.Fatal("partition treated as isolated")
	}
}

func TestRemoteFenceOwnership(t *testing.T) {
	for _, mode := range []string{"normal", "renew", "maintenance", "occupied", "drain", "stop", "probe", "ownership lost", "no callback"} {
		t.Run(mode, func(t *testing.T) {
			sequence := ""
			own := func(_ context.Context, fn func() error) error {
				if mode == "maintenance" {
					return ErrOldWriter
				}
				if mode == "no callback" {
					return nil
				}
				sequence += "["
				e := fn()
				sequence += "]"
				if mode == "ownership lost" {
					return ErrOldWriter
				}
				return e
			}
			check := func(context.Context, IsolationChallenge) bool { sequence += "v"; return mode != "occupied" }
			drain := func(context.Context) error {
				sequence += "d"
				if mode == "drain" {
					return ErrOldWriter
				}
				return nil
			}
			stop := func(context.Context, IsolationChallenge) error {
				sequence += "s"
				if mode == "stop" {
					return ErrOldWriter
				}
				return nil
			}
			probe := func(context.Context, IsolationChallenge) (uint64, []byte, error) {
				sequence += "p"
				if mode == "probe" {
					return 0, nil, ErrOldWriter
				}
				return 15, make([]byte, 64), nil
			}
			q := IsolationChallenge{}
			if mode == "renew" {
				q.Current = gateTerm()
			}
			n, sig, e := ownedFence(own, check, drain, stop, probe)(t.Context(), q)
			if mode == "normal" || mode == "renew" {
				if e != nil || n != 15 || len(sig) != 64 || mode == "normal" && sequence != "[vdsp]" || mode == "renew" && sequence != "[p]" {
					t.Fatal(e, sequence)
				}
			} else if e == nil || n != 0 || sig != nil {
				t.Fatal("lost isolation", mode)
			}
			if mode == "occupied" && sequence != "[v]" || mode == "drain" && sequence != "[vd]" || mode == "stop" && sequence != "[vds]" {
				t.Fatal(sequence)
			}
		})
	}
}

func TestRemoteFenceWire(t *testing.T) {
	raw, _ := json.Marshal(IsolationChallenge{})
	for _, invalid := range [][]byte{append(raw, ' '), append(raw, raw...), []byte(`{"Nonce":[1]}`), bytes.Repeat([]byte{' '}, maxFenceMessage+1)} {
		if readFenceMessage(bytes.NewReader(invalid), &IsolationChallenge{}) {
			t.Fatal("noncanonical challenge")
		}
	}
}

func remotePair(t *testing.T, prev LeaderTerm) (*net.TCPListener, RemoteFencePeer, RemoteFencePeer, tls.Certificate) {
	t.Helper()
	bundle, err := hapki.Issue(prev.Scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bundle.Clear)
	setup := func(files map[string][]byte, name, ca string) RemoteFencePeer {
		identity, err := tls.X509KeyPair(files[name+".crt"], files[name+".key"])
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(files[ca+".crt"]) {
			t.Fatal("missing CA")
		}
		return RemoteFencePeer{Roots: roots, Identity: identity, Previous: prev, ExpiresAt: time.Now().Add(time.Minute)}
	}
	l := writerListener(t)
	server := setup(bundle.Members[0].Etcd, "server", "client-ca")
	client := setup(bundle.Probe, "client", "server-ca")
	server.Address = l.Addr().(*net.TCPAddr).AddrPort()
	client.Address, client.ServerName = server.Address, "dcs-a"
	server.PeerSHA256 = sha256.Sum256(client.Identity.Certificate[0])
	client.PeerSHA256 = sha256.Sum256(server.Identity.Certificate[0])
	return l, server, client, setup(bundle.RejoinA, "client", "server-ca").Identity
}
