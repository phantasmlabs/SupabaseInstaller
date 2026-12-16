//go:build integration

package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"reflect"
	"testing"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

func checkBootstrapAllocation(t *testing.T, admin *nodeHTTPClient, reopen func() http.Handler, faults *stageFaults, r contracts.HAReservation, a contracts.HAStage, files [3]string) contracts.HAAllocation {
	t.Helper()
	const list = "/api/ha/allocations"
	target := list + "/" + r.ID
	hold := "/api/ha/reservations/" + r.ID
	stage := "/api/ha/stages/" + a.ID
	read := func() []contracts.HAAllocation {
		t.Helper()
		return bootstrapReply[struct{ Allocations []contracts.HAAllocation }](t, admin.request(t, "GET", list, nil, 200, "")).Allocations
	}

	// A past successful check is insufficient if the bytes have since changed.
	data, err := os.ReadFile(files[1])
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(files[1], []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	admin.request(t, "POST", stage+"/allocate", nil, 409, "HA_STAGE_CHANGED")
	if len(read()) != 0 {
		t.Fatal("allocated with changed configuration")
	}
	if err = os.WriteFile(files[1], data, 0600); err != nil {
		t.Fatal(err)
	}

	// Simulate an unavailable peer just after commit. Cleanup must survive a
	// Manager restart without releasing any claims or allocating a second scope.
	faults.blockCleanup.Store(true)
	response := admin.request(t, "POST", stage+"/allocate", nil, 201, "")
	original := bootstrapReply[contracts.HAAllocation](t, response)
	if original.ID != r.ID || original.StageID != a.ID || original.State != "allocated" || original.Members != a.Members ||
		original.Scope != "sbi-ha-"+r.ID || !reflect.DeepEqual(original.Plan, r.Plan) ||
		habootstrap.ValidateAllocation(original) != nil {
		t.Fatal("invalid durable allocation")
	}
	for _, key := range []string{"password", "10.1.1.1", "fingerprint", "PRIVATE KEY"} {
		if bytes.Contains(response.Body.Bytes(), []byte(key)) {
			t.Fatal("private data in allocation")
		}
	}
	admin.handler = reopen()
	records := read()
	if len(records) != 1 || !reflect.DeepEqual(records[0], original) {
		t.Fatal("allocation lost after reopen")
	}
	replay := bootstrapReply[contracts.HAAllocation](t, admin.request(t, "POST", stage+"/allocate", nil, 200, ""))
	if !reflect.DeepEqual(replay, original) {
		t.Fatal("replayed allocation changed")
	}
	admin.request(t, "DELETE", hold, nil, 404, "HA_RESERVATION_NOT_FOUND")
	admin.request(t, "POST", hold+"/verify", nil, 404, "HA_RESERVATION_NOT_FOUND")
	admin.request(t, "POST", target+"/verify", nil, 503, "HA_STAGE_CLEANUP_PENDING")
	admin.request(t, "POST", target+"/server", map[string]string{"slug": "bee"}, 503, "HA_STAGE_CLEANUP_PENDING")
	admin.request(t, "DELETE", target, nil, 409, "HA_ALLOCATION_CONFLICT")
	admin.request(t, "POST", "/api/ha/reservations", r.Plan, 409, "HA_RESERVATION_CONFLICT")
	faults.blockCleanup.Store(false)
	admin.request(t, "DELETE", stage, nil, 204, "")
	for _, file := range files {
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("stage file survived cleanup")
		}
	}
	// Reload from disk again, after temporary material has gone.
	admin.handler = reopen()
	current := bootstrapReply[contracts.HAAllocation](t, admin.request(t, "POST", target+"/verify", nil, 200, ""))
	if !reflect.DeepEqual(current, original) {
		t.Fatal("allocation changed after stage cleanup")
	}
	admin.request(t, "POST", "/api/ha/reservations", r.Plan, 409, "HA_RESERVATION_CONFLICT")
	return current
}
