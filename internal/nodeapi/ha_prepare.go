package nodeapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"supabase-manager/internal/hadcs"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hastage"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/haworkspace"
	"supabase-manager/internal/nodeidentity"
)

const (
	HADCSPath         = "/internal/v1/node/ha/dcs"
	HAWorkspacePath   = "/internal/v1/node/ha/workspace"
	HATrustPath       = "/internal/v1/node/ha/trust"
	HAChallengeHeader = "X-HA-Challenge"
	HAReceiptHeader   = "X-HA-Receipt"
)

// mTLS authenticates the peer. A fresh challenge binds each reply to this
// attempt, even for a repeated check of the same unexpired reservation.
func HAReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("prepare", challenge, capabilities, body)
}

func HAStageReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("stage", challenge, capabilities, body)
}

func HADCSReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("dcs", challenge, capabilities, body)
}
func HAWorkspaceReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("workspace", challenge, capabilities, body)
}

func HATrustReceipt(challenge string, capabilities []string, body []byte) string {
	return receipt("trust", challenge, capabilities, body)
}

func receipt(operation, challenge string, capabilities []string, body []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "supabase-manager/ha/%s/v1\x00%s\x00%s\x00", operation, challenge, strings.Join(capabilities, "\x00"))
	h.Write(body)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func SingleHeader(header http.Header, key, want string) bool {
	values := header.Values(key)
	return len(values) == 1 && values[0] == want
}

// Select both implementations at handler construction. Requests never choose
// a runtime, and factories resolve node-local flags at execution time.
type workloadRuntimes struct {
	app     func(string) appRuntime
	gateway func() gatewayRuntime
}

