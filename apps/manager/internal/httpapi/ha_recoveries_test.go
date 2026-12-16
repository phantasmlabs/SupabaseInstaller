package httpapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
)

func TestHARegionalRecoveryManagement(t *testing.T) {
	const base = "/api/ha/recoveries"
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	standalone := nodeHTTPClient{handler: NewRouter(RouterOptions{})}
	standalone.request(t, "GET", base, nil, 404, "")
	standalone.request(t, "POST", base+"/project/report", "{}", 404, "")
	anon.request(t, "GET", base, nil, 401, "UNAUTHENTICATED")
	key, secret, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	reg := store.HARecoveryRegistration{HARecoveryIdentity: store.HARecoveryIdentity{
		ProjectID: "project", SystemID: "18446744073709551615", Attempt: strings.Repeat("b", 32), Manifest: strings.Repeat("f", 64), Controller: "new", Witness: "remote", Term: "921",
	}, PublicKey: hex.EncodeToString(key)}
	bad := admin
	bad.csrf = "wrong"
	bad.request(t, "POST", base, reg, 403, "INVALID_CSRF")
	malformed := reg
	malformed.PublicKey = strings.Repeat("0", 64)
	admin.request(t, "POST", base, malformed, 400, "INVALID_HA_REQUEST")
	malformed = reg
	malformed.Witness = reg.Controller
	admin.request(t, "POST", base, malformed, 400, "INVALID_HA_REQUEST")
	pending := admin.request(t, "POST", base, reg, 200, "")
	if !strings.Contains(pending.Body.String(), `"state":"pending"`) || strings.Contains(pending.Body.String(), reg.PublicKey) {
		t.Fatal(pending.Body.String())
	}
	admin.request(t, "POST", base, reg, 409, "HA_RECOVERY_CONFLICT")
	send := func(report store.HARecoveryReport, status int, tamper bool) {
		t.Helper()
		body, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(secret, append([]byte("SBI-HA-RECOVERY-V1\n"), body...))
		if tamper {
			body = append(body, ' ')
		}
		req := httptest.NewRequest("POST", nodeTestOrigin+base+"/project/report", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-HA-Signature", hex.EncodeToString(sig))
		rec := httptest.NewRecorder()
		admin.handler.ServeHTTP(rec, req)
		if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("report wanted %d got %d %s", status, rec.Code, rec.Body.String())
		}
	}
	report := store.HARecoveryReport{HARecoveryIdentity: reg.HARecoveryIdentity, Sequence: 1, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		State: "healthy", Primary: "A", Standbys: []string{"B", "C"}}
	anon.request(t, "POST", base+"/project/report", report, 400, "INVALID_HA_REQUEST")
	send(report, 403, true)
	for _, edit := range []func(*store.HARecoveryReport){
		func(r *store.HARecoveryReport) { r.Term = "920" },
		func(r *store.HARecoveryReport) { r.Term = "922" },
		func(r *store.HARecoveryReport) { r.ProjectID = "different" },
		func(r *store.HARecoveryReport) { r.Standbys = []string{"B", "B"} },
		func(r *store.HARecoveryReport) { r.Standbys = []string{"B"} },
		func(r *store.HARecoveryReport) { r.ObservedAt = time.Now().Add(-3 * time.Minute).Format(time.RFC3339) },
		func(r *store.HARecoveryReport) { r.ObservedAt = time.Now().Add(time.Minute).Format(time.RFC3339) },
	} {
		copy := report
		edit(&copy)
		send(copy, 403, false)
	}
	send(report, 200, false)
	send(report, 409, false)
	report.Sequence = 2
	report.State, report.Primary, report.Standbys = "degraded", "B", []string{"C"}
	send(report, 200, false)
	report.Sequence = 3
	report.State, report.Primary, report.Standbys = "fenced", "", []string{}
	send(report, 200, false)
	list := admin.request(t, "GET", base, nil, 200, "")
	if !strings.Contains(list.Body.String(), `"primary":""`) || !strings.Contains(list.Body.String(), `"standbys":[]`) {
		t.Fatal(list.Body.String())
	}
	report.Sequence = 4
	report.State, report.Primary, report.Standbys = "healthy", "A", []string{"B", "C"}
	send(report, 409, false)
	report.State, report.Primary, report.Standbys = "degraded", "C", []string{"B"}
	send(report, 409, false)
	report.Primary, report.Standbys = "B", []string{"C"}
	send(report, 200, false)
	bad.request(t, "DELETE", base+"/project?revision=5", nil, 403, "INVALID_CSRF")
	admin.request(t, "DELETE", base+"/project?revision=4", nil, 409, "HA_RECOVERY_CONFLICT")
	admin.request(t, "DELETE", base+"/project?revision=5", nil, 200, "")
	send(report, 403, false)
	admin.request(t, "POST", base, reg, 409, "HA_RECOVERY_CONFLICT")
	reg.Attempt = strings.Repeat("c", 32)
	admin.request(t, "POST", base, reg, 200, "")
	send(report, 403, false)
	report.Attempt = reg.Attempt
	send(report, 200, false)
	list = admin.request(t, "GET", base, nil, 200, "")
	var inventory struct{ Recoveries []store.HARecovery }
	if err := json.Unmarshal(list.Body.Bytes(), &inventory); err != nil || len(inventory.Recoveries) != 1 || inventory.Recoveries[0].Primary != "B" || inventory.Recoveries[0].Revision != 8 {
		t.Fatal(list.Body.String())
	}
}
