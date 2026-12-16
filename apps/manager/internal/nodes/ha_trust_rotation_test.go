package nodes

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"supabase-manager/internal/hatruststore"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

func TestHATrustRotationRPC(t *testing.T) {
	s := newService(t)
	a := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	handler := nodeapi.NewAgentHandler(a.id, a.generation, haHost{2}, t.TempDir(), http.NotFoundHandler(), false)
	var mode atomic.Value
	mode.Store("normal")
	server := a.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeapi.HAPostgresReloadPath && mode.Load() != "unsupported" {
			body, _ := io.ReadAll(r.Body)
			n, err := s.db.GetNode(r.Context(), a.id)
			if err != nil {
				w.WriteHeader(500)
				return
			}
			w.Header().Set(nodeapi.IDHeader, a.id)
			w.Header().Set(nodeapi.GenerationHeader, r.Header.Get(nodeapi.GenerationHeader))
			if mode.Load() != "lost receipt" {
				w.Header().Set(nodeapi.HAReceiptHeader, nodeapi.HAPostgresReloadReceipt(r.Header.Get(nodeapi.HAChallengeHeader), n.Capabilities, body))
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path != nodeapi.HATrustRotationPath {
			handler.ServeHTTP(w, r)
			return
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, r)
		h := rr.Header()
		switch mode.Load() {
		case "unsupported":
			w.WriteHeader(http.StatusNotFound)
			return
		case "wrong digest":
			h.Set(nodeapi.HATrustRotationHeader, strings.Repeat("1", 64))
		case "duplicate":
			h.Add(nodeapi.HATrustRotationHeader, h.Get(nodeapi.HATrustRotationHeader))
		case "lost receipt":
			h.Del(nodeapi.HAReceiptHeader)
		}
		maps.Copy(w.Header(), h)
		w.WriteHeader(rr.Code)
	}))
	routeTo(s, map[string]*httptest.Server{a.address: server})
	ctx := t.Context()
	if err := s.Heartbeat(ctx, a.id, a.generation); err != nil {
		t.Fatal(err)
	}
	install := func(id string, now time.Time) contracts.HATrustRequest {
		serverID := strings.Repeat("a", 32)
		scope := "sbi-ha-" + serverID
		b, err := hapki.Issue(scope, now)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Clear()
		files := maps.Clone(b.Members[0].Etcd)
		maps.Copy(files, b.Members[0].Patroni)
		pg, err := hapki.IssuePostgres(scope, now)
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(files, pg[0])
		req := contracts.HATrustRequest{ID: strings.Repeat(id, 32), ServerID: serverID, ManifestSHA256: strings.Repeat("b", 64), Scope: scope, NodeID: a.id, Generation: a.generation, Seat: "A", Action: "install", ExpiresAt: hapki.ExpiresAt(now), Files: files, SHA256: contracts.HATrustDigest(files)}
		if err := s.ApplyHATrust(ctx, req); err != nil {
			t.Fatal("install", err)
		}
		req.Files, req.Action = nil, "check"
		return req
	}
	now := time.Now().UTC().Truncate(time.Second)
	first, second := install("2", now.Add(-time.Hour)), install("3", now)
	if err := s.CheckRotation(ctx, first, second, strings.Repeat("1", 64)); !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatal("missing record", err)
	}
	mode.Store("lost receipt")
	if digest, err := s.StageRotation(ctx, first, second); digest != "" || !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatal("lost receipt", err)
	}
	mode.Store("normal")
	digest, err := s.StageRotation(ctx, first, second)
	if err != nil || !nodeidentity.ValidFingerprint(digest) {
		t.Fatal("retry", err)
	}
	if err := s.CheckRotation(ctx, first, second, digest); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckRotation(ctx, first, second, strings.Repeat("1", 64)); !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatal("wrong pin", err)
	}
	if err := s.CheckRotation(ctx, first, second, ""); !errors.Is(err, ErrInvalid) {
		t.Fatal("empty pin", err)
	}
	for name, want := range map[string]error{"wrong digest": store.ErrNodeUnavailable, "duplicate": store.ErrNodeUnavailable, "unsupported": ErrHATrustRotationUnsupported} {
		mode.Store(name)
		if got, err := s.StageRotation(ctx, first, second); got != "" || !errors.Is(err, want) {
			t.Fatal(name, err)
		}
	}
	mode.Store("normal")
	q := nodeapi.PostgresReloadRequest{Pair: contracts.HATrustRotationRequest{Current: first, Next: second, Action: "check", Digest: digest}, From: hatruststore.CurrentOnly, To: hatruststore.CurrentOverlap}
	for scenario, want := range map[string]error{"normal": nil, "lost receipt": store.ErrNodeUnavailable, "unsupported": ErrHAPostgresReloadUnsupported} {
		mode.Store(scenario)
		if err := s.ReloadPostgresSeat(ctx, q); !errors.Is(err, want) {
			t.Fatal("postgres", scenario, err)
		}
	}
	mode.Store("normal")
	q.To = hatruststore.NextOnly
	if err := s.ReloadPostgresSeat(ctx, q); !errors.Is(err, ErrInvalid) {
		t.Fatal("phase skip", err)
	}
	first.Action = "remove"
	if err := s.ApplyHATrust(ctx, first); err != nil {
		t.Fatal(err)
	}
	first.Action = "check"
	if err := s.CheckRotation(ctx, first, second, digest); !errors.Is(err, store.ErrNodeUnavailable) {
		t.Fatal("accepted retired CA", err)
	}
}
