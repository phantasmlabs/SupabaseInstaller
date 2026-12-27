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
	"time"

	"supabase-manager/internal/contracts"
)

// The browser never chooses a Kubernetes resource, command, cluster or patch.
type workerHead struct {
	Head            string            `json:"head"`
	Revision        int               `json:"revision"`
	Values          map[string]int    `json:"values"`
	Previous        []string          `json:"previous"`
	UndoFirst       string            `json:"undoFirst,omitempty"`
	Services        map[string]string `json:"services,omitempty"`
	ServicePrevious []string          `json:"servicePrevious,omitempty"`
	Managed         bool              `json:"managed,omitempty"`
	Variables       []string          `json:"variables,omitempty"`
	VariableHistory []string          `json:"variableHistory,omitempty"`
	Deleted         []string          `json:"deleted,omitempty"`
	Budget          *workerBudget     `json:"budget,omitempty"`
}

type workerBudget struct {
	Parallelism int `json:"parallelism"`
	Total       int `json:"totalMs"`
	Idle        int `json:"idleMs"`
}

var allowedFields = []string{"memoryLimitMb", "workerTimeoutMs"}
var workerApproval = regexp.MustCompile("^[0-9]{10}[.][a-f0-9]{64}$")

func validValue(key string, v int) bool {
	return key == "memoryLimitMb" && v >= 16 && v <= 4096 || key == "workerTimeoutMs" && v >= 1000 && v <= 3600000
}

func validGrant(r inventoryReply) bool {
	h := r.Change
	if h == nil || !inventoryDigest.MatchString(h.Head) || h.Revision < 1 || len(h.Values) != 2 || h.Previous == nil ||
		len(r.Permissions) < 3 || !slices.Equal(r.Permissions[:2], []string{"functions.list", "functions.versions"}) {
		return false
	}
	for _, key := range allowedFields {
		if !validValue(key, h.Values[key]) {
			return false
		}
	}
	for i, key := range h.Previous {
		if !slices.Contains(allowedFields, key) || i > 0 && h.Previous[i-1] >= key {
			return false
		}
	}
	allow := r.Permissions[2:]
	if !validExtendedGrant(r, allow) {
		return false
	}
	hasField := false
	for i, k := range allow {
		if i > 0 && allow[i-1] >= k {
			return false
		}
		switch k {
		case "memoryLimitMb", "workerTimeoutMs":
			hasField = true
		case "deploy", "rollback", "settingsRollback", "undoFirstDeploy":
		default:
			if !extendedPermission(k) {
				return false
			}
		}
	}
	undo := slices.Contains(allow, "undoFirstDeploy")
	b := h.Budget
	if hasField != (b != nil) || b != nil && (b.Parallelism < 1 || b.Parallelism > 100 || b.Total < 1 || b.Total > 410000 || b.Idle < 1 || b.Idle > 160000) {
		return false
	}
	return (hasField || !slices.Contains(allow, "settingsRollback")) && (!undo || slices.Contains(allow, "rollback")) &&
		(h.UndoFirst == "" || undo && h.UndoFirst != "bgsgs" && slices.ContainsFunc(r.Functions, func(fn clusterFunction) bool {
			return fn.Name == h.UndoFirst && fn.Current != nil && fn.Previous == nil
		}))
}

func (a *inventoryAccess) permissions(allowed []string) {
	a.Deploy = slices.Contains(allowed, "deploy")
	a.Rollback = slices.Contains(allowed, "rollback")
	a.UndoFirstDeploy = slices.Contains(allowed, "undoFirstDeploy")
	a.Allowed = slices.Clone(allowed[2:])
	a.Delete = slices.Contains(allowed, "delete")
	a.Logs = slices.Contains(allowed, "logs")
	a.Variables = slices.ContainsFunc(allowed, variableChange)
	a.FunctionWrite = a.Deploy || a.Rollback || a.Delete || a.Variables || slices.Contains(allowed, "restore") || slices.Contains(allowed, "enableDispatcher") || slices.Contains(allowed, "restoreDispatcher")
	a.SettingsRollback = slices.Contains(allowed, "settingsRollback")
	for _, field := range allowedFields {
		if slices.Contains(allowed, field) {
			a.WritableFields = append(a.WritableFields, field)
		}
	}
	a.RuntimeWrite = len(a.WritableFields) > 0 || slices.ContainsFunc(allowed, serviceField)
}

