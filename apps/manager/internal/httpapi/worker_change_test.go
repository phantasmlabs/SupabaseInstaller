package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/store"
)

func TestWorkerChangeGrantAndEnvelope(t *testing.T) {
	h := strings.Repeat("b", 64)
	inv := inventoryReply{Access: "grant", Revision: 3, Binding: inventoryBinding{Project: "ha.k3s-" + strings.Repeat("b", 32)},
		Change:      &workerHead{Head: h, Revision: 8, Values: map[string]int{"memoryLimitMb": 150, "workerTimeoutMs": 60000}, Previous: []string{"memoryLimitMb"}, Budget: &workerBudget{1, 90000, 70000}},
		Permissions: []string{"functions.list", "functions.versions", "memoryLimitMb"}}
	input := changeInput{Revision: 3, Head: h, Kind: "configure", Name: "memoryLimitMb", Value: "144"}
	check := func(in changeInput, allowed bool) {
		t.Helper()
		_, err := in.intent("plan", h, inv)
		if (err == nil) != allowed {
			t.Fatalf("unexpected decision on %s %s %v", in.Kind, in.Name, err)
		}
	}
	check(input, true)
	for _, mutate := range []func(*changeInput){
		func(i *changeInput) { i.Head = "stale" }, func(i *changeInput) { i.Revision-- },
		func(i *changeInput) { i.Value = "150" }, func(i *changeInput) { i.Name = "workerTimeoutMs"; i.Value = "40000" },
		func(i *changeInput) { i.Kind = "settingsRollback"; i.Value = "" }, func(i *changeInput) { i.Name = "verifyJWT" },
		func(i *changeInput) { i.Archive = []byte("unexpected") }, func(i *changeInput) { i.Password = "password" },
	} {
		i := input
		mutate(&i)
		check(i, false)
	}
	inv.Permissions = append(inv.Permissions, "settingsRollback")
	restore := input
	restore.Kind, restore.Value = "settingsRollback", ""
	check(restore, true)
	inv.Permissions = append(inv.Permissions, "secret")
	check(input, false)
	inv.Permissions = inv.Permissions[:3]
	input.Approval = "1750000000." + h
	if _, err := input.intent("apply", h, inv); err == nil {
		t.Fatal("missing password")
	}
	input.Password = "do-not-forward"
	req, err := input.intent("apply", h, inv)
	raw, _ := json.Marshal(req)
	if err != nil || bytes.Contains(raw, []byte(input.Password)) {
		t.Fatal("unsafe writer envelope")
	}
	proof := changeResult{Binding: inv.Binding, Head: h, Action: "apply", Kind: req.Kind, Name: req.Name, Before: "150", After: "144", Revision: 9, Verified: true}
	for _, valid := range []bool{true, false} {
		proof.Verified = valid
		data, _ := json.Marshal(proof)
		if _, err := changeResponse(data, req, 8); (err == nil) != valid {
			t.Fatal("unconfirmed result")
		}
		if _, err := changeResponse(data, req, 9); err == nil {
			t.Fatal("stale result")
		}
	}
	archive := func(key string) []byte {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		file, _ := z.Create(key)
		_, _ = file.Write([]byte("Deno.serve(() => new Response('orders'))"))
		_ = z.Close()
		return buf.Bytes()
	}
	input = changeInput{Revision: 3, Head: h, Kind: "deploy", Name: "orders", Archive: archive("orders/index.ts")}
	check(input, false)
	inv.Permissions[2] = "deploy"
	inv.Change.Budget = nil
	check(input, true)
	input.Archive = archive("../index.ts")
	check(input, false)
	input.Kind, input.Archive = "rollback", nil
	release := &clusterRelease{SHA256: h, DeployedAt: time.Now()}
	inv.Functions = []clusterFunction{{Name: "orders", Current: release, Previous: release}}
	check(input, false)
	inv.Permissions[2] = "rollback"
	check(input, true)
	input.Kind = "undoFirstDeploy"
	inv.Change.UndoFirst = "orders"
	inv.Functions[0].Previous = nil
	check(input, false)
	inv.Permissions = append(inv.Permissions, "undoFirstDeploy")
	check(input, true)
	inv.Access = "revoke"
	check(input, false)
}

func TestWorkerChangeSession(t *testing.T) {
	user := auth.Identity{AdminID: "admin", Role: "admin"}
	obs := &observation{db: new(store.Store), project: "one", event: &auditEvent{Actor: user.AdminID}}
	check := func(valid bool) {
		t.Helper()
		r := httptest.NewRequest("POST", "/", nil)
		ctx := context.WithValue(r.Context(), eventKey{}, obs)
		r = r.WithContext(context.WithValue(ctx, identityContextKey{}, user))
		if writableSession(r, "one", true) != valid || writableSession(r, "other", true) {
			t.Fatal("unexpected session access")
		}
	}
	check(true)
	user.Role = "viewer"
	check(false)
	user.Role = "admin"
	user.Recovery = true
	check(false)
	user.Recovery = false
	obs.readOnly = true
	check(false)
	obs.readOnly = false
	obs.event = nil
	check(false)
}
