//go:build integration

package runtime

import (
	"context"

	"supabase-manager/apps/provisioner/internal/officialtemplate"
)

// UseIntegrationTemplate is compiled only into offline integration tests.
func (b *Backend) UseIntegrationTemplate(s officialtemplate.Snapshot) {
	b.templates = offlineTemplate{s}
}

type offlineTemplate struct{ snapshot officialtemplate.Snapshot }

func (s offlineTemplate) Resolve(context.Context, string, bool) (officialtemplate.Snapshot, error) {
	return s.snapshot, nil
}
