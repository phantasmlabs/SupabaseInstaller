//go:build integration

package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
	"supabase-manager/internal/nodeapi"
	"supabase-manager/internal/nodeidentity"
)

// Only seat C passes through this fault injector. Exercise the real handler,
// including mTLS and disk writes, then suppress the acknowledgement.
type stageFaults struct {
	seedWrites   atomic.Int32
	blockBuild   atomic.Bool
	loseReply    atomic.Bool
	loseSwitch   atomic.Bool
	blockCleanup atomic.Bool
	legacy       atomic.Bool
}

func (f *stageFaults) intercept(t *testing.T, handler http.Handler, w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == nodeapi.HASwitchPath && f.loseSwitch.Load() {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req contracts.HASwitchRequest
		if err != nil || json.Unmarshal(body, &req) != nil {
			t.Error("invalid switch request")
			w.WriteHeader(400)
			return true
		}
		if (req.Action == "enable" || req.Action == "disable") && f.loseSwitch.CompareAndSwap(true, false) {
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, r)
			if result.Code != 204 {
				t.Errorf("switch failed before fault injection: %d", result.Code)
			}
			w.WriteHeader(503)
			return true
		}
	}
	if r.URL.Path == nodeapi.HADCSPath && f.blockCleanup.Load() {
		w.WriteHeader(503)
		return true
	}
	if r.URL.Path == nodeapi.HATrustPath || r.URL.Path == nodeapi.HAWorkspacePath {
		return f.interceptTrust(t, handler, w, r)
	}
	if r.URL.Path == nodeidentity.BuildPath && f.blockBuild.Load() {
		http.Error(w, "private-agent-detail", http.StatusServiceUnavailable)
		return true
	}
	if r.URL.Path != nodeidentity.HAStagePath {
		return false
	}
	if f.legacy.Load() {
		http.NotFound(w, r)
		return true
	}
	b, err := io.ReadAll(r.Body)
	var req contracts.HAStageRequest
	if err != nil || json.Unmarshal(b, &req) != nil {
		t.Error("invalid stage body")
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	if req.Action == "discard" && f.blockCleanup.Load() {
		w.WriteHeader(503)
		return true
	}
	if req.Action != "stage" || !f.loseReply.Swap(false) {
		return false
	}
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, r)
	if reply.Code != 204 {
		t.Errorf("stage before lost response: %d", reply.Code)
	}
	http.Error(w, "private-agent-detail", 503)
	return true
}

