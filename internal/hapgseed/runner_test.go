package hapgseed

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func sample(t *testing.T) contracts.HASeedRequest {
	var rnd [32]byte
	random := func() string { rand.Read(rnd[:]); return hex.EncodeToString(rnd[:16]) }
	id := random()
	w := contracts.HAWorkspaceRequest{ID: random(), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("b", 64), Seat: "A", NodeID: "a", Generation: 1, Action: "check", Replication: "strict_sync", MaxConnections: 64, Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 5432}, {NodeID: "b", WriterPort: 5432}, {NodeID: "c"}}}
	files, err := w.Files()
	if err != nil {
		t.Fatal(err)
	}
	w.SHA256 = contracts.HAWorkspaceDigest(files)
	trust := contracts.HATrustRequest{ID: random(), ServerID: id, ManifestSHA256: w.ManifestSHA256, Scope: w.Scope, Seat: w.Seat, NodeID: w.NodeID, Generation: 1, Action: "check", SHA256: strings.Repeat("c", 64), ExpiresAt: time.Now().UTC().Truncate(time.Second).Add(time.Hour)}
	token := func() string { rand.Read(rnd[:]); return base64.RawURLEncoding.EncodeToString(rnd[:]) }
	return contracts.HASeedRequest{RequireTLS: true, ID: random(), DCS: contracts.HADCSRequest{ID: random(), Action: "check", Trust: trust, Workspace: w}, Action: "initialize", Password: token(), JWTSecret: token()}
}

func TestOfflineSeedLifecycle(t *testing.T) {
	r := Runner{Image: "sha256:" + strings.Repeat("a", 64), Root: t.TempDir()}
	for _, scenario := range []string{"initialize", "probe", "check", "partial", "occupied", "foreign", "driver", "options", "daemon", "unsafe-output", "failed", "malformed", "missing-check", "expired", "legacy-probe", "legacy-init", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			q := sample(t)
			init := q
			tlsDir := filepath.Join(r.Root, ".ha-trust-a", q.DCS.Trust.ID, "postgres")
			if scenario == "symlink" {
				if err := os.MkdirAll(filepath.Dir(tlsDir), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), tlsDir); err != nil {
					t.Fatal(err)
				}
			} else if scenario != "check" && !strings.HasPrefix(scenario, "legacy-") {
				if err := os.MkdirAll(tlsDir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "legacy-probe" {
				q.Action, q.Password, q.JWTSecret = "probe", "", ""
			}
			if scenario == "probe" || scenario == "check" || scenario == "missing-check" {
				q.Password, q.JWTSecret = "", ""
				q.Action = "check"
				if scenario == "probe" {
					q.Action = "probe"
				}
			}
			if scenario == "expired" {
				q.DCS.Trust.ExpiresAt = time.Now().UTC().Truncate(time.Second)
			}
			vols := map[string]string{}
			label := binding(q, r.Image)
			scope := q.DCS.Workspace.Scope
			if scenario != "initialize" && scenario != "probe" && scenario != "missing-check" {
				vols[scope+"-data-a"] = label
				if scenario != "partial" {
					vols[scope+"-config-a"] = label
				}
			}
			if scenario == "foreign" {
				vols[scope+"-config-a"] = "wrong"
			}
			var runs, creates, commands int
			var input []byte
			run := func(ctx context.Context, b []byte, args ...string) ([]byte, error) {
				commands++
				joined := strings.Join(args, " ")
				if strings.Contains(joined, init.Password) || strings.Contains(joined, init.JWTSecret) {
					t.Fatal("credential leaked in arguments")
				}
				if args[0] != "run" && b != nil {
					t.Fatal("unexpected input")
				}
				last := args[len(args)-1]
				switch args[0] + " " + args[1] {
				case "image inspect":
					return fmt.Appendf(nil, `{"Id":"%s"}`, r.Image), nil
				case "volume ls":
					if scenario == "daemon" {
						return nil, errors.New(init.Password)
					}
					n := strings.TrimSuffix(strings.TrimPrefix(last, "name=^"), "$")
					if vols[n] != "" {
						return []byte(n), nil
					}
					return nil, nil
				case "volume create":
					creates++
					if !slices.Contains(args, owner+"="+label) || vols[last] != "" {
						t.Fatal("created unowned volume")
					}
					vols[last] = label
					return []byte(last), nil
				case "volume inspect":
					driver, opts := "local", "null"
					if scenario == "driver" {
						driver = "remote"
					}
					if scenario == "options" {
						opts = `{"device":"/data"}`
					}
					return fmt.Appendf(nil, `{"Name":"%s","Driver":"%s","Options":%s,"Scope":"local","Labels":{"%s":"%s"}}`, last, driver, opts, owner, vols[last]), nil
				case "container ls":
					if scenario == "occupied" {
						return []byte("active"), nil
					}
					return nil, nil
				case "run --rm":
					runs++
					if args[len(args)-2] != jwtClaims || !strings.Contains(jwtClaims, "request.jwt.claims") {
						t.Fatal("missing JWT compatibility migration")
					}
					if last != readGuard || !strings.Contains(readGuard, "require_fresh_replica") {
						t.Fatal("missing replica admission migration")
					}
					for _, flag := range []string{"--pull=never", "--network=none", "--log-driver=none", r.Image, program, owner + "=" + label} {
						if !slices.Contains(args, flag) {
							t.Fatal("missing isolated runtime flag", flag)
						}
					}
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("unbounded runtime")
					}
					if q.Action == "check" {
						if strings.Contains(joined, "type=bind") || b != nil || !slices.Contains(args, "--read-only") || strings.Count(joined, ",readonly") != 2 {
							t.Fatal("writable verification")
						}
					} else {
						if !slices.Contains(args, "type=bind,src="+tlsDir+",dst=/seed-certs,readonly") || strings.Count(joined, "type=bind") != 1 || !slices.Contains(args, "/seed-tls:rw,noexec,nosuid,nodev,mode=0700,size=1m") {
							t.Fatal("TLS material must be mounted separately, read-only, and copied only into memory")
						}
						if string(b) != SigningProof(q)+"\n"+q.Password+"\n"+q.JWTSecret+"\n"+ReplicationPassword(q.Password, q.DCS.Workspace.ManifestSHA256)+"\n"+PoolMetadataPassword(q.Password, q.DCS.Workspace.ManifestSHA256)+"\n" {
							t.Fatal("wrong bootstrap inputs")
						}
						input = b
					}
					switch scenario {
					case "unsafe-output":
						return []byte(init.Password), nil
					case "failed":
						return []byte("123"), errors.New(init.JWTSecret)
					case "malformed":
						return []byte("123\n123"), nil
					}
					return []byte("123\n"), nil
				default:
					t.Fatal("unexpected Docker operation")
				}
				return nil, nil
			}
			got, err := r.apply(t.Context(), q, run)
			if scenario == "initialize" || scenario == "check" {
				if err != nil || got != "123" {
					t.Fatal("failed seed")
				}
			} else if scenario == "probe" {
				if err != nil || got != "" {
					t.Fatal("unexpected probe result")
				}
			} else if err != unavailable || got != "" {
				t.Fatal("unsafe acceptance or output")
			}
			if (scenario == "expired" || scenario == "symlink" || strings.HasPrefix(scenario, "legacy-")) && commands != 0 {
				t.Fatal("executed stale request")
			}
			if (scenario == "initialize" && creates != 2) || (scenario != "initialize" && creates != 0) {
				t.Fatal("unexpected volume creation")
			}
			wantRun := slices.Contains([]string{"initialize", "check", "unsafe-output", "failed", "malformed"}, scenario)
			if (runs == 1) != wantRun || runs > 1 {
				t.Fatal("unexpected execution count")
			}
			for _, v := range input {
				if v != 0 {
					t.Fatal("unwiped input")
				}
			}
		})
	}
}

