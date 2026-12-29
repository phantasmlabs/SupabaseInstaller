package hapgprimary

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestStoppedSeatResolvesOnlyOwnedDetachedDockerPaths(t *testing.T) {
	w := contracts.HAWorkspaceRequest{Scope: "sbi-ha-example", Seat: "A"}
	foreign, attached := false, false
	run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		name := args[len(args)-1]
		switch args[0] + " " + args[1] {
		case "container ls":
			if attached {
				return []byte("active"), nil
			}
		case "volume ls":
			return []byte(strings.TrimSuffix(strings.TrimPrefix(name, "name=^"), "$")), nil
		case "volume inspect":
			path := "/var/lib/docker/volumes/" + name + "/_data"
			if foreign {
				path = "/tmp/another/_data"
			}
			return []byte(fmt.Sprintf(`{"Name":%q,"Mountpoint":%q,"Driver":"local","Scope":"local","Labels":{"pin":"owned"}}`, name, path)), nil
		default:
			t.Fatalf("unexpected mutation: %v", args)
		}
		return nil, nil
	}
	call := func() ([2]string, error) { return seatPaths(t.Context(), run, w, "pin", "owned") }
	if p, e := call(); e != nil || p[0] != "/var/lib/docker/volumes/sbi-ha-example-data-a/_data" || p[1] != "/var/lib/docker/volumes/sbi-ha-example-config-a/_data" {
		t.Fatal(p, e)
	}
	foreign = true
	if _, e := call(); e == nil {
		t.Fatal("foreign volume path")
	}
	foreign, attached = false, true
	if _, e := call(); e == nil {
		t.Fatal("mounted volume")
	}
}
