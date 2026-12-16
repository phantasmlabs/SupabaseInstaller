package nodes

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/ports"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

func newService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "nodes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, cipher, 8100, 8199)
	// A test must never connect to a real private address.
	s.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unreachable") }
	return s
}

type host int

func (h host) HostResources(context.Context, string) (contracts.HostResources, error) {
	return contracts.HostResources{CPUCores: int(h), CollectedAt: time.Now()}, nil
}
func (h host) HostPortAvailable(_ context.Context, port int) (bool, error) {
	return port != 8100+int(h), nil
}

type agent struct {
	id, address string
	generation  int64
	pair        nodeidentity.KeyPair
	grant       nodeidentity.Grant
}

func enroll(t *testing.T, s *Service, id, address string, old int64) agent {
	t.Helper()
	pair, err := nodeidentity.NewAgent(id, address, s.now())
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := nodeidentity.Fingerprint(pair.Certificate)
	var inv Invitation
	if old > 0 {
		inv, err = s.Rotate(t.Context(), id, old, fingerprint)
	} else {
		inv, err = s.Invite(t.Context(), Registration{ID: id, Address: address, FailureDomain: "zone-" + id, Fingerprint: fingerprint})
	}
	if err != nil {
		t.Fatal(err)
	}
	e, err := pair.Enroll(id, inv.Generation, inv.Token)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := s.Enroll(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	return agent{id, address, inv.Generation, pair, grant}
}

func (a agent) serve(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	cfg, err := nodeidentity.PeerTLS(a.id, a.address, a.generation, a.pair, a.grant.ManagerCertificate, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = cfg
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func (a agent) handler(cores int) http.Handler {
	return nodeapi.NewHandler(a.id, a.generation, host(cores), "/projects")
}

func routeTo(s *Service, endpoints map[string]*httptest.Server) {
	s.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		server := endpoints[address]
		if server == nil {
			return nil, errors.New("no route")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
}

func TestTwoAgentsMutualTLSOfflineAndRotation(t *testing.T) {
	s := newService(t)
	ctx := t.Context()
	a := enroll(t, s, "node-a", "10.1.0.2:9443", 0)
	b := enroll(t, s, "node-b", "10.2.0.2:9443", 0)
	sa, sb := a.serve(t, a.handler(2)), b.serve(t, b.handler(4))
	endpoints := map[string]*httptest.Server{a.address: sa, b.address: sb}
	routeTo(s, endpoints)
	s.poll(ctx, false)
	statuses, err := s.List(ctx)
	if err != nil || len(statuses) != 2 || !statuses[0].Online || !statuses[1].Online || len(statuses[0].Capabilities) != 2 {
		t.Fatalf("status %v %v", statuses, err)
	}
	for _, n := range []agent{a, b} {
		cores := 2
		if n.id == b.id {
			cores = 4
		}
		resources, err := s.Resources(ctx, n.id, 1)
		if err != nil || resources.CPUCores != cores {
			t.Fatalf("resources for %s: %+v %v", n.id, resources, err)
		}
		probe := s.PortProbe(n.id, 1)
		if available, err := probe.AvailableContext(ctx, 8100+cores); err != nil || available {
			t.Fatalf("busy %v %v", available, err)
		}
		if _, err := probe.AvailableContext(ctx, 7999); !errors.Is(err, ErrInvalid) {
			t.Fatal("outside of allocation range")
		}
		// A healthy read-only peer must never acquire a project client.
		d := contracts.LocalDeployment()
		d.NodeID = n.id
		if _, err := s.Runtime(ctx, store.Target{Deployment: d, Slug: "test", NodeGeneration: 1}, ""); !errors.Is(err, contracts.ErrDeploymentUnavailable) {
			t.Fatalf("read-only peer accepted for project runtime: %v", err)
		}
		project := contracts.Project{ID: n.id, Name: n.id, Slug: n.id, Domain: n.id + ".test", SiteURL: "https://example.com", Status: contracts.ProjectStatusDraft, Health: contracts.HealthUnknown, SupabaseVersion: "self-hosted/v0.8.0", Preset: contracts.PresetLightweight}
		if err := s.db.CreateProject(ctx, project, contracts.ProjectConfiguration{General: contracts.GeneralConfig{Domain: project.Domain, SiteURL: project.SiteURL, SupabaseVersion: project.SupabaseVersion}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.DB().Exec("UPDATE project_deployments SET node_id=? WHERE project_id=?", n.id, n.id); err != nil {
			t.Fatal(err)
		}
		reserved, err := ports.NewNodeAllocator(s.db, 8100, 8100, n.id, probe).ReserveMany(ctx, n.id, []ports.Kind{ports.KindAPI})
		if err != nil || reserved[ports.KindAPI] != 8100 {
			t.Fatalf("bound allocator: %v %v", reserved, err)
		}
	}
	endpoints[a.address] = sb
	if err := s.Heartbeat(ctx, a.id, 1); err == nil {
		t.Fatal("accepted a different Agent")
	}
	endpoints[a.address] = sa
	sa.Close()
	if free, err := s.PortProbe(a.id, 1).AvailableContext(ctx, 8100); err == nil || free {
		t.Fatal("offline port treated as available")
	}
	now := time.Now().Add(freshness)
	s.now = func() time.Time { return now }
	s.poll(ctx, false)
	statuses, err = s.List(ctx)
	if err != nil || statuses[0].Online || !statuses[1].Online {
		t.Fatalf("offline status: %+v %v", statuses, err)
	}
	s.now = time.Now
	old := s.PortProbe(b.id, 1)
	b2 := enroll(t, s, b.id, b.address, 1)
	if err := s.Heartbeat(ctx, b.id, 2); err == nil {
		t.Fatal("old Agent served the next generation")
	}
	endpoints[b.address] = b2.serve(t, b2.handler(8))
	if err := s.Heartbeat(ctx, b.id, 2); err != nil {
		t.Fatal(err)
	}
	if free, err := old.AvailableContext(ctx, 8101); err == nil || free {
		t.Fatal("old probe followed rotation")
	}
	if err := s.Revoke(ctx, b.id, 1); !errors.Is(err, store.ErrNodeConflict) {
		t.Fatal("stale revoke")
	}
	if err := s.Revoke(ctx, b.id, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, b.id, 2); err == nil {
		t.Fatal("revoked node answered heartbeat")
	}
}

func TestAgentRejectsMissingOrUntrustedManagerAndProjectAPI(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.0.2:9443", 0)
	server := a.serve(t, a.handler(1))
	n, err := s.db.GetNode(t.Context(), a.id)
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.cipher.Decrypt("node:"+a.id, credentialKind(1), n.Credential)
	if err != nil {
		t.Fatal(err)
	}
	var manager nodeidentity.KeyPair
	if err = json.Unmarshal(data, &manager); err != nil {
		t.Fatal(err)
	}
	other, err := nodeidentity.NewManager(a.id, 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		pair      nodeidentity.KeyPair
		anonymous bool
		path      string
		want      int
	}{
		{manager, true, nodeidentity.HeartbeatPath, 0}, {other, false, nodeidentity.HeartbeatPath, 0},
		{manager, false, "/internal/v1/projects/test", 404}, {manager, false, nodeidentity.HeartbeatPath, 200},
	} {
		cfg, err := nodeidentity.PeerTLS(a.id, a.address, 1, test.pair, a.pair.Certificate, false, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if test.anonymous {
			cfg.Certificates = nil
		}
		if cfg.MinVersion != tls.VersionTLS13 || cfg.InsecureSkipVerify {
			t.Fatal("unexpected TLS options")
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}, Timeout: time.Second}
		resp, err := client.Get(server.URL + test.path)
		if err != nil {
			if test.want == 0 {
				continue
			}
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != test.want {
			t.Fatalf("%s: got %d, want %d", test.path, resp.StatusCode, test.want)
		}
	}
}

func TestRevocationFencesInflightReply(t *testing.T) {
	for _, action := range []string{"heartbeat", "resources", "port"} {
		t.Run(action, func(t *testing.T) {
			s := newService(t)
			ctx := t.Context()
			a := enroll(t, s, "node-a", "10.1.0.2:9443", 0)
			started, release := make(chan struct{}), make(chan struct{})
			server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-release:
					a.handler(1).ServeHTTP(w, r)
				case <-r.Context().Done():
				}
			}))
			routeTo(s, map[string]*httptest.Server{a.address: server})
			done := make(chan error, 1)
			go func() {
				var err error
				switch action {
				case "heartbeat":
					err = s.Heartbeat(ctx, a.id, 1)
				case "resources":
					_, err = s.Resources(ctx, a.id, 1)
				case "port":
					_, err = s.PortProbe(a.id, 1).AvailableContext(ctx, 8100)
				}
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("request failed before reaching Agent: %v", err)
			}
			err := s.Revoke(ctx, a.id, 1)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			if err = <-done; !errors.Is(err, store.ErrNodeUnavailable) {
				t.Fatalf("accepted late response: %v", err)
			}
			n, err := s.db.GetNode(ctx, a.id)
			if err != nil || n.State != "revoked" || !n.LastSeen.IsZero() || len(n.Capabilities) != 0 || len(n.Credential.Ciphertext) != 0 {
				t.Fatal("revocation was lost")
			}
		})
	}
}

func TestBlockedNodeDoesNotBlockHealthyNodeOrInventory(t *testing.T) {
	s := newService(t)
	ctx := t.Context()
	a := enroll(t, s, "a", "10.1.0.2:9443", 0)
	b := enroll(t, s, "b", "10.2.0.2:9443", 0)
	started := make(chan struct{})
	sa := a.serve(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	sb := b.serve(t, b.handler(4))
	routeTo(s, map[string]*httptest.Server{a.address: sa, b.address: sb})
	s.timeout = 750 * time.Millisecond
	done := make(chan struct{})
	go func() { s.poll(ctx, false); close(done) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("poll missed blocked Agent")
	}
	for {
		list, err := s.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if list[1].Online && !list[0].Online {
			break
		}
		select {
		case <-done:
			t.Fatal("healthy agent waiting for blocked peer")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("missed independent timeout")
	}
}

func TestTokenBoundToKeyAddressGenerationAndTime(t *testing.T) {
	s := newService(t)
	ctx := t.Context()
	now := time.Now()
	s.now = func() time.Time { return now }
	const id, address = "agent", "10.0.0.2:9443"
	key, err := nodeidentity.NewAgent(id, address, now)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := s.Invite(ctx, Registration{ID: id, Address: address, FailureDomain: "zone", Fingerprint: nodeidentity.Fingerprint(key.Certificate)})
	if err != nil {
		t.Fatal(err)
	}
	e, err := key.Enroll(id, 1, inv.Token)
	if err != nil {
		t.Fatal(err)
	}
	if e.Verify("10.0.0.3:9443", nodeidentity.Fingerprint(key.Certificate), now) == nil {
		t.Fatal("wrong IP")
	}
	if e.Verify("10.0.0.2:9444", nodeidentity.Fingerprint(key.Certificate), now) == nil {
		t.Fatal("wrong port")
	}
	wrong, _ := nodeidentity.NewToken(id, 1)
	forged, _ := key.Enroll(id, 1, wrong)
	if _, err = s.Enroll(ctx, forged); err == nil {
		t.Fatal("valid proof over wrong token")
	}
	inv2, err := s.Rotate(ctx, id, 1, nodeidentity.Fingerprint(key.Certificate))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Enroll(ctx, e); err == nil {
		t.Fatal("old invitation accepted")
	}
	current, _ := key.Enroll(id, 2, inv2.Token)
	now = inv2.ExpiresAt
	if _, err = s.Enroll(ctx, current); err == nil {
		t.Fatal("expired invitation accepted")
	}
	status, err := s.List(ctx)
	if err != nil || len(status) != 1 || status[0].State != "expired" {
		t.Fatalf("expiry status %v %v", status, err)
	}
}

func TestHandshakeTimeoutClosesSilentConnection(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "agent", "10.0.0.2:9443", 0)
	s.timeout = 100 * time.Millisecond
	closed := make(chan error, 1)
	s.dial = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			_, err := io.Copy(io.Discard, peer)
			closed <- err
		}()
		return client, nil
	}
	if err := s.Heartbeat(t.Context(), a.id, 1); err == nil {
		t.Fatal("silent endpoint accepted")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("abandoned TLS handshake kept the socket open")
	}
}

func TestRecoverySweepCannotStarveHealthyHeartbeats(t *testing.T) {
	s := newService(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := 1; i <= 10; i++ {
		enroll(t, s, fmt.Sprintf("lost-%02d", i), fmt.Sprintf("10.0.0.%d:9443", i), 0)
	}
	live := enroll(t, s, "z-live", "10.0.0.20:9443", 0)
	if err := s.db.RecordNodeHeartbeat(ctx, live.id, 1, time.Now().Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	activeTime := time.Now().Add(2 * time.Second)
	s.now = func() time.Time { return activeTime }
	server := live.serve(t, live.handler(2))
	blocked := make(chan struct{}, 10)
	s.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == live.address {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		blocked <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.After(2 * time.Second)
	for range 8 {
		select {
		case <-blocked:
		case <-deadline:
			t.Fatal("background sweep did not start")
		}
	}
	for {
		n, err := s.db.GetNode(ctx, live.id)
		if err != nil {
			t.Fatal(err)
		}
		if n.LastSeen.Equal(activeTime) {
			break
		}
		select {
		case <-time.After(time.Millisecond):
		case <-deadline:
			t.Fatal("offline nodes starved an online node")
		}
	}
}
