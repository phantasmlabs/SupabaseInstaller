package nodes

import (
	"bytes"
	"context"
	"crypto/rand"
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

var ErrHAAppUnsupported = errors.New("Agent does not support HA applications")

type haRPCResponse struct {
	report contracts.LoginReport
}

func (s *Service) haRPCResult(ctx context.Context, req contracts.HAPrepareRequest, payload contracts.HALoginQuery, result *haRPCResponse) error {
	if result == nil {
		return ErrInvalid
	}
	path, unsupported := nodeapi.HALoginPath, ErrHAAppUnsupported
	timeout := 20 * time.Second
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
	expectedStatus := http.StatusOK
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &result.report) != nil || !result.report.Valid() {
		return store.ErrNodeUnavailable
	}
	canonical, _ := json.Marshal(result.report)
	if !bytes.Equal(data, canonical) {
		return store.ErrNodeUnavailable
	}
	receiptFor := func(challenge string, caps []string, body []byte) string {
		return nodeapi.HALoginReceipt(data, challenge, caps, body)
	}
	if resp.StatusCode != expectedStatus || !nodeapi.SingleHeader(resp.Header, nodeapi.IDHeader, n.ID) ||
		!nodeapi.SingleHeader(resp.Header, nodeapi.GenerationHeader, generation) ||
		!nodeapi.SingleHeader(resp.Header, nodeapi.HAReceiptHeader, receiptFor(challenge, n.Capabilities, body)) {
		return store.ErrNodeUnavailable
	}
	latest, err := s.haNode(ctx, req)
	if err != nil || !slices.Equal(latest.Capabilities, n.Capabilities) || ctx.Err() != nil {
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
