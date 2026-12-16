package runtime

import (
	"errors"
	"fmt"
	"strings"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestPropertyStorageMigration(t *testing.T) {
	for _, backend := range []contracts.StorageBackend{contracts.StorageBackendR2, contracts.StorageBackendS3, contracts.StorageBackendAWSS3} {
		for mask := 0; mask < 64; mask++ {
			before := contracts.StorageConfig{Backend: backend, Region: "legacy"}
			after := before
			for i, p := range []*string{&after.Region, &after.Bucket, &after.AccountID, &after.Endpoint, &after.LocalPath} {
				if mask&(1<<i) != 0 {
					*p = "updated"
				}
			}
			if mask&32 != 0 {
				after.Backend = contracts.StorageBackendLocal
			}
			changed := mask > 1 || mask == 1 && backend != contracts.StorageBackendR2
			if storageLocationChanged(before, after) != changed || storageLocationChanged(after, before) != changed {
				t.Fatalf("%s %d", backend, mask)
			}
		}
	}
}
func TestPropertySecretDiagnostics(t *testing.T) {
	var req contracts.ReconcileProjectRequest
	for i, field := range []*string{&req.Secrets.SupabasePublishableKey, &req.Secrets.SupabaseSecretKey, &req.Secrets.AnonKeyAsymmetric, &req.Secrets.ServiceRoleKeyAsymmetric, &req.Secrets.JWTKeys, &req.Secrets.JWTJWKS} {
		for n := 16; n <= 96; n += 8 {
			*field = fmt.Sprintf("sample%d%s", i, strings.Repeat("z", n))
			cause := errors.New("failed using " + *field + " and " + *field)
			rotation := contracts.RotateDatabasePasswordRequest{Secrets: req.Secrets}
			for _, out := range []string{redactedReconcileDiagnostic(req, cause), redactedRotationFailureDiagnostic(rotation, cause)} {
				if out == "" || strings.Contains(out, *field) {
					t.Fatalf("invalid diagnostic for field %d length %d", i, n)
				}
			}
			*field = ""
		}
	}
}
func TestPropertyRateLimitRetryUTC(t *testing.T) {
	for offset := -12 * 60; offset <= 14*60; offset += 15 {
		reset := time.Date(2026, 12, 31, 23, 59, 59, 0, time.FixedZone("local", offset*60))
		cause := fmt.Errorf("fetch: %w", &officialtemplate.RateLimitError{Reset: reset})
		msg := redactedReconcileDiagnostic(contracts.ReconcileProjectRequest{}, cause)
		if !strings.Contains(msg, reset.UTC().Format(time.RFC3339)) {
			t.Fatalf("offset %d: %s", offset, msg)
		}
	}
}
