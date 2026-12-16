package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeapi"
)

// Use only the installed generation's credential. The Manager sends neither
// an upstream URL nor a port, and cannot request arbitrary GoTrue endpoints.
func serveAuth(w http.ResponseWriter, r *http.Request, root *projectfs.Root, m projectfs.Metadata) {
	path := strings.TrimPrefix(r.URL.Path, nodeapi.AuthPrefix)
	switch r.Method + " " + path {
	case "GET /admin/users", "GET /admin/oauth/clients":
		if r.URL.RawQuery != "page=1&per_page=100" {
			denyProject(w)
			return
		}
		path += "?page=1&per_page=100"
	case "POST /admin/custom-providers", "POST /admin/users", "POST /admin/invite", "POST /admin/oauth/clients":
		if r.URL.RawQuery != "" {
			denyProject(w)
			return
		}
	default:
		provider, ok := strings.CutPrefix(path, "/admin/custom-providers/custom:")
		if !ok || contracts.SocialProviderName(provider) == "" || (r.Method != "GET" && r.Method != "PUT") || r.URL.RawQuery != "" {
			denyProject(w)
			return
		}
	}
	port := m.Configuration.Network.APIPort
	if !m.Configuration.Services.Auth || port < 1 || port > 65535 {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	key, err := runtimeServiceKey(root, m.Slug)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var body io.Reader
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if path == "/admin/custom-providers" {
			var input struct {
				Identifier   string `json:"identifier"`
				ProviderType string `json:"provider_type"`
			}
			if json.Unmarshal(data, &input) != nil || !strings.HasPrefix(input.Identifier, "custom:") || contracts.SocialProviderName(strings.TrimPrefix(input.Identifier, "custom:")) == "" || input.ProviderType != "oauth2" {
				denyProject(w)
				return
			}
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://127.0.0.1:"+strconv.Itoa(port)+"/auth/v1"+path, body)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("apikey", key)
	req.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, DisableKeepAlives: true, ResponseHeaderTimeout: 15 * time.Second}
	defer transport.CloseIdleConnections()
	res, err := transport.RoundTrip(req)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if res.StatusCode >= 400 {
		w.WriteHeader(res.StatusCode)
		return
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil || len(data) > 2<<20 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(data)
}

func runtimeServiceKey(root *projectfs.Root, slug string) (string, error) {
	ref, err := root.CurrentRuntimeGeneration(slug)
	if err != nil {
		return "", err
	}
	dir, err := root.ProjectPath(slug)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(dir, ref.EnvFile)
	if err != nil {
		return "", err
	}
	project, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer project.Close()
	f, err := project.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	scan := bufio.NewScanner(io.LimitReader(f, 4<<20))
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		if key, ok := strings.CutPrefix(scan.Text(), "SERVICE_ROLE_KEY="); ok && key != "" && !strings.ContainsAny(key, " \t\r\n\"'") {
			return key, nil
		}
	}
	return "", errTarget
}
