package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/store"
)

func TestWorkerZipLimits(t *testing.T) {
	h := strings.Repeat("a", 64)
	inv := inventoryReply{Access: "grant", Revision: 4, Permissions: []string{"functions.list", "functions.versions", "deploy"},
		Change: &workerHead{Head: h, Revision: 2, Values: map[string]int{"workerTimeoutMs": 60000, "memoryLimitMb": 150}, Previous: []string{}}}
	check := func(files map[string]string, ok bool) error {
		t.Helper()
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		for name, content := range files {
			entry, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = entry.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		req := changeInput{Revision: 4, Head: h, Kind: "deploy", Name: "orders", Archive: buf.Bytes()}
		_, err := req.intent("plan", h, inv)
		if (err == nil) != ok {
			t.Fatalf("files=%d expected accepted=%v got %v", len(files), ok, err)
		}
		return err
	}
	single := strings.Repeat("é", 128<<10)
	check(map[string]string{"index.ts": single}, true)
	checkSize := func(err error) {
		t.Helper()
		if e, ok := err.(*functionLimitError); !ok || *e != (functionLimitError{sourceLimit, 262145, 262144}) {
			t.Fatalf("wrong UTF-8 or bundle size: %v", err)
		}
	}
	checkSize(check(map[string]string{"index.ts": single + "x"}, false))
	files := map[string]string{}
	remaining := (256 << 10) - 5 - len("index.ts") - 2
	for n := 0; n < 64; n++ {
		name := fmt.Sprintf("h%d.ts", n)
		files[name] = "x"
		remaining -= len(name) + 3
	}
	files["index.ts"] = strings.Repeat("a", remaining)
	check(files, true)
	if _, err := packProjectFunction(files); err == nil {
		t.Fatal("extended native HA limits")
	}
	files["index.ts"] += "x"
	checkSize(check(files, false))
	files["index.ts"] = "x"
	checkModules := func(files map[string]string, actual uint64) {
		t.Helper()
		err := check(files, false)
		e, ok := err.(*functionLimitError)
		if !ok || *e != (functionLimitError{moduleLimit, actual, 64}) {
			t.Fatalf("wrong helper count: %v", err)
		}
	}
	wrapped := map[string]string{"orders/": ""}
	for name, content := range files {
		wrapped["orders/"+name] = content
	}
	check(wrapped, true)
	files["extra.ts"] = "x"
	checkModules(files, 65)
	wrapped["orders/extra.ts"] = "x"
	checkModules(wrapped, 65)
	wrapped["orders/another.ts"] = "x"
	checkModules(wrapped, 66)
	for bad, code := range map[string]string{"index.ts": "FUNCTION_DUPLICATE_MODULE", "orders/invalid.js": "FUNCTION_INVALID_MODULE_NAME"} {
		wrapped[bad] = "x"
		if problem, ok := check(wrapped, false).(*functionArchiveError); !ok || problem.code != code {
			t.Fatalf("invalid archive reported as a module limit: %s", bad)
		}
		delete(wrapped, bad)
	}
	wrapped["orders/../escape.ts"] = "x"
	if check(wrapped, false) != invalidInventory {
		t.Fatal("traversal must still fail as an unsafe archive")
	}
	delete(wrapped, "orders/../escape.ts")
	delete(wrapped, "orders/index.ts")
	if problem, ok := check(wrapped, false).(*functionArchiveError); !ok || problem.code != "FUNCTION_MISSING_INDEX" {
		t.Fatal("missing entry point reported as a module limit")
	}
	for _, s := range []string{"", " ", "\x00", "\xff"} {
		check(map[string]string{"index.ts": s}, false)
	}
	if e, ok := check(map[string]string{"index.ts": single, "orders/index.ts": "b"}, false).(*functionArchiveError); !ok || e.code != "FUNCTION_DUPLICATE_MODULE" {
		t.Fatal("duplicate entries must not be reported as a size limit")
	}
	in := changeInput{Revision: 4, Head: h, Kind: "deploy", Name: "orders", Archive: make([]byte, 524289)}
	if _, err := in.intent("plan", h, inv); err == nil {
		t.Fatal("accepted oversized ZIP")
	} else if e, ok := err.(*functionLimitError); !ok || *e != (functionLimitError{zipLimit, 524289, 524288}) {
		t.Fatalf("wrong ZIP size: %v", err)
	}
	in.Revision--
	if _, err := in.intent("plan", h, inv); err != invalidInventory {
		t.Fatal("size error concealed a stale grant")
	}
}

func TestWorkerArchiveRejections(t *testing.T) {
	h := strings.Repeat("a", 64)
	folder80 := strings.Repeat("a", 80)
	const maskedFolder = `Folder name at ZIP entry 1 does not match function name "orders".`
	const folderFix = `Rename the folder to "orders" or move index.ts and all helpers to the ZIP root.`
	const mixedReason = `The ZIP mixes files at the root with the "orders/" folder.`
	const mixedFix = `Put index.ts and all helpers together at the ZIP root or inside "orders/".`
	inv := inventoryReply{Access: "grant", Revision: 4, Permissions: []string{"functions.list", "functions.versions", "deploy"},
		Change: &workerHead{Head: h, Revision: 2, Values: map[string]int{"workerTimeoutMs": 60000, "memoryLimitMb": 150}, Previous: []string{}}}
	for _, tc := range []struct {
		paths             []string
		code, reason, fix string
	}{
		{[]string{"helper.ts"}, "FUNCTION_MISSING_INDEX", "missing index.ts", "Add a file named exactly index.ts"},
		{[]string{"index.ts", "helper.ts", "helper.ts"}, "FUNCTION_DUPLICATE_MODULE", `Duplicate module "helper.ts"`, "Keep one copy"},
		{[]string{"index.ts", "bad name.ts"}, "FUNCTION_INVALID_MODULE_NAME", `Invalid module name "bad name.ts"`, "1 to 63 ASCII"},
		{[]string{"other/", "other/index.ts", "other/helper.ts"}, "FUNCTION_FOLDER_MISMATCH", `Folder name "other" does not match function name "orders".`, folderFix},
		{[]string{"Orders/helper.ts", "Orders/index.ts"}, "FUNCTION_FOLDER_MISMATCH", `Folder name "Orders" does not match function name "orders".`, folderFix},
		{[]string{folder80 + "/", folder80 + "/index.ts"}, "FUNCTION_FOLDER_MISMATCH", fmt.Sprintf(`Folder name %q does not match function name "orders".`, folder80), folderFix},
		{[]string{folder80 + "b/index.ts"}, "FUNCTION_FOLDER_MISMATCH", maskedFolder, folderFix},
		{[]string{"中文目录/", "中文目录/index.ts"}, "FUNCTION_FOLDER_MISMATCH", maskedFolder, folderFix},
		{[]string{"folder@#&/index.ts"}, "FUNCTION_FOLDER_MISMATCH", maskedFolder, folderFix},
		{[]string{"untrusted\n<script>/index.ts"}, "FUNCTION_FOLDER_MISMATCH", maskedFolder, folderFix},
		{[]string{"index.ts", "orders/helper.ts"}, "FUNCTION_MIXED_LAYOUT", mixedReason, mixedFix},
		{[]string{"orders/index.ts", "helper.ts"}, "FUNCTION_MIXED_LAYOUT", mixedReason, mixedFix},
		{[]string{"orders/", "orders/helper.ts", "index.ts"}, "FUNCTION_MIXED_LAYOUT", mixedReason, mixedFix},
		{[]string{"index.ts", "orders/"}, "FUNCTION_MIXED_LAYOUT", mixedReason, mixedFix},
		{[]string{"index.ts", "orders/helper.ts", "helper.ts"}, "FUNCTION_DUPLICATE_MODULE", `Duplicate module "helper.ts"`, "Keep one copy"},
		{[]string{"index.ts", "lib/helper.ts"}, "FUNCTION_NESTED_DIRECTORY", `Nested path "lib/helper.ts"`, "Put index.ts and all helpers together"},
		{[]string{"lib/helper.ts", "index.ts"}, "FUNCTION_NESTED_DIRECTORY", `Nested path "lib/helper.ts"`, "Put index.ts and all helpers together"},
		{[]string{"other/index.ts", "other/lib/helper.ts"}, "FUNCTION_NESTED_DIRECTORY", "Nested path", "Put index.ts and all helpers together"},
		{[]string{"other/index.ts", "lib/helper.ts"}, "FUNCTION_NESTED_DIRECTORY", "Nested path", "Put index.ts and all helpers together"},
		{[]string{"orders/index.ts", "orders/lib/"}, "FUNCTION_NESTED_DIRECTORY", `Nested path "lib/"`, "Put index.ts and all helpers together"},
		{[]string{"index.ts", "untrusted\n<script>.ts"}, "FUNCTION_INVALID_MODULE_NAME", "at ZIP entry 2", "1 to 63 ASCII"},
	} {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		for _, path := range tc.paths {
			f, err := z.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(path, "/") {
				if _, err = f.Write([]byte("export const x = 1")); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		input := changeInput{Revision: 4, Head: h, Kind: "deploy", Name: "orders", Archive: buf.Bytes()}
		intent, err := input.intent("plan", h, inv)
		problem, ok := err.(*functionArchiveError)
		if !ok || intent.Files != nil || intent.Approval != "" {
			t.Fatalf("expected archive rejection for %q, got %v", tc.paths, err)
		}
		w := httptest.NewRecorder()
		problem.write(w)
		var reply struct {
			Error struct{ Code, Message string }
		}
		if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Error.Code != tc.code ||
			!strings.Contains(reply.Error.Message, tc.reason) || !strings.Contains(reply.Error.Message, tc.fix) ||
			(tc.code == "FUNCTION_FOLDER_MISMATCH" && reply.Error.Message != tc.reason+" "+tc.fix) ||
			strings.Contains(reply.Error.Message, "untrusted") {
			t.Fatalf("wrong archive diagnostic for %q: %s", tc.paths, w.Body.String())
		}
		input.Revision--
		if _, err := input.intent("plan", h, inv); err != invalidInventory {
			t.Fatal("archive diagnostics concealed a stale grant")
		}
		input.Revision = inv.Revision
		input.Approval, input.Password = "1234567890."+h, "example"
		if _, err := input.intent("apply", h, inv); err != invalidInventory {
			t.Fatal("invalid ZIP reached apply or exposed review-only diagnostics")
		}
	}
}

func TestWorkerModuleLimitResponse(t *testing.T) {
	w := httptest.NewRecorder()
	(&functionLimitError{moduleLimit, 65, 64}).write(w)
	var reply struct {
		Error struct {
			Code, Message string
			Fields        map[string]string
		}
	}
	if w.Code != 413 || json.Unmarshal(w.Body.Bytes(), &reply) != nil ||
		reply.Error.Code != "FUNCTION_TOO_MANY_MODULES" || len(reply.Error.Fields) != 2 ||
		reply.Error.Fields["actualModules"] != "65" || reply.Error.Fields["limitModules"] != "64" ||
		reply.Error.Message != "The function ZIP contains 65 helper modules. The limit is 64 helper modules, excluding index.ts." {
		t.Fatalf("incorrect module rejection: %s", w.Body.String())
	}
}

func TestWorkerSizeResponses(t *testing.T) {
	for _, e := range []functionLimitError{{zipLimit, 524289, 524288}, {sourceLimit, 262145, 262144}, {projectLimit, 786433, 786432}} {
		w := httptest.NewRecorder()
		e.write(w)
		var reply struct {
			Error struct {
				Code, Message string
				Fields        map[string]string
			}
		}
		if w.Code != 413 || json.Unmarshal(w.Body.Bytes(), &reply) != nil ||
			reply.Error.Code != e.code || reply.Error.Fields["actualBytes"] != fmt.Sprint(e.actual) ||
			reply.Error.Fields["limitBytes"] != fmt.Sprint(e.limit) ||
			!strings.Contains(reply.Error.Message, fmt.Sprintf("%d bytes", e.actual)) ||
			!strings.Contains(reply.Error.Message, fmt.Sprintf("%d KiB (%d bytes)", e.limit/1024, e.limit)) {
			t.Fatalf("incorrect rejection: %s", w.Body.String())
		}
	}
	req := changeIntent{Binding: inventoryBinding{Project: "shop"}, Head: strings.Repeat("a", 64), Action: "plan", Kind: "deploy", Name: "orders"}
	rejection := map[string]any{"binding": req.Binding, "head": req.Head, "action": "plan", "kind": "deploy",
		"name": "orders", "revision": 2, "projectBytes": 786433, "limitBytes": 786432}
	data, _ := json.Marshal(rejection)
	if size := projectSizeRejection(data, req, 2); size == nil || size.code != projectLimit || size.actual != 786433 {
		t.Fatal("missing project limit")
	}
	if _, err := changeResponse(data, req, 2); err == nil {
		t.Fatal("rejection interpreted as approval")
	}
	for k, v := range map[string]any{"binding": inventoryBinding{Project: "other"}, "revision": 1, "name": "other",
		"head": "other", "action": "apply", "kind": "restore", "approval": "unexpected", "limitBytes": 1, "projectBytes": 786432} {
		old, present := rejection[k]
		rejection[k] = v
		bad, _ := json.Marshal(rejection)
		if projectSizeRejection(bad, req, 2) != nil {
			t.Fatalf("accepted invalid rejection field %s", k)
		}
		if present {
			rejection[k] = old
		} else {
			delete(rejection, k)
		}
	}
}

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

func TestWorkerRealtimeRecoveryIsHostOnly(t *testing.T) {
	h := strings.Repeat("b", 64)
	const field = "realtime.maxConcurrentUsers"
	inv := inventoryReply{Access: "grant", Revision: 4, Change: &workerHead{Head: h, Revision: 9,
		Values: map[string]int{"workerTimeoutMs": 60000, "memoryLimitMb": 150}, Previous: []string{}},
		Permissions: []string{"functions.list", "functions.versions", "realtimeRecover"}}
	if validGrant(inv) {
		t.Fatal("automatic recovery without Realtime access")
	}
	inv.Permissions = []string{"functions.list", "functions.versions", field, "realtimeRecover"}
	inv.Change.Services = map[string]string{field: "240"}
	if !validGrant(inv) {
		t.Fatal("missing recovery permission")
	}
	for _, kind := range []string{"realtimeRecover", "recoverRealtime", "serviceRollback"} {
		in := changeInput{Revision: 4, Head: h, Kind: kind, Name: field}
		if _, err := in.intent("plan", h, inv); err == nil {
			t.Fatal("Manager cannot invoke recovery or inherit rollback")
		}
	}
}

func TestWorkerServiceAndEdgeScopes(t *testing.T) {
	h := strings.Repeat("b", 64)
	inv := inventoryReply{Access: "grant", Revision: 4, Binding: inventoryBinding{Project: "ha.k3s-" + strings.Repeat("a", 32)},
		Functions: []clusterFunction{{Name: "orders", Current: &clusterRelease{SHA256: h, DeployedAt: time.Now()}}},
		Change: &workerHead{Head: h, Revision: 9, Values: map[string]int{"workerTimeoutMs": 60000, "memoryLimitMb": 150}, Previous: []string{},
			Services: map[string]string{"storage.fileLimit": "50"}, ServicePrevious: []string{"storage.fileLimit"}, Managed: true,
			Variables: []string{"APP_KEY"}, VariableHistory: []string{"APP_KEY"}, Deleted: []string{"billing"}},
		Permissions: []string{"functions.list", "functions.versions", "delete", "logs", "removeVariable", "restore", "rollbackVariable",
			"serviceRollback", "setVariable", "storage.fileLimit"}}
	var a inventoryAccess
	a.permissions(inv.Permissions)
	if !a.RuntimeWrite || a.Deploy || a.Rollback || a.Secrets || !a.Logs || !a.Delete || !a.Variables || len(a.WritableFields) > 0 {
		t.Fatal("unrelated Worker permissions")
	}
	for _, tc := range []struct {
		kind, name, value string
		allowed           bool
	}{
		{"service", "storage.fileLimit", "12", true}, {"service", "storage.fileLimit", "51", false}, {"service", "storage.fileLimit", "050", false},
		{"service", "auth.emailRate", "5", false}, {"service", "realtime.maxConcurrentUsers", "30", false},
		{"service", "storage.objectStore", "1", false}, {"serviceRollback", "storage.fileLimit", "", true},
		{"serviceRollback", "auth.emailRate", "", false}, {"setVariable", "APP_KEY", "private-test", true},
		{"setVariable", "SUPABASE_URL", "test", false}, {"setVariable", "PATH", "test", false}, {"setVariable", "APP_KEY", "a\x00b", false},
		{"removeVariable", "OTHER", "", false}, {"rollbackVariable", "APP_KEY", "", true}, {"delete", "orders", "", true},
		{"delete", "bgsgs", "", false}, {"delete", "missing", "", false}, {"restore", "billing", "", true},
		{"restore", "orders", "", false}, {"enableDispatcher", "dispatcher", "", false}, {"logs", "orders", "", false},
	} {
		in := changeInput{Revision: 4, Head: h, Kind: tc.kind, Name: tc.name, Value: tc.value}
		if _, err := in.intent("plan", h, inv); (err == nil) != tc.allowed {
			t.Fatalf("unexpected authorization for %s %s", tc.kind, tc.name)
		}
	}
	del := changeInput{Revision: 4, Head: h, Kind: "delete", Name: "orders", Approval: "1750000000." + h, Password: "private-test"}
	if _, err := del.intent("apply", h, inv); err == nil {
		t.Fatal("unconfirmed delete")
	}
	del.ConfirmName = "orders"
	if _, err := del.intent("apply", h, inv); err != nil {
		t.Fatal(err)
	}
	inv.Change.Services["auth.emailRate"] = "3"
	if validGrant(inv) {
		t.Fatal("ungranted service exposed")
	}
	if extendedResponse(changeResult{Before: "present", After: "private-test"}, changeIntent{Kind: "setVariable"}) {
		t.Fatal("reflected value")
	}
}

func TestWorkerRestrictedInvocationLog(t *testing.T) {
	req := changeIntent{Binding: inventoryBinding{Project: "bound"}, Head: strings.Repeat("f", 64), Name: "orders"}
	row := map[string]any{"at": "2026-12-27T01:01:01.000000000Z", "status": 204}
	data := map[string]any{"binding": req.Binding, "head": req.Head, "name": req.Name, "logs": []any{row}}
	check := func(ok bool) {
		t.Helper()
		raw, _ := json.Marshal(data)
		if _, err := invocationRows(raw, req); (err == nil) != ok {
			t.Fatalf("invocation validation %v", err)
		}
	}
	check(true)
	data["name"] = "other"
	check(false)
	data["name"] = req.Name
	row["message"] = "private"
	check(false)
	delete(row, "message")
	row["status"] = 999
	check(false)
}
