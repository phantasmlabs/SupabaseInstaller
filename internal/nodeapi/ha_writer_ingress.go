package nodeapi

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json/v2"
	"net"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
	"supabase-manager/internal/hadcs"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
	"supabase-manager/internal/nodeidentity"
)

// WriterIngressConfig is local-only. Never accept this file from an RPC.
// The previous term must be independently confirmed and persisted by the
// operator. Hot replacement additionally requires an explicit fencing and
// replay attestation. Neither a new lease nor a promotion is sufficient.
type WriterIngressConfig struct {
	// GrantKey arms a foreign Previous term. Wait for a signed local successor
	// without accepting any address, role or deployment configuration from it.
	// HistoryKey only verifies prior terms retained after local confirmation.
	// It cannot arm the receiver or authorize a live grant.
	HistoryKey        ed25519.PublicKey            `json:"historyKey,omitempty"`
	GrantHistory      []hapgprimary.WriterGrant    `json:"grantHistory,omitempty"`
	GrantPort         uint16                       `json:"grantPort,omitempty"`
	GrantClientSHA256 string                       `json:"grantClientSHA256,omitempty"`
	GrantKey          ed25519.PublicKey            `json:"grantKey,omitempty"`
	Switch            contracts.HASwitchRequest    `json:"switch"`
	Previous          hapgprimary.LeaderTerm       `json:"previous"`
	Handoff           *hapgprimary.HandoffEvidence `json:"handoff,omitempty"`
	Listen            netip.Addr                   `json:"listen"`
	Database          netip.Addr                   `json:"database"`
	Limit             int                          `json:"limit"`
}

type writerSource struct {
	dir, root, id string
	generation    int64
}

type writerPin struct {
	replacement *hapgprimary.TargetReceipt
	relays      []storageRoute
	excluded    []netip.Addr
	cfg         WriterIngressConfig
	hash        [sha256.Size]byte
	address     netip.AddrPort
	target      hapgprimary.WriterTarget
	limit       int
	gate        *hapgprimary.WriterGate
	receiver    *hapgprimary.WriterGrantPeer
	arm         func(*writerHistoryLock) (*hapgprimary.WriterGate, error)
}

type WriterIngress struct {
	writerSource
	initial     *writerPin
	waitRevoked bool
	mu          sync.Mutex
	stopped     bool
	cancel      context.CancelFunc
	done        chan struct{}
}

func readWriterConfig(dir string) ([]byte, error) {
	fd, err := haagentfs.OpenRoot(dir)
	if err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&07777 != 0700 || int(st.Uid) != os.Geteuid() {
		return nil, hapgprimary.ErrWriterIngress
	}
	return haagentfs.ReadFile(fd, "writer-ingress.json", 16<<10)
}

func LoadWriterIngress(dir, root, id string, generation int64) (*WriterIngress, error) {
	return (writerSource{dir, root, id, generation}).load(false)
}

// ResumeWriterIngress keeps the authenticated Agent available after a
// terminal lease change. A revoked pin can only wait for a proven successor.
// Installation checks and LoadWriterIngress still reject that pin.
func ResumeWriterIngress(dir, root, id string, generation int64) (*WriterIngress, error) {
	return (writerSource{dir, root, id, generation}).load(true)
}

func (src writerSource) load(waitRevoked bool) (*WriterIngress, error) {
	h, err := src.acquireForAgent(waitRevoked)
	if err != nil {
		return nil, err
	}
	defer h.close()
	return &WriterIngress{writerSource: src, initial: h.pin, waitRevoked: waitRevoked}, nil
}

