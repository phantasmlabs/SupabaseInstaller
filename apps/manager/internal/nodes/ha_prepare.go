package nodes

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

var ErrHAPrepareUnsupported = errors.New("Agent does not support HA reservation verification")
var ErrHAStageUnsupported = errors.New("Agent does not support HA configuration staging")
var ErrHADCSUnsupported = errors.New("HA etcd execution is not enabled")
var ErrHAStandbyUnsupported = errors.New("Agent does not support PostgreSQL standby")
var ErrHAGatewayUnsupported = errors.New("Agent does not support HA gateways")
var ErrHAAppUnsupported = errors.New("Agent does not support HA applications")
var ErrHAWriterUnsupported = errors.New("Agent does not support writer proxies")
var ErrHASwitchUnsupported = errors.New("Agent does not support Patroni switchover")
var ErrHAPrimaryUnsupported = errors.New("Agent does not support Patroni")
var ErrHASeedUnsupported = errors.New("Agent does not support PostgreSQL initialization")
var ErrHAWorkspaceUnsupported = errors.New("Agent does not support HA workspace preparation")
var ErrHATrustUnsupported = errors.New("Agent does not support HA certificate delivery")

// VerifyHA performs a fresh read-only check on the exact enrolled Agent.
// The caller owns the reservation and rechecks its claims after all seats
// reply. No project client, credential fallback or redirect is involved.
func (s *Service) VerifyHA(ctx context.Context, req contracts.HAPrepareRequest) error {
	if s == nil || !req.ValidAt(s.now()) {
		return ErrInvalid
	}
	return s.haRPC(ctx, req, req)
}

func (s *Service) ApplyHAStage(ctx context.Context, req contracts.HAStageRequest) error {
	if s == nil {
		return ErrInvalid
	}
	if _, err := req.CheckedArtifact(s.now()); err != nil {
		return ErrInvalid
	}
	return s.haRPC(ctx, req.Prepare, req)
}

func (s *Service) ApplyHATrust(ctx context.Context, req contracts.HATrustRequest) error {
	if s == nil || !req.ValidAt(s.now()) {
		return ErrInvalid
	}
	peer := contracts.HAPrepareRequest{NodeID: req.NodeID, Generation: req.Generation, ExpiresAt: req.ExpiresAt}
	return s.haRPC(ctx, peer, req)
}

func (s *Service) ApplyHADCS(ctx context.Context, r contracts.HADCSRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: r.Workspace.NodeID, Generation: r.Workspace.Generation}, r)
}
func (s *Service) ApplyHAPurge(ctx context.Context, r contracts.HAPurgeRequest) error {
	if s == nil || !r.Valid() {
		return ErrInvalid
	}
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: r.Workspace.NodeID, Generation: r.Workspace.Generation}, r)
}

func (s *Service) ApplyHAWorkspace(ctx context.Context, req contracts.HAWorkspaceRequest) error {
	if s == nil || !req.Valid() {
		return ErrInvalid
	}
	peer := contracts.HAPrepareRequest{NodeID: req.NodeID, Generation: req.Generation}
	return s.haRPC(ctx, peer, req)
}

func (s *Service) haRPC(ctx context.Context, req contracts.HAPrepareRequest, payload any) error {
	return s.haRPCResult(ctx, req, payload, nil)
}

func (s *Service) ApplyHAPrimary(ctx context.Context, r contracts.HAPrimaryRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	w := r.DCS.Workspace
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r)
}

func (s *Service) ApplyHAGateway(ctx context.Context, r contracts.HAGatewayRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	w := r.App.DCS.Workspace
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r)
}

func (s *Service) ApplyHAApp(ctx context.Context, r contracts.HAAppRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	w := r.DCS.Workspace
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r)
}

func (s *Service) ApplyHAWriter(ctx context.Context, r contracts.HAWriterRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	w := r.DCS.Workspace
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r)
}

func (s *Service) ApplyHASwitch(ctx context.Context, r contracts.HASwitchRequest) error {
	if s == nil || !r.ValidAt(s.now()) {
		return ErrInvalid
	}
	w := r.DCS.Workspace
	return s.haRPC(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r)
}

type appLogQuery contracts.HAAppRequest

