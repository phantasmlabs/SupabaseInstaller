// Package hapgseed initializes only the A member, in an offline, disposable
// container. Data and private configuration remain in separate owned volumes.
package hapgseed

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
)

type Runner struct{ Image, Root string }

//go:embed seed.sh
var program string

//go:embed jwt_claims.sql
var jwtClaims string

//go:embed read_guard.sql
var readGuard string

const owner = "io.supabase-manager.ha.seed"

var (
	unavailable = errors.New("offline database initialization unavailable")
	immutable   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type command func(context.Context, []byte, ...string) ([]byte, error)

func docker(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return cmd.Output()
}

// Never include command output, secret material or Docker errors in replies.
func (r Runner) Apply(ctx context.Context, q contracts.HASeedRequest) (string, error) {
	return r.apply(ctx, q, docker)
}

// ReplicationPassword derives a distinct credential that can be recovered
// for a standby without sharing the database administrator password with it.
func ReplicationPassword(databasePassword, manifest string) string {
	mac := hmac.New(sha256.New, []byte(databasePassword))
	mac.Write([]byte("supabase-manager/replication/v1\x00" + manifest))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// PoolMetadataPassword is scoped to one manifest and never grants database administrator access.
func PoolMetadataPassword(databasePassword, manifest string) string {
	mac := hmac.New(sha256.New, []byte(databasePassword))
	mac.Write([]byte("supabase-manager/ha-pool-meta/v1\x00" + manifest))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SigningProof binds the immutable seed and manifest across all physical replicas.
// Verification-only RPCs never receive or regenerate this value.
func SigningProof(q contracts.HASeedRequest) string {
	w := q.DCS.Workspace
	label := strings.Join([]string{w.Scope, w.ManifestSHA256, q.ID}, "\x00")
	mac := hmac.New(sha256.New, []byte(q.JWTSecret))
	mac.Write([]byte("sbi/ha-seed-jwt/v1\x00" + label))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func binding(q contracts.HASeedRequest, image string) string {
	w := q.DCS.Workspace
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"seed-v1", image, q.ID, w.ID, w.SHA256, w.Scope, w.NodeID, w.ManifestSHA256}, "\x00"))))
}

func (r Runner) apply(ctx context.Context, q contracts.HASeedRequest, run command) (string, error) {
	return r.execute(ctx, q, run, q.ValidAt)
}

