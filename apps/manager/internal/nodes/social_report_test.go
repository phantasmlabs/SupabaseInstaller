package nodes

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
)

func TestLoginReportTransport(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	handler := nodeapi.NewAgentHandler(a.id, a.generation, haHost{2}, "/projects", http.NotFoundHandler(), true)
	var mode atomic.Value
	server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeapi.HALoginPath {
			handler.ServeHTTP(w, r)
			return
		}
		if mode.Load() == "legacy" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		n, err := s.db.GetNode(r.Context(), a.id)
		if err != nil {
			t.Error(err)
			return
		}
		data := []byte(`{"days":[]}`)
		w.Header().Set(nodeapi.IDHeader, a.id)
		w.Header().Set(nodeapi.GenerationHeader, r.Header.Get(nodeapi.GenerationHeader))
		w.Header().Set(nodeapi.HAReceiptHeader, nodeapi.HALoginReceipt(data, r.Header.Get(nodeapi.HAChallengeHeader), n.Capabilities, body))
		if mode.Load() == "changed" {
			data = []byte(`{"days":[{"day_utc":"2026-12-15","provider":"custom:wechat","logins":1,"unique_users":1,"recorded_links":0,"recorded_unlinks":0}]}`)
		}
		w.Write(data)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: server})
	if err := s.Heartbeat(t.Context(), a.id, 1); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"ok", "changed", "legacy"} {
		mode.Store(scenario)
		var out haRPCResponse
		err := s.haRPCResult(t.Context(), contracts.HAPrepareRequest{NodeID: a.id, Generation: a.generation}, contracts.HALoginQuery{}, &out)
		switch scenario {
		case "ok":
			if err != nil || !out.report.Valid() {
				t.Fatal("valid empty report rejected", err)
			}
		case "changed":
			if err == nil {
				t.Fatal("unbound report accepted")
			}
		case "legacy":
			if !errors.Is(err, ErrHAAppUnsupported) {
				t.Fatal("unexpected legacy response", err)
			}
		}
	}
}
