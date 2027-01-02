package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"supabase-manager/internal/contracts"
)

// Separate from ClusterSocketDir. This endpoint never accepts an arbitrary
// Worker action, and a list grant never enables a legacy write route.
type inventoryAccess struct {
	State            string      `json:"state"`
	Revision         int         `json:"revision"`
	List             bool        `json:"list"`
	Versions         bool        `json:"versions"`
	Runtime          string      `json:"runtime"`
	RuntimeWrite     bool        `json:"runtimeWrite"`
	WritableFields   []string    `json:"writableFields"`
	FunctionWrite    bool        `json:"functionWrite"`
	Deploy           bool        `json:"deploy"`
	Rollback         bool        `json:"rollback"`
	UndoFirstDeploy  bool        `json:"undoFirstDeploy"`
	Delete           bool        `json:"delete"`
	Variables        bool        `json:"variables"`
	Logs             bool        `json:"logs"`
	Secrets          bool        `json:"secrets"`
	SettingsRollback bool        `json:"settingsRollback"`
	Allowed          []string    `json:"allowed,omitempty"`
	Change           *workerHead `json:"change,omitempty"`
}
type inventoryBinding struct {
	Project     string `json:"project"`
	Cluster     string `json:"cluster"`
	Namespace   string `json:"namespace"`
	Application string `json:"application"`
}
type inventoryReply struct {
	Binding     inventoryBinding  `json:"binding"`
	Revision    int               `json:"revision"`
	Access      string            `json:"access"`
	Permissions []string          `json:"permissions"`
	Functions   []clusterFunction `json:"functions"`
	Change      *workerHead       `json:"change,omitempty"`
}

var invalidInventory = errors.New("unverified project inventory")
var inventoryDigest = regexp.MustCompile("^[0-9a-f]{64}$")

func readInventory(reader io.Reader, binding inventoryBinding) (inventoryReply, error) {
	var reply inventoryReply
	raw, err := io.ReadAll(io.LimitReader(reader, 32769))
	if err != nil || len(raw) > 32768 {
		return inventoryReply{}, invalidInventory
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&reply) != nil || dec.Decode(new(any)) != io.EOF ||
		reply.Binding != binding || reply.Revision <= 0 || reply.Revision > 100000 ||
		(reply.Revision == 1) != (reply.Access == "install") || reply.Permissions == nil ||
		reply.Functions == nil || len(reply.Functions) > 8 {
		return inventoryReply{}, invalidInventory
	}
	var expected []string
	switch reply.Access {
	case "install", "revoke":
		if len(reply.Functions) != 0 {
			return inventoryReply{}, invalidInventory
		}
	case "names":
		expected = []string{"functions.list"}
	case "versions":
		expected = []string{"functions.list", "functions.versions"}
	case "grant":
		if !validGrant(reply) {
			return inventoryReply{}, invalidInventory
		}
		expected = reply.Permissions
	default:
		return inventoryReply{}, invalidInventory
	}
	if !slices.Equal(reply.Permissions, expected) || (reply.Change != nil) != (reply.Access == "grant") {
		return inventoryReply{}, invalidInventory
	}
	last := ""
	for _, fn := range reply.Functions {
		if !contracts.ValidHAFunctionName(fn.Name) || fn.Name <= last ||
			(fn.Current != nil) != (reply.Access == "versions" || reply.Access == "grant") || fn.Previous != nil && fn.Current == nil {
			return inventoryReply{}, invalidInventory
		}
		last = fn.Name
		for _, r := range []*clusterRelease{fn.Current, fn.Previous} {
			if r != nil && (!inventoryDigest.MatchString(r.SHA256) || r.DeployedAt.IsZero()) {
				return inventoryReply{}, invalidInventory
			}
		}
	}
	return reply, nil
}

func fetchInventory(ctx context.Context, cmd clusterCommand, operation string) (inventoryReply, error) {
	if !clusterID.MatchString(cmd.Project) || cmd.Project != "ha.k3s-"+operation || cmd.Namespace == "" ||
		cmd.Cluster == "" || cmd.Application == "" {
		return inventoryReply{}, invalidInventory
	}
	binding := inventoryBinding{cmd.Project, cmd.Cluster, cmd.Namespace, cmd.Application}
	raw, err := workerRPC(ctx, operation, false, struct {
		inventoryBinding
		Action string `json:"action"`
	}{binding, "inventory"})
	if err != nil {
		return inventoryReply{}, err
	}
	return readInventory(bytes.NewReader(raw), binding)
}