func (s *Service) AppLogs(ctx context.Context, r contracts.HAAppRequest) (contracts.HAAppLogs, error) {
	var result haRPCResponse
	if s == nil || r.Action != "check" || !r.ValidAt(s.now()) {
		return result.logs, ErrInvalid
	}
	w := r.DCS.Workspace
	err := s.haRPCResult(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, appLogQuery(r), &result)
	if err != nil {
		return contracts.HAAppLogs{}, err
	}
	return result.logs, nil
}

type haRPCResponse struct {
	report   contracts.LoginReport
	rotation string
	logs     contracts.HAAppLogs
	systemID string
	key      []byte
}

func (s *Service) ApplyHAStandby(ctx context.Context, r contracts.HAStandbyRequest) ([]byte, error) {
	if s == nil || !r.ValidAt(s.now()) {
		return nil, ErrInvalid
	}
	w := r.DCS.Workspace
	var result haRPCResponse
	err := s.haRPCResult(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r, &result)
	if err != nil {
		clear(result.key)
		return nil, err
	}
	return result.key, nil
}

// Only the exporting Agent may return a key. Bind the exact bytes to its
// authenticated receipt and reject duplicates and noncanonical encodings.
func standbyKey(headers http.Header, export bool) ([]byte, error) {
	values := headers.Values(nodeapi.HAStandbyKeyHeader)
	headers.Del(nodeapi.HAStandbyKeyHeader)
	if !export && len(values) == 0 {
		return nil, nil
	}
	if !export || len(values) != 1 || len(values[0]) > 128 {
		return nil, store.ErrNodeUnavailable
	}
	key, err := base64.StdEncoding.Strict().DecodeString(values[0])
	if err != nil || !contracts.ValidHARootKey(key) || base64.StdEncoding.EncodeToString(key) != values[0] {
		clear(key)
		return nil, store.ErrNodeUnavailable
	}
	return key, nil
}

func (s *Service) ApplyHASeed(ctx context.Context, r contracts.HASeedRequest) (string, error) {
	if s == nil || !r.ValidAt(s.now()) {
		return "", ErrInvalid
	}
	w := r.DCS.Workspace
	var result haRPCResponse
	err := s.haRPCResult(ctx, contracts.HAPrepareRequest{NodeID: w.NodeID, Generation: w.Generation}, r, &result)
	if err != nil {
		return "", err
	}
	return result.systemID, nil
}