func (src writerSource) parse(raw []byte) (*writerPin, error) {
	dir, root, id, generation := src.dir, src.root, src.id, src.generation
	var cfg WriterIngressConfig
	if json.Unmarshal(raw, &cfg, json.RejectUnknownMembers(true)) != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	hash := sha256.Sum256(raw)
	q := cfg.Switch
	d := q.DCS
	w := d.Workspace
	if !q.ValidAt(time.Now()) || w.NodeID != id || w.Generation != generation || !cfg.Listen.IsValid() || cfg.Listen.Zone() != "" || cfg.Listen.Is4In6() || !(cfg.Listen.IsPrivate() || cfg.Listen.IsLoopback()) || cfg.Limit < 1 || cfg.Limit > w.MaxConnections {
		return nil, hapgprimary.ErrWriterIngress
	}
	if (cfg.GrantHistory != nil || cfg.HistoryKey != nil) && !cfg.validGrantHistory() {
		return nil, hapgprimary.ErrWriterIngress
	}
	if proof := cfg.Handoff; proof != nil && (proof.Current != cfg.Previous || proof.Current == proof.Previous || proof.Current.ValidateHandoff(proof.Previous, proof, w.Replication == "strict_sync") != nil) {
		return nil, hapgprimary.ErrWriterIngress
	}
	port := w.Placements[w.Seat[0]-'A'].WriterPort
	if port < 1024 || port > 65535 || cfg.Listen == cfg.Database && port == 5432 {
		return nil, hapgprimary.ErrWriterIngress
	}
	etcdImage := os.Getenv("NODE_HA_ETCD_IMAGE")
	etcd, ok := strings.CutPrefix(etcdImage, "sha256:")
	if !ok || !nodeidentity.ValidFingerprint(etcd) {
		return nil, hapgprimary.ErrWriterIngress
	}
	r := hapgprimary.Runner{Root: root, Image: os.Getenv("NODE_HA_STANDBY_IMAGE")}
	pin := contracts.HAStandbyRequest{ID: q.StandbyID, PrimaryID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: d, Action: "check"}
	if w.Seat == "A" {
		r.SeedImage = os.Getenv("NODE_HA_SEED_IMAGE")
		if r.Image != os.Getenv("NODE_HA_PRIMARY_IMAGE") || r.SeedImage == "" {
			return nil, hapgprimary.ErrWriterIngress
		}
		pin.Action = "export"
	}
	anchor := cfg.Previous
	if cfg.Handoff != nil {
		anchor = cfg.Handoff.Previous
	}
	if len(cfg.GrantHistory) > 0 {
		anchor = cfg.GrantHistory[0].Proof.Previous
	}
	if bindCandidate(&r, q, anchor) != nil || !cfg.validReplacement(r.Replacement) {
		return nil, hapgprimary.ErrWriterIngress
	}
	_, op, proof := standbyPin(pin)
	dcs := hadcs.Runner{Image: etcdImage}
	checkDCS := dcs.Apply
	if cfg.GrantKey != nil {
		// The signed successor gate independently checks the exact lease
		// with two linearizable reads bracketing Patroni and SQL. Requiring
		// the old host here would prevent recovery after losing its vote.
		checkDCS = dcs.CheckMember
	}
	check := func(ctx context.Context, observe func() error) error {
		return haworkspace.WithDCS(ctx, root, w, "check", d.ID, func() error {
			if cfg.GrantKey != nil {
				if err := haagentfs.CheckSwitchIdle(root, ".ha-work-"+id, w.ID, q.ID, q.Epoch); err != nil {
					return err
				}
			}
			return hatruststore.WithDCS(ctx, root, d.Trust, "check", d.ID, func() error {
				if err := checkDCS(ctx, root, d); err != nil {
					return err
				}
				verify := func() error {
					if err := observe(); err != nil {
						return err
					}
					current, err := readWriterConfig(dir)
					defer clear(current)
					if err != nil || sha256.Sum256(current) != hash {
						return hapgprimary.ErrWriterIngress
					}
					return nil
				}
				if r.Replacement != nil {
					return withCandidate(ctx, r, q, verify)
				}
				if w.Seat == "A" {
					if _, err := haworkspace.ClaimSeed(root, contracts.HASeedRequest{ID: q.SeedID, DCS: d, Action: "check"}, r.SeedImage); err != nil {
						return err
					}
				}
				return haagentfs.WithPrimary(ctx, root, ".ha-work-"+id, w.ID, "check", op, proof[:], verify)
			})
		})
	}
	p := &writerPin{replacement: r.Replacement, hash: hash, cfg: cfg, address: netip.AddrPortFrom(cfg.Listen, uint16(port)), target: hapgprimary.WriterTarget{Scope: w.Scope, SystemID: q.SystemID, Seat: w.Seat, Address: netip.AddrPortFrom(cfg.Database, 5432)}, limit: cfg.Limit}
	if value := os.Getenv("NODE_HA_S3_GATE"); value != "" {
		route, e := parseStorageRoute(value, p.address, cfg.GrantPort)
		if e != nil {
			return nil, e
		}
		p.relays = []storageRoute{*route}
	}
	if tasks := os.Getenv("NODE_HA_SINGLETON_GATES"); tasks != "" {
		gates, e := writerRoutes(os.Getenv("NODE_HA_WRITER_GATES"), cfg)
		if e != nil || p.reserveTasks(tasks, gates) != nil {
			return nil, hapgprimary.ErrWriterIngress
		}
	}
	if cfg.GrantPort != 0 || cfg.GrantClientSHA256 != "" {
		receiver, e := grantReceiver(dir, cfg, p.address)
		if e != nil {
			return nil, e
		}
		p.receiver = receiver
	}
	if cfg.GrantKey != nil {
		if _, err := r.NewWriterGate(q, cfg.Previous, nil); err != nil || len(cfg.GrantKey) != ed25519.PublicKeySize || cfg.Handoff != nil || cfg.Previous.Seat == w.Seat || !cfg.Database.Is4() || !cfg.Database.IsPrivate() || !strings.HasPrefix(r.Image, "sha256:") || !nodeidentity.ValidFingerprint(strings.TrimPrefix(r.Image, "sha256:")) {
			return nil, hapgprimary.ErrWriterIngress
		}
		p.arm = func(h *writerHistoryLock) (*hapgprimary.WriterGate, error) { return p.armGrant(h, r, check) }
		return p, nil
	}
	gate, err := r.NewAgentWriterGate(q, cfg.Previous, cfg.Database, check)
	if err != nil {
		return nil, hapgprimary.ErrWriterIngress
	}
	p.gate = gate
	return p, nil
}

