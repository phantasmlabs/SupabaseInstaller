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

	"supabase-manager/internal/contracts"
)

// Separate from ClusterSocketDir. This endpoint never accepts an arbitrary
// Worker action, and a list grant never enables a legacy write route.
type inventoryAccess struct {
	State          string   `json:"state"`
	Revision       int      `json:"revision"`
	List           bool     `json:"list"`
	Versions       bool     `json:"versions"`
	Runtime        string   `json:"runtime"`
	RuntimeWrite   bool     `json:"runtimeWrite"`
	WritableFields []string `json:"writableFields"`
	FunctionWrite  bool     `json:"functionWrite"`
	Deploy         bool     `json:"deploy"`
	Rollback       bool     `json:"rollback"`
	Delete         bool     `json:"delete"`
	Variables      bool     `json:"variables"`
	Logs           bool     `json:"logs"`
	Secrets        bool     `json:"secrets"`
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
	default:
		return inventoryReply{}, invalidInventory
	}
	if !slices.Equal(reply.Permissions, expected) {
		return inventoryReply{}, invalidInventory
	}
	last := ""
	for _, fn := range reply.Functions {
		if !contracts.ValidHAFunctionName(fn.Name) || fn.Name <= last ||
			(fn.Current != nil) != (reply.Access == "versions") || fn.Previous != nil && fn.Current == nil {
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
	path := "/run/sbi-inventory-" + operation + ".sock"
	info, err := os.Lstat(path)
	if err != nil || info.Mode() != os.ModeSocket|0660 {
		return inventoryReply{}, invalidInventory
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return inventoryReply{}, invalidInventory
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if !inventoryPeer(conn, info) || conn.SetDeadline(time.Now().Add(55*time.Second)) != nil {
		return inventoryReply{}, invalidInventory
	}
	binding := inventoryBinding{cmd.Project, cmd.Cluster, cmd.Namespace, cmd.Application}
	if json.NewEncoder(conn).Encode(struct {
		inventoryBinding
		Action string `json:"action"`
	}{binding, "inventory"}) != nil {
		return inventoryReply{}, invalidInventory
	}
	result, err := readInventory(conn, binding)
	after, e := os.Lstat(path)
	if err != nil || e != nil || !os.SameFile(info, after) || after.Mode() != info.Mode() || !inventoryPeer(conn, after) {
		return inventoryReply{}, invalidInventory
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

func serveInventory(w http.ResponseWriter, r *http.Request, path string, cmd clusterCommand, operation string) bool {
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
		reply, err := fetchInventory(r.Context(), cmd, operation)
		if err != nil {
			writeError(w, 503, "WORKER_UNVERIFIED", "Project Worker access could not be verified. No changes are allowed.")
			return true
		}
		access.State, access.Revision = reply.Access, reply.Revision
		access.List = reply.Access == "names" || reply.Access == "versions"
		access.Versions = reply.Access == "versions"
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
