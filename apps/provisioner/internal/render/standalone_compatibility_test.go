package render

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

// Compare the pre-migration output (Compose, ports, mounts, environment,
// templates and service list) without writing credentials to the test log.
func TestStandaloneRenderMatrix(t *testing.T) {
	baseline, err := os.ReadFile("testdata/standalone-render.sha256")
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]string)
	for _, row := range strings.Split(strings.TrimSpace(string(baseline)), "\n") {
		name, digest, ok := strings.Cut(row, " ")
		if !ok || len(digest) != 64 || want[name] != "" {
			t.Fatalf("invalid baseline row %q", row)
		}
		want[name] = digest
	}
	if len(want) != 16 {
		t.Fatalf("expected 16 render fixtures, got %d", len(want))
	}
	for _, preset := range []contracts.Preset{contracts.PresetLightweight, contracts.PresetStandard, contracts.PresetFull, contracts.PresetCustom} {
		cfg := testConfiguration()
		switch preset {
		case contracts.PresetStandard, contracts.PresetFull:
			cfg.Services.Realtime, cfg.Services.Storage = true, true
			cfg.Services.Functions, cfg.Services.Supavisor = true, true
			if preset == contracts.PresetFull {
				cfg.Services.Imgproxy, cfg.Services.Logs, cfg.Services.Vector = true, true, true
			}
		case contracts.PresetCustom:
			cfg.Services.Functions = true
		}
		for _, gateway := range []contracts.Gateway{contracts.GatewayEnvoy, contracts.GatewayKong} {
			cfg.Network.Gateway = gateway
			for _, profile := range []string{"compact", "upstream"} {
				name := string(preset) + "/" + string(gateway) + "/" + profile
				t.Run(name, func(t *testing.T) {
					input := Input{
						Slug: "bee", APIPort: 18001, Configuration: cfg, UseUpstreamResources: profile == "upstream",
						RuntimeSecrets: map[string]string{SecretLogsPublic: "public", SecretLogsPrivate: "private"},
					}
					fresh, err := Project(input)
					if err != nil {
						t.Fatal(err)
					}
					// Keep the original fixture hashes for populated legacy roots.
					// A new project changes only the file backend's directory prefix.
					input.PreviousFilePrefix = new(string)
					out, err := Project(input)
					if err != nil {
						t.Fatal(err)
					}
					const legacy = "GLOBAL_S3_BUCKET=\"\"\n"
					if strings.Count(out.Env, legacy) != 1 || fresh.Env != strings.Replace(out.Env, legacy, "GLOBAL_S3_BUCKET=stub\n", 1) {
						t.Fatal("unexpected fresh Storage environment")
					}
					fresh.Env = out.Env
					if !reflect.DeepEqual(out, fresh) {
						t.Fatal("the Storage prefix changed other rendered files")
					}
					payload, err := json.Marshal(out)
					if err != nil {
						t.Fatal(err)
					}
					if got := fmt.Sprintf("%x", sha256.Sum256(payload)); got != want[name] {
						t.Fatalf("render changed: got %s, baseline %s", got, want[name])
					}
				})
			}
		}
	}
}