// Start is called only after the Agent's mTLS port was bound. The listener
// rejects connections until all local and live checks have succeeded.
func (s *WriterIngress) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.cancel != nil || s.initial == nil {
		return hapgprimary.ErrWriterIngress
	}
	h, err := s.acquireForAgent(s.waitRevoked)
	if err != nil {
		return hapgprimary.ErrWriterIngress
	}
	if h.pin.hash != s.initial.hash {
		h.close()
		return hapgprimary.ErrWriterIngress
	}
	var l *net.TCPListener
	if !h.revoked && s.initial.arm == nil {
		l, err = net.ListenTCP("tcp", net.TCPAddrFromAddrPort(s.initial.address))
		if err != nil {
			h.close()
			return hapgprimary.ErrWriterIngress
		}
	}
	var incoming *net.TCPListener
	if !h.revoked && s.initial.receiver != nil {
		incoming, err = net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(s.initial.receiver.TLS.Address))
		if err != nil {
			h.close()
			return hapgprimary.ErrWriterIngress
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		defer h.close()
		if incoming != nil {
			finished := make(chan struct{})
			go func() { defer close(finished); defer cancel(); _ = s.initial.receiver.Serve(ctx, incoming, s.dir) }()
			defer func() { cancel(); <-finished }()
		}
		s.supervise(ctx, l, tick.C, h)
	}()
	return nil
}

