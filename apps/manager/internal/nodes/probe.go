package nodes

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/ports"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

// A probe never follows a rotated credential, an HTTP redirect or a local
// fallback. Load credentials for each call so revocation fences new requests.
type probe struct {
	service    *Service
	id         string
	generation int64
}

func (s *Service) PortProbe(id string, generation int64) ports.NodeProbe {
	return probe{s, id, generation}
}
func (p probe) NodeID() string { return p.id }
func (p probe) AvailableContext(ctx context.Context, port int) (bool, error) {
	if port < 1 || port > 65535 || port < p.service.minPort || port > p.service.maxPort {
		return false, ErrInvalid
	}
	var result contracts.HostPortAvailability
	if err := p.get(ctx, nodeidentity.PortPath+strconv.Itoa(port), &result); err != nil {
		return false, err
	}
	if result.Port != port {
		return false, store.ErrNodeUnavailable
	}
	return result.Available, nil
}

func (s *Service) Resources(ctx context.Context, id string, generation int64) (contracts.HostResources, error) {
	if generation < 1 || id == "local" || !nodeidentity.ValidName(id) {
		return contracts.HostResources{}, ErrInvalid
	}
	result, err := s.inventory.Resources(ctx, id, generation)
	if err != nil {
		return contracts.HostResources{}, err
	}
	if result.CollectedAt.IsZero() || result.CPUCores < 1 || !(result.CPUPercent >= 0 && result.CPUPercent <= 100) || result.MemoryUsedBytes > result.MemoryTotalBytes || result.DiskUsedBytes > result.DiskTotalBytes {
		return contracts.HostResources{}, store.ErrNodeUnavailable
	}
	return result, nil
}
func (s *Service) Heartbeat(ctx context.Context, id string, generation int64) error {
	var result nodeidentity.Heartbeat
	if err := (probe{s, id, generation}).get(ctx, nodeidentity.HeartbeatPath, &result); err != nil {
		return err
	}
	if result.NodeID != id || result.Generation != generation {
		return store.ErrNodeUnavailable
	}
	for version := 1; version <= 3; version++ {
		if slices.Equal(result.Capabilities, nodeidentity.Capabilities(version)) {
			return s.db.RecordNodeCapabilities(ctx, id, generation, s.now(), version)
		}
	}
	return store.ErrNodeUnavailable
}
func (p probe) get(ctx context.Context, path string, target any) error {
	s := p.service
	if p.generation < 1 || p.id == "local" || !nodeidentity.ValidName(p.id) {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	n, err := s.db.GetNode(ctx, p.id)
	if err != nil {
		return err
	}
	if n.State != "active" || n.Generation != p.generation {
		return store.ErrNodeUnavailable
	}
	transport, err := s.transport(n)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+n.Address+path, nil)
	if err != nil {
		return store.ErrNodeUnavailable
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return store.ErrNodeUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(nodeapi.IDHeader) != n.ID || resp.Header.Get(nodeapi.GenerationHeader) != strconv.FormatInt(n.Generation, 10) || nodeapi.Decode(resp.Body, target) != nil {
		return store.ErrNodeUnavailable
	}
	// A revocation may have committed while the network request was in flight.
	// Heartbeats use the conditional write in RecordNodeHeartbeat instead.
	if path != nodeidentity.HeartbeatPath {
		latest, err := s.db.GetNode(ctx, p.id)
		if err != nil || latest.State != "active" || latest.Generation != p.generation {
			return store.ErrNodeUnavailable
		}
	}
	return nil
}

func (s *Service) Run(ctx context.Context) {
	// Keep a separate concurrency budget for rechecking offline nodes. A long
	// sweep of unreachable addresses cannot starve already healthy nodes.
	var workers sync.WaitGroup
	for _, online := range []bool{true, false} {
		workers.Go(func() {
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()
			for ctx.Err() == nil {
				s.poll(ctx, online)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	workers.Wait()
}

// Never wait on the network while holding a SQLite cursor or transaction.
// The status endpoint reads the last observation without triggering a poll.
func (s *Service) poll(ctx context.Context, online bool) {
	all, err := s.List(ctx)
	if err != nil {
		return
	}
	slots := make(chan struct{}, 8)
	var group sync.WaitGroup
	defer group.Wait()
	for _, n := range all {
		if n.State != "active" || n.Online != online {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		group.Go(func() {
			defer func() { <-slots }()
			_ = s.Heartbeat(ctx, n.ID, n.Generation)
		})
	}
}

func (s *Service) transport(n store.ManagedNode) (*http.Transport, error) {
	data, err := s.cipher.Decrypt("node:"+n.ID, credentialKind(n.Generation), n.Credential)
	var pair nodeidentity.KeyPair
	if err != nil || json.Unmarshal(data, &pair) != nil {
		return nil, store.ErrNodeUnavailable
	}
	cfg, err := nodeidentity.PeerTLS(n.ID, n.Address, n.Generation, pair, n.AgentCert, false, s.now())
	if err != nil {
		return nil, store.ErrNodeUnavailable
	}
	return &http.Transport{DialContext: s.dial, TLSHandshakeTimeout: s.timeout, TLSClientConfig: cfg,
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192}, nil
}
