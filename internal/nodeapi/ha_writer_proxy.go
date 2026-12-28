package nodeapi

import (
	"os"
	"strings"

	"supabase-manager/internal/nodeidentity"
)

func writerEnabled() bool {
	id, ok := strings.CutPrefix(os.Getenv("NODE_HA_WRITER_IMAGE"), "sha256:")
	return ok && nodeidentity.ValidFingerprint(id)
}
