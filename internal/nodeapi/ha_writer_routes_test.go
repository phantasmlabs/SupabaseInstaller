package nodeapi

import (
	"encoding/json/v2"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestWriterGateRoutes(t *testing.T) {
	dir := t.TempDir()
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	s := ownershipRequest(t)
	s.Action, s.Target, s.Leader = "ready", "B", "B"
	c := WriterIngressConfig{Switch: s, Listen: netip.MustParseAddr("10.2.0.2")}
	raw, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "writer-ingress.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("NODE_HA_WRITER_DIR", dir)
	t.Setenv("NODE_HA_WRITER_INGRESS", "1")
	t.Setenv("NODE_HA_WRITER_IMAGE", "sha256:"+strings.Repeat("a", 64))
	const value = "10.2.0.1:6200,10.2.0.2:6201,10.2.0.3:6202"
	t.Setenv("NODE_HA_WRITER_GATES", value)
	q := contracts.HAWriterRequest{PrimaryID: s.PrimaryID, SeedID: s.SeedID, StandbyID: s.StandbyID, SystemID: s.SystemID, DCS: s.DCS}
	if routes, e := CheckWriterRoutes(&q); e != nil || routes[1].Addr() != c.Listen {
		t.Fatal(routes, e)
	}
	q.DCS.Action = "stop"
	if _, e := CheckWriterRoutes(&q); e != nil {
		t.Fatal(e)
	}
	q.SystemID = "other"
	if _, e := CheckWriterRoutes(&q); e == nil {
		t.Fatal("different system")
	}
	for _, bad := range []string{"off", value + ",", strings.Replace(value, "6202", "6201", 1), strings.Replace(value, "0.2:", "0.5:", 1), strings.Replace(value, "0.3:", "0.1:", 1), strings.Replace(value, "10.2.0.1", "8.8.8.8", 1)} {
		t.Setenv("NODE_HA_WRITER_GATES", bad)
		if _, e := CheckWriterRoutes(nil); e == nil {
			t.Fatal(bad)
		}
	}
	t.Setenv("NODE_HA_WRITER_GATES", value)
	t.Setenv("NODE_HA_WRITER_INGRESS", "")
	if _, e := CheckWriterRoutes(nil); e == nil {
		t.Fatal("missing local gate")
	}
}
