package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

func TestHAFunctionBoundary(t *testing.T) {
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/functions"
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	bad := admin
	bad.csrf = "expired"
	drain := path + "/drain/" + strings.Repeat("a", 32) + "/echo/" + strings.Repeat("b", 64)
	admin.request(t, "POST", drain, nil, 409, "HA_FUNCTION_CONFLICT")
	admin.request(t, "POST", drain, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "POST", drain+"x", nil, 400, "HA_FUNCTION_INVALID")
	resume := strings.Replace(drain, "/drain/", "/resume/", 1)
	admin.request(t, "POST", resume, nil, 409, "HA_FUNCTION_CONFLICT")
	rollback := path + "/rollback-batch"
	admin.request(t, "POST", rollback, `{"expected":"other","batch":{}}`, 400, "HA_FUNCTION_INVALID")
	admin.request(t, "POST", rollback, `{"batch":{},"force":true}`, 400, "HA_FUNCTION_INVALID")
	batch := path + "/rollout-batch"
	admin.request(t, "POST", batch, `{"isolated":false}`, 400, "HA_FUNCTION_INVALID")
	admin.request(t, "POST", batch, `{"isolated":true,"force":true}`, 400, "HA_FUNCTION_INVALID")
	for _, p := range []string{path, path + "/select", drain, resume, batch, rollback} {
		bad.request(t, "POST", p, "{}", 403, "INVALID_CSRF")
		admin.request(t, "POST", p+"?force=1", "{}", 400, "HA_FUNCTION_INVALID")
	}
	admin.request(t, "POST", path, `{"name":"demo","files":{"index.ts":"import './a.ts'","a.ts":"export const value=1"}}`, 409, "HA_FUNCTION_CONFLICT")
	for _, body := range []string{
		`{"name":"ok","files":{"index.ts":"a","../a.ts":"b"}}`,
		`{"name":"ok","files":{"index.ts":"a","a.ts":"b","a.ts":"c"}}`,
		`{"name":"ok","source":"a","files":{"index.ts":"a","a.ts":"b"}}`,
		`{"name":"main","source":"test"}`, `{"name":"health","source":"test"}`,
		`{"name":"ok","source":"test","active":true}`, `{"name":"ok","source":"test","source":"override"}`,
		`{"name":"ok","source":"\u0000"}`, `{"name":"ok","source":"` + strings.Repeat("a", 16385) + `"}`,
	} {
		admin.request(t, "POST", path, body, 400, "HA_FUNCTION_INVALID")
	}
	for _, body := range []string{
		`{"name":"ok","expected":""}`, `{"name":"ok","expected":"","sha256":null}`, `{"name":"ok","expected":"bad","sha256":""}`, `{"name":"ok","sha256":"","expected":""}`,
	} {
		admin.request(t, "POST", path+"/select", body, 400, "HA_FUNCTION_INVALID")
	}
	admin.request(t, "GET", path, nil, 409, "HA_FUNCTION_CONFLICT")
}

func TestHAFunctionTokenAndRemovalBoundary(t *testing.T) {
	const path = "/api/ha/servers/0123456789abcdef0123456789abcdef/functions"
	target := path + "/echo/" + strings.Repeat("c", 64)
	admin, _, _ := newNodeHTTPClient(t)
	bad := admin
	bad.csrf = "expired"
	bad.request(t, "POST", path+"/token", "{}", 403, "INVALID_CSRF")
	bad.request(t, "DELETE", target, nil, 403, "INVALID_CSRF")
	admin.request(t, "DELETE", target, "{}", 400, "INVALID_HA_REQUEST")
	admin.request(t, "DELETE", path+"/echo/invalid", nil, 400, "HA_FUNCTION_INVALID")
	admin.request(t, "DELETE", target, nil, 409, "HA_FUNCTION_CONFLICT")
	admin.request(t, "POST", path+"/token", `{"password":"x","role":"service_role"}`, 400, "HA_FUNCTION_INVALID")
	r := admin.request(t, "POST", path+"/token", `{"password":"not-the-password"}`, 401, "RECENT_AUTH_REQUIRED")
	if strings.Contains(r.Body.String(), "not-the-password") || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unsafe token reply")
	}
	admin.request(t, "POST", path+"/token", `{"password":"correct horse battery staple"}`, 409, "HA_FUNCTION_CONFLICT")
}

type functionReceiptFixture struct{ hapreflight.ReservationStore }

func (functionReceiptFixture) StageHAFunction(_ context.Context, id, name, sha string, _ []byte) (contracts.HAFunctionVersion, error) {
	return contracts.HAFunctionVersion{OperationID: strings.Repeat("f", 32), ServerID: id, Name: name, SHA256: sha, CreatedAt: time.Unix(17, 0).UTC()}, nil
}

func TestHAFunctionUploadReceipt(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerHAFunctions(mux, hapreflight.Reservations{Store: functionReceiptFixture{}, Cipher: cipher}, nil)
	for _, representation := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/api/ha/servers/"+id+"/functions", strings.NewReader(`{"name":"echo","source":"sensitiveFunctionBody"}`))
		req.Header.Set("Content-Type", "application/json")
		if representation {
			req.Header.Set("Prefer", "return=representation")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Header().Get("X-Operation-ID") != strings.Repeat("f", 32) || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "sensitiveFunctionBody") {
			t.Fatal("unsafe upload receipt", w.Code)
		}
		if !representation {
			if w.Code != 204 || w.Body.Len() != 0 {
				t.Fatal("legacy response changed")
			}
			continue
		}
		var got contracts.HAFunctionVersion
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.OperationID != w.Header().Get("X-Operation-ID") || got.Name != "echo" || got.ServerID != id || got.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("sensitiveFunctionBody"))) {
			t.Fatal("unexpected receipt", got)
		}
	}
}
