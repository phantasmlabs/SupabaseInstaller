package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/internal/contracts"
)

var clusterID = regexp.MustCompile(`^ha\.(k3s-)?[a-f0-9]{32}$`)

// Only these project operations may cross the host boundary. Never proxy
// browser paths, headers, credentials or arbitrary commands to the worker.
type clusterSettings struct {
	Revision int               `json:"revision"`
	Applied  int               `json:"applied"`
	Values   map[string]string `json:"values"`
	Secrets  []string          `json:"secrets"`
}
type clusterChange struct {
	Revision int    `json:"revision"`
	Key      string `json:"key"`
	Value    string `json:"value"`
}
type clusterCommand struct {
	Point       string                      `json:"point,omitempty"`
	LogQuery    *contracts.FunctionLogQuery `json:"logQuery,omitempty"`
	Change      *clusterChange              `json:"change,omitempty"`
	Cluster     string                      `json:"cluster,omitempty"`
	Namespace   string                      `json:"namespace,omitempty"`
	Application string                      `json:"application,omitempty"`
	Project     string                      `json:"project"`
	Action      string                      `json:"action"`
	Name        string                      `json:"name,omitempty"`
	System      string                      `json:"system,omitempty"`
	Files       map[string]string           `json:"files,omitempty"`
}
type clusterReply struct {
	Drill               *drillReceipt                       `json:"drill,omitempty"`
	JointEnabled        bool                                `json:"jointEnabled,omitempty"`
	JointRestoreEnabled bool                                `json:"jointRestoreEnabled,omitempty"`
	ManagedSetting      string                              `json:"managedSetting,omitempty"`
	LoginReport         *contracts.LoginReport              `json:"loginReport,omitempty"`
	StaleSettings       bool                                `json:"staleSettings,omitempty"`
	BackupDisabled      bool                                `json:"backupDisabled,omitempty"`
	Secret              string                              `json:"secret,omitempty"`
	Cleared             *contracts.FunctionLogCleanupResult `json:"cleared,omitempty"`
	LogPage             *contracts.FunctionLogPage          `json:"logPage,omitempty"`
	Settings            *clusterSettings                    `json:"settings,omitempty"`
	Services            map[string]bool                     `json:"services,omitempty"`
	Project             string                              `json:"project"`
	Error               string                              `json:"error"`
	OperationID         string                              `json:"operationId,omitempty"`
	Functions           []clusterFunction                   `json:"functions,omitempty"`
	Jobs                []clusterJob                        `json:"jobs,omitempty"`
}
type clusterJob struct {
	Failure     string     `json:"failure,omitempty"`
	Scope       string     `json:"scope,omitempty"`
	Point       string     `json:"point,omitempty"`
	Target      string     `json:"target,omitempty"`
	Objects     *int       `json:"objects,omitempty"`
	BackupID    string     `json:"backupId,omitempty"`
	OperationID string     `json:"operationId"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	Verified    bool       `json:"verified,omitempty"`
}
type clusterRelease struct {
	SHA256     string    `json:"sha256"`
	DeployedAt time.Time `json:"deployedAt"`
}
type clusterFunction struct {
	Name     string          `json:"name"`
	Current  *clusterRelease `json:"current,omitempty"`
	Previous *clusterRelease `json:"previous,omitempty"`
}

func runClusterCommand(ctx context.Context, dir string, req clusterCommand) (clusterReply, error) {
	var result clusterReply
	unavailable := errors.New("cluster project worker unavailable")
	if !filepath.IsAbs(dir) || !clusterID.MatchString(req.Project) {
		return result, unavailable
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", filepath.Join(dir, req.Project+".sock"))
	if err != nil {
		return result, unavailable
	}
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(45*time.Second)) != nil || json.NewEncoder(conn).Encode(req) != nil ||
		json.NewDecoder(io.LimitReader(conn, 256<<10)).Decode(&result) != nil || result.Project != req.Project || result.Error != "" {
		return result, unavailable
	}
	return result, nil
}

// A standard host without a project Worker can opt into the fixed, redacted
// view on its existing socket. Don't downgrade to this on a Worker failure.
func standardSettings(ctx context.Context, path string, cmd clusterCommand) (*clusterSettings, error) {
	invalid := errors.New("standard project view unavailable")
	if !filepath.IsAbs(path) || !clusterID.MatchString(cmd.Project) || cmd.Action != "settings" ||
		cmd.Change != nil || cmd.Cluster == "" || cmd.Application == "" || cmd.Namespace == "" {
		return nil, invalid
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, invalid
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	view := map[string]string{"action": "configurationView"}
	// Only a jointly deployed Manager and control pair can request the
	// single-guard read. Older installations keep the original wire format.
	if pin := os.Getenv("SBI_PROJECT_CONTROL"); pin != "" {
		if !aliyunApproval.MatchString(pin) {
			return nil, invalid
		}
		view["controlRelease"] = pin
	}
	request := map[string]any{"id": cmd.Project, "cluster": cmd.Cluster, "namespace": cmd.Namespace,
		"project": cmd.Application, "request": view}
	var reply struct {
		Project  string           `json:"project"`
		Cluster  string           `json:"cluster"`
		Settings *clusterSettings `json:"settings"`
		Busy     bool             `json:"busy,omitempty"`
	}
	dec := json.NewDecoder(io.LimitReader(conn, 256<<10))
	dec.DisallowUnknownFields()
	if conn.SetDeadline(time.Now().Add(45*time.Second)) != nil || json.NewEncoder(conn).Encode(request) != nil ||
		dec.Decode(&reply) != nil || reply.Project != cmd.Project || reply.Cluster != cmd.Cluster {
		return nil, invalid
	}
	s := reply.Settings
	if reply.Busy {
		if s != nil {
			return nil, invalid
		}
		return nil, errReleaseBusy
	}
	if s == nil || s.Revision < 1 || s.Revision != s.Applied || s.Values["configurationReadOnly"] != "true" ||
		s.Values["workerLimitsEnabled"] != "false" || s.Secrets == nil || len(s.Secrets) > 0 {
		return nil, invalid
	}
	return s, nil
}

func packProjectFunction(files map[string]string) ([]byte, error) {
	if len(files) == 1 && contracts.ValidHAFunctionSource([]byte(files["index.ts"])) {
		return []byte(files["index.ts"]), nil
	}
	return contracts.PackHAFunction(files)
}

func clusterArchive(w http.ResponseWriter, r *http.Request, name string) (map[string]string, error) {
	invalid := errors.New("invalid cluster archive")
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, invalid
	}
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "archive" {
		return nil, invalid
	}
	raw, err := io.ReadAll(part)
	if err != nil {
		return nil, invalid
	}
	if _, err = reader.NextPart(); err != io.EOF {
		return nil, invalid
	}
	return readFunctionZip(raw, name, 16, contracts.MaxHAFunctionSourceBytes, func(files map[string]string) bool { _, err := packProjectFunction(files); return err == nil })
}

// Only classify an already rejected path. An enclosing folder may have no
// explicit ZIP entry, and a root file may appear after a nested helper.
func singleZipFolder(files []*zip.File, folder string) bool {
	prefix := folder + "/"
	directory, hasFile := false, false
	for _, f := range files {
		child, ok := strings.CutPrefix(f.Name, prefix)
		if !ok || f.Flags&1 != 0 || f.Method != zip.Store && f.Method != zip.Deflate {
			return false
		}
		if child == "" {
			if directory || f.Mode().Type() != os.ModeDir || f.UncompressedSize64 != 0 {
				return false
			}
			directory = true
			continue
		}
		if !f.Mode().IsRegular() || strings.ContainsAny(child, "/\\") || !fs.ValidPath(f.Name) {
			return false
		}
		hasFile = true
	}
	return hasFile
}

func readFunctionZip(raw []byte, name string, count, limit int, validate func(map[string]string) bool) (map[string]string, error) {
	invalid := errors.New("invalid cluster archive")
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, invalid
	}
	// The ZIP byte cap bounds this metadata pass. Count only distinct, valid
	// modules, excluding the optional enclosing directory and entry point.
	sizes := map[string]uint64{}
	var directory, rootFiles, folderFiles bool
	for i, f := range archive.File {
		if f.Flags&1 != 0 || f.Method != zip.Store && f.Method != zip.Deflate {
			return nil, invalid
		}
		if f.Name == name+"/" {
			if f.Mode().Type() != os.ModeDir || directory || f.UncompressedSize64 != 0 {
				return nil, invalid
			}
			directory = true
			continue
		}
		key, wrapped := strings.CutPrefix(f.Name, name+"/")
		if strings.Contains(key, "\\") || !f.Mode().IsRegular() && !f.Mode().IsDir() {
			return nil, invalid
		}
		if strings.Contains(key, "/") || f.Mode().IsDir() {
			// Never normalize traversal or absolute paths into valid module names.
			if !fs.ValidPath(strings.TrimSuffix(key, "/")) {
				return nil, invalid
			}
			if folder, _, ok := strings.Cut(f.Name, "/"); ok && folder != name && singleZipFolder(archive.File, folder) {
				return nil, &functionArchiveError{"FUNCTION_FOLDER_MISMATCH", fmt.Sprintf(
					"Folder name %s does not match function name %q. Rename the folder to %q or move index.ts and all helpers to the ZIP root.", zipEntryLabel(i, folder), name, name)}
			}
			return nil, &functionArchiveError{"FUNCTION_NESTED_DIRECTORY", fmt.Sprintf(
				"Nested path %s is not allowed. Put index.ts and all helpers together at the ZIP root or in one folder named after the function.", zipEntryLabel(i, key))}
		}
		if !contracts.ValidFunctionModuleName(key) {
			return nil, &functionArchiveError{"FUNCTION_INVALID_MODULE_NAME", fmt.Sprintf(
				"Invalid module name %s. Use 1 to 63 ASCII letters, digits, underscores or hyphens followed by .ts. Do not start with a hyphen.", zipEntryLabel(i, key))}
		}
		if _, exists := sizes[key]; exists {
			return nil, &functionArchiveError{"FUNCTION_DUPLICATE_MODULE", fmt.Sprintf(
				"Duplicate module %q. Keep one copy or rename the duplicate and update its imports.", key)}
		}
		sizes[key] = f.UncompressedSize64
		if wrapped {
			folderFiles = true
		} else {
			rootFiles = true
		}
	}
	// Check the whole layout after duplicate detection, before extraction.
	// Silently flattening a mixed ZIP can break relative imports.
	if rootFiles && (folderFiles || directory) {
		return nil, &functionArchiveError{"FUNCTION_MIXED_LAYOUT", fmt.Sprintf(
			"The ZIP mixes files at the root with the %[1]q folder. Put index.ts and all helpers together at the ZIP root or inside %[1]q. Update relative imports to match.", name+"/")}
	}
	if _, ok := sizes["index.ts"]; !ok {
		return nil, &functionArchiveError{"FUNCTION_MISSING_INDEX",
			"The ZIP is missing index.ts. Add a file named exactly index.ts at the ZIP root or in one folder named after the function."}
	}
	declared, err := contracts.DeclaredFunctionBytes(sizes)
	if err != nil {
		return nil, invalid
	}
	if len(sizes) > count {
		return nil, &functionLimitError{moduleLimit, uint64(len(sizes) - 1), count - 1}
	}
	if declared > uint64(limit) {
		return nil, &functionLimitError{sourceLimit, declared, limit}
	}
	// Keep the independent read cap, CRC and content checks even when the
	// central directory advertises a small bundle.
	files := map[string]string{}
	remaining := limit
	for _, f := range archive.File {
		if f.Name == name+"/" {
			continue
		}
		if f.UncompressedSize64 > uint64(remaining) {
			return nil, invalid
		}
		in, e := f.Open()
		if e != nil {
			return nil, invalid
		}
		data, e := io.ReadAll(io.LimitReader(in, int64(remaining)+1))
		in.Close()
		if e != nil || len(data) > remaining {
			return nil, invalid
		}
		remaining -= len(data)
		files[strings.TrimPrefix(f.Name, name+"/")] = string(data)
	}
	if !validate(files) {
		return nil, invalid
	}
	return files, nil
}

func clusterProjects(o RouterOptions, next http.Handler) http.Handler {
	inventory := sharedInventory(fetchInventory)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/projects/"), "/")
		id := segments[0]
		if strings.HasPrefix(id, "ha.monitor-") || strings.HasPrefix(id, "ha.recovery-") {
			writeError(w, 409, "READ_ONLY", "Connect this project to a verified management endpoint to enable this operation.")
			return
		}
		if !clusterID.MatchString(id) || (len(segments) == 2 && segments[1] == "servers") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		fail := func() {
			writeError(w, 503, "CLUSTER_UNAVAILABLE", "Check the project binding, cluster readiness and project worker. Refresh before retrying.")
		}
		if strings.HasPrefix(strings.Join(segments[1:], "/"), "auth/social/") {
			http.NotFound(w, r)
			return
		}
		if o.Nodes == nil {
			fail()
			return
		}
		if len(segments) == 1 && r.Method == "GET" {
			cards, err := clusterCards(r.Context(), o)
			for _, card := range cards {
				if card.ID == id {
					writeJSON(w, 200, card)
					return
				}
			}
			if err != nil {
				fail()
				return
			}
			http.NotFound(w, r)
			return
		}
		k3s := strings.HasPrefix(id, "ha.k3s-")
		server := strings.TrimPrefix(id, "ha.")
		ctx := r.Context()
		if k3s {
			if o.Projects.AuthAdmin == nil || o.Projects.AuthAdmin.K3sID() != id {
				fail()
				return
			}
		} else {
			if o.HAReservations == nil {
				fail()
				return
			}
			s, e := o.HAReservations.HAServer(ctx, server)
			if e != nil || s.ID != server || s.AllocationID != server || s.State != "prepared" {
				fail()
				return
			}
		}
		path := strings.Join(segments[1:], "/")
		if k3s && o.ProjectInventory != "" && (o.ClusterSocketDir != "" || o.ProjectServersSocket == "" ||
			id != "ha.k3s-"+o.ProjectInventory) {
			fail()
			return
		}
		if path == "auth/users" || path == "auth/users/invite" || path == "auth/oauth-apps" {
			next.ServeHTTP(w, r)
			return
		}
		if path == "auth/login-report" && !k3s {
			clone := r.Clone(ctx)
			clone.URL.Path = "/api/ha/servers/" + server + "/auth/login-report"
			clone.URL.RawPath = ""
			next.ServeHTTP(w, clone)
			return
		}
		cmd := clusterCommand{Project: id}
		if k3s {
			b := o.Projects.AuthAdmin.K3sProject()
			cmd.Cluster, cmd.Namespace, cmd.Application = b["cluster"], b["namespace"], b["name"]
			if o.ClusterSocketDir == "" && (path == "services" || path == "backups") {
				// The standard control and inventory sockets do not own these
				// commands. In particular, the independent repository is private.
				http.NotFound(w, r)
				return
			}
			if strings.HasPrefix(path, "worker-logs/") {
				serveWorkerLogs(w, r, o, cmd, strings.TrimPrefix(path, "worker-logs/"))
				return
			}
			if strings.HasPrefix(path, "worker-changes/") {
				serveWorkerChange(w, r, o, cmd, strings.TrimPrefix(path, "worker-changes/"))
				return
			}
			if o.ProjectServersSocket != "" && o.ClusterSocketDir == "" &&
				serveInventory(w, r, path, cmd, o.ProjectInventory, inventory) {
				return
			}
		}
		if k3s && path == "auth/login-report" && r.Method == http.MethodGet {
			cmd.Action = "loginReport"
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err != nil || result.LoginReport == nil || !result.LoginReport.Valid() {
				writeError(w, http.StatusServiceUnavailable, "LOGIN_REPORT_UNAVAILABLE", "Login report unavailable")
				return
			}
			writeJSON(w, http.StatusOK, result.LoginReport)
			return
		}
		if k3s && len(segments) > 1 && segments[1] == "storage" {
			clusterStorage(w, r, o.Projects.AuthAdmin, id, segments[2:])
			return
		}
		if k3s && path == "secrets/databasePassword/rotate" && r.Method == "POST" {
			changeClusterKeys(w, r, o, cmd, "database")
			return
		}
		if k3s && (path == "auth-keys/migrate" || path == "auth-keys/rotate-api" || path == "auth-keys/rotate-signing") && r.Method == "POST" {
			changeClusterKeys(w, r, o, cmd, segments[2])
			return
		}
		if k3s && len(segments) == 4 && segments[1] == "secrets" && segments[3] == "reveal" && r.Method == "POST" {
			revealClusterKey(w, r, o, cmd, segments[2])
			return
		}
		if k3s && path == "functions/logs/clear" && r.Method == "POST" {
			cmd.Action = "clearLogs"
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err != nil || result.Cleared == nil {
				fail()
				return
			}
			writeJSON(w, 200, result.Cleared)
			return
		}
		if k3s && len(segments) == 4 && segments[1] == "functions" && segments[3] == "logs" && r.Method == "GET" {
			q := r.URL.Query()
			query := contracts.FunctionLogQuery{Limit: 200, Before: q.Get("before"), After: q.Get("after"), Level: q.Get("level"), Search: q.Get("search")}
			if q.Get("limit") != "" {
				query.Limit, _ = strconv.Atoi(q.Get("limit"))
			}
			if !contracts.ValidHAFunctionName(segments[2]) || contracts.ValidateFunctionLogQuery(query) != nil {
				writeError(w, 400, "INVALID_FUNCTION_LOG_QUERY", "Function log query is invalid")
				return
			}
			cmd.Action, cmd.Name, cmd.LogQuery = "logs", segments[2], &query
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err != nil || result.LogPage == nil {
				fail()
				return
			}
			for _, row := range result.LogPage.Logs {
				if row.ProjectID != id || row.FunctionName != cmd.Name {
					fail()
					return
				}
			}
			writeJSON(w, 200, result.LogPage)
			return
		}
		if k3s && path == "runtime-settings" && (r.Method == "GET" || r.Method == "PUT") {
			cmd.Action = "settings"
			if o.ClusterSocketDir == "" && o.ProjectServersSocket != "" {
				if r.Method != http.MethodGet {
					writeError(w, 409, "READ_ONLY", "This installation has no authorized settings writer.")
					return
				}
				settings, e := standardSettings(ctx, o.ProjectServersSocket, cmd)
				if errors.Is(e, errReleaseBusy) {
					writeError(w, 409, "INSTALLER_MAINTENANCE", "Project maintenance is in progress. Configuration was not read.")
					return
				}
				if e != nil || settings.Values["apiOrigin"] != o.Projects.AuthAdmin.K3sProject()["api"] {
					fail()
					return
				}
				writeJSON(w, 200, settings)
				return
			}
			if r.Method == "PUT" {
				var change clusterChange
				r.Body = http.MaxBytesReader(w, r.Body, 65536)
				if decodeJSON(w, r, &change) != nil || change.Revision < 1 || len(change.Value) > 48000 || !regexp.MustCompile(`^(batch|signup|site|redirect|emailConfirm|emailRate|totp|fileLimit|secret:[A-Z][A-Z0-9_]{0,62})$`).MatchString(change.Key) {
					writeError(w, 400, "INVALID_SETTING", "Check the setting name and value")
					return
				}
				cmd.Change = &change
			}
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err == nil && cmd.Change != nil && result.ManagedSetting != "" {
				messages := map[string]string{
					"database":     "Database and connection pool changes require a coordinated maintenance window for this project.",
					"ingress":      "This project uses an external HTTPS gateway. Manage its domain and certificate on the gateway.",
					"storage":      "Changing this storage connection requires a separate migration. The current bucket and credentials were preserved.",
					"verification": "The connected project requires JWT verification for Edge Functions.",
					"workerLimits": "Save worker limits separately. This requires a project worker with a configured resource budget.",
					"services":     "This service is managed independently of this project. No services were changed.",
				}
				if message, ok := messages[result.ManagedSetting]; ok {
					writeError(w, 409, "MANAGED_SETTING", message)
				} else {
					fail()
				}
				return
			}
			if err == nil && cmd.Change != nil && result.StaleSettings {
				writeError(w, 409, "STALE_SETTING", "Refresh settings and retry")
				return
			}
			if err != nil || result.Settings == nil {
				fail()
				return
			}
			if cmd.Change != nil && result.Settings.Revision != cmd.Change.Revision+1 {
				writeError(w, 409, "STALE_SETTING", "Refresh settings and retry")
				return
			}
			writeJSON(w, 200, result.Settings)
			return
		}
		if k3s && path == "services" && r.Method == "GET" {
			cmd.Action = "services"
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err != nil || result.Services == nil {
				fail()
				return
			}
			writeJSON(w, 200, map[string]any{"services": result.Services})
			return
		}
		if path == "backups" && (r.Method == "GET" || r.Method == "POST") {
			cmd.Action = "history"
			if !k3s {
				policy, err := o.HAReservations.HABackupPolicy(ctx, server)
				if err != nil || policy.ServerID != server {
					fail()
					return
				}
				cmd.System = policy.SystemID
			}
			if r.Method == "POST" {
				var body contracts.ClusterBackupRequest
				if decodeJSON(w, r, &body) != nil || (!k3s && body.Scope != "") {
					writeError(w, 400, "INVALID_BACKUP", "Unsupported backup scope or recovery point")
					return
				}
				cmd.Action = "backup"
				if body.Scope != "" {
					cmd.Action, cmd.Point = body.Scope, body.Point
				}
			}
			result, err := runClusterCommand(ctx, o.ClusterSocketDir, cmd)
			if err != nil {
				fail()
				return
			}
			if r.Method == "POST" {
				if result.OperationID == "" {
					fail()
					return
				}
				writeJSON(w, 202, map[string]string{"projectId": id, "operationId": result.OperationID})
				return
			}
			if result.BackupDisabled {
				writeJSON(w, 200, map[string]any{"enabled": false, "reason": "disabled", "jobs": result.Jobs})
				return
			}
			if result.Jobs == nil {
				result.Jobs = []clusterJob{}
			}
			report := map[string]any{"enabled": true, "reason": "ready", "jobs": result.Jobs, "recovery": hasRecovery(o.ClusterSocketDir, id)}
			if k3s {
				now := time.Now()
				limits, e := sampleLimits(ctx)
				if e != nil {
					fail()
					return
				}
				issues := backupAlertsWith(result.Jobs, result.Drill, now, limits)
				// The joint cut reserves SQLite for a consistent snapshot.
				// Show live alerts but leave their durable transition to the
				// monitor or next completed history read. Never repeat a POST.
				capturing := slices.ContainsFunc(result.Jobs, func(j clusterJob) bool {
					return j.Scope == "joint" && j.Status == "RUNNING"
				})
				if !capturing && alarms(ctx, "recovery", now.Unix(), issues) != nil {
					fail()
					return
				}
				report["alerts"] = issues
				if result.Drill != nil {
					report["drill"] = result.Drill
				}
			}
			if k3s && result.JointEnabled {
				report["jointEnabled"] = true
				report["jointRestoreEnabled"] = result.JointRestoreEnabled
			}
			writeJSON(w, 200, report)
			return
		}
		switch {
		case path == "functions" && r.Method == "GET":
			cmd.Action = "list"
		case len(segments) == 4 && segments[1] == "functions" && r.Method == "POST" && (segments[3] == "deploy" || segments[3] == "rollback"):
			cmd.Action = segments[3]
			cmd.Name = segments[2]
		case len(segments) == 3 && segments[1] == "functions" && r.Method == "DELETE":
			cmd.Name = segments[2]
			cmd.Action = "delete"
			var confirm struct {
				Confirmation string `json:"confirmation"`
			}
			if decodeJSON(w, r, &confirm) != nil || confirm.Confirmation != cmd.Name {
				writeError(w, 400, "INVALID_CONFIRMATION", "Confirm the exact function name")
				return
			}
		default:
			writeError(w, 409, "CLUSTER_CAPABILITY", "This operation is not exposed by the connected cluster.")
			return
		}
		if cmd.Action != "list" && !contracts.ValidHAFunctionName(cmd.Name) {
			writeError(w, 400, "INVALID_FUNCTION", "Invalid function name")
			return
		}
		if cmd.Action == "deploy" {
			files, err := clusterArchive(w, r, cmd.Name)
			if err != nil {
				writeError(w, 400, "INVALID_ARCHIVE", "Include index.ts and up to 15 TypeScript modules within 16 KiB.")
				return
			}
			cmd.Files = files
		}
		var result clusterReply
		var err error
		if k3s {
			result, err = runClusterCommand(ctx, o.ClusterSocketDir, cmd)
		} else {
			result, err = managedFunction(ctx, hapreflight.Reservations{Store: o.HAReservations, Cipher: o.HACipher, Agent: o.Nodes}, server, cmd)
		}
		if err != nil {
			fail()
			return
		}
		if cmd.Action == "list" {
			if result.Functions == nil {
				result.Functions = []clusterFunction{}
			}
			writeJSON(w, 200, map[string]any{"enabled": result.Services == nil || result.Services["functions"], "functions": result.Functions})
			return
		}
		writeJSON(w, 200, map[string]any{"applied": true, "restartRequired": !k3s})
	})
}

func managedFunction(ctx context.Context, s hapreflight.Reservations, id string, cmd clusterCommand) (clusterReply, error) {
	var out clusterReply
	versions, err := s.Store.HAFunctionVersions(ctx, id)
	if err != nil {
		return out, err
	}
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].CreatedAt.After(versions[j].CreatedAt) })
	items := map[string]*clusterFunction{}
	for _, v := range versions {
		if v.ServerID != id {
			return out, errors.New("server mismatch")
		}
		f := items[v.Name]
		if f == nil {
			f = &clusterFunction{Name: v.Name}
			items[v.Name] = f
		}
		rel := &clusterRelease{v.SHA256, v.CreatedAt}
		if v.Active {
			f.Current = rel
		} else if f.Previous == nil {
			f.Previous = rel
		}
	}
	if cmd.Action == "list" {
		for _, f := range items {
			if f.Current != nil {
				out.Functions = append(out.Functions, *f)
			}
		}
		sort.Slice(out.Functions, func(i, j int) bool { return out.Functions[i].Name < out.Functions[j].Name })
		return out, nil
	}
	if s.Cipher == nil {
		return out, errors.New("missing cipher")
	}
	current := ""
	target := ""
	f := items[cmd.Name]
	if f != nil && f.Current != nil {
		current = f.Current.SHA256
	}
	switch cmd.Action {
	case "deploy":
		src, e := packProjectFunction(cmd.Files)
		if e != nil {
			return out, e
		}
		defer clear(src)
		staged, e := s.StageFunction(ctx, id, cmd.Name, src)
		if e != nil {
			return out, e
		}
		target = staged.SHA256
	case "rollback":
		if current == "" || f.Previous == nil {
			return out, errors.New("no previous release")
		}
		target = f.Previous.SHA256
	case "delete":
		if current == "" {
			return out, errors.New("function missing")
		}
	default:
		return out, errors.New("unknown action")
	}
	return out, s.SelectFunction(ctx, id, cmd.Name, target, current)
}

// Project cards are projections. Do not persist a second lifecycle owner or
// manufacture Docker configuration for a cluster managed by another controller.
type clusterCard struct {
	ID         string                      `json:"id"`
	Name       string                      `json:"name"`
	Slug       string                      `json:"slug"`
	Domain     string                      `json:"domain"`
	Health     string                      `json:"health"`
	Deployment contracts.ProjectDeployment `json:"deployment"`
	Services   map[string]bool             `json:"services"`
}

func clusterCards(ctx context.Context, o RouterOptions) ([]clusterCard, error) {
	var cards []clusterCard
	deployment := contracts.ProjectDeployment{Mode: contracts.DeploymentModeHA}
	if admin := o.Projects.AuthAdmin; admin != nil {
		if b := admin.K3sProject(); b != nil {
			card := clusterCard{ID: b["id"], Name: b["name"], Slug: b["name"], Domain: strings.TrimPrefix(b["api"], "https://"), Health: "UNKNOWN", Deployment: deployment, Services: map[string]bool{"auth": true}}
			if b["namespace"] != "docker" && o.ClusterSocketDir != "" {
				result, err := runClusterCommand(ctx, o.ClusterSocketDir, clusterCommand{Action: "services", Project: b["id"], Namespace: b["namespace"], Application: b["name"], Cluster: b["cluster"]})
				if err == nil && len(result.Services) > 0 {
					card.Services = result.Services
					card.Health = projectReadiness(result.Services)
				}
			}
			cards = append(cards, card)
		}
	}
	if o.HAReservations == nil {
		return cards, nil
	}
	allocations, err := o.HAReservations.HAAllocations(ctx)
	if err != nil {
		return cards, err
	}
	servers, err := o.HAReservations.HAServers(ctx)
	if err != nil {
		return cards, err
	}
	for _, a := range allocations {
		card := clusterCard{ID: "ha." + a.ID, Name: a.Scope, Slug: a.Scope, Domain: a.Plan.Ingress.HTTPHost, Health: "UNKNOWN", Deployment: deployment, Services: map[string]bool{"database": true}}
		for _, s := range servers {
			if s.ID == a.ID && s.AllocationID == a.ID && s.Scope == a.Scope && s.ConfigSHA256 == a.ConfigSHA256 {
				card.Name, card.Slug = s.Slug, s.Slug
			}
		}
		for _, svc := range a.Plan.Services {
			name := svc.Name
			if name == "postgrest" {
				name = "rest"
			}
			for _, n := range svc.Replicas {
				if n > 0 {
					card.Services[name] = true
				}
			}
		}
		cards = append(cards, card)
	}
	return cards, nil
}

// Only a complete worker response can establish that the core stack is ready.
func projectReadiness(services map[string]bool) string {
	for _, key := range []string{"database", "auth", "gateway", "rest", "functions", "realtime", "storage"} {
		if _, ok := services[key]; !ok {
			return "UNKNOWN"
		}
	}
	if !services["database"] || !services["gateway"] {
		return "UNHEALTHY"
	}
	for _, ready := range services {
		if !ready {
			return "DEGRADED"
		}
	}
	return "HEALTHY"
}
