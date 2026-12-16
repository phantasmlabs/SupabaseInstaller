package nodeapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

type checkHost struct {
	resources contracts.HostResources
	sampleErr error
	portErr   error
	busy      int
	samples   int
	checked   []int
}

func (h *checkHost) HostResources(context.Context, string) (contracts.HostResources, error) {
	panic("a best-effort dashboard sample cannot authorize HA verification")
}
func (h *checkHost) StrictHostResources(_ context.Context, root string) (contracts.HostResources, error) {
	if root != "/node-projects" {
		panic("wrong filesystem")
	}
	h.samples++
	return h.resources, h.sampleErr
}
func (h *checkHost) HostPortAvailable(_ context.Context, port int) (bool, error) {
	h.checked = append(h.checked, port)
	return h.busy != port, h.portErr
}

func checkInput(t *testing.T) (contracts.HAPrepareRequest, *checkHost) {
	t.Helper()
	digest, err := nodeidentity.RunningBinarySHA256()
	if err != nil {
		t.Fatal(err)
	}
	return contracts.HAPrepareRequest{
		ReservationID: strings.Repeat("a", 32), Seat: "A", NodeID: "node-a", Generation: 7,
		AgentSHA256: digest, ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
		Services:  map[string]int{"gateway": 0, "postgrest": 100, "auth": 1, "storage": 1, "functions": 1, "supavisor": 1},
		Ports:     map[string]int{"http": 8101, "session": 8102, "transaction": 8103, "writer": 8104},
		FreeCores: 2, FreeMemoryGiB: 4, FreeDiskGiB: 50,
	}, &checkHost{resources: contracts.HostResources{
		CollectedAt: time.Now(), CPUCores: 4, CPUPercent: 50, MemoryTotalBytes: 8 << 30,
		MemoryUsedBytes: 4 << 30, DiskTotalBytes: 80 << 30, DiskUsedBytes: 30 << 30,
	}}
}

func prepareRequest(t *testing.T, input contracts.HAPrepareRequest) *http.Request {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, nodeidentity.HAPreparePath, bytes.NewReader(body))
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{}}}}
	r.Header.Set(IDHeader, "node-a")
	r.Header.Set(GenerationHeader, "7")
	r.Header.Set(HAChallengeHeader, strings.Repeat("b", 64))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func checkResponse(h *checkHost, req *http.Request) *httptest.ResponseRecorder {
	runtime := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("project runtime reached") })
	w := httptest.NewRecorder()
	NewAgentHandler("node-a", 7, h, "/node-projects", runtime, false).ServeHTTP(w, req)
	return w
}

func TestHAPrepareChecksEveryPortAndStrictCapacity(t *testing.T) {
	req, host := checkInput(t)
	r := prepareRequest(t, req)
	w := checkResponse(host, r)
	body, _ := json.Marshal(req)
	want := HAReceipt(r.Header.Get(HAChallengeHeader), nodeidentity.Capabilities(2), body)
	slices.Sort(host.checked)
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || !SingleHeader(w.Header(), HAReceiptHeader, want) ||
		w.Header().Get("Cache-Control") != "no-store" || host.samples != 1 || !slices.Equal(host.checked, []int{8101, 8102, 8103, 8104}) {
		t.Fatalf("invalid receipt or incomplete probes: %d %+v", w.Code, host)
	}
	req.Ports = map[string]int{}
	if w = checkResponse(host, prepareRequest(t, req)); w.Code != http.StatusNoContent || host.samples != 2 || len(host.checked) != 4 {
		t.Fatal("a seat without listeners must still verify capacity")
	}
}

func TestHAPrepareRejectsUnavailableCapacityAndPorts(t *testing.T) {
	for name, change := range map[string]func(*checkHost){
		"sample failure": func(h *checkHost) { h.sampleErr = errors.New("unavailable") },
		"stale":          func(h *checkHost) { h.resources.CollectedAt = time.Now().Add(-time.Minute) },
		"future":         func(h *checkHost) { h.resources.CollectedAt = time.Now().Add(time.Minute) },
		"cpu":            func(h *checkHost) { h.resources.CPUPercent = 50.1 },
		"invalid cpu":    func(h *checkHost) { h.resources.CPUPercent = math.NaN() },
		"memory":         func(h *checkHost) { h.resources.MemoryUsedBytes++ },
		"disk":           func(h *checkHost) { h.resources.DiskUsedBytes++ },
		"bad counters":   func(h *checkHost) { h.resources.DiskUsedBytes = ^uint64(0) },
		"busy port":      func(h *checkHost) { h.busy = 8103 },
		"port error":     func(h *checkHost) { h.portErr = errors.New("unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			req, host := checkInput(t)
			change(host)
			w := checkResponse(host, prepareRequest(t, req))
			if w.Code != http.StatusConflict || w.Header().Get(HAReceiptHeader) != "" || host.samples != 1 {
				t.Fatalf("unsafe verification result: %d", w.Code)
			}
		})
	}
}

