package render

import (
	"fmt"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
)

func TestPropertyR2Signing(t *testing.T) {
	for i := 0; i < 32; i++ {
		cfg := testConfiguration()
		cfg.Services.Storage = true
		cfg.Storage = contracts.StorageConfig{Backend: contracts.StorageBackendR2, AccountID: fmt.Sprintf("account%d", i), Bucket: "bucket", Region: fmt.Sprintf("legacy-%d", i), ForcePathStyle: i%2 == 0}
		env, _, err := renderEnvironment(Input{Slug: "r2", APIPort: 18001, Configuration: cfg}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{"GLOBAL_S3_PROTOCOL=https", "GLOBAL_S3_FORCE_PATH_STYLE=true", "REGION=auto"} {
			if !strings.Contains(env, "\n"+line+"\n") {
				t.Fatalf("missing %s at %d", line, i)
			}
		}
	}
}

// Exhaust all C0/C1 and printable Latin-1 runes, at each boundary.
func TestPropertyMultilineEnv(t *testing.T) {
	for r := rune(0); r <= 255; r++ {
		control := r < 32 || r >= 127 && r <= 159
		for _, s := range []string{string(r) + "end", "a" + string(r) + "b", "start" + string(r)} {
			values := map[string]string{"VALUE": s}
			if (validateDotEnvValues(values) != nil) != control || (validateFunctionDotEnvValues(values) != nil) != (control && r != 9 && r != 10 && r != 13) {
				t.Fatalf("unexpected control handling at %U", r)
			}
		}
	}
}
