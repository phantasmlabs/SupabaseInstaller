package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"supabase-manager/apps/manager/internal/authadmin"
)

func clusterStorage(w http.ResponseWriter, r *http.Request, admin *authadmin.Service, id string, parts []string) {
	if len(parts) > 2 || (r.Method != "GET" && (r.Method != "POST" || len(parts) != 2)) {
		http.NotFound(w, r)
		return
	}
	var bucket, key string
	if len(parts) > 0 {
		bucket = parts[0]
	}
	if len(parts) == 2 {
		key = parts[1]
	}
	var upload io.Reader
	if r.Method == "POST" {
		r.Body = http.MaxBytesReader(w, r.Body, (50<<20)+65536)
		file, _, err := r.FormFile("file")
		if err != nil {
			writeError(w, 400, "INVALID_FILE", "Select a file up to 50 MiB.")
			return
		}
		defer file.Close()
		upload = file
	}
	resp, err := admin.ClusterStorage(r.Context(), id, r.Method, bucket, key, upload)
	if err != nil {
		writeError(w, 400, "INVALID_STORAGE_REQUEST", "Check the Storage binding and file name.")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeError(w, 502, "STORAGE_ERROR", "Storage could not complete the request. Check permissions and file name conflicts.")
		return
	}
	if r.Method == "POST" {
		writeJSON(w, 201, map[string]bool{"uploaded": true})
		return
	}
	if key != "" {
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		io.Copy(w, resp.Body)
		return
	}
	// Return only names and IDs. Object metadata may include user-supplied values.
	var items []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil || json.NewDecoder(bytes.NewReader(data)).Decode(&items) != nil {
		writeError(w, 502, "STORAGE_ERROR", "Could not read Storage inventory.")
		return
	}
	writeJSON(w, 200, items)
}
