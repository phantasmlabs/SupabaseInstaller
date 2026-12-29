package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

type stagingHost struct {
	haHost
	busy   atomic.Bool
	probes atomic.Int64
}

func (h *stagingHost) HostPortAvailable(context.Context, int) (bool, error) {
	h.probes.Add(1)
	return !h.busy.Load(), nil
}

func stageFor(t *testing.T, a agent) contracts.HAStageRequest {
	t.Helper()
	input := contracts.HAStageRequest{
		Action: "probe", AttemptID: strings.Repeat("b", 32), Prepare: haCheck(t, a),
		Replication: "async", MaxConnections: 300,
		Placements: [3]haconfig.Placement{{NodeID: "node-a", WriterPort: 8101}, {NodeID: "node-b"}, {NodeID: a.id, WriterPort: 8101}},
	}
	data, err := input.Artifact()
	if err != nil {
		t.Fatal(err)
	}
	input.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	return input
}

func TestApplyHAStageChecksHostAndWritesOnlyPrivateArtifact(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-c", "10.1.1.3:9443", 0)
	root := t.TempDir()
	host := &stagingHost{}
	runtime := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("project handler reached") })
	srv := a.serve(t, nodeapi.NewAgentHandler(a.id, 1, host, root, runtime, true))
	routeTo(s, map[string]*httptest.Server{a.address: srv})
	ctx := t.Context()
	if err := s.Heartbeat(ctx, a.id, 1); err != nil {
		t.Fatal(err)
	}
	input := stageFor(t, a)
	dir := filepath.Join(root, ".ha-stage-"+a.id)
	path := filepath.Join(dir, input.Prepare.ReservationID+"-"+input.AttemptID+".json")
	if err := s.ApplyHAStage(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("protocol probe wrote a directory")
	}
	input.Action = "stage"
	host.busy.Store(true)
	if err := s.ApplyHAStage(ctx, input); err == nil {
		t.Fatal("busy listener was accepted")
	}
	host.busy.Store(false)
	if err := s.ApplyHAStage(ctx, input); err != nil {
		t.Fatal(err)
	}
	want, _ := input.Artifact()
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("expected staged bytes on node: %v", err)
	}
	input.Action = "check"
	if err := s.ApplyHAStage(ctx, input); err != nil {
		t.Fatal(err)
	}
	host.busy.Store(true)
	if err := s.ApplyHAStage(ctx, input); err == nil || host.probes.Load() != 5 {
		t.Fatalf("check did not repeat port inspection: %d %v", host.probes.Load(), err)
	}
	changed := input
	changed.Action = "discard"
	changed.SHA256 = strings.Repeat("3", 64)
	if err := s.ApplyHAStage(ctx, changed); err == nil {
		t.Fatal("mismatched cleanup accepted")
	}
	input.Action = "discard"
	if err := s.ApplyHAStage(ctx, input); err != nil || host.probes.Load() != 5 {
		t.Fatalf("rollback in a degraded runtime: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("discard left staged data")
	}
	host.busy.Store(false)
	input.Action = "stage"
	if err := s.ApplyHAStage(ctx, input); err == nil {
		t.Fatal("late writer resurrected a cancelled attempt")
	}
}

func TestApplyHAStageRejectsWrongReceiptAndSupportsLegacyCleanup(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-c", "10.1.1.3:9443", 0)
	ctx, root := t.Context(), t.TempDir()
	handler := nodeapi.NewAgentHandler(a.id, 1, haHost{2}, root, http.NotFoundHandler(), false)
	var mode, cached atomic.Value
	mode.Store("old")
	srv := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeidentity.HAStagePath {
			handler.ServeHTTP(w, r)
			return
		}
		action := mode.Load().(string)
		if action == "old" {
			http.NotFound(w, r)
			return
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		for name, values := range rec.Header() {
			w.Header()[name] = values
		}
		if action == "cache" {
			cached.Store(w.Header().Get(nodeapi.HAReceiptHeader))
		} else if action == "replay" {
			w.Header().Set(nodeapi.HAReceiptHeader, cached.Load().(string))
		}
		w.WriteHeader(rec.Code)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: srv})
	if err := s.Heartbeat(ctx, a.id, 1); err != nil {
		t.Fatal(err)
	}
	input := stageFor(t, a)
	if err := s.ApplyHAStage(ctx, input); !errors.Is(err, ErrHAStageUnsupported) {
		t.Fatalf("old Agent response: %v", err)
	}
	mode.Store("cache")
	if err := s.ApplyHAStage(ctx, input); err != nil {
		t.Fatal(err)
	}
	mode.Store("replay")
	if err := s.ApplyHAStage(ctx, input); !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatal("replayed receipt was accepted")
	}
	mode.Store("normal")
	input.Prepare.ExpiresAt = time.Now().UTC().Add(-time.Hour)
	input.Prepare.AgentSHA256 = strings.Repeat("c", 64)
	dir := filepath.Join(root, ".ha-stage-"+a.id)
	path := filepath.Join(dir, input.Prepare.ReservationID+"-"+input.AttemptID+".json")
	legacy, _ := input.Artifact()
	legacy = bytes.Replace(legacy, []byte("48MB"), []byte("64MB"), 1)
	input.SHA256 = fmt.Sprintf("%x", sha256.Sum256(legacy))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	input.Action = "discard"
	if err := s.ApplyHAStage(ctx, input); err != nil {
		t.Fatalf("could not discard after Agent upgrade: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("old file remained")
	}
}
