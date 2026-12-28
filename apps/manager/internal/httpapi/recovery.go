package httpapi

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var recoveryID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,75}$`)

func registerRecovery(mux *http.ServeMux, dir string) {
	handle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		if strings.HasPrefix(id, "ha.") {
			http.NotFound(w, r)
			return
		}
		if !filepath.IsAbs(dir) || !recoveryID.MatchString(id) {
			writeJSON(w, 200, nil)
			return
		}
		socket := filepath.Join(dir, "recovery-"+id+".sock")
		transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}
		var body io.Reader
		if r.Method == "POST" {
			if r.Header.Get("Content-Type") != "application/json" {
				writeError(w, 400, "INVALID_REQUEST", "Expected JSON.")
				return
			}
			body = http.MaxBytesReader(w, r.Body, 8192)
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, "http://worker/"+id, body)
		resp, e := (&http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 5 * time.Second}).Do(req)
		if e != nil {
			if r.Method == "GET" && !socketExists(socket) {
				writeJSON(w, 200, nil)
				return
			}
			writeError(w, 503, "RECOVERY_OFFLINE", "Recovery worker unavailable.")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			writeError(w, resp.StatusCode, "RECOVERY_REQUEST", "Check the schedule, destination credentials and active job.")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.Copy(w, io.LimitReader(resp.Body, 8<<20))
	}
	mux.HandleFunc("GET /api/recovery/{id}", handle)
	mux.HandleFunc("POST /api/recovery/{id}", handle)
}
func hasRecovery(dir, id string) bool {
	return filepath.IsAbs(dir) && recoveryID.MatchString(id) && socketExists(filepath.Join(dir, "recovery-"+id+".sock"))
}
func socketExists(path string) bool { _, e := os.Stat(path); return !os.IsNotExist(e) }