func TestSeedRejectsDowngradedTransport(t *testing.T) {
	q := sample(t)
	q.RequireTLS = false
	if q.ValidAt(time.Now()) {
		t.Fatal("accepted legacy initialization")
	}
	q.Action, q.Password, q.JWTSecret = "probe", "", ""
	if q.ValidAt(time.Now()) {
		t.Fatal("accepted legacy preflight")
	}
	q.Action = "check"
	if !q.ValidAt(time.Now()) {
		t.Fatal("blocked read-only legacy verification")
	}
}

func TestSigningProofFollowsClusterNotSeat(t *testing.T) {
	q := sample(t)
	original := SigningProof(q)
	other := q
	other.DCS.Workspace.Seat = "B"
	other.DCS.Workspace.NodeID = "b"
	other.DCS.Workspace.SHA256 = strings.Repeat("a", 64)
	if SigningProof(other) != original {
		t.Fatal("physical replica lost cluster identity")
	}
	for _, change := range []func(*contracts.HASeedRequest){
		func(r *contracts.HASeedRequest) { r.JWTSecret = sample(t).JWTSecret },
		func(r *contracts.HASeedRequest) { r.ID = sample(t).ID },
		func(r *contracts.HASeedRequest) { r.DCS.Workspace.Scope = sample(t).DCS.Workspace.Scope },
		func(r *contracts.HASeedRequest) { r.DCS.Workspace.ManifestSHA256 = strings.Repeat("d", 64) },
	} {
		other = q
		change(&other)
		if SigningProof(other) == original {
			t.Fatal("foreign proof accepted")
		}
	}
}
