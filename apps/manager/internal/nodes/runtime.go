package nodes

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/ports"
	"supabase-manager/apps/manager/internal/provisioner"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

// Runtime is immutable and scoped to one project and one credential generation.
// The localhost Provisioner token never crosses the Agent boundary.
type Runtime struct {
	Client     *provisioner.Client
	Allocator  *ports.Allocator
	Auth       *http.Client
	ManagedTLS bool
}

const RemoteOrigin = "https://node.invalid"

type projectTransport struct {
	service     *Service
	target      store.Target
	operationID string
	install     bool
}

func (s *Service) Runtime(ctx context.Context, t store.Target, operationID string) (Runtime, error) {
	if s == nil || t.Deployment.Mode != contracts.DeploymentModeStandalone || t.Deployment.Generation != 1 || t.NodeGeneration <= 0 || t.Deployment.NodeID == contracts.LocalNodeID {
		return Runtime{}, contracts.ErrDeploymentUnavailable
	}
	rt := &projectTransport{service: s, target: t, operationID: operationID}
	n, err := rt.current(ctx)
	if err != nil {
		return Runtime{}, err
	}
	if operationID != "" {
		op, err := s.db.GetOperation(ctx, operationID)
		if err != nil {
			return Runtime{}, err
		}
		rt.install = op.Type == contracts.OperationCreate
	}
	httpClient := func(timeout time.Duration) *http.Client {
		return &http.Client{Transport: rt, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return Runtime{Client: provisioner.NewClient(RemoteOrigin, "", httpClient(provisioner.DefaultRequestTimeout)),
		Auth: httpClient(20 * time.Second), ManagedTLS: slices.Contains(n.Capabilities, nodeidentity.TLSCapability),
		Allocator: ports.NewNodeAllocator(s.db, s.minPort, s.maxPort, n.ID, s.PortProbe(n.ID, n.Generation))}, nil
}

func (p *projectTransport) current(ctx context.Context) (store.ManagedNode, error) {
	s, t := p.service, p.target
	if t.ProjectID != "" {
		actual, err := s.db.ResolveTarget(ctx, t.ProjectID, p.operationID)
		if err != nil {
			return store.ManagedNode{}, err
		}
		if actual != t {
			return store.ManagedNode{}, contracts.ErrDeploymentUnavailable
		}
	}
	n, err := s.db.GetNode(ctx, t.Deployment.NodeID)
	if err != nil {
		return store.ManagedNode{}, err
	}
	if n.State != "active" || n.Generation != t.NodeGeneration || !slices.Contains(n.Capabilities, nodeidentity.RuntimeCapability) {
		return store.ManagedNode{}, contracts.ErrDeploymentUnavailable
	}
	if age := s.now().Sub(n.LastSeen); age < 0 || age >= freshness {
		return store.ManagedNode{}, store.ErrNodeUnavailable
	}
	return n, nil
}

func (p *projectTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	sent := false
	defer func() {
		if !sent && request.Body != nil {
			request.Body.Close()
		}
	}()
	ctx := request.Context()
	n, err := p.current(ctx)
	if err != nil {
		return nil, err
	}
	path := request.URL.Path
	if request.URL.Scheme != "https" || request.URL.Host != "node.invalid" || request.URL.User != nil || request.URL.RawPath != "" ||
		(path == nodeapi.StagePath && !slices.Contains(n.Capabilities, nodeidentity.TLSCapability)) ||
		(path != nodeapi.StagePath && (p.target.ProjectID == "" || (!nodeapi.BackupRoute(request, p.target.ProjectID) && !strings.HasPrefix(path, "/internal/v1/projects/") && !strings.HasPrefix(path, nodeapi.AuthPrefix+"/")))) {
		return nil, contracts.ErrDeploymentUnavailable
	}
	transport, err := p.service.transport(n)
	if err != nil {
		return nil, store.ErrNodeUnavailable
	}
	defer transport.CloseIdleConnections()
	req := request.Clone(ctx)
	req.URL.Host = n.Address
	req.Host = n.Address
	req.Header.Del("Authorization")
	req.Header.Del("apikey")
	req.Header.Del("Cookie")
	req.Header.Set(nodeapi.IDHeader, n.ID)
	req.Header.Set(nodeapi.GenerationHeader, strconv.FormatInt(n.Generation, 10))
	req.Header.Set(nodeapi.ProjectHeader, p.target.ProjectID)
	req.Header.Set(nodeapi.SlugHeader, p.target.Slug)
	req.Header.Set(nodeapi.TopologyHeader, strconv.FormatInt(p.target.Deployment.Generation, 10))
	req.Header.Del(nodeapi.InstallHeader)
	req.Header.Del(nodeapi.UninstalledHeader)
	if (p.install && path == "/internal/v1/projects/reconcile") || path == "/internal/v1/projects/lifecycle" {
		initialized, err := p.service.db.NodeRuntimeInitialized(ctx, p.target)
		if err != nil {
			return nil, err
		}
		if !initialized {
			if p.install {
				req.Header.Set(nodeapi.InstallHeader, "1")
			} else {
				// Explicit data deletion may discard a failed preflight draft
				// that never reached the Agent.
				req.Header.Set(nodeapi.UninstalledHeader, "1")
			}
		}
	}
	sent = true
	res, err := transport.RoundTrip(req)
	if err != nil {
		return nil, store.ErrNodeUnavailable
	}
	defer res.Body.Close()
	if res.Header.Get(nodeapi.IDHeader) != n.ID || res.Header.Get(nodeapi.GenerationHeader) != strconv.FormatInt(n.Generation, 10) ||
		res.Header.Get(nodeapi.ProjectHeader) != p.target.ProjectID || res.Header.Get(nodeapi.SlugHeader) != p.target.Slug || res.Header.Get(nodeapi.TopologyHeader) != req.Header.Get(nodeapi.TopologyHeader) ||
		(res.StatusCode >= 300 && res.StatusCode < 400) {
		return nil, contracts.ErrDeploymentUnavailable
	}
	// Check again after reading the complete, bounded reply. A rotation during
	// the upload or response must not report success for the new target.
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, store.ErrNodeUnavailable
	}
	if _, err = p.current(ctx); err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.Request = request
	return res, nil
}
