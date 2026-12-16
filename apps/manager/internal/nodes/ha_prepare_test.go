package nodes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

type haHost struct{ host }

func (h haHost) HostResources(context.Context, string) (contracts.HostResources, error) {
	return contracts.HostResources{CollectedAt: time.Now(), CPUCores: 4, CPUPercent: 25, MemoryTotalBytes: 8 << 30, DiskTotalBytes: 120 << 30}, nil
}

func haCheck(t *testing.T, a agent) contracts.HAPrepareRequest {
	t.Helper()
	digest, err := nodeidentity.RunningBinarySHA256()
	if err != nil {
		t.Fatal(err)
	}
	return contracts.HAPrepareRequest{
		NodeID: a.id, Generation: a.generation, Seat: "C", ExpiresAt: time.Now().UTC().Add(contracts.HAPrepareTTL),
		ReservationID: strings.Repeat("e", 32), AgentSHA256: digest, FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50,
		Ports:    map[string]int{"writer": 8101},
		Services: map[string]int{"gateway": 0, "postgrest": 0, "auth": 1, "storage": 1, "functions": 0, "supavisor": 1},
	}
}

func TestVerifyHAPinnedRuntimeAndLocalLimits(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	b := enroll(t, s, "node-b", "10.1.1.2:9443", 0)
	handler := nodeapi.NewAgentHandler(a.id, a.generation, haHost{2}, "/projects", http.NotFoundHandler(), true)
	var checks atomic.Int64
	server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeidentity.HAPreparePath {
			checks.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: server})
	input := haCheck(t, a)
	if err := s.VerifyHA(t.Context(), input); err == nil {
		t.Fatal("accepted an Agent without a confirmed runtime heartbeat")
	}
	if err := s.Heartbeat(t.Context(), a.id, 1); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*contracts.HAPrepareRequest){
		func(r *contracts.HAPrepareRequest) { r.NodeID = "local" },
		func(r *contracts.HAPrepareRequest) { r.Generation++ },
		func(r *contracts.HAPrepareRequest) { r.Ports = map[string]int{"writer": 8200} },
		func(r *contracts.HAPrepareRequest) { r.ExpiresAt = time.Now() },
	} {
		bad := input
		change(&bad)
		if err := s.VerifyHA(t.Context(), bad); err == nil {
			t.Fatal("invalid HA reservation accepted")
		}
	}
	if checks.Load() != 0 {
		t.Fatal("invalid local input triggered a remote check")
	}
	if err := s.VerifyHA(t.Context(), input); err != nil || checks.Load() != 1 {
		t.Fatalf("expected a fresh successful check: %v", err)
	}
	for _, change := range []func(*contracts.HAPrepareRequest){
		func(r *contracts.HAPrepareRequest) { r.FreeCores = 4 },
		func(r *contracts.HAPrepareRequest) { r.AgentSHA256 = strings.Repeat("1", 64) },
		func(r *contracts.HAPrepareRequest) { r.Ports = map[string]int{"writer": 8102} },
	} {
		bad := input
		change(&bad)
		if err := s.VerifyHA(t.Context(), bad); !errors.Is(err, store.ErrNodeUnavailable) {
			t.Fatalf("unsafe HA check accepted: %v", err)
		}
	}
	if checks.Load() != 4 {
		t.Fatal("a check reused an earlier observation")
	}
	routeTo(s, map[string]*httptest.Server{a.address: b.serve(t, handler)})
	if err := s.VerifyHA(t.Context(), input); err == nil || checks.Load() != 4 {
		t.Fatal("a different Agent was accepted")
	}
}

func TestVerifyHARejectsReplayAndChangedTargets(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	handler := nodeapi.NewAgentHandler(a.id, a.generation, haHost{2}, "/projects", http.NotFoundHandler(), false)
	var mode atomic.Value
	mode.Store("normal")
	var cached atomic.Value
	server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeidentity.HAPreparePath {
			handler.ServeHTTP(w, r)
			return
		}
		action := mode.Load().(string)
		switch action {
		case "old":
			http.NotFound(w, r)
			return
		case "redirect":
			http.Redirect(w, r, nodeidentity.HeartbeatPath, http.StatusTemporaryRedirect)
			return
		case "changed seat":
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte(`"seat":"C"`), []byte(`"seat":"B"`), 1)))
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusNoContent {
			t.Errorf("Agent unexpectedly rejected probe: %s (%d)", action, recorder.Code)
		}
		for key, values := range recorder.Header() {
			w.Header()[key] = values
		}
		switch action {
		case "normal":
			cached.Store(w.Header().Get(nodeapi.HAReceiptHeader))
		case "replay":
			w.Header().Set(nodeapi.HAReceiptHeader, cached.Load().(string))
		case "wrong node":
			w.Header().Set(nodeapi.IDHeader, "node-b")
		case "ambiguous generation":
			w.Header().Add(nodeapi.GenerationHeader, "2")
		case "no receipt":
			w.Header().Del(nodeapi.HAReceiptHeader)
		case "revoked in flight":
			if err := s.Revoke(r.Context(), a.id, a.generation); err != nil {
				t.Errorf("revoke failed: %v", err)
			}
		}
		w.WriteHeader(recorder.Code)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: server})
	if err := s.Heartbeat(t.Context(), a.id, 1); err != nil {
		t.Fatal(err)
	}
	req := haCheck(t, a)
	if err := s.VerifyHA(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"replay", "changed seat", "wrong node", "ambiguous generation", "no receipt", "redirect", "old", "revoked in flight"} {
		mode.Store(action)
		err := s.VerifyHA(t.Context(), req)
		if err == nil || errors.Is(err, ErrHAPrepareUnsupported) != (action == "old") {
			t.Fatalf("%s was handled incorrectly: %v", action, err)
		}
	}
}