func (s *Service) haRPCResult(ctx context.Context, req contracts.HAPrepareRequest, payload any, result *haRPCResponse) error {
	path, unsupported, receiptFor := nodeidentity.HAPreparePath, ErrHAPrepareUnsupported, nodeapi.HAReceipt
	// Permanent workspaces have no lease. Expired reservations and certificates
	// can still be removed by the same enrolled generation.
	leased := true
	switch op := payload.(type) {
	case contracts.HAPrepareRequest:
	case contracts.HAStageRequest:
		path, unsupported, receiptFor = nodeidentity.HAStagePath, ErrHAStageUnsupported, nodeapi.HAStageReceipt
		leased = op.Action != "discard"
	case nodeapi.PostgresReloadRequest:
		path, unsupported, receiptFor = nodeapi.HAPostgresReloadPath, ErrHAPostgresReloadUnsupported, nodeapi.HAPostgresReloadReceipt
	case contracts.HATrustRotationRequest:
		if result == nil {
			return ErrInvalid
		}
		path, unsupported = nodeapi.HATrustRotationPath, ErrHATrustRotationUnsupported
	case contracts.HATrustRequest:
		path, unsupported, receiptFor = nodeapi.HATrustPath, ErrHATrustUnsupported, nodeapi.HATrustReceipt
		leased = op.Action != "remove"
	case contracts.HAStandbyRequest:
		if result == nil {
			return ErrInvalid
		}
		path, unsupported = nodeapi.HAStandbyPath, ErrHAStandbyUnsupported
		leased = false
	case contracts.HAGatewayRequest:
		path, unsupported, receiptFor = nodeapi.HAGatewayPath, ErrHAGatewayUnsupported, nodeapi.HAGatewayReceipt
		leased = false
	case contracts.HALoginQuery:
		if result == nil {
			return ErrInvalid
		}
		path, unsupported, leased = nodeapi.HALoginPath, ErrHAAppUnsupported, false
	case appLogQuery:
		if result == nil {
			return ErrInvalid
		}
		path, unsupported, leased = nodeapi.HAAppLogPath, ErrHAAppUnsupported, false
	case contracts.HAAppRequest:
		path, unsupported, receiptFor = nodeapi.HAAppPath, ErrHAAppUnsupported, nodeapi.HAAppReceipt
		leased = false
	case contracts.HAWriterRequest:
		path, unsupported, receiptFor = nodeapi.HAWriterPath, ErrHAWriterUnsupported, nodeapi.HAWriterReceipt
		leased = false
	case contracts.HASwitchRequest:
		path, unsupported, receiptFor = nodeapi.HASwitchPath, ErrHASwitchUnsupported, nodeapi.HASwitchReceipt
		leased = false
	case contracts.HAPrimaryRequest:
		path, unsupported, receiptFor = nodeapi.HAPrimaryPath, ErrHAPrimaryUnsupported, nodeapi.HAPrimaryReceipt
		leased = false
	case contracts.HASeedRequest:
		if result == nil {
			return ErrInvalid
		}
		path, unsupported = nodeapi.HASeedPath, ErrHASeedUnsupported
		leased = false
	case contracts.HADCSRequest:
		path, unsupported, receiptFor = nodeapi.HADCSPath, ErrHADCSUnsupported, nodeapi.HADCSReceipt
		leased = false
	case contracts.HAPurgeRequest:
		path, unsupported, receiptFor = nodeapi.HAPurgePath, ErrHAWorkspaceUnsupported, nodeapi.HAPurgeReceipt
		leased = false
	case contracts.HAWorkspaceRequest:
		path, unsupported, receiptFor = nodeapi.HAWorkspacePath, ErrHAWorkspaceUnsupported, nodeapi.HAWorkspaceReceipt
		leased = false
	default:
		return ErrInvalid
	}
	timeout := s.timeout
	if path == nodeapi.HALoginPath || path == nodeapi.HAAppLogPath {
		timeout = 20 * time.Second
	}
	if path == nodeapi.HAStandbyPath || path == nodeapi.HAGatewayPath || path == nodeapi.HAAppPath {
		timeout = 130 * time.Second
	}
	if path == nodeapi.HAWriterPath || path == nodeapi.HAPrimaryPath || path == nodeapi.HASwitchPath {
		timeout = 100 * time.Second
	}
	if path == nodeapi.HASeedPath || path == nodeapi.HAPurgePath {
		timeout = 150 * time.Second
	}
	if path == nodeapi.HAPostgresReloadPath {
		timeout = 34 * time.Second
	}
	if path == nodeapi.HADCSPath {
		timeout = 22 * time.Second
	}
	if leased {
		for _, port := range req.Ports {
			if port < s.minPort || port > s.maxPort {
				return ErrInvalid
			}
		}
		timeout = min(timeout, req.ExpiresAt.Sub(s.now()))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	n, err := s.haNode(ctx, req)
	if err != nil {
		return err
	}
	transport, err := s.transport(n)
	if err != nil {
		return err
	}
	defer transport.CloseIdleConnections()
	body, err := json.Marshal(payload)
	defer clear(body)
	if err != nil {
		return ErrInvalid
	}
	check, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+n.Address+path, bytes.NewReader(body))
	if err != nil {
		return store.ErrNodeUnavailable
	}
	var nonce [32]byte
	rand.Read(nonce[:])
	challenge := hex.EncodeToString(nonce[:])
	generation := strconv.FormatInt(n.Generation, 10)
	check.Header.Set("Content-Type", "application/json")
	if path == nodeapi.HAAppLogPath {
		check.Header.Set(nodeapi.HAAppEventsHeader, "1")
	}
	check.Header.Set(nodeapi.IDHeader, n.ID)
	check.Header.Set(nodeapi.GenerationHeader, generation)
	check.Header.Set(nodeapi.HAChallengeHeader, challenge)
	resp, err := transport.RoundTrip(check)
	if err != nil {
		return store.ErrNodeUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return unsupported
	}
	if op, ok := payload.(contracts.HATrustRotationRequest); ok {
		v := resp.Header.Get(nodeapi.HATrustRotationHeader)
		if !nodeidentity.ValidFingerprint(v) || !nodeapi.SingleHeader(resp.Header, nodeapi.HATrustRotationHeader, v) || op.Action == "check" && op.Digest != v {
			return store.ErrNodeUnavailable
		}
		result.rotation = v
		receiptFor = func(challenge string, caps []string, body []byte) string {
			return nodeapi.HATrustRotationReceipt(v, challenge, caps, body)
		}
	}
	if q, ok := payload.(appLogQuery); ok {
		v := resp.Header.Get(nodeapi.HAAppLogHeader)
		if len(v) > 4096 || !nodeapi.SingleHeader(resp.Header, nodeapi.HAAppLogHeader, v) || json.Unmarshal([]byte(v), &result.logs) != nil || !result.logs.Valid(q.Rest, q.Functions) {
			return store.ErrNodeUnavailable
		}
		canonical, _ := json.Marshal(result.logs)
		if string(canonical) != v {
			return store.ErrNodeUnavailable
		}
		receiptFor = func(challenge string, caps []string, body []byte) string {
			return nodeapi.HAAppLogReceipt(v, challenge, caps, body)
		}
	}
	if op, ok := payload.(contracts.HAStandbyRequest); ok {
		result.key, err = standbyKey(resp.Header, op.Action == "export")
		if err != nil {
			return err
		}
		receiptFor = func(challenge string, caps []string, body []byte) string {
			return nodeapi.HAStandbyReceipt(result.key, challenge, caps, body)
		}
	}
	if seed, ok := payload.(contracts.HASeedRequest); ok {
		values := resp.Header.Values(nodeapi.HASeedSystemHeader)
		if seed.Action == "probe" {
			if len(values) != 0 {
				return store.ErrNodeUnavailable
			}
		} else {
			if len(values) != 1 || !contracts.ValidPGSystemID(values[0]) {
				return store.ErrNodeUnavailable
			}
			result.systemID = values[0]
		}
		receiptFor = func(challenge string, caps []string, body []byte) string {
			return nodeapi.HASeedReceipt(result.systemID, challenge, caps, body)
		}
	}
	expectedStatus := http.StatusNoContent
	if path == nodeapi.HALoginPath {
		expectedStatus = http.StatusOK
		data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
		if err != nil || len(data) > 65536 || json.Unmarshal(data, &result.report) != nil || !result.report.Valid() {
			return store.ErrNodeUnavailable
		}
		canonical, _ := json.Marshal(result.report)
		if !bytes.Equal(data, canonical) {
			return store.ErrNodeUnavailable
		}
		receiptFor = func(challenge string, caps []string, body []byte) string {
			return nodeapi.HALoginReceipt(data, challenge, caps, body)
		}
	}
	if resp.StatusCode != expectedStatus || !nodeapi.SingleHeader(resp.Header, nodeapi.IDHeader, n.ID) ||
		!nodeapi.SingleHeader(resp.Header, nodeapi.GenerationHeader, generation) ||
		!nodeapi.SingleHeader(resp.Header, nodeapi.HAReceiptHeader, receiptFor(challenge, n.Capabilities, body)) {
		return store.ErrNodeUnavailable
	}
	latest, err := s.haNode(ctx, req)
	if err != nil || !slices.Equal(latest.Capabilities, n.Capabilities) || ctx.Err() != nil || leased && !req.ExpiresAt.After(s.now()) {
		return store.ErrNodeUnavailable
	}
	return nil
}

func (s *Service) haNode(ctx context.Context, req contracts.HAPrepareRequest) (store.ManagedNode, error) {
	n, err := s.db.GetNode(ctx, req.NodeID)
	age := s.now().Sub(n.LastSeen)
	if err != nil || n.State != "active" || n.Generation != req.Generation || age < 0 || age >= freshness ||
		!slices.Contains(n.Capabilities, nodeidentity.RuntimeCapability) {
		return store.ManagedNode{}, store.ErrNodeUnavailable
	}
	return n, nil
}

func (s *Service) HALoginReport(ctx context.Context, q contracts.HALoginQuery) (contracts.LoginReport, error) {
	var result haRPCResponse
	if s == nil || !q.ValidAt(s.now()) {
		return result.report, ErrInvalid
	}
	ws := q.DCS.Workspace
	err := s.haRPCResult(ctx, contracts.HAPrepareRequest{NodeID: ws.NodeID, Generation: ws.Generation}, q, &result)
	if err != nil {
		return contracts.LoginReport{}, err
	}
	return result.report, nil
}
