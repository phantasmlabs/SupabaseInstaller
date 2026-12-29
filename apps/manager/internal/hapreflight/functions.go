package hapreflight

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haedge"
	"supabase-manager/internal/nodeidentity"
)

type FunctionStore interface {
	HARolloutSeats(context.Context, string) ([]store.RolloutSeat, error)
	HAAppReleases(context.Context, string) ([]contracts.HAFunctionRelease, error)
	RollbackHAFunction(context.Context, string, string, string, string, map[string]string) error
	RollHAFunction(context.Context, string, string, string, string) error
	DeleteHAFunction(context.Context, string, string, string) error
	HAFunctionVersions(context.Context, string) ([]contracts.HAFunctionVersion, error)
	StageHAFunction(context.Context, string, string, string, []byte) (contracts.HAFunctionVersion, error)
	SelectHAFunction(context.Context, string, string, string, string) error
	HAFunctionCiphertext(context.Context, string, string, string) ([]byte, error)
	BeginHAAppWithFunctions(context.Context, contracts.HAApp, [2]string, []string, []contracts.HAFunctionVersion) error
}

var ErrFunctionInvalid = errors.New("invalid private function")
var errFunctionSource = errors.New("private function source unavailable")

func functionKind(name, digest string) string { return "ha-function:" + name + ":" + digest }

func (s Reservations) StageFunction(ctx context.Context, id, name string, source []byte) (contracts.HAFunctionVersion, error) {
	if !contracts.ValidHAFunctionName(name) || !contracts.ValidHAFunctionArtifact(source) {
		return contracts.HAFunctionVersion{}, ErrFunctionInvalid
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(source))
	sealed, err := s.Cipher.Encrypt(id, functionKind(name, digest), source)
	if err != nil {
		return contracts.HAFunctionVersion{}, errFunctionSource
	}
	b, err := json.Marshal(sealed)
	if err != nil {
		return contracts.HAFunctionVersion{}, errFunctionSource
	}
	return s.Store.StageHAFunction(ctx, id, name, digest, b)
}

func (s Reservations) SelectFunction(ctx context.Context, id, name, digest, expected string) error {
	if !contracts.ValidHAFunctionName(name) || digest != "" && !nodeidentity.ValidFingerprint(digest) || expected != "" && !nodeidentity.ValidFingerprint(expected) || digest == "" && expected == "" {
		return ErrFunctionInvalid
	}
	if digest != "" {
		src, err := s.functionSource(ctx, id, name, digest)
		clear(src)
		if err != nil {
			return err
		}
	}
	return s.Store.SelectHAFunction(ctx, id, name, digest, expected)
}

func (s Reservations) functionSource(ctx context.Context, id, name, digest string) ([]byte, error) {
	b, err := s.Store.HAFunctionCiphertext(ctx, id, name, digest)
	if err != nil {
		return nil, err
	}
	var env secrets.Envelope
	if json.Unmarshal(b, &env) != nil {
		return nil, errFunctionSource
	}
	src, err := s.Cipher.Decrypt(id, functionKind(name, digest), env)
	if err != nil || !contracts.ValidHAFunctionArtifact(src) || fmt.Sprintf("%x", sha256.Sum256(src)) != digest {
		clear(src)
		return nil, errFunctionSource
	}
	return src, nil
}

func (s Reservations) activeReleases(ctx context.Context, id string) ([]contracts.HAFunctionRelease, error) {
	rows, err := s.Store.HAFunctionVersions(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []contracts.HAFunctionRelease
	for _, v := range rows {
		if !v.Active {
			continue
		}
		if v.ServerID != id || !contracts.ValidHAFunctionName(v.Name) || !nodeidentity.ValidFingerprint(v.SHA256) || len(out) >= contracts.MaxHAFunctionReleases {
			return nil, store.ErrHAConflict
		}
		out = append(out, contracts.HAFunctionRelease{Name: v.Name, SHA256: v.SHA256})
	}
	slices.SortFunc(out, func(a, b contracts.HAFunctionRelease) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Only the startup RPC needs plaintext. Keep the original request source-free
// for probes, recovery, and the gateway's snapshot of the same application.
func (s Reservations) launchApp(ctx context.Context, w contracts.HAApp, ids [2]string, writers []string, req contracts.HAAppRequest) (bool, error) {
	req.Releases = slices.Clone(req.Releases)
	var selected []contracts.HAFunctionVersion
	for i, v := range req.Releases {
		src, err := s.functionSource(ctx, w.ServerID, v.Name, v.SHA256)
		if err != nil {
			return false, err
		}
		defer clear(src)
		req.Releases[i].Source = src
		selected = append(selected, contracts.HAFunctionVersion{ServerID: w.ServerID, Name: v.Name, SHA256: v.SHA256, Active: true})
	}
	if err := s.Store.BeginHAAppWithFunctions(ctx, w, ids, writers, selected); err != nil {
		return false, err
	}
	return s.Agent.ApplyHAApp(ctx, req) == nil, nil
}

// A failed rollback keeps the reversed durable target and can be resumed with
// the normal managed rollout action, using fresh gateway IDs.
func (s Reservations) RollbackFunctionBatch(ctx context.Context, id, expected string, b RolloutBatch) error {
	if !b.valid() || !b.Managed || b.EdgeCount < 1 || !nodeidentity.ValidFingerprint(expected) || expected == b.Target {
		return ErrFunctionInvalid
	}
	second := os.Getenv("HA_EDGE_SECOND_DIR")
	if (second != "") != (b.EdgeCount == 2) || !haedge.Configured(os.Getenv("HA_EDGE_DIR"), second, id) {
		return ErrRolloutEdge
	}
	src, err := s.functionSource(ctx, id, b.Name, b.Target)
	clear(src)
	if err != nil {
		return err
	}
	pins := make(map[string]string, len(b.Seats))
	for _, m := range b.Seats {
		pins[m.Seat] = m.Gateway
	}
	if err := s.Store.RollbackHAFunction(ctx, id, b.Name, b.Target, expected, pins); err != nil {
		return err
	}
	return s.RunRolloutBatch(ctx, id, b)
}
