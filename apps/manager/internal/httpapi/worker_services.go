package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"supabase-manager/internal/contracts"
)

var serviceLimits = map[string]int{
	"auth.emailRate": 1000000, "auth.rateLimits.tokenRefresh": 1000000,
	"storage.fileLimit": 50, "realtime.maxConcurrentUsers": 100000,
}

func serviceField(k string) bool { return serviceLimits[k] > 0 }
func serviceValue(k, s string) bool {
	v, err := strconv.Atoi(s)
	return err == nil && v > 0 && v <= serviceLimits[k] && strconv.Itoa(v) == s
}

func variableChange(k string) bool {
	return k == "setVariable" || k == "removeVariable" || k == "rollbackVariable"
}

func extendedPermission(k string) bool {
	switch k {
	case "realtimeRecover", "serviceRollback", "delete", "restore", "logs", "enableDispatcher", "restoreDispatcher":
		return true
	}
	return variableChange(k) || serviceField(k)
}

var variableKey = regexp.MustCompile("^[A-Z][A-Z0-9_]{0,62}$")

func userVariable(name string) bool {
	if !variableKey.MatchString(name) {
		return false
	}
	for _, prefix := range []string{"SUPABASE_", "SB_", "SBI_", "DENO_", "HA_", "AWS_", "KUBERNETES_", "POSTGRES_"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	switch name {
	case "PATH", "HOME", "LD_PRELOAD", "LD_LIBRARY_PATH", "JWT_SECRET", "DATABASE_URL":
		return false
	}
	return true
}
func userFunction(name string) bool {
	return name != "main" && name != "health" && name != "bgsgs" && contracts.ValidHAFunctionName(name)
}
func hasFunction(inv inventoryReply, name string) bool {
	return slices.ContainsFunc(inv.Functions, func(f clusterFunction) bool { return f.Name == name && f.Current != nil })
}

func validExtendedGrant(inv inventoryReply, allow []string) bool {
	h := inv.Change
	has := func(k string) bool { return slices.Contains(allow, k) }
	if has("realtimeRecover") && !has("realtime.maxConcurrentUsers") ||
		has("serviceRollback") && len(h.Services) == 0 || len(h.ServicePrevious) > 0 && !has("serviceRollback") ||
		len(h.Variables) > 0 && (!h.Managed || !slices.ContainsFunc(allow, variableChange)) ||
		len(h.VariableHistory) > 0 && !has("rollbackVariable") || len(h.Deleted) > 0 && !has("restore") && !has("deploy") {
		return false
	}
	for key := range serviceLimits {
		_, present := h.Services[key]
		if has(key) != present {
			return false
		}
	}
	for key, v := range h.Services {
		if !has(key) || !serviceValue(key, v) {
			return false
		}
	}
	for _, list := range [][]string{h.ServicePrevious, h.Variables, h.VariableHistory, h.Deleted} {
		if len(list) > 32 {
			return false
		}
		for i, v := range list {
			if i > 0 && list[i-1] >= v {
				return false
			}
		}
	}
	for _, key := range h.ServicePrevious {
		if h.Services[key] == "" {
			return false
		}
	}
	for _, list := range [][]string{h.Variables, h.VariableHistory} {
		for _, key := range list {
			if !userVariable(key) {
				return false
			}
		}
	}
	for _, key := range h.Deleted {
		if !userFunction(key) || hasFunction(inv, key) {
			return false
		}
	}
	return true
}

func (i changeInput) extendedIntent(inv inventoryReply) bool {
	h := inv.Change
	allowed := func(k string) bool { return slices.Contains(inv.Permissions[2:], k) }
	if len(i.Archive) != 0 {
		return false
	}
	if i.Kind == "service" || i.Kind == "serviceRollback" {
		if !serviceField(i.Name) || !allowed(i.Name) {
			return false
		}
		if i.Kind == "serviceRollback" {
			return i.Value == "" && allowed(i.Kind) && slices.Contains(h.ServicePrevious, i.Name)
		}
		return serviceValue(i.Name, i.Value) && i.Value != h.Services[i.Name]
	}
	if !allowed(i.Kind) || (i.Kind != "setVariable" && i.Value != "") {
		return false
	}
	switch i.Kind {
	case "enableDispatcher", "restoreDispatcher":
		return i.Name == "dispatcher" && (i.Kind == "enableDispatcher" && !h.Managed || i.Kind == "restoreDispatcher" && h.Managed && len(h.Variables) == 0)
	case "delete":
		return userFunction(i.Name) && hasFunction(inv, i.Name)
	case "restore":
		return userFunction(i.Name) && slices.Contains(h.Deleted, i.Name) && !hasFunction(inv, i.Name)
	case "setVariable", "removeVariable", "rollbackVariable":
		if !h.Managed || !userVariable(i.Name) {
			return false
		}
		if i.Kind == "removeVariable" {
			return slices.Contains(h.Variables, i.Name)
		}
		if i.Kind == "rollbackVariable" {
			return slices.Contains(h.VariableHistory, i.Name)
		}
		return len(i.Value) > 0 && len(i.Value) <= 4096 && utf8.ValidString(i.Value) && !strings.ContainsRune(i.Value, 0)
	}
	return false
}

// Restrict every review to typed, non-secret fields. Neither a raw Worker
// error nor a variable value can become a response or an audit detail.
func extendedResponse(out changeResult, req changeIntent) bool {
	a, b := out.Before, out.After
	switch req.Kind {
	case "service", "serviceRollback":
		return serviceValue(req.Name, a) && serviceValue(req.Name, b) && (req.Kind == "serviceRollback" || b == req.Value)
	case "delete":
		return inventoryDigest.MatchString(a) && b == "absent"
	case "restore":
		return a == "absent" && inventoryDigest.MatchString(b)
	case "enableDispatcher":
		return a == "original" && b == "managed"
	case "restoreDispatcher":
		return a == "managed" && b == "original"
	case "removeVariable":
		return a == "present" && b == "absent"
	case "setVariable", "rollbackVariable":
		return a == "absent" && b == "present" || a == "present" && (b == "replaced" || req.Kind == "rollbackVariable" && b == "absent")
	}
	return false
}

type invocation struct {
	At     string `json:"at"`
	Status int    `json:"status"`
}

func invocationRows(raw []byte, req changeIntent) ([]invocation, error) {
	var result struct {
		Binding inventoryBinding `json:"binding"`
		Head    string           `json:"head"`
		Name    string           `json:"name"`
		Logs    []invocation     `json:"logs"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil || decoder.Decode(new(any)) != io.EOF || result.Binding != req.Binding ||
		result.Head != req.Head || result.Name != req.Name || result.Logs == nil || len(result.Logs) > 40 {
		return nil, invalidInventory
	}
	for i, row := range result.Logs {
		stamp, err := time.Parse(time.RFC3339Nano, row.At)
		if err != nil || stamp.UTC().Format("2006-01-02T15:04:05.000000000Z") != row.At || row.Status < 100 || row.Status > 599 ||
			i > 0 && row.At > result.Logs[i-1].At {
			return nil, invalidInventory
		}
	}
	return result.Logs, nil
}

func serveWorkerLogs(w http.ResponseWriter, r *http.Request, o RouterOptions, cmd clusterCommand, name string) {
	token, ok := sessionToken(r)
	if !ok || r.Method != http.MethodGet || r.URL.RawQuery != "" || !userFunction(name) ||
		o.ProjectInventory == "" || cmd.Project != "ha.k3s-"+o.ProjectInventory || o.ClusterSocketDir != "" ||
		o.ProjectServersSocket == "" || !o.Auth.projectServers || o.ClusterReadOnly || !writableSession(r, cmd.Project, false) {
		writeError(w, 403, "READ_ONLY", "This session cannot read project invocations.")
		return
	}
	inv, err := fetchInventory(r.Context(), cmd, o.ProjectInventory)
	if err != nil || inv.Access != "grant" || !slices.Contains(inv.Permissions, "logs") || !inv.Change.Managed || !hasFunction(inv, name) {
		writeError(w, 409, "WORKER_UNVERIFIED", "Verify the invocation grant, dispatcher and function release.")
		return
	}
	user, _ := IdentityFromContext(r.Context())
	actor := sha256.Sum256([]byte(user.AdminID + "\x00" + token))
	req := changeIntent{inv.Binding, hex.EncodeToString(actor[:]), "plan", inv.Revision, inv.Change.Head, "logs", name, "", map[string]string{}, ""}
	raw, err := workerRPC(r.Context(), o.ProjectInventory, true, req)
	if err == nil {
		if rows, e := invocationRows(raw, req); e == nil {
			writeJSON(w, 200, map[string]any{"logs": rows, "head": req.Head})
			return
		}
	}
	writeError(w, 503, "WORKER_UNVERIFIED", "The invocation source could not be verified.")
}