func workerRPC(ctx context.Context, operation string, changes bool, request any) ([]byte, error) {
	if !clusterID.MatchString("ha.k3s-" + operation) {
		return nil, invalidInventory
	}
	path, timeout := "/run/sbi-inventory-"+operation+".sock", 55*time.Second
	if changes {
		path, timeout = "/run/sbi-changes-"+operation+".sock", 235*time.Second
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != os.ModeSocket|0660 {
		return nil, invalidInventory
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, invalidInventory
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if !inventoryPeer(conn, info) || conn.SetDeadline(time.Now().Add(timeout)) != nil {
		return nil, invalidInventory
	}
	if json.NewEncoder(conn).Encode(request) != nil {
		return nil, invalidInventory
	}
	result, err := io.ReadAll(io.LimitReader(conn, 32769))
	after, e := os.Lstat(path)
	if err != nil || len(result) == 0 || len(result) > 32768 || e != nil || !os.SameFile(info, after) || after.Mode() != info.Mode() || !inventoryPeer(conn, after) {
		return nil, invalidInventory
	}
	return result, nil
}

// InventoryEnrollment verifies the first, permissionless handshake. It exposes
// neither permission details nor a way to initiate a probe over HTTP.
func InventoryEnrollment(ctx context.Context, project map[string]string, operation string) bool {
	reply, err := fetchInventory(ctx, clusterCommand{Project: project["id"], Cluster: project["cluster"],
		Namespace: project["namespace"], Application: project["name"]}, operation)
	return err == nil && reply.Access == "install" && reply.Revision == 1
}

type inventoryRead func(context.Context, clusterCommand, string) (inventoryReply, error)

// Both GETs require the same live proof. Share only overlapping reads for
// the exact binding. No completed proof, session decision or write is cached.
func sharedInventory(read inventoryRead) inventoryRead {
	var pending singleflight.Group
	return func(ctx context.Context, cmd clusterCommand, operation string) (inventoryReply, error) {
		key, err := json.Marshal([5]string{operation, cmd.Project, cmd.Cluster, cmd.Namespace, cmd.Application})
		if err != nil {
			return inventoryReply{}, invalidInventory
		}
		value, err, _ := pending.Do(string(key), func() (any, error) {
			return read(ctx, cmd, operation)
		})
		if err != nil || ctx.Err() != nil {
			return inventoryReply{}, invalidInventory
		}
		return value.(inventoryReply), nil
	}
}

func serveInventory(w http.ResponseWriter, r *http.Request, path string, cmd clusterCommand, operation string, read inventoryRead) bool {
	if path != "worker-access" && path != "functions" && !strings.HasPrefix(path, "functions/") {
		return false
	}
	if r.Method != http.MethodGet || path != "worker-access" && path != "functions" {
		writeError(w, 409, "READ_ONLY", "The project inventory Worker cannot change functions or access logs.")
		return true
	}
	access := inventoryAccess{State: "not-installed", Runtime: "unknown", WritableFields: []string{}}
	rows := []clusterFunction{}
	if operation != "" {
		reply, err := read(r.Context(), cmd, operation)
		if err != nil {
			writeError(w, 503, "WORKER_UNVERIFIED", "Project Worker access could not be verified. No changes are allowed.")
			return true
		}
		access.State, access.Revision = reply.Access, reply.Revision
		access.Versions = reply.Access == "versions" || reply.Access == "grant"
		access.List = reply.Access == "names" || access.Versions
		if reply.Access == "grant" {
			if writableSession(r, cmd.Project, false) {
				access.Change = reply.Change
				access.permissions(reply.Permissions)
			}
		}
		if access.List {
			// Both grants require a live, fully converged Functions Deployment.
			access.Runtime = "ready"
		}
		rows = reply.Functions
	}
	if path == "worker-access" {
		writeJSON(w, 200, access)
	} else {
		writeJSON(w, 200, map[string]any{"functions": rows, "enabled": false, "access": access})
	}
	return true
}
