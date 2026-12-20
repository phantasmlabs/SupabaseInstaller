package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"supabase-manager/internal/authkeys"
)

// The mount is operator-provided. Never derive its path from the request.
func revealClusterKey(w http.ResponseWriter, r *http.Request, o RouterOptions, cmd clusterCommand, kind string) {
	var input struct {
		Password string `json:"password"`
	}
	identity, ok := IdentityFromContext(r.Context())
	if !ok || o.Auth.Service == nil || decodeJSON(w, r, &input) != nil || o.Auth.Service.VerifyPassword(r.Context(), identity, input.Password) != nil {
		writeError(w, 401, "RECENT_AUTH_REQUIRED", "Administrator password confirmation is required")
		return
	}
	if kind == "databasePassword" || kind == "publishable-api-key" || kind == "secret-api-key" {
		cmd.Action = "readKey"
		cmd.Name = kind
		result, err := runClusterCommand(r.Context(), o.ClusterSocketDir, cmd)
		if err == nil && kind == "databasePassword" && result.Secret == "" {
			result.Secret = mountedClusterKey(cmd, kind)
		}
		if err != nil && kind == "databasePassword" {
			writeError(w, 503, "KEY_UNAVAILABLE", "Cannot verify the active database credential")
			return
		}
		if err != nil || result.Secret == "" {
			writeError(w, 404, "SECRET_NOT_FOUND", "Migrate auth keys before revealing this key")
			return
		}
		writeJSON(w, 200, map[string]string{"kind": kind, "value": result.Secret})
		return
	}
	value := mountedClusterKey(cmd, kind)
	if value == "" {
		writeError(w, 404, "SECRET_NOT_FOUND", "Secret is not available")
		return
	}
	writeJSON(w, 200, map[string]string{"kind": kind, "value": value})
}

func mountedClusterKey(cmd clusterCommand, kind string) string {
	var keys struct {
		ID, Cluster string
		Values      map[string]string
	}
	path := "/run/runtime-keys.json"
	if cmd.Namespace != "docker" {
		if cmd.Namespace == "" || os.Getenv("CREDENTIALS_DIRECTORY") == "" {
			return ""
		}
		path = os.Getenv("CREDENTIALS_DIRECTORY") + "/runtime-keys.json"
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &keys) != nil || keys.ID != cmd.Project || keys.Cluster != cmd.Cluster || keys.Values[kind] == "" {
		return ""
	}
	return keys.Values[kind]
}

func changeClusterKeys(w http.ResponseWriter, r *http.Request, o RouterOptions, cmd clusterCommand, kind string) {
	var input struct {
		Password           string `json:"password"`
		ConfirmProjectName string `json:"confirmProjectName"`
	}
	identity, ok := IdentityFromContext(r.Context())
	if !ok || o.Auth.Service == nil || decodeJSON(w, r, &input) != nil || o.Auth.Service.VerifyPassword(r.Context(), identity, input.Password) != nil {
		writeError(w, 401, "RECENT_AUTH_REQUIRED", "Administrator password confirmation is required")
		return
	}
	if kind == "rotate-signing" && input.ConfirmProjectName != cmd.Application {
		writeError(w, 400, "INVALID_PROJECT", "Confirm the project name")
		return
	}
	var raw []byte
	if kind != "database" {
		bundle, err := authkeys.Generate(rand.Reader, mountedClusterKey(cmd, "jwtSecret"))
		if err != nil {
			writeError(w, 503, "KEY_GENERATION_FAILED", "Check the project key binding")
			return
		}
		raw, err = json.Marshal(bundle)
		if err != nil {
			writeError(w, 500, "KEY_GENERATION_FAILED", "Cannot generate auth keys")
			return
		}
	}
	cmd.Action = "changeKeys"
	cmd.Change = &clusterChange{Key: kind, Value: string(raw)}
	result, err := runClusterCommand(r.Context(), o.ClusterSocketDir, cmd)
	if err != nil || result.OperationID == "" {
		writeError(w, 409, "KEY_STATE", "Check migration status and wait for pending changes to finish")
		return
	}
	writeJSON(w, 202, map[string]string{"projectId": cmd.Project, "operationId": result.OperationID})
}