func testStageRouting(t *testing.T, admin nodeHTTPClient, action string, r contracts.HAReservation, roots [3]string, faults *stageFaults) {
	t.Helper()
	const list = "/api/ha/stages"
	attempts := func(count int) []contracts.HAStage {
		t.Helper()
		var out struct{ Stages []contracts.HAStage }
		raw := admin.request(t, "GET", list, nil, 200, "").Body.Bytes()
		if json.Unmarshal(raw, &out) != nil || len(out.Stages) != count || bytes.Contains(raw, []byte("private-agent-detail")) {
			t.Fatalf("expected %d active stages", count)
		}
		return out.Stages
	}
	files := func(index, n int) []string {
		t.Helper()
		dir := filepath.Join(roots[index], ".ha-stage-"+r.Plan.Members[index].NodeID)
		names, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil || len(names) != n {
			t.Fatalf("seat %d: found %d configurations, want %d", index, len(names), n)
		}
		return names
	}
	faults.legacy.Store(true)
	admin.request(t, "POST", action+"/stage", nil, 409, "HA_STAGE_UNSUPPORTED")
	faults.legacy.Store(false)
	attempts(0)
	for i := range roots {
		files(i, 0)
	}
	faults.loseReply.Store(true)
	raw := admin.request(t, "POST", action+"/stage", nil, 502, "HA_STAGE_FAILED").Body.Bytes()
	if faults.loseReply.Load() || bytes.Contains(raw, []byte("private-agent-detail")) {
		t.Fatal("lost-reply path not handled")
	}
	attempts(0)
	for i := range roots {
		files(i, 0)
	}

	faults.loseReply.Store(true)
	faults.blockCleanup.Store(true)
	admin.request(t, "POST", action+"/stage", nil, 503, "HA_STAGE_CLEANUP_PENDING")
	failed := attempts(1)[0]
	if failed.State != "discarding" || failed.Members[2].State == "discarded" {
		t.Fatal("incomplete cleanup marked successful")
	}
	files(0, 0)
	files(1, 0)
	files(2, 1)
	admin.request(t, "DELETE", action, nil, 409, "HA_RESERVATION_CONFLICT")
	faults.blockCleanup.Store(false)
	admin.request(t, "DELETE", list+"/"+failed.ID, nil, 204, "")
	files(2, 0)
	attempts(0)

	var staged contracts.HAStage
	var preview contracts.HAVerification
	if json.Unmarshal(admin.request(t, "POST", action+"/verify", nil, 200, "").Body.Bytes(), &preview) != nil || preview.DatabasePreview == nil {
		t.Fatal("missing preview before staging")
	}
	raw = admin.request(t, "POST", action+"/stage", nil, 201, "").Body.Bytes()
	if json.Unmarshal(raw, &staged) != nil || staged.State != "staged" || staged.ID == failed.ID || staged.ReservationID != r.ID || attempts(1)[0] != staged {
		t.Fatal("invalid stage after retry")
	}
	admin.request(t, "POST", action+"/stage", nil, 409, "HA_RESERVATION_CONFLICT")
	verifyStage := list + "/" + staged.ID + "/verify"
	admin.request(t, "POST", verifyStage, nil, 200, "")
	admin.request(t, "DELETE", action, nil, 409, "HA_RESERVATION_CONFLICT")
	for i, m := range staged.Members {
		file := files(i, 1)[0]
		data, err := os.ReadFile(file)
		hash := sha256.Sum256(data)
		var payload struct {
			contracts.HAPrepareRequest
			AttemptID string
			Member    haconfig.Member
			Scope     string
			Writer    json.RawMessage
		}
		if err != nil || m.State != "verified" || hex.EncodeToString(hash[:]) != m.SHA256 ||
			json.Unmarshal(data, &payload) != nil || payload.AttemptID != staged.ID || payload.ReservationID != r.ID ||
			payload.Member.Seat != m.Seat || payload.Member.NodeID != m.NodeID || payload.NodeID != m.NodeID ||
			bytes.Contains(data, []byte("password")) || bytes.Contains(data, []byte("never-send-to-node")) {
			t.Fatalf("incorrect seat artifact %d", i)
		}
		want := preview.DatabasePreview.Members[i]
		if payload.Scope != preview.DatabasePreview.Scope || !reflect.DeepEqual(payload.Member, want) ||
			(want.WriterPort > 0 && !bytes.Equal(payload.Writer, preview.DatabasePreview.Writer)) ||
			(want.WriterPort == 0 && len(payload.Writer) != 0) {
			t.Fatalf("seat %d does not match the verified database preview", i)
		}
		if i == 2 {
			// An unrelated file at the same path may never be removed by rollback.
			if err := os.WriteFile(file, []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			admin.request(t, "POST", verifyStage, nil, 409, "HA_STAGE_CHANGED")
			if attempts(1)[0] != staged {
				t.Fatal("readback altered staging state")
			}
			admin.request(t, "DELETE", list+"/"+staged.ID, nil, 503, "HA_STAGE_CLEANUP_PENDING")
			if current, err := os.ReadFile(file); err != nil || string(current) != "changed" {
				t.Fatal("modified configuration removed")
			}
			if err := os.WriteFile(file, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 2 {
		admin.request(t, "DELETE", list+"/"+staged.ID, nil, 204, "")
	}
	admin.request(t, "POST", verifyStage, nil, 409, "HA_STAGE_CHANGED")
	for i := range roots {
		files(i, 0)
	}
	attempts(0)
}
