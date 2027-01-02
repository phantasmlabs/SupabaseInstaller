package project

import (
	"reflect"
	"testing"

	"supabase-manager/internal/contracts"
)

// Legacy rows may omit defaults. Explicit updates must never inherit
// that exception (a1c8ed53, 2a763ad6).
func FuzzStoredConfiguration(f *testing.F) {
	for _, size := range []int64{-1, 0, 1<<20 - 1, 1 << 20, 5 << 30, 5<<30 + 1} {
		f.Add(size, 0, true, "")
		f.Add(size, 7200, false, "replace")
	}
	f.Fuzz(func(t *testing.T, size int64, expiry int, set bool, action string) {
		cfg := DefaultConfiguration(contracts.PresetLightweight)
		cfg.Storage.UploadFileSizeLimit = size
		cfg.Auth.JWTExpiry = expiry
		p := contracts.OAuthProviderConfig{SecretSet: set}
		p.Secret.Action = action
		cfg.Auth.OAuth = map[string]contracts.OAuthProviderConfig{"github": p}
		v := contracts.FunctionVariable{ValueSet: set}
		v.Value.Action = action
		cfg.Functions.Variables = []contracts.FunctionVariable{v}
		normalized := NormalizeStoredConfiguration(cfg)
		if cfg.Auth.OAuth["github"].Secret.Action != action || cfg.Functions.Variables[0].Value.Action != action {
			t.Fatal("normalization modified its input through shared collections")
		}
		if !reflect.DeepEqual(normalized, NormalizeStoredConfiguration(normalized)) {
			t.Fatal("not idempotent")
		}
		if size == 0 {
			size = 50 << 20
		}
		if expiry == 0 {
			expiry = 3600
		}
		if set && action == "" {
			action = "retain"
		}
		if normalized.Storage.UploadFileSizeLimit != size || normalized.Auth.JWTExpiry != expiry || normalized.Auth.OAuth["github"].Secret.Action != action || normalized.Functions.Variables[0].Value.Action != action {
			t.Fatal("changed explicit value or failed to restore missing default")
		}
		for _, legacy := range []bool{true, false} {
			var errs ValidationError
			validateStorage(cfg.Storage, &errs, legacy)
			n := cfg.Storage.UploadFileSizeLimit
			valid := (n >= 1<<20 && n <= 5<<30) || (legacy && n == 0)
			if _, rejected := errs.Fields["storage.uploadFileSizeLimit"]; rejected == valid {
				t.Fatal("incorrect upload limit boundary")
			}
		}
	})
}

// Exhaustive equivalence over the full finite Services domain. Fail when a
// new switch is added so its dependency contract cannot silently escape.
func TestAllServiceDependencyCombinations(t *testing.T) {
	var s contracts.Services
	fields := reflect.ValueOf(&s).Elem()
	if fields.NumField() != 14 {
		t.Fatal("update service dependency model")
	}
	for mask := 0; mask < 1<<14; mask++ {
		for i := 0; i < 14; i++ {
			fields.Field(i).SetBool(mask&(1<<i) != 0)
		}
		// A mandatory database discharges the redundant per-service DB edges.
		public := s.Auth || s.REST || s.Realtime || s.Storage || s.Studio || s.Functions
		valid := s.Database && (!public || s.Gateway) && (!s.Studio || s.PostgresMeta) &&
			(!s.Imgproxy || s.Storage) && (!s.Storage || s.REST) && s.Logs == s.Vector
		var result ValidationError
		validateServicesConfiguration(s, &result)
		if (len(result.Fields) == 0) != valid {
			t.Fatalf("counterexample: %+v: %v", s, result.Fields)
		}
	}
}
