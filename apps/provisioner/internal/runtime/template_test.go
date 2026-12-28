package runtime

import (
	"context"
	"testing"

	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/render"

	"gopkg.in/yaml.v3"
)

type fixtureTemplateSource struct{ snapshot officialtemplate.Snapshot }

func (s fixtureTemplateSource) Resolve(context.Context, string, bool) (officialtemplate.Snapshot, error) {
	return s.snapshot, nil
}

func init() {
	testTemplateSourceFactory = func(*projectfs.Root) templateSource {
		snapshot, err := officialtemplate.ReadSnapshot("../../../../tests/testdata/runtime", "")
		if err != nil {
			panic(err)
		}
		return fixtureTemplateSource{snapshot: snapshot}
	}
}

func TestRuntimeTemplateFixtureIsComplete(t *testing.T) {
	snapshot, err := fixtureTemplateSnapshot()
	if err != nil || len(snapshot.Compose()) == 0 || len(snapshot.EnvExample()) == 0 {
		t.Fatalf("fixture = %#v, %v", snapshot, err)
	}
}

func fixtureTemplateSnapshot() (officialtemplate.Snapshot, error) {
	return testTemplateSourceFactory(nil).Resolve(context.Background(), "self-hosted/latest", false)
}

func fixtureRenderInput(t *testing.T, input render.Input) render.Input {
	t.Helper()
	snapshot, err := fixtureTemplateSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	compose, err := render.LoadOfficialCompose(input.Configuration, snapshot.Files)
	if err != nil {
		t.Fatal(err)
	}
	input.TemplateCompose, err = yaml.Marshal(compose)
	if err != nil {
		t.Fatal(err)
	}
	input.TemplateEnv, input.TemplateFiles = snapshot.EnvExample(), snapshot.Files
	input.ProvisionerImageRef = "supabase-provisioner:test"
	return input
}
