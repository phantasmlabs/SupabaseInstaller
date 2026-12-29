package nodeapi

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
)

func replacementEnrollment(t *testing.T) (contracts.HASwitchRequest, hapgprimary.Runner, hapgprimary.LeaderTerm) {
	t.Helper()
	q := ownershipRequest(t)
	w := q.DCS.Workspace
	root := t.TempDir()
	image := "sha256:" + strings.Repeat("a", 64)
	t.Setenv("NODE_HA_STANDBY_IMAGE", image)
	t.Setenv("NODE_HA_ETCD_IMAGE", image)
	runner := hapgprimary.Runner{Root: root, Image: image}
	dir := filepath.Join(root, ".ha-work-"+w.NodeID)
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	old := hapgprimary.LeaderTerm{Scope: w.Scope, Seat: "B", SystemID: q.SystemID, Cluster: 90, Timeline: 2, Lease: 22, Revision: 34}
	leader := old
	leader.Seat, leader.Timeline, leader.Lease, leader.Revision = "A", 3, 24, 38
	volume := func(s string) hapgprimary.CleanStandby {
		return hapgprimary.CleanStandby{Volume: w.Scope + "-rejoin-b-" + strings.Repeat(s, 32) + "-data", Binding: strings.Repeat(s, 64), Seat: "B", Leader: leader}
	}
	c := candidateRecord{Image: image, Deployment: candidateDeployment(q), Offer: hapgprimary.RejoinOffer{Proof: hapgprimary.HandoffEvidence{Previous: old, Current: leader, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: 2, ReplayLSN: 99, FlushLSN: 98}, DeletedAt: 35, Replay: 105, Manifest: w.ManifestSHA256, Standby: volume("a")}, Target: hapgprimary.TargetReceipt{Standby: volume("b"), ContainerID: strings.Repeat("d", 64), Boot: 101, Lease: 32, Created: 41, Replay: 107}}
	c.Target.Standby.Binding = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%v", c.Offer.Manifest, c.Offer.Standby.Binding, c.Target.Standby.Volume, leader))))
	s := TakeoverService{cfg: &TakeoverConfig{replacement: &replacementService{request: q}}, runner: runner}
	if e := s.claimReplacement(c.Offer); e != nil {
		t.Fatal(e)
	}
	if _, _, e := takeoverOwnership(root, q); e == nil {
		t.Fatal("accepted partial import")
	}
	if e := publishCandidate(runner, q, c, 0); e != nil {
		t.Fatal(e)
	}
	if _, _, e := takeoverOwnership(root, q); e == nil {
		t.Fatal("accepted restricted member")
	}
	if e := publishCandidate(runner, q, c, 106); e == nil {
		t.Fatal("replay regression")
	}
	if e := publishCandidate(runner, q, c, 119); e != nil {
		t.Fatal(e)
	}
	q.ID = strings.Repeat("9", 32)
	q.Epoch++
	bound, _, e := takeoverOwnership(root, q)
	if e != nil || bound.Replacement == nil || bound.Replacement.Replay != 119 {
		t.Fatal("re-enrollment", e)
	}
	return q, bound, leader
}

func TestReplacementNextEnrollment(t *testing.T) {
	q, bound, leader := replacementEnrollment(t)
	w, root := q.DCS.Workspace, bound.Root
	dir := filepath.Join(root, ".ha-work-"+w.NodeID)
	other := q
	other.SeedID = strings.Repeat("0", 32)
	if _, _, e := takeoverOwnership(root, other); e == nil {
		t.Fatal("changed deployment")
	}
	writer := q
	writer.Action, writer.Leader, writer.Target = "ready", "B", "B"
	pub, signer, e := ed25519.GenerateKey(nil)
	if e != nil {
		t.Fatal(e)
	}
	cfg := WriterIngressConfig{Switch: writer, Previous: leader, GrantKey: pub, Listen: netip.MustParseAddr("10.0.0.3"), Database: netip.MustParseAddr("10.0.0.4"), Limit: 3}
	parse := func() error {
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = (writerSource{root: root, id: w.NodeID, generation: w.Generation}).parse(raw)
		return err
	}
	if e := parse(); e != nil {
		t.Fatal("matching writer", e)
	}
	cfg.Previous.Lease++
	if parse() == nil {
		t.Fatal("different lease")
	}
	cfg.Previous = leader
	t.Run("survives another promotion", func(t *testing.T) {
		next := leader
		next.Seat, next.Timeline, next.Lease, next.Revision = "C", 4, 51, 56
		request := q
		request.Leader, request.Target = "C", "C"
		if _, _, err := takeoverOwnership(root, request); err == nil {
			t.Fatal("unverified term")
		}
		r, check, err := takeoverReplicaOwnership(root, request)
		if err != nil {
			t.Fatal(err)
		}
		service := TakeoverService{runner: r, check: check, cfg: &TakeoverConfig{Replica: &hapgprimary.RemoteReplicaPeer{Request: request}, DCS: hapgprimary.EtcdVacancyObserver{Previous: next}}}
		const agent = "10.0.0.3:9000"
		if service.CheckLocal(agent, "", root) == nil || service.followValid() {
			t.Fatal("missing writer")
		}
		start := time.Now().UTC().Add(-time.Minute)
		g := hapgprimary.WriterGrant{Strict: true, Generation: w.Generation, Manifest: w.ManifestSHA256, IssuedAt: start, ExpiresAt: start.Add(time.Second), Proof: hapgprimary.HandoffEvidence{Previous: leader, Current: next, OldWriterIsolated: true, Synchronous: true, FlushLSN: 141, ReplayLSN: 141, ReplayTimeline: leader.Timeline}}
		if err := g.Sign(signer); err != nil {
			t.Fatal(err)
		}
		conf := cfg
		conf.Previous, conf.GrantPort, conf.GrantClientSHA256 = next, 9443, strings.Repeat("a", 64)
		conf.GrantHistory = []hapgprimary.WriterGrant{g}
		d := t.TempDir()
		if err := os.Chmod(d, 0700); err != nil {
			t.Fatal(err)
		}
		write := func(name string, b []byte) {
			if err := os.WriteFile(filepath.Join(d, name), b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		keys, err := hapki.Issue(w.Scope, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		defer keys.Clear()
		for _, file := range []string{"server.crt", "server.key", "client-ca.crt"} {
			write("grant-"+file, keys.Members[1].Etcd[file])
		}
		raw, err := json.Marshal(conf)
		if err != nil {
			t.Fatal(err)
		}
		write("writer-ingress.json", raw)
		if err := service.CheckLocal(agent, d, root); err != nil || !service.followValid() {
			t.Fatal("signed chain rejected", err)
		}
		write("writer-ingress.json", append(raw, ' '))
		if service.followValid() {
			t.Fatal("writer enrollment changed")
		}
		conf.GrantHistory[0].Signature[0] ^= 1
		raw, _ = json.Marshal(conf)
		write("writer-ingress.json", raw)
		if service.CheckLocal(agent, d, root) == nil || service.follow != nil {
			t.Fatal("tampered history")
		}
	})
	if e := withCandidate(t.Context(), bound, q, func() error {
		return os.WriteFile(filepath.Join(dir, w.ID+".replacement-ready"), make([]byte, 40), 0600)
	}); e == nil {
		t.Fatal("mid-observation receipt corruption")
	}
	if parse() == nil {
		t.Fatal("writer accepted damaged receipt")
	}
}
