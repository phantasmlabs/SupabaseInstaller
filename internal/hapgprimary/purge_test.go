package hapgprimary

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestPurgeVolumePair(t *testing.T) {
	w := contracts.HAWorkspaceRequest{Seat: "C", Scope: "sbi-ha-example"}
	volumes := map[string]string{w.Scope + "-data-c": "owned", w.Scope + "-config-c": "wrong", w.Scope + "-backup-c": "keep"}
	attached := true
	run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		name := args[len(args)-1]
		switch args[0] + " " + args[1] {
		case "volume ls":
			n := strings.TrimSuffix(strings.TrimPrefix(name, "name=^"), "$")
			if volumes[n] != "" {
				return []byte(n), nil
			}
		case "volume inspect":
			return []byte(fmt.Sprintf(`{"Name":%q,"Driver":"local","Scope":"local","Labels":{"pin":%q}}`, name, volumes[name])), nil
		case "container ls":
			if attached {
				return []byte("busy"), nil
			}
		case "volume rm":
			delete(volumes, name)
			return []byte(name), nil
		default:
			t.Fatal(args)
		}
		return nil, nil
	}
	attempt := func() error { return purgeVolumes(t.Context(), run, w, "pin", "owned", true, true, true) }
	if attempt() == nil {
		t.Fatal("attached")
	}
	attached = false
	if attempt() == nil || len(volumes) != 3 {
		t.Fatal("partial deletion on foreign label")
	}
	volumes[w.Scope+"-config-c"] = "owned"
	if attempt() != nil || attempt() != nil || len(volumes) != 1 || volumes[w.Scope+"-backup-c"] != "keep" {
		t.Fatal(volumes)
	}
}
