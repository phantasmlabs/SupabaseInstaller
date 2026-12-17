package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// Accept the legacy empty body and {}. Read both optional members explicitly
// so duplicate keys, aliases and null cannot change an operator's choice.
func readBackupOptions(body io.Reader) (store.BackupOptions, bool) {
	var options store.BackupOptions
	d := json.NewDecoder(body)
	first, err := d.Token()
	if err == io.EOF {
		return options, true
	}
	if err != nil || first != json.Delim('{') {
		return options, false
	}
	var scopeSeen, coordinationSeen bool
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return options, false
		}
		value, err := d.Token()
		if err != nil {
			return options, false
		}
		switch key {
		case "scope":
			scope, ok := value.(string)
			if !ok || scopeSeen {
				return options, false
			}
			options.Scope, scopeSeen = scope, true
		case "coordinateStorage":
			coordinate, ok := value.(bool)
			if !ok || coordinationSeen {
				return options, false
			}
			options.CoordinateStorage, coordinationSeen = coordinate, true
		default:
			return options, false
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return options, false
	}
	_, err = d.Token()
	return options, err == io.EOF && options.Valid() && (!coordinationSeen || options.Scope == contracts.BackupScopeLocal)
}

func registerBackups(mux *http.ServeMux, s *backups.Service, dir string) {
	if s == nil {
		return
	}
	fail := func(w http.ResponseWriter, err error) {
		if writeDeploymentError(w, err) {
			return
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, 404, "PROJECT_NOT_FOUND", "Server was not found")
		case errors.Is(err, store.ErrBackupSource):
			writeError(w, 409, "BACKUP_SOURCE", "Start the database and finish applying changes first")
		case errors.Is(err, store.ErrBackupStorageBackend):
			writeError(w, 409, "BACKUP_STORAGE_BACKEND", "Local recovery points require local file storage")
		case errors.Is(err, store.ErrBackupStorageDisabled):
			writeError(w, 409, "BACKUP_STORAGE_DISABLED", "Enable local Storage before coordinating metadata writes")
		case errors.Is(err, store.ErrConfigurationBusy):
			writeError(w, 409, "PROJECT_BUSY", "Another project operation is active")
		default:
			writeError(w, 503, "BACKUP_UNAVAILABLE", "Database backups are unavailable")
		}
	}
	mux.HandleFunc("POST /api/projects/{id}/backups/{backup}/restore-copy", func(w http.ResponseWriter, r *http.Request) {
		if !contracts.ValidBackupID(r.PathValue("backup")) || decodeJSON(w, r, &struct{}{}) != nil {
			writeError(w, 400, "INVALID_REQUEST", "Invalid backup")
			return
		}
		name, e := s.RestoreCopy(r.Context(), r.PathValue("id"), r.PathValue("backup"))
		if e != nil {
			writeError(w, 409, "RESTORE_FAILED", "Cannot verify recovery. Check the Provisioner repository before retrying.")
			return
		}
		writeJSON(w, 200, map[string]string{"copy": name})
	})
	mux.HandleFunc("GET /api/projects/{id}/backups", func(w http.ResponseWriter, r *http.Request) {
		list, err := s.List(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		list.Recovery = hasRecovery(dir, r.PathValue("id"))
		writeJSON(w, 200, list)
	})
	mux.HandleFunc("POST /api/projects/{id}/backups", func(w http.ResponseWriter, r *http.Request) {
		options, ok := readBackupOptions(http.MaxBytesReader(w, r.Body, 1024))
		if !ok {
			writeError(w, 400, "INVALID_REQUEST", "Send an empty JSON object or request a local recovery point")
			return
		}
		id := r.PathValue("id")
		operationID, err := s.QueueWithOptions(r.Context(), id, options)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, 202, map[string]string{"projectId": id, "operationId": operationID})
	})
}