func (r Runner) execute(ctx context.Context, q contracts.HASeedRequest, run command, valid func(time.Time) bool) (string, error) {
	if !immutable.MatchString(r.Image) || ctx.Err() != nil || !valid(time.Now()) || q.DCS.Workspace.Seat != "A" {
		return "", unavailable
	}
	w := q.DCS.Workspace
	// WithDCS has already authenticated the complete trust set under lock.
	// Legacy sets have no postgres directory. They can still check existing
	// volumes but must not authorize an initialization or credential delivery.
	tlsDir := filepath.Join(r.Root, ".ha-trust-"+w.NodeID, q.DCS.Trust.ID, "postgres")
	if q.Action != "check" {
		if !filepath.IsAbs(r.Root) || r.Root == "/" || filepath.Clean(r.Root) != r.Root || strings.ContainsAny(r.Root, ",\"\n\r") {
			return "", unavailable
		}
		if info, err := os.Lstat(tlsDir); err != nil || !info.IsDir() {
			return "", unavailable
		}
	}
	label := binding(q, r.Image)
	raw, err := run(ctx, nil, "image", "inspect", "--format", "{{json .}}", r.Image)
	var image struct {
		ID     string
		Config struct{ Volumes map[string]any }
	}
	if err != nil || json.Unmarshal(raw, &image) != nil || image.ID != r.Image || len(image.Config.Volumes) != 0 {
		return "", unavailable
	}
	data, config := w.Scope+"-data-a", w.Scope+"-config-a"
	names := []string{data, config}
	var exists [2]bool
	for i, name := range names {
		raw, err := run(ctx, nil, "volume", "ls", "--quiet", "--filter", "name=^"+name+"$")
		if err != nil {
			return "", unavailable
		}
		if found := strings.TrimSpace(string(raw)); found != "" {
			if found != name || !owned(ctx, run, name, label) {
				return "", unavailable
			}
			exists[i] = true
		}
	}
	// A missing volume must never be silently recreated next to a used volume.
	// A partial create requires operator inspection, not new initialization.
	if exists[0] != exists[1] {
		return "", unavailable
	}
	if q.Action == "probe" && !exists[0] {
		return "", nil
	}
	if !exists[0] {
		if q.Action != "initialize" {
			return "", unavailable
		}
		for _, name := range names {
			raw, err := run(ctx, nil, "volume", "create", "--driver", "local", "--label", owner+"="+label, name)
			if err != nil || strings.TrimSpace(string(raw)) != name || !owned(ctx, run, name, label) {
				return "", unavailable
			}
		}
	}
	for _, name := range names {
		out, err := run(ctx, nil, "container", "ls", "--all", "--quiet", "--filter", "volume="+name)
		if err != nil || len(bytes.TrimSpace(out)) != 0 {
			return "", unavailable
		}
	}
	if q.Action == "probe" {
		return "", nil
	}
	if ctx.Err() != nil || !valid(time.Now()) {
		return "", unavailable
	}
	args := []string{"run", "--rm", "--pull=never", "--network=none", "--log-driver=none", "--security-opt=no-new-privileges", "--name", w.Scope + "-seed-a", "--label", owner + "=" + label, "--entrypoint", "/bin/bash"}
	var input []byte
	suffix := ",readonly"
	if q.Action == "initialize" {
		suffix = ""
		args = append(args, "-i",
			"--mount", "type=bind,src="+tlsDir+",dst=/seed-certs,readonly",
			"--tmpfs", "/seed-tls:rw,noexec,nosuid,nodev,mode=0700,size=1m")
		replication := ReplicationPassword(q.Password, w.ManifestSHA256)
		input = make([]byte, 0, len(q.Password)+len(q.JWTSecret)+2*len(replication)+4+65)
		input = append(input, SigningProof(q)...)
		input = append(input, '\n')
		input = append(input, q.Password...)
		input = append(input, '\n')
		input = append(input, q.JWTSecret...)
		input = append(input, '\n')
		input = append(input, replication...)
		input = append(input, '\n')
		input = append(input, PoolMetadataPassword(q.Password, w.ManifestSHA256)...)
		input = append(input, '\n')
		defer clear(input)
	} else {
		args = append(args, "--read-only")
	}
	args = append(args, "--mount", "type=volume,src="+data+",dst=/var/lib/postgresql/data,volume-nocopy"+suffix,
		"--mount", "type=volume,src="+config+",dst=/seed-config,volume-nocopy"+suffix,
		r.Image, "-c", `timeout -s KILL 105 /bin/bash "$@"; exit $?`, "watchdog", "-euc", program, "seed", q.Action, label, strconv.Itoa(w.MaxConnections), jwtClaims, readGuard)
	// Keep the Agent locks through a lost HTTP response. An independent deadline
	// bounds the Docker client. PID 1 waits for a time-limited subprocess, so
	// even an Agent crash cannot leave PostgreSQL running indefinitely.
	op, cancel := context.WithTimeout(context.WithoutCancel(ctx), 120*time.Second)
	defer cancel()
	raw, err = run(op, input, args...)
	id := strings.TrimSpace(string(raw))
	if err != nil || !contracts.ValidPGSystemID(id) {
		return "", unavailable
	}
	return id, nil
}

func owned(ctx context.Context, run command, name, label string) bool {
	raw, err := run(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	var v struct {
		Name, Driver, Scope string
		Labels, Options     map[string]string
	}
	return err == nil && json.Unmarshal(raw, &v) == nil && v.Name == name && v.Driver == "local" && v.Scope == "local" && len(v.Options) == 0 && v.Labels[owner] == label
}

// VolumeOwner derives exactly the label pair used during initialization.
func VolumeOwner(q contracts.HASeedRequest, image string) (string, string) {
	return owner, binding(q, image)
}
