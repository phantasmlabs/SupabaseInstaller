package nodeapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/nodeidentity"
	"testing"
	"time"
)

func reloadFixture(t *testing.T, dir string) (PostgresReloadRequest, func(PostgresReloadRequest, int)) {
	t.Helper()
	input, host := checkInput(t)
	root := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	issue := func(id string, at time.Time) contracts.HATrustRequest {
		r := contracts.HATrustRequest{ID: strings.Repeat(id, 32), ServerID: input.ReservationID, ManifestSHA256: strings.Repeat("c", 64), Scope: "sbi-ha-" + input.ReservationID, NodeID: input.NodeID, Generation: input.Generation, Seat: input.Seat, Action: "install", ExpiresAt: at.Add(23*time.Hour + 55*time.Minute)}
		b, err := hapki.Issue(r.Scope, at)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Clear()
		pg, err := hapki.IssuePostgres(r.Scope, at)
		if err != nil {
			t.Fatal(err)
		}
		r.Files = maps.Clone(b.Members[0].Etcd)
		maps.Copy(r.Files, b.Members[0].Patroni)
		maps.Copy(r.Files, pg[0])
		r.SHA256 = contracts.HATrustDigest(r.Files)
		if err := hatruststore.Apply(t.Context(), root, r); err != nil {
			t.Fatal(err)
		}
		r.Action, r.Files = "check", nil
		return r
	}
	a, b := issue("1", now.Add(-time.Hour)), issue("2", now)
	digest, err := hatruststore.StageRotation(t.Context(), root, a, b)
	if err != nil {
		t.Fatal(err)
	}
	pair := contracts.HATrustRotationRequest{Current: a, Next: b, Action: "check", Digest: digest}
	if err := os.Mkdir(filepath.Join(dir, "tls"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := hatruststore.WithReloadFiles(t.Context(), root, pair, hatruststore.CurrentOnly, func(files map[string][]byte) error {
		for _, n := range contracts.HAPostgresTrustFiles {
			if err := os.WriteFile(filepath.Join(dir, "tls", n), files[n], 0600); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := NewAgentHandler(input.NodeID, input.Generation, host, root, http.NotFoundHandler(), false)
	return PostgresReloadRequest{Pair: pair, From: "current", To: "current-dual"}, func(q PostgresReloadRequest, status int) {
		t.Helper()
		req := prepareRequest(t, input)
		req.URL.Path = HAPostgresReloadPath
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		req.ContentLength = int64(len(raw))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		expected := ""
		if status == 204 {
			expected = HAPostgresReloadReceipt(req.Header.Get(HAChallengeHeader), nodeidentity.Capabilities(2), raw)
		}
		if w.Code != status || w.Body.Len() != 0 || w.Header().Get(HAReceiptHeader) != expected {
			t.Fatalf("reload %s -> %s status %d, expected %d", q.From, q.To, w.Code, status)
		}
	}
}

func pinReload(t *testing.T, dir string, q PostgresReloadRequest) {
	t.Helper()
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"sha256":"%x","endpoint":"127.0.0.1:15432"}`, sha256.Sum256(raw))
	if err := os.WriteFile(filepath.Join(dir, "reload.json"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAgentPostgresReloadAuthorization(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	q, call := reloadFixture(t, dir)
	t.Setenv("NODE_HA_PG_RELOAD_DIR", "")
	call(q, 404)
	wrong := q
	wrong.Pair.Current.Generation++
	wrong.Pair.Next.Generation++
	call(wrong, 400)
	t.Setenv("NODE_HA_PG_RELOAD_DIR", dir)
	call(q, 409)
	if err := os.Mkdir(filepath.Join(dir, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	pinReload(t, dir, q)
	wrong = q
	wrong.To = "next-dual"
	call(wrong, 409)
	call(q, 409)
}
