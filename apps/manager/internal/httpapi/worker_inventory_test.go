package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkerInventorySharesOnlyInFlightBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		started := make(chan string, 3)
		read := sharedInventory(func(_ context.Context, cmd clusterCommand, _ string) (inventoryReply, error) {
			started <- cmd.Namespace
			<-block
			return inventoryReply{Revision: 3}, nil
		})
		cmd := clusterCommand{Project: "shop", Namespace: "lab"}
		for _, ns := range []string{"lab", "lab", "another"} {
			c := cmd
			c.Namespace = ns
			go func() {
				if reply, err := read(t.Context(), c, "one"); err != nil || reply.Revision != 3 {
					t.Error(reply, err)
				}
			}()
		}
		synctest.Wait()
		close(block)
		synctest.Wait()
		if len(started) != 2 || <-started == <-started {
			t.Fatal("overlapping requests must share only the exact binding")
		}
		if _, err := read(t.Context(), cmd, "one"); err != nil || len(started) != 1 {
			t.Fatal("completed proof reused")
		}
	})
}

func TestWorkerInventoryScopes(t *testing.T) {
	b := inventoryBinding{"ha.k3s-" + strings.Repeat("b", 32), "cl", "sbi-shop", "shop"}
	release := &clusterRelease{SHA256: strings.Repeat("e", 64), DeployedAt: time.Now()}
	check := func(reply inventoryReply, valid bool) {
		t.Helper()
		data, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		_, err = readInventory(bytes.NewReader(data), b)
		if (err == nil) != valid {
			t.Errorf("accepted=%t, wanted %t for %s", err == nil, valid, data)
		}
	}
	r := inventoryReply{b, 1, "install", []string{}, []clusterFunction{}, nil}
	check(r, true)
	r.Functions = []clusterFunction{{Name: "orders"}}
	check(r, false)
	r.Access = "names"
	r.Permissions = []string{"functions.list"}
	check(r, false)
	r.Revision = 2
	check(r, true)
	r.Functions[0].Current = release
	check(r, false)
	r.Access = "versions"
	r.Permissions = append(r.Permissions, "functions.versions")
	check(r, true)
	r.Permissions = append(r.Permissions, "functionWrite")
	check(r, false)
	r.Permissions = r.Permissions[:2]
	r.Binding.Namespace = "foreign"
	check(r, false)
	r.Binding = b
	r.Functions[0].Name = "main"
	check(r, false)
	r.Functions[0].Name = "orders"
	r.Access = "revoke"
	r.Permissions = []string{}
	check(r, false)
	r.Functions = []clusterFunction{}
	check(r, true)
	data, _ := json.Marshal(r)
	for _, raw := range []string{string(data) + "{}", string(data) + strings.Repeat(" ", 32768), strings.Replace(string(data), "{", "{\"secret\":\"hidden\",", 1)} {
		if _, err := readInventory(strings.NewReader(raw), b); err == nil {
			t.Error("accepted extra response fields")
		}
	}
}

func TestWorkerInventoryNeverForwardsWrites(t *testing.T) {
	cmd := clusterCommand{Project: "ha.k3s-" + strings.Repeat("e", 32), Cluster: "test", Application: "shop", Namespace: "sbi-shop"}
	for _, test := range []struct {
		verb, path, op string
		status         int
	}{
		{"GET", "functions", "", 200}, {"GET", "worker-access", "", 200},
		{"GET", "functions", strings.Repeat("a", 32), 503},
		{"POST", "functions/orders/deploy", "", 409}, {"DELETE", "functions/orders", "", 409},
		{"GET", "functions/orders/logs", "", 409}, {"POST", "functions/orders/rollback", "", 409},
		{"POST", "worker-access", "", 409},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(test.verb, "/api/projects/"+cmd.Project+"/"+test.path, nil)
		if !serveInventory(w, r, test.path, cmd, test.op, fetchInventory) || w.Code != test.status ||
			w.Code == 200 && !strings.Contains(w.Body.String(), `"state":"not-installed"`) {
			t.Fatal(test, w.Code, w.Body.String())
		}
	}
	if serveInventory(nil, nil, "runtime-settings", cmd, "", fetchInventory) {
		t.Fatal("read-only settings must stay on the existing guard")
	}
}