func (runtimes workloadRuntimes) haEndpoint(id string, generation int64, capabilities []string, host Host, root string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		challenge := r.Header.Get(HAChallengeHeader)
		if !SingleHeader(r.Header, IDHeader, id) || !SingleHeader(r.Header, GenerationHeader, strconv.FormatInt(generation, 10)) ||
			!SingleHeader(r.Header, HAChallengeHeader, challenge) || !nodeidentity.ValidFingerprint(challenge) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.RawPath != "" || r.URL.RawQuery != "" || !SingleHeader(r.Header, "Content-Type", "application/json") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		limit := int64(16 << 10)
		switch r.URL.Path {
		case HATrustPath:
			limit = 32 << 10
		case HAAppPath:
			// At most eight 16 KiB sources in base64 plus placement metadata.
			limit = 192 << 10
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		defer clear(body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var stage contracts.HAStageRequest
		var req contracts.HAPrepareRequest
		var valid bool
		receiptFor := HAReceipt
		switch r.URL.Path {
		case HAPostgresReloadPath:
			postgresReloadEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HATrustRotationPath:
			rotationEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HAGatewayPath:
			gatewayEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities, runtimes.gateway)
			return
		case HALoginPath:
			loginEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HAAppPath, HAAppLogPath:
			appEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities, r.URL.Path == HAAppLogPath, r.Header.Get(HAAppEventsHeader) == "1", runtimes.app)
			return
		case HAWriterPath:
			writerEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HASwitchPath:
			switchEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HAStandbyPath:
			standbyEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HAPrimaryPath:
			primaryEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HAPurgePath:
			purgeEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HASeedPath:
			seedEndpoint(r.Context(), w, body, root, id, generation, challenge, capabilities)
			return
		case HADCSPath:
			op, ok := contracts.DecodeHADCSRequest(body, time.Now())
			if !ok || op.Workspace.NodeID != id || op.Workspace.Generation != generation {
				w.WriteHeader(400)
				return
			}
			image := os.Getenv("NODE_HA_ETCD_IMAGE")
			if image == "" && op.Action != "stop" {
				w.WriteHeader(404)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			err := haworkspace.WithDCS(ctx, root, op.Workspace, op.Action, op.ID, func() error {
				return hatruststore.WithDCS(ctx, root, op.Trust, op.Action, op.ID, func() error {
					return (hadcs.Runner{Image: image}).Apply(ctx, root, op)
				})
			})
			if err != nil || ctx.Err() != nil {
				w.WriteHeader(409)
				return
			}
			w.Header().Set(HAReceiptHeader, HADCSReceipt(challenge, capabilities, body))
			w.WriteHeader(204)
			return
		case HAWorkspacePath:
			op, ok := contracts.DecodeHAWorkspaceRequest(body)
			if !ok || op.NodeID != id || op.Generation != generation {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if haworkspace.Apply(r.Context(), root, op) != nil || r.Context().Err() != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set(HAReceiptHeader, HAWorkspaceReceipt(challenge, capabilities, body))
			w.WriteHeader(http.StatusNoContent)
			return
		case HATrustPath:
			req, ok := contracts.DecodeHATrustRequest(body, time.Now())
			if !ok || req.NodeID != id || req.Generation != generation {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer func() {
				for _, b := range req.Files {
					clear(b)
				}
			}()
			if hatruststore.Apply(r.Context(), root, req) != nil || r.Context().Err() != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.Header().Set(HAReceiptHeader, HATrustReceipt(challenge, capabilities, body))
			w.WriteHeader(http.StatusNoContent)
			return
		case nodeidentity.HAPreparePath:
			req, valid = contracts.DecodeHAPrepareRequest(body, time.Now())
		case nodeidentity.HAStagePath:
			stage, valid = contracts.DecodeHAStageRequest(body, time.Now())
			req = stage.Prepare
			receiptFor = HAStageReceipt
		}
		if !valid || req.NodeID != id || req.Generation != generation {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		if stage.Action != "discard" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, req.ExpiresAt)
			defer cancel()
			if !verifyHost(ctx, req, host, root) {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		if stage.Action != "" && stage.Action != "probe" && hastage.Apply(ctx, root, stage) != nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if ctx.Err() != nil || stage.Action != "discard" && !time.Now().Before(req.ExpiresAt) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set(HAReceiptHeader, receiptFor(challenge, capabilities, body))
		w.WriteHeader(http.StatusNoContent)
	}
}

func verifyHost(ctx context.Context, req contracts.HAPrepareRequest, host Host, root string) bool {
	digest, err := nodeidentity.RunningBinarySHA256()
	if err != nil || digest != req.AgentSHA256 || ctx.Err() != nil || host == nil {
		return false
	}
	sample := host.HostResources
	if strict, ok := host.(interface {
		StrictHostResources(context.Context, string) (contracts.HostResources, error)
	}); ok {
		sample = strict.StrictHostResources
	}
	resources, err := sample(ctx, root)
	if err != nil || !enoughCapacity(resources, req) {
		return false
	}
	for _, port := range req.Ports {
		if available, err := host.HostPortAvailable(ctx, port); err != nil || !available {
			return false
		}
	}
	return ctx.Err() == nil && time.Now().Before(req.ExpiresAt)
}

func enoughCapacity(r contracts.HostResources, req contracts.HAPrepareRequest) bool {
	age := time.Since(r.CollectedAt)
	return age >= -5*time.Second && age < 45*time.Second && r.CPUCores > 0 &&
		!math.IsNaN(r.CPUPercent) && r.CPUPercent >= 0 && r.CPUPercent <= 100 &&
		float64(r.CPUCores)*(100-r.CPUPercent) >= float64(req.FreeCores)*100 &&
		r.MemoryTotalBytes >= r.MemoryUsedBytes && (r.MemoryTotalBytes-r.MemoryUsedBytes)>>30 >= uint64(req.FreeMemoryGiB) &&
		r.DiskTotalBytes >= r.DiskUsedBytes && (r.DiskTotalBytes-r.DiskUsedBytes)>>30 >= uint64(req.FreeDiskGiB)
}
