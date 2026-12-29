package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/store"
)

const policyID = "0123456789abcdef0123456789abcdef"
const policyPath = "/api/ha/servers/" + policyID + "/backup-policy"
const policyBody = `{"revision":0,"systemId":"18446744073709551615","enabled":true,"timeUTC":"10:30"}`

func TestHABackupPolicyAuthorization(t *testing.T) {
	admin, _, _ := newNodeHTTPClient(t)
	bad := admin
	bad.csrf = "stale"
	bad.request(t, "PUT", policyPath, policyBody, 403, "INVALID_CSRF")
	admin.request(t, "GET", policyPath, nil, 409, "HA_BACKUP_POLICY_CONFLICT")
	admin.request(t, "PUT", policyPath, policyBody, 409, "HA_BACKUP_POLICY_CONFLICT")
	admin.request(t, "GET", policyPath+"?extra=1", nil, 400, "INVALID_HA_REQUEST")
	for _, bad := range []string{
		"{}",
		strings.Replace(policyBody, "10:30", "1:30", 1),
		strings.Replace(policyBody, "10:30", "24:00", 1),
		strings.Replace(policyBody, "10:30", `12:00\n[Service]`, 1),
		strings.Replace(policyBody, "615", "616", 1),
		strings.Replace(policyBody, `"revision":0,`, "", 1),
		strings.Replace(policyBody, `"enabled":true`, `"enabled":null`, 1),
		strings.Replace(policyBody, `"enabled":true`, `"enabled":true,"enabled":true`, 1),
		strings.Replace(policyBody, `"enabled":true`, `"enabled":true,"command":"no"`, 1),
	} {
		admin.request(t, "PUT", policyPath, bad, 400, "INVALID_HA_REQUEST")
	}
}

type fakePolicies struct {
	hapreflight.ReservationStore
	policy store.HABackupPolicy
}

func (f *fakePolicies) HABackupPolicy(context.Context, string) (store.HABackupPolicy, error) {
	return f.policy, nil
}
func (f *fakePolicies) SaveHABackupPolicy(_ context.Context, p store.HABackupPolicy) error {
	if p.Revision != f.policy.Revision || p.SystemID != f.policy.SystemID {
		return store.ErrHAConflict
	}
	p.Revision++
	f.policy = p
	return nil
}

func TestHABackupPolicyExport(t *testing.T) {
	db := &fakePolicies{policy: store.HABackupPolicy{ServerID: policyID, SystemID: "18446744073709551615", TimeUTC: "02:00"}}
	mux := http.NewServeMux()
	registerHABackupPolicy(mux, hapreflight.Reservations{Store: db}, func(http.ResponseWriter, *http.Request) bool { return true })
	client := nodeHTTPClient{handler: mux}
	put := client.request(t, "PUT", policyPath, policyBody, 200, "")
	client.request(t, "PUT", policyPath, policyBody, 409, "HA_BACKUP_POLICY_CONFLICT")
	get := client.request(t, "GET", policyPath, nil, 200, "")
	var got struct {
		store.HABackupPolicy
		TimerDropIn string
		Identity    string
	}
	if put.Body.String() != get.Body.String() || get.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("policy response mismatch")
	}
	if err := json.Unmarshal(get.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.HABackupPolicy != db.policy || !got.Enabled || got.Revision != 1 || got.ServerID != policyID || got.Identity != "SYSTEM_ID=18446744073709551615\n" || got.TimerDropIn != "[Timer]\nOnCalendar=\nOnCalendar=*-*-* 10:30:00 UTC\n" {
		t.Fatal(got)
	}
}
