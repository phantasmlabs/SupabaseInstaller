package nodeapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

func TestHATrustBoundToRuntimeAndEnrolledGeneration(t *testing.T) {
	input, host := checkInput(t)
	root := t.TempDir()
	runtime := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected project request") })
	writer := NewAgentHandler(input.NodeID, input.Generation, host, root, runtime, false)
	readonly := NewHandler(input.NodeID, input.Generation, host, root)
	base := contracts.HATrustRequest{Action: "probe", Seat: input.Seat, NodeID: input.NodeID, Generation: input.Generation,
		Scope: "sbi-ha-" + input.ReservationID, ServerID: input.ReservationID, ID: strings.Repeat("4", 32),
		ManifestSHA256: strings.Repeat("d", 64), SHA256: strings.Repeat("e", 64), ExpiresAt: input.ExpiresAt.Truncate(time.Second)}
	for _, tc := range []struct {
		name   string
		status int
		edit   func(*contracts.HATrustRequest, *http.Request)
	}{
		{"probe", 204, nil},
		{"no-runtime", 404, nil},
		{"no-peer", 403, func(_ *contracts.HATrustRequest, r *http.Request) { r.TLS = nil }},
		{"wrong-header", 403, func(_ *contracts.HATrustRequest, r *http.Request) { r.Header.Set(GenerationHeader, "8") }},
		{"no-challenge", 403, func(_ *contracts.HATrustRequest, r *http.Request) { r.Header.Del(HAChallengeHeader) }},
		{"wrong-peer", 400, func(v *contracts.HATrustRequest, _ *http.Request) { v.NodeID = "node-b" }},
		{"wrong-generation", 400, func(v *contracts.HATrustRequest, _ *http.Request) { v.Generation++ }},
		{"wrong-path", 400, func(_ *contracts.HATrustRequest, r *http.Request) { r.URL.RawQuery = "x=1" }},
		{"no-keys", 400, func(v *contracts.HATrustRequest, _ *http.Request) { v.Action = "install" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := base
			req := prepareRequest(t, input)
			req.URL.Path = HATrustPath
			if tc.edit != nil {
				tc.edit(&v, req)
			}
			body, _ := json.Marshal(v)
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			w := httptest.NewRecorder()
			h := writer
			if tc.name == "no-runtime" {
				h = readonly
			}
			h.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status %d", w.Code)
			}
			if w.Code == 204 {
				want := HATrustReceipt(req.Header.Get(HAChallengeHeader), nodeidentity.Capabilities(2), body)
				if !SingleHeader(w.Header(), HAReceiptHeader, want) || w.Body.Len() != 0 {
					t.Fatal("unbound certificate response")
				}
			} else if w.Header().Get(HAReceiptHeader) != "" {
				t.Fatal("receipt returned for rejection")
			}
		})
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("probe or rejection created files")
	}
}