func TestHAPrepareRejectsBadInputBeforeSampling(t *testing.T) {
	for name, change := range map[string]func(*contracts.HAPrepareRequest){
		"reservation": func(r *contracts.HAPrepareRequest) { r.ReservationID = strings.Repeat("F", 32) },
		"node":        func(r *contracts.HAPrepareRequest) { r.NodeID = "node-b" },
		"generation":  func(r *contracts.HAPrepareRequest) { r.Generation++ },
		"seat":        func(r *contracts.HAPrepareRequest) { r.Seat = "D" },
		"binary":      func(r *contracts.HAPrepareRequest) { r.AgentSHA256 = strings.Repeat("0", 64) },
		"expired":     func(r *contracts.HAPrepareRequest) { r.ExpiresAt = time.Now() },
		"long lease":  func(r *contracts.HAPrepareRequest) { r.ExpiresAt = time.Now().Add(16 * time.Minute) },
		"nil ports":   func(r *contracts.HAPrepareRequest) { r.Ports = nil },
		"port name":   func(r *contracts.HAPrepareRequest) { r.Ports = map[string]int{"debug": 8101} },
		"duplicate":   func(r *contracts.HAPrepareRequest) { r.Ports["http"] = 8102 },
		"port range":  func(r *contracts.HAPrepareRequest) { r.Ports["http"] = 65536 },
		"missing":     func(r *contracts.HAPrepareRequest) { delete(r.Services, "gateway") },
		"extra":       func(r *contracts.HAPrepareRequest) { r.Services["other"] = 1 },
		"over limit":  func(r *contracts.HAPrepareRequest) { r.Services["gateway"] = 101 },
		"negative":    func(r *contracts.HAPrepareRequest) { r.Services["auth"] = -1 },
		"no budget":   func(r *contracts.HAPrepareRequest) { r.FreeDiskGiB = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			req, host := checkInput(t)
			change(&req)
			w := checkResponse(host, prepareRequest(t, req))
			if w.Code < 400 || host.samples != 0 || len(host.checked) != 0 || w.Header().Get(HAReceiptHeader) != "" {
				t.Fatalf("accepted invalid request: %d", w.Code)
			}
		})
	}
}

func TestHAPrepareRejectsAmbiguousWireFormatAndUnauthenticatedRequests(t *testing.T) {
	req, host := checkInput(t)
	raw, _ := json.Marshal(req)
	for _, body := range []string{
		strings.Replace(string(raw), `"gateway":0`, `"gateway":null`, 1),
		strings.Replace(string(raw), `"gateway":0`, `"gateway":2,"gateway":0`, 1),
		strings.Replace(string(raw), `"seat":`, `"Seat":`, 1),
		strings.Replace(string(raw), `"seat":`, `"x":1,"seat":`, 1),
		string(raw) + " {}", string(raw) + strings.Repeat(" ", 16<<10),
	} {
		r := httptest.NewRequest(http.MethodPost, nodeidentity.HAPreparePath, strings.NewReader(body))
		base := prepareRequest(t, req)
		r.Header, r.TLS = base.Header, base.TLS
		if w := checkResponse(host, r); w.Code < 400 || host.samples > 0 {
			t.Errorf("ambiguous JSON reached host probe: %d", w.Code)
		}
	}
	for _, alter := range []func(*http.Request){
		func(r *http.Request) { r.TLS = nil },
		func(r *http.Request) { r.Header.Add(IDHeader, "other") },
		func(r *http.Request) { r.Header.Del(HAChallengeHeader) },
		func(r *http.Request) { r.Header.Del(GenerationHeader) },
		func(r *http.Request) { r.Method = http.MethodGet },
	} {
		r := prepareRequest(t, req)
		alter(r)
		if w := checkResponse(host, r); w.Code < 400 || host.samples > 0 {
			t.Errorf("untrusted request reached host probe: %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	NewHandler("node-a", 7, host, "/node-projects").ServeHTTP(w, prepareRequest(t, req))
	if w.Code != http.StatusNotFound || host.samples != 0 {
		t.Fatalf("probe-only Agent accepted an HA reservation: %d", w.Code)
	}
}
