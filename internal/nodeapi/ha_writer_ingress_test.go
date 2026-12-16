package nodeapi

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/hapgprimary"
)

func TestAgentWriterIngress(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	defer l.Close()
	dir, root := t.TempDir(), t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	image := "sha256:" + strings.Repeat("a", 64)
	t.Setenv("NODE_HA_ETCD_IMAGE", image)
	t.Setenv("NODE_HA_STANDBY_IMAGE", image)
	id := strings.Repeat("1", 32)
	w := contracts.HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64),
		Seat: "B", NodeID: "b", Generation: 2, Action: "check", Replication: "strict_sync", MaxConnections: 80,
		Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: port}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: strings.Repeat("3", 32), ServerID: id, Scope: w.Scope, ManifestSHA256: w.ManifestSHA256, Seat: w.Seat, NodeID: w.NodeID, Generation: 2, Action: "check", SHA256: strings.Repeat("d", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	dcs := contracts.HADCSRequest{ID: strings.Repeat("4", 32), Action: "check", Workspace: w, Trust: trust}
	q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: strings.Repeat("5", 32), StandbyID: strings.Repeat("7", 32), SeedID: strings.Repeat("6", 32), SystemID: "18446744073709551612", DCS: dcs, Action: "ready", Leader: "B", Target: "B"}
	cfg := WriterIngressConfig{Switch: q, Previous: hapgprimary.LeaderTerm{Scope: w.Scope, SystemID: q.SystemID, Seat: "B", Cluster: 9, Revision: 12, Lease: 32, Timeline: 3}, Listen: netip.MustParseAddr("127.0.0.1"), Database: netip.MustParseAddr("172.20.0.5"), Limit: 4}
	write := func(c WriterIngressConfig) {
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "writer-ingress.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*WriterIngressConfig){
		func(c *WriterIngressConfig) { c.Listen = netip.MustParseAddr("0.0.0.0") },
		func(c *WriterIngressConfig) { c.Database = netip.MustParseAddr("1.2.3.4") },
		func(c *WriterIngressConfig) { c.Limit = 81 },
		func(c *WriterIngressConfig) { c.Previous.Seat = "A" },
	} {
		bad := cfg
		change(&bad)
		write(bad)
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("unsafe address, limit or term")
		}
	}
	write(cfg)
	if err := CheckWriterIngress(dir, root, "b", 2); err != nil {
		t.Fatal("fresh read-only check", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatal("preflight created writer history")
	}
	if err := CheckWriterIngress(dir, root, "b", 3); err == nil {
		t.Fatal("wrong generation in preflight")
	}
	if _, err := LoadWriterIngress(dir, root, "b", 3); err == nil {
		t.Fatal("wrong generation")
	}
	s, err := LoadWriterIngress(dir, root, "b", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Start() == nil {
		t.Fatal("occupied listener")
	}
	l.Close()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if s.Start() == nil {
		t.Fatal("duplicate start")
	}
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	_, err = conn.Read(make([]byte, 1))
	if err == nil || os.IsTimeout(err) {
		t.Fatal("session survived missing ownership pins")
	}
	s.Close()
	if s.Start() == nil {
		t.Fatal("reused closed ingress")
	}
	again, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()

	t.Run("remote signed standby", func(t *testing.T) { testGrantReceiver(t, cfg, root) })
	t.Run("signed standby grants", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		key, signer, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		standby := cfg
		standby.GrantKey = key
		standby.Previous.Seat = "A"
		raw, _ := json.Marshal(standby)
		if err = os.WriteFile(filepath.Join(dir, "writer-ingress.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		agent, err := ResumeWriterIngress(dir, root, "b", 2)
		if err != nil {
			t.Fatal(err)
		}
		h, err := agent.acquire()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = agent.initial.arm(h); err == nil {
			t.Fatal("missing grant")
		}
		current := cfg.Previous
		current.Timeline++
		current.Revision++
		current.Lease++
		g := hapgprimary.WriterGrant{Proof: hapgprimary.HandoffEvidence{Previous: standby.Previous, Current: current, OldWriterIsolated: true, ReplayTimeline: standby.Previous.Timeline, ReplayLSN: 45, FlushLSN: 45, Synchronous: true}, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true}
		send := func(v hapgprimary.WriterGrant) {
			t.Helper()
			v.IssuedAt = time.Now().UTC()
			v.ExpiresAt = v.IssuedAt.Add(9 * time.Second)
			if err := v.Sign(signer); err != nil {
				t.Fatal(err)
			}
			if err := hapgprimary.WriterGrantDirectory(dir, key)(t.Context(), v); err != nil {
				t.Fatal(err)
			}
		}
		for _, bad := range []func(*hapgprimary.WriterGrant){
			func(v *hapgprimary.WriterGrant) { v.Manifest = strings.Repeat("f", 64) },
			func(v *hapgprimary.WriterGrant) { v.Generation++ },
			func(v *hapgprimary.WriterGrant) { v.Strict = false },
			func(v *hapgprimary.WriterGrant) { v.Proof.Current.Seat = "C" },
			func(v *hapgprimary.WriterGrant) { v.Proof.Previous.Lease += 3 },
		} {
			v := g
			bad(&v)
			send(v)
			if _, err = agent.initial.arm(h); err == nil {
				t.Fatal("accepted misbound grant")
			}
		}
		h.close()
		if err := agent.Start(); err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		if c, e := net.DialTimeout("tcp", addr, time.Second); e == nil {
			c.Close()
			t.Fatal("listening before grant")
		}
		send(g)
		deadline := time.Now().Add(5 * time.Second)
		for {
			c, e := net.DialTimeout("tcp", addr, time.Second)
			if e == nil {
				c.SetDeadline(time.Now().Add(time.Second))
				_, e = c.Read(make([]byte, 1))
				c.Close()
				if e == nil || os.IsTimeout(e) {
					t.Fatal("missing local ownership admitted a session")
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("did not activate after grant", e)
			}
			time.Sleep(20 * time.Millisecond)
		}
		agent.Close()
		resumed, err := ResumeWriterIngress(dir, root, "b", 2)
		if err != nil {
			t.Fatal(err)
		}
		h, err = resumed.acquire()
		if err != nil {
			t.Fatal(err)
		}
		send(g)
		if _, err = resumed.initial.arm(h); err != nil {
			t.Fatal("renewal rejected", err)
		}
		g.Proof.Current.Revision++
		g.Proof.Current.Lease++
		send(g)
		if _, err = resumed.initial.arm(h); err == nil {
			t.Fatal("changed successor accepted after restart")
		}
		h.close()
		// The old B journal accepted A->B. B can be a candidate again
		// after B->C only with both archived signatures.
		archive := func(from, to hapgprimary.LeaderTerm) hapgprimary.WriterGrant {
			v := g
			v.Proof.Previous, v.Proof.Current, v.Proof.ReplayTimeline = from, to, from.Timeline
			v.IssuedAt = time.Now().UTC().Add(-time.Minute)
			v.ExpiresAt = v.IssuedAt.Add(time.Second)
			if err := v.Sign(signer); err != nil {
				t.Fatal(err)
			}
			return v
		}
		third := current
		third.Seat = "C"
		third.Timeline++
		third.Revision++
		third.Lease++
		next := standby
		next.Previous = third
		next.Switch.Epoch++
		next.Switch.ID = strings.Repeat("9", 32)
		put := func(c WriterIngressConfig) {
			t.Helper()
			b, e := json.Marshal(c)
			if e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(filepath.Join(dir, "writer-ingress.json"), b, 0600); e != nil {
				t.Fatal(e)
			}
		}
		reject := func() {
			t.Helper()
			if CheckWriterIngress(dir, root, "b", 2) == nil {
				t.Fatal("invalid history accepted")
			}
		}
		next.GrantHistory = []hapgprimary.WriterGrant{archive(current, third)}
		put(next)
		reject()
		fork := current
		fork.Lease += 10
		next.GrantHistory = []hapgprimary.WriterGrant{archive(standby.Previous, fork), archive(fork, third)}
		put(next)
		reject()
		next.GrantHistory = []hapgprimary.WriterGrant{archive(standby.Previous, current), archive(current, third)}
		next.GrantHistory[1].Signature[0] ^= 1
		put(next)
		reject()
		next.GrantHistory[1].Signature[0] ^= 1
		put(next)
		if e := CheckWriterIngress(dir, root, "b", 2); e != nil {
			t.Fatal(e)
		}
		rotated, e := ResumeWriterIngress(dir, root, "b", 2)
		if e != nil {
			t.Fatal(e)
		}
		lock, e := rotated.acquire()
		if e != nil {
			t.Fatal(e)
		}
		if _, e = rotated.initial.arm(lock); e == nil {
			t.Fatal("old grant reopened writer")
		}
		fourth := third
		fourth.Seat = "B"
		fourth.Timeline++
		fourth.Revision++
		fourth.Lease++
		send(archive(third, fourth))
		if _, e = rotated.initial.arm(lock); e != nil {
			t.Fatal("new grant rejected", e)
		}
		verify := func(_ context.Context, _ *writerPin, term hapgprimary.LeaderTerm) error {
			if term != fourth {
				t.Fatal("unexpected recovery term")
			}
			return nil
		}
		if _, e := rotated.confirmation(t.Context(), func(context.Context, *writerPin, hapgprimary.LeaderTerm) error { return hapgprimary.ErrCandidate }); e == nil {
			t.Fatal("unconfirmed replicas accepted")
		}
		auto, e := rotated.confirmation(t.Context(), verify)
		if e != nil {
			t.Fatal("recovery proposal", e)
		}
		var derived WriterIngressConfig
		if json.Unmarshal(auto, &derived) != nil || derived.Previous != fourth || derived.Handoff == nil || *derived.Handoff != archive(third, fourth).Proof || derived.GrantKey != nil || derived.Switch.Epoch <= next.Switch.Epoch {
			t.Fatal("wrong recovery proposal")
		}
		if _, e := rotated.initial.arm(lock); e != nil {
			t.Fatal("proposal disturbed live authorization", e)
		}
		if e := os.WriteFile(filepath.Join(dir, writerHistory, rotated.initial.archiveName()), []byte("{}"), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := rotated.confirmation(t.Context(), verify); e == nil {
			t.Fatal("tampered archive accepted")
		}
		put(standby)
		reject()
		// Require the accepted proof, not merely another valid handoff.
		local := next
		local.GrantHistory = nil
		local.GrantKey = nil
		local.Switch.Epoch++
		local.Switch.ID = strings.Repeat("a", 32)
		local.Previous = fourth
		proof := archive(third, fourth).Proof
		local.Handoff = &proof
		proof.ReplayLSN++
		proof.FlushLSN++
		put(local)
		reject()
		proof.ReplayLSN--
		proof.FlushLSN--
		put(local)
		if e := CheckWriterConfirmation(dir, root, "b", 2); e != nil {
			t.Fatal("local confirmation failed", e)
		}
		lock.close()
		confirmed, e := ResumeWriterIngress(dir, root, "b", 2)
		if e != nil || confirmed.initial.arm != nil || confirmed.initial.gate == nil {
			t.Fatal("failed to pin recovered writer", e)
		}
		put(next)
		reject()
		// A previously confirmed local leader can return as a replica.
		fifth := fourth
		fifth.Seat = "A"
		fifth.Lease++
		fifth.Revision++
		fifth.Timeline++
		next.Switch.ID = strings.Repeat("b", 32)
		next.Switch.Epoch = local.Switch.Epoch + 1
		next.GrantHistory = []hapgprimary.WriterGrant{archive(fourth, fifth)}
		next.Previous = fifth
		put(next)
		if _, e = ResumeWriterIngress(dir, root, "b", 2); e != nil {
			t.Fatal("confirmed writer could not rejoin", e)
		}
		put(local)
		reject()
	})
	t.Run("local handoff", func(t *testing.T) {
		fresh, err := LoadWriterIngress(dir, root, "b", 2)
		if err != nil {
			t.Fatal(err)
		}
		next := cfg
		next.Switch.ID = strings.Repeat("9", 32)
		next.Switch.Epoch++
		next.Previous.Revision += 2
		next.Previous.Timeline += 2
		next.Previous.Lease += 2
		other := cfg.Previous
		other.Seat = "A"
		other.Revision++
		other.Timeline++
		other.Lease++
		next.Handoff = &hapgprimary.HandoffEvidence{Previous: other, Current: next.Previous, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: other.Timeline, FlushLSN: 99, ReplayLSN: 99}
		t.Run("terminal exit burns unchanged pin and restart waits for successor", func(t *testing.T) {
			state := t.TempDir()
			if err := os.Chmod(state, 0700); err != nil {
				t.Fatal(err)
			}
			publish := func(c WriterIngressConfig) {
				t.Helper()
				b, e := json.Marshal(c)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(state, "writer-ingress.json"), b, 0600); e != nil {
					t.Fatal(e)
				}
			}
			publish(cfg)
			agent, e := ResumeWriterIngress(state, root, "b", 2)
			if e != nil {
				t.Fatal(e)
			}
			h, e := agent.acquire()
			if e != nil {
				t.Fatal(e)
			}
			listener, e := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(agent.initial.address))
			if e != nil {
				h.close()
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); defer h.close(); agent.supervise(ctx, listener, nil, h) }()
			// Simulate terminal exit without any file-change tick.
			listener.Close()
			for {
				if _, e := os.Stat(filepath.Join(state, writerHistory, "revoked")); e == nil {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("unchanged pin was not revoked")
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
			<-done
			if _, e = LoadWriterIngress(state, root, "b", 2); e == nil {
				t.Fatal("reopened burned pin")
			}
			if CheckWriterIngress(state, root, "b", 2) == nil {
				t.Fatal("installer accepted burned pin")
			}
			idle, e := ResumeWriterIngress(state, root, "b", 2)
			if e != nil {
				t.Fatal(e)
			}
			if e = idle.Start(); e != nil {
				t.Fatal(e)
			}
			defer idle.Close()
			if c, e := net.DialTimeout("tcp", addr, time.Second); e == nil {
				c.Close()
				t.Fatal("revoked Agent bound a listener")
			}
			publish(next)
			deadline := time.Now().Add(5 * time.Second)
			for {
				c, e := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if e == nil {
					defer c.Close()
					c.SetDeadline(time.Now().Add(time.Second))
					if _, e = c.Read(make([]byte, 1)); e == nil || os.IsTimeout(e) {
						t.Fatal("unconfirmed successor admitted session")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("new authorized pin was not bound")
				}
				time.Sleep(15 * time.Millisecond)
			}
			idle.Close()
			if _, e = LoadWriterIngress(state, root, "b", 2); e != nil {
				t.Fatal("normal shutdown revoked current pin", e)
			}
		})
		for name, change := range map[string]func(*WriterIngressConfig){
			"proof absent":  func(c *WriterIngressConfig) { c.Handoff = nil },
			"unfenced":      func(c *WriterIngressConfig) { c.Handoff.OldWriterIsolated = false },
			"behind":        func(c *WriterIngressConfig) { c.Handoff.ReplayLSN-- },
			"wrong current": func(c *WriterIngressConfig) { c.Handoff.Current.Lease++ },
			"stale":         func(c *WriterIngressConfig) { c.Handoff.Previous.Revision-- },
			"replay":        func(c *WriterIngressConfig) { c.Switch.Epoch-- },
			"retarget":      func(c *WriterIngressConfig) { c.Database = netip.MustParseAddr("172.20.0.6") },
			"changed cluster": func(c *WriterIngressConfig) {
				c.Handoff.Previous.Cluster++
				c.Handoff.Current.Cluster++
				c.Previous.Cluster++
			},
		} {
			bad := next
			h := *bad.Handoff
			bad.Handoff = &h
			change(&bad)
			b, err := json.Marshal(bad)
			if err != nil {
				t.Fatal(err)
			}
			if candidate, err := fresh.parse(b); err == nil && candidate.follows(fresh.initial) {
				t.Errorf("accepted %s", name)
			}
		}
		l, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(fresh.initial.address))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		ticks := make(chan time.Time)
		done := make(chan struct{})
		history, err := fresh.acquire()
		if err != nil {
			t.Fatal(err)
		}
		go func() { defer close(done); defer history.close(); fresh.supervise(ctx, l, ticks, history) }()
		defer func() { cancel(); <-done }()
		check := func(wantBound bool) {
			t.Helper()
			for range 2 {
				select {
				case ticks <- time.Now():
				case <-ctx.Done():
					t.Fatal("supervisor stalled")
				}
			}
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if (err == nil) != wantBound {
				t.Fatalf("bound=%v want %v: %v", err == nil, wantBound, err)
			}
			if err == nil {
				defer c.Close()
				c.SetDeadline(time.Now().Add(time.Second))
				if _, err := c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
					t.Fatal("accepted session without live ownership checks")
				}
			}
		}
		check(true)
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("second Agent acquired live history")
		}
		if err := CheckWriterIngress(dir, root, "b", 2); err != nil {
			t.Fatal("read-only check blocked by live Agent", err)
		}
		unproven := next
		unproven.Handoff = nil
		write(unproven)
		check(false)
		write(cfg)
		check(false)
		write(next)
		check(true)
		write(cfg)
		check(false)
		write(next)
		check(false)
		cancel()
		<-done
		for _, replay := range []WriterIngressConfig{cfg, next} {
			write(replay)
			if err := CheckWriterIngress(dir, root, "b", 2); err == nil {
				t.Fatal("preflight accepted revoked authorization")
			}
			if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
				t.Fatal("restarted a revoked authorization")
			}
		}
		advance := func(old WriterIngressConfig) WriterIngressConfig {
			c := old
			c.Switch.ID = strings.Repeat("a", 32)
			c.Switch.Epoch++
			c.Previous.Revision += 2
			c.Previous.Timeline += 2
			c.Previous.Lease += 2
			h := *old.Handoff
			h.Previous = old.Previous
			h.Previous.Seat = "A"
			h.Previous.Revision++
			h.Previous.Timeline++
			h.Previous.Lease++
			h.Current = c.Previous
			h.ReplayTimeline = h.Previous.Timeline
			c.Handoff = &h
			return c
		}
		newer := advance(next)
		write(newer)
		if err := CheckWriterIngress(dir, root, "b", 2); err != nil {
			t.Fatal("handoff rejected in preflight", err)
		}
		if _, err := os.Stat(filepath.Join(dir, writerHistory, "revoked")); err != nil {
			t.Fatal("preflight published a new authorization", err)
		}
		for range 2 {
			instance, err := LoadWriterIngress(dir, root, "b", 2)
			if err != nil {
				t.Fatal("authorized restart", err)
			}
			if err := instance.Start(); err != nil {
				t.Fatal(err)
			}
			instance.Close()
		}
		if err := os.Rename(filepath.Join(dir, "writer-ingress.json"), filepath.Join(dir, "offline")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("missing config accepted")
		}
		write(newer)
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("restored offline authorization")
		}
		last := advance(newer)
		last.Switch.ID = strings.Repeat("f", 32)
		write(last)
		if _, err := LoadWriterIngress(dir, root, "b", 2); err != nil {
			t.Fatal("valid recovery", err)
		}
		journal := filepath.Join(dir, writerHistory)
		path := filepath.Join(journal, "current")
		if err := os.WriteFile(path, []byte("truncated"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("accepted corrupt record")
		}
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("accepted missing record")
		}
		if err := os.Rename(journal, journal+".old"); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWriterIngress(dir, root, "b", 2); err == nil {
			t.Fatal("history reset after lost directory")
		}
	})
}