// A different seat may have led since this node was last authorized.
// In that case the operator must identify that newer intervening term.
// Never let a hot swap repurpose a listener or weaken its replication policy.
func (p *writerPin) follows(old *writerPin) bool {
	a, b := old.cfg, p.cfg
	h := b.Handoff
	if a.GrantKey != nil || b.GrantKey != nil || h == nil || a.Switch.Epoch >= b.Switch.Epoch || a.Switch.ID == b.Switch.ID ||
		a.Listen != b.Listen || a.Database != b.Database || a.Limit != b.Limit ||
		a.Switch.PrimaryID != b.Switch.PrimaryID || a.Switch.SeedID != b.Switch.SeedID ||
		a.Switch.StandbyID != b.Switch.StandbyID || !reflect.DeepEqual(a.Switch.DCS, b.Switch.DCS) ||
		a.Previous.Cluster != b.Previous.Cluster || a.Previous.SystemID != b.Previous.SystemID ||
		a.Previous.Lease == b.Previous.Lease {
		return false
	}
	return h.Previous == a.Previous || (h.Previous.Seat != a.Previous.Seat &&
		h.Previous.Revision > a.Previous.Revision && h.Previous.Timeline > a.Previous.Timeline &&
		h.Previous.Lease != a.Previous.Lease)
}

func (p *writerPin) serve(ctx context.Context, l *net.TCPListener) (func(), <-chan struct{}) {
	life, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { defer cancel(); _ = p.gate.Run(life) })
	for i := range p.relays {
		wg.Go(func() { p.relays[i].run(life, p.gate, p.target) })
	}
	wg.Go(func() { defer cancel(); _ = p.gate.ServeWriter(life, l, p.target, p.limit, p.excluded...) })
	return func() { cancel(); wg.Wait() }, life.Done()
}

// Close the old socket and wait for all relays before binding its replacement.
// An unreadable or changed authorization durably burns the old pin.
// Restoring an older file cannot silently reopen an invalidated gate.
func (s *WriterIngress) supervise(ctx context.Context, l *net.TCPListener, ticks <-chan time.Time, h *writerHistoryLock) {
	last := s.initial
	var stop func()
	var terminated <-chan struct{}
	if !h.revoked && last.arm == nil {
		stop, terminated = last.serve(ctx, l)
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-terminated:
			// Transient sample failures revoke individual permits, but Run
			// exits for a changed lease or expired trust. Burn the pin even
			// when the local configuration bytes have not changed.
			if ctx.Err() != nil || h.revoke() != nil {
				return
			}
			stop()
			stop, terminated = nil, nil
			continue
		case <-ticks:
		}
		raw, err := readWriterConfig(s.dir)
		if !h.valid() {
			clear(raw)
			return
		}
		if err == nil && sha256.Sum256(raw) == last.hash {
			clear(raw)
			if h.revoked || last.arm == nil || stop != nil {
				continue
			}
			gate, e := last.arm(h)
			if e != nil {
				continue
			}
			listener, e := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(last.address))
			if e != nil {
				continue
			}
			last.gate = gate
			stop, terminated = last.serve(ctx, listener)
			continue
		}
		if !h.revoked && h.revoke() != nil {
			clear(raw)
			return
		}
		if stop != nil {
			stop()
			stop, terminated = nil, nil
		}
		if err != nil || ctx.Err() != nil {
			clear(raw)
			continue
		}
		next, err := s.parse(raw)
		if err != nil || !next.follows(last) {
			clear(raw)
			continue
		}
		l, err = net.ListenTCP("tcp", net.TCPAddrFromAddrPort(next.address))
		if err != nil {
			clear(raw)
			continue
		}
		err = h.publish(next, raw)
		clear(raw)
		if err != nil {
			l.Close()
			return
		}
		last = next
		stop, terminated = next.serve(ctx, l)
	}
}

func (s *WriterIngress) Close() {
	s.mu.Lock()
	s.stopped = true
	done := s.done
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}