func writableSession(r *http.Request, id string, mutation bool) bool {
	user, ok := IdentityFromContext(r.Context())
	obs, _ := r.Context().Value(eventKey{}).(*observation)
	return ok && user.Role == "admin" && user.AdminID != "" && !user.MustChangePassword && !user.Recovery &&
		obs != nil && obs.project == id && !obs.readOnly && obs.db != nil &&
		(!mutation || obs.event != nil && obs.event.Actor == user.AdminID)
}

type changeInput struct {
	Revision    int    `json:"revision"`
	Head        string `json:"head"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Value       string `json:"value"`
	Archive     []byte `json:"archive"`
	Approval    string `json:"approval"`
	ConfirmName string `json:"confirmName"`
	Password    string `json:"password"`
}

type changeIntent struct {
	Binding  inventoryBinding  `json:"binding"`
	Actor    string            `json:"actor"`
	Action   string            `json:"action"`
	Revision int               `json:"revision"`
	Head     string            `json:"head"`
	Kind     string            `json:"kind"`
	Name     string            `json:"name"`
	Value    string            `json:"value"`
	Files    map[string]string `json:"files"`
	Approval string            `json:"approval"`
}

func (i changeInput) intent(action, actor string, inv inventoryReply) (changeIntent, error) {
	bad := func() (changeIntent, error) { return changeIntent{}, invalidInventory }
	if inv.Access != "grant" || !validGrant(inv) || inv.Revision != i.Revision || inv.Change.Head != i.Head ||
		action != "plan" && action != "apply" || action == "plan" && (i.Approval != "" || i.Password != "") ||
		action == "apply" && (!workerApproval.MatchString(i.Approval) || len(i.Password) == 0 || len(i.Password) > 1024) {
		return bad()
	}
	grants := inv.Permissions[2:]
	confirm := action == "apply" && (i.Kind == "delete" || i.Kind == "removeVariable" || i.Kind == "rollbackVariable")
	if confirm && i.ConfirmName != i.Name || !confirm && i.ConfirmName != "" {
		return bad()
	}
	files := map[string]string{}
	switch i.Kind {
	case "deploy", "rollback", "undoFirstDeploy":
		if !slices.Contains(grants, i.Kind) || !contracts.ValidHAFunctionName(i.Name) || i.Name == "bgsgs" || i.Value != "" {
			return bad()
		}
		if i.Kind == "deploy" {
			if slices.Contains(inv.Change.Deleted, i.Name) || len(i.Archive) == 0 {
				return bad()
			}
			if len(i.Archive) > contracts.MaxWorkerZipBytes {
				return changeIntent{}, &functionLimitError{zipLimit, uint64(len(i.Archive)), contracts.MaxWorkerZipBytes}
			}
			var err error
			files, err = readFunctionZip(i.Archive, i.Name, contracts.MaxWorkerFunctionFiles, contracts.MaxWorkerFunctionBytes, contracts.ValidWorkerModules)
			if err != nil {
				if problem, ok := err.(functionUploadError); ok && action == "plan" {
					return changeIntent{}, problem
				}
				return bad()
			}
		} else if i.Kind == "undoFirstDeploy" {
			if len(i.Archive) != 0 || i.Name != inv.Change.UndoFirst {
				return bad()
			}
		} else if len(i.Archive) != 0 || !slices.ContainsFunc(inv.Functions, func(fn clusterFunction) bool { return fn.Name == i.Name && fn.Previous != nil }) {
			return bad()
		}
	case "configure", "settingsRollback":
		if !slices.Contains(allowedFields, i.Name) || !slices.Contains(grants, i.Name) || len(i.Archive) != 0 {
			return bad()
		}
		if i.Kind == "configure" {
			v, err := strconv.Atoi(i.Value)
			if err != nil || strconv.Itoa(v) != i.Value || !validValue(i.Name, v) || v == inv.Change.Values[i.Name] {
				return bad()
			}
		} else if i.Value != "" || !slices.Contains(grants, "settingsRollback") || !slices.Contains(inv.Change.Previous, i.Name) {
			return bad()
		}
	default:
		if !i.extendedIntent(inv) {
			return bad()
		}
	}
	return changeIntent{inv.Binding, actor, action, i.Revision, i.Head, i.Kind, i.Name, i.Value, files, i.Approval}, nil
}

type changeResult struct {
	Binding  inventoryBinding `json:"binding"`
	Head     string           `json:"head"`
	Action   string           `json:"action"`
	Kind     string           `json:"kind"`
	Name     string           `json:"name"`
	Before   string           `json:"before"`
	After    string           `json:"after"`
	Revision int              `json:"revision"`
	Approval string           `json:"approval,omitempty"`
	Expires  int64            `json:"expires,omitempty"`
	Verified bool             `json:"verified"`
}

func changeResponse(raw []byte, request changeIntent, revision int) (changeResult, error) {
	var out changeResult
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&out) != nil || decoder.Decode(new(any)) != io.EOF ||
		out.Binding != request.Binding || out.Head != request.Head || out.Action != request.Action ||
		out.Kind != request.Kind || out.Name != request.Name || out.Revision != revision+1 || out.Before == out.After {
		return changeResult{}, invalidInventory
	}
	if extendedPermission(request.Kind) || request.Kind == "service" {
		if !extendedResponse(out, request) {
			return changeResult{}, invalidInventory
		}
	} else if request.Kind == "undoFirstDeploy" {
		if !inventoryDigest.MatchString(out.Before) || out.After != "absent" {
			return changeResult{}, invalidInventory
		}
	} else if request.Kind == "deploy" || request.Kind == "rollback" {
		if !inventoryDigest.MatchString(out.After) || (!inventoryDigest.MatchString(out.Before) && !(request.Kind == "deploy" && out.Before == "absent")) {
			return changeResult{}, invalidInventory
		}
	} else {
		for _, value := range []string{out.Before, out.After} {
			n, err := strconv.Atoi(value)
			if err != nil || strconv.Itoa(n) != value || !validValue(out.Name, n) {
				return changeResult{}, invalidInventory
			}
		}
		if request.Kind == "configure" && out.After != request.Value {
			return changeResult{}, invalidInventory
		}
	}
	if request.Action == "plan" {
		if out.Verified || !workerApproval.MatchString(out.Approval) || out.Expires <= time.Now().Unix() || out.Expires > time.Now().Unix()+300 {
			return changeResult{}, invalidInventory
		}
	} else if !out.Verified || out.Approval != "" || out.Expires != 0 {
		return changeResult{}, invalidInventory
	}
	return out, nil
}

func serveWorkerChange(w http.ResponseWriter, r *http.Request, o RouterOptions, cmd clusterCommand, action string) {
	if r.Method != http.MethodPost || (action != "plan" && action != "apply") || o.ProjectInventory == "" ||
		o.ClusterSocketDir != "" || o.ProjectServersSocket == "" || cmd.Project != "ha.k3s-"+o.ProjectInventory ||
		!o.Auth.projectServers || o.ClusterReadOnly || !writableSession(r, cmd.Project, true) {
		writeError(w, 403, "READ_ONLY", "This session cannot make project Worker changes.")
		return
	}
	token, ok := sessionToken(r)
	user, _ := IdentityFromContext(r.Context())
	var input changeInput
	if !ok || decodeJSON(w, r, &input) != nil {
		writeError(w, 400, "INVALID_WORKER_CHANGE", "Invalid project change.")
		return
	}
	inv, err := fetchInventory(r.Context(), cmd, o.ProjectInventory)
	if err != nil {
		writeError(w, 503, "WORKER_UNVERIFIED", "Cannot verify the current project. Check the Worker receipt before continuing.")
		return
	}
	actor := sha256.Sum256([]byte(user.AdminID + "\x00" + token))
	request, err := input.intent(action, hex.EncodeToString(actor[:]), inv)
	if err != nil {
		if problem, ok := err.(functionUploadError); ok && action == "plan" {
			problem.write(w)
			return
		}
		writeError(w, 409, "INVALID_WORKER_CHANGE", "Check the grant, revision, field, archive or rollback version. Refresh before reviewing a new change.")
		return
	}
	if action == "apply" && o.Auth.Service.VerifyPassword(r.Context(), user, input.Password) != nil {
		writeError(w, 403, "RECENT_AUTH_REQUIRED", "Confirm your current administrator password.")
		return
	}
	obs := r.Context().Value(eventKey{}).(*observation)
	obs.event.Details = request.Kind
	if !variableChange(request.Kind) {
		obs.event.Details += " " + request.Name
	}
	raw, err := workerRPC(r.Context(), o.ProjectInventory, true, request)
	if err == nil {
		result, e := changeResponse(raw, request, inv.Change.Revision)
		if e == nil {
			writeJSON(w, 200, result)
			return
		}
		if size := projectSizeRejection(raw, request, inv.Change.Revision); size != nil {
			size.write(w)
			return
		}
	}
	if action == "plan" {
		writeError(w, 409, "WORKER_PREFLIGHT_BLOCKED", "Preflight stopped. Verify identity, resources, routing, budget and the active release.")
	} else {
		writeError(w, 503, "WORKER_UNCONFIRMED", "Change not confirmed. Inspect the host receipt and live release before any further action. Do not retry automatically.")
	}
}
